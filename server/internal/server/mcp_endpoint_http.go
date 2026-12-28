package server

import (
	"context"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/krillinai/Clawee/server/internal/mcpauth"
	"github.com/krillinai/Clawee/server/internal/mcpgateway"
	"github.com/krillinai/Clawee/server/internal/mcpserver"
	"github.com/krillinai/Clawee/server/internal/workflow"
)

var upstreamEndpointServerIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

type upstreamMCPHandlerRegistry struct {
	mu       sync.Mutex
	opts     Options
	handlers map[string]http.Handler
}

func newUpstreamMCPHandlerRegistry(opts Options) *upstreamMCPHandlerRegistry {
	return &upstreamMCPHandlerRegistry{opts: opts, handlers: map[string]http.Handler{}}
}

func (r *upstreamMCPHandlerRegistry) handler(endpointPath, serverID string) http.Handler {
	r.mu.Lock()
	defer r.mu.Unlock()
	if handler := r.handlers[endpointPath]; handler != nil {
		return handler
	}
	handler := newMCPHandler(r.opts, serverID, endpointPath)
	r.handlers[endpointPath] = handler
	return handler
}

func mountMCPEndpoints(router *gin.Engine, opts Options) {
	feedbackOpts := opts
	feedbackOpts.MCPAuth.Enabled = true
	feedbackOpts.MCPAuth.DemoTokens = nil
	feedbackHandler := newMCPHandler(feedbackOpts, "feedback", "/mcp/feedback")
	router.Any("/mcp/feedback", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		if opts.FeedbackService == nil {
			c.Status(404)
			return
		}
		if opts.AccountService == nil || opts.RBACService == nil || opts.DataAccessService == nil || opts.MCPAuth.AccountTokenStore == nil || opts.MCPAuth.AccountService == nil {
			c.Status(503)
			return
		}
		feedbackHandler.ServeHTTP(c.Writer, c.Request)
	})
	router.Any("/.well-known/oauth-protected-resource/mcp/feedback", func(c *gin.Context) {
		if opts.FeedbackService == nil {
			c.Status(404)
			return
		}
		auth.ProtectedResourceMetadataHandler(mcpauth.ProtectedResourceMetadata(mcpAuthConfig(feedbackOpts, "/mcp/feedback"))).ServeHTTP(c.Writer, c.Request)
	})
	rootHandler := newMCPHandler(opts, "", "/mcp")
	router.Any("/mcp", gin.WrapH(rootHandler))
	if opts.MCPAuth.Enabled && opts.ProxyGateway != nil && opts.WorkflowService != nil && opts.WorkflowService.DB != nil {
		opts.ProxyGateway.SetWorkflowGateResourceResolver(func(ctx context.Context, taskID, userID string) ([]string, []string, error) {
			task, err := opts.WorkflowService.Task(ctx, taskID, userID, "agent")
			if err != nil || task.Resources == nil {
				return nil, nil, workflow.ErrForbidden
			}
			return task.Resources.KnowledgeBaseIDs, task.Resources.MCPServerIDs, nil
		})
		router.Any("/mcp/workflow/:task_id", gin.WrapH(newWorkflowMCPHandler(opts)))
	}

	registry := newUpstreamMCPHandlerRegistry(opts)
	serve := func(c *gin.Context, serverID, endpointPath string) {
		if !upstreamEndpointServerIDPattern.MatchString(serverID) || !activeUpstreamServer(c.Request, opts.ProxyGateway, serverID) {
			c.Status(http.StatusNotFound)
			return
		}
		registry.handler(endpointPath, serverID).ServeHTTP(c.Writer, c.Request)
	}
	router.Any("/mcp/servers/:server_id", func(c *gin.Context) {
		serverID := c.Param("server_id")
		serve(c, serverID, "/mcp/servers/"+serverID)
	})
	router.Any("/mcp/knowledge", func(c *gin.Context) {
		if !activeUpstreamServer(c.Request, opts.ProxyGateway, mcpgateway.KnowledgeAdapterServerID) {
			c.Status(http.StatusNotFound)
			return
		}
		if opts.MCPAuth.Enabled {
			c.Header("X-Knowledge-Scope", "1")
		}
		if opts.MCPAuth.Enabled && c.Request.Method == http.MethodOptions {
			c.Header("Cache-Control", "no-store")
			c.Status(http.StatusNoContent)
			return
		}
		registry.handler("/mcp/knowledge", mcpgateway.KnowledgeAdapterServerID).ServeHTTP(c.Writer, c.Request)
	})

	if !opts.MCPAuth.Enabled {
		return
	}
	router.Any("/.well-known/oauth-protected-resource/mcp", gin.WrapH(
		auth.ProtectedResourceMetadataHandler(mcpauth.ProtectedResourceMetadata(mcpAuthConfig(opts, "/mcp"))),
	))
	router.Any("/.well-known/oauth-protected-resource/mcp/servers/:server_id", func(c *gin.Context) {
		serverID := c.Param("server_id")
		if !upstreamEndpointServerIDPattern.MatchString(serverID) || !activeUpstreamServer(c.Request, opts.ProxyGateway, serverID) {
			c.Status(http.StatusNotFound)
			return
		}
		path := "/mcp/servers/" + serverID
		auth.ProtectedResourceMetadataHandler(mcpauth.ProtectedResourceMetadata(mcpAuthConfig(opts, path))).ServeHTTP(c.Writer, c.Request)
	})
	router.Any("/.well-known/oauth-protected-resource/mcp/knowledge", func(c *gin.Context) {
		if !activeUpstreamServer(c.Request, opts.ProxyGateway, mcpgateway.KnowledgeAdapterServerID) {
			c.Status(http.StatusNotFound)
			return
		}
		auth.ProtectedResourceMetadataHandler(mcpauth.ProtectedResourceMetadata(mcpAuthConfig(opts, "/mcp/knowledge"))).ServeHTTP(c.Writer, c.Request)
	})
}

func newWorkflowMCPHandler(opts Options) http.Handler {
	type workflowMCPContext struct {
		id, accountToken string
		resources        *workflow.NodeResources
	}
	verify := mcpauth.NewStaticTokenVerifier(mcpAuthConfig(opts, "/mcp"))
	stream := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		scope := auth.TokenInfoFromContext(r.Context()).Extra["workflow_resources"].(workflowMCPContext)
		return mcpserver.New(mcpserver.Options{ProxyGateway: opts.ProxyGateway, WorkflowResources: scope.resources, WorkflowTaskID: scope.id, WorkflowAccountToken: scope.accountToken}, r)
	}, &mcp.StreamableHTTPOptions{Stateless: true, PropagateRequestCancellation: true})
	serve := auth.RequireBearerToken(func(ctx context.Context, token string, req *http.Request) (*auth.TokenInfo, error) {
		taskID := strings.TrimPrefix(req.URL.Path, "/mcp/workflow/")
		agentID, accountToken, valid := opts.ProxyGateway.OpenWorkflowCredential(token, taskID)
		if !valid {
			return nil, auth.ErrInvalidToken
		}
		request := req.Clone(ctx)
		request.Header.Set("X-Claw-Agent-ID", agentID)
		info, err := verify(ctx, accountToken, request)
		if err != nil {
			return nil, err
		}
		task, err := opts.WorkflowService.Task(ctx, taskID, info.UserID, "agent")
		if err != nil || task.Resources == nil {
			return nil, auth.ErrInvalidToken
		}
		info.Extra["workflow_resources"] = workflowMCPContext{id: taskID, accountToken: accountToken, resources: task.Resources}
		return info, nil
	}, &auth.RequireBearerTokenOptions{Scopes: opts.MCPAuth.RequiredScopes})(stream)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Accel-Buffering", "no")
		serve.ServeHTTP(w, r)
	})
}

func newMCPHandler(opts Options, upstreamServerID, endpointPath string) http.Handler {
	var handler http.Handler = mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return mcpserver.New(mcpserver.Options{
			ProxyGateway:     opts.ProxyGateway,
			UpstreamServerID: upstreamServerID,
			Workflow:         opts.WorkflowService,
			Accounts:         opts.AccountService,
		}, r)
	}, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		PropagateRequestCancellation: true,
	})
	if opts.MCPAuth.Enabled {
		handler = mcpauth.RequireBearerToken(mcpAuthConfig(opts, endpointPath))(handler)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if upstreamServerID == "feedback" || opts.FeedbackService != nil {
			w.Header().Set("Cache-Control", "no-store")
		} else {
			w.Header().Set("Cache-Control", "no-cache, no-transform")
		}
		w.Header().Set("X-Accel-Buffering", "no")
		handler.ServeHTTP(w, r)
	})
}

func mcpAuthConfig(opts Options, endpointPath string) mcpauth.Config {
	resource := endpointResourceURL(opts.MCPAuth, endpointPath)
	metadataPath := "/.well-known/oauth-protected-resource" + endpointPath
	metadataURL := endpointResourceURL(opts.MCPAuth, metadataPath)
	if endpointPath == "/mcp" {
		resource = opts.MCPAuth.Resource
		metadataURL = opts.MCPAuth.ResourceMetadataURL
	}
	return mcpauth.Config{
		Enabled:              opts.MCPAuth.Enabled,
		Resource:             resource,
		ResourceMetadataURL:  metadataURL,
		AuthorizationServers: opts.MCPAuth.AuthorizationServers,
		RequiredScopes:       opts.MCPAuth.RequiredScopes,
		DemoTokens:           opts.MCPAuth.DemoTokens,
		AccountTokenStore:    opts.MCPAuth.AccountTokenStore,
		AccountService:       opts.MCPAuth.AccountService,
	}
}

func endpointResourceURL(authOpts MCPAuthOptions, path string) string {
	base := strings.TrimRight(strings.TrimSpace(authOpts.PublicBaseURL), "/")
	if base == "" {
		parsed, err := url.Parse(authOpts.Resource)
		if err == nil && parsed.Scheme != "" && parsed.Host != "" {
			parsed.Path = strings.TrimSuffix(parsed.Path, "/mcp")
			parsed.RawPath = ""
			parsed.RawQuery = ""
			parsed.Fragment = ""
			base = strings.TrimRight(parsed.String(), "/")
		}
	}
	return base + path
}

func activeUpstreamServer(r *http.Request, proxy *mcpgateway.Service, serverID string) bool {
	if proxy == nil || r == nil {
		return false
	}
	server, err := proxy.Store().GetUpstreamServer(r.Context(), serverID)
	return err == nil && server.DeletedAt == nil && server.Status == mcpgateway.StatusActive
}

package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/krillinai/Clawee/server/internal/accounts"
	"github.com/krillinai/Clawee/server/internal/dshauth"
)

const (
	dshAuthPath         = "/api/v1/auth/dsh"
	dshAuthorizePath    = dshAuthPath + "/authorize"
	dshResumePath       = dshAuthPath + "/resume"
	dshTokenPrefix      = "dsh_v1_"
	dshBrowserTTL       = 10 * time.Minute
	dshCodeTTL          = time.Minute
	dshCredentialTTL    = 30 * 24 * time.Hour
	dshRequestBodyLimit = 4096
)

var (
	dshRedirectPattern = regexp.MustCompile(`^http://127\.0\.0\.1:([1-9][0-9]{0,4})/oauth/aigateway/callback$`)
	dshVerifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	dshConsentPage     = template.Must(template.New("dsh-consent").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>授权 DeepSeek Harness</title><style>
body{color-scheme:light dark;font:1rem/1.6 system-ui,sans-serif;margin:10vh auto;padding:0 1rem;max-width:38rem}
form{display:flex;gap:.75rem;flex-wrap:wrap}button{font:inherit;padding:.45rem .85rem}
code{overflow-wrap:anywhere}</style></head>
<body><main><h1>授权 DeepSeek Harness</h1>
<p>是否允许本机 DeepSeek Harness 使用账户 <strong>{{.Name}}</strong> 调用 AI Gateway 模型？</p>
<p>此授权有效期为 30 天，仅用于模型调用；调用遵循账户的模型路由和审计策略。不授予管理台、用户端 API 或 MCP 访问权限。</p>
<p>回调地址：<code>{{.Redirect}}</code>。如未主动从本机发起连接，请选择拒绝。</p>
<form method="post" action="/api/v1/auth/dsh/authorize">
<input type="hidden" name="csrf" value="{{.CSRF}}">
<button type="submit" name="decision" value="deny">拒绝</button>
<button type="submit" name="decision" value="approve">批准模型访问</button>
</form></main></body></html>`))
)

func dshAuthEnabled(opts Options) bool {
	return opts.DSHAuthStore != nil && opts.AccountService != nil && opts.ProxyGateway != nil && modelAccessMode(opts) == ModelAccessPlatformManaged
}

func mountDSHAuthRoutes(auth *gin.RouterGroup, opts Options, cookies authCookieConfig) {
	if !dshAuthEnabled(opts) {
		return
	}
	h := dshAuthHandler{store: opts.DSHAuthStore, accounts: opts.AccountService, cookies: cookies, logger: opts.Logger}
	group := auth.Group("/dsh", dshRateLimit(opts.FeedbackTrustedProxies))
	group.GET("", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"data": gin.H{"version": 1}}) })
	group.GET("/authorize", h.authorize)
	group.POST("/authorize", h.consent)
	group.GET("/resume", h.resume)
	group.POST("/token", h.token)
	group.POST("/revoke", h.revoke)
}

type dshAuthHandler struct {
	store    dshauth.Store
	accounts *accounts.Service
	cookies  authCookieConfig
	logger   *zap.Logger
}

type dshAuthorizeRequest struct{ redirect, state, challenge string }

func validDSHRedirect(raw string) bool {
	matches := dshRedirectPattern.FindStringSubmatch(raw)
	if matches == nil {
		return false
	}
	port, err := strconv.Atoi(matches[1])
	return err == nil && port <= 65535
}

func parseDSHAuthorizeQuery(raw string) (req dshAuthorizeRequest, ok bool) {
	if len(raw) > 1024 {
		return req, false
	}
	query, err := url.ParseQuery(raw)
	if err != nil || len(query) != 4 {
		return req, false
	}
	for _, name := range []string{"redirect_uri", "state", "code_challenge", "code_challenge_method"} {
		if len(query[name]) != 1 {
			return req, false
		}
	}
	req = dshAuthorizeRequest{query.Get("redirect_uri"), query.Get("state"), query.Get("code_challenge")}
	return req, validDSHRedirect(req.redirect) && validBase64URL32(req.state) && validBase64URL32(req.challenge) && query.Get("code_challenge_method") == pkceMethodS256
}

func dshBrowserCookie(secure bool) string {
	if secure {
		return "__Host-claw_dsh_flow"
	}
	return "claw_dsh_flow"
}

func dshFlowCookie(r *http.Request, secure bool) string {
	cookie, err := r.Cookie(dshBrowserCookie(secure))
	if err != nil || !validBase64URL32(cookie.Value) {
		return ""
	}
	return cookie.Value
}

func (h dshAuthHandler) setFlowCookie(c *gin.Context, flow string, maxAge int) {
	http.SetCookie(c.Writer, &http.Cookie{
		Name: dshBrowserCookie(h.cookies.Secure), Value: flow, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: h.cookies.Secure, SameSite: http.SameSiteLaxMode,
	})
}

func (h dshAuthHandler) browserIdentity(c *gin.Context) (accounts.AuthenticatedIdentity, error) {
	cookie, err := c.Request.Cookie(h.cookies.FrontendName)
	if err != nil {
		return accounts.AuthenticatedIdentity{}, accounts.ErrInvalidSession
	}
	identity, err := h.accounts.AuthenticateToken(c.Request.Context(), cookie.Value, accounts.AudienceFrontend)
	if err == nil && identity.Principal.ClientID != accounts.ClientWeb {
		return accounts.AuthenticatedIdentity{}, accounts.ErrInvalidSession
	}
	return identity, err
}

func dshConsentCSRF(flow, sessionID string) string {
	mac := hmac.New(sha256.New, []byte(flow))
	_, _ = mac.Write([]byte("dsh-consent:" + sessionID))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (h dshAuthHandler) authorize(c *gin.Context) {
	rawQuery := c.Request.URL.RawQuery
	req, ok := parseDSHAuthorizeQuery(rawQuery)
	if !ok {
		authBadRequest(c)
		return
	}

	ctx, now := c.Request.Context(), time.Now().UTC()
	flow := dshFlowCookie(c.Request, h.cookies.Secure)
	pendingQuery := ""
	if flow != "" {
		var err error
		pendingQuery, err = h.store.BrowserFlow(ctx, hashOAuthState(flow), now)
		if err != nil && !errors.Is(err, dshauth.ErrNotFound) {
			authError(c, err)
			return
		}
	}
	if pendingQuery != rawQuery {
		var err error
		flow, err = randomOAuthState()
		if err != nil {
			authError(c, err)
			return
		}
		if err := h.store.StartBrowserFlow(ctx, hashOAuthState(flow), rawQuery, now, now.Add(dshBrowserTTL)); err != nil {
			authError(c, err)
			return
		}
		h.setFlowCookie(c, flow, int(dshBrowserTTL.Seconds()))
	}
	identity, err := h.browserIdentity(c)
	if errors.Is(err, accounts.ErrInvalidSession) {
		c.Redirect(http.StatusFound, "/login?dsh=1")
		return
	}
	if err != nil {
		authError(c, err)
		return
	}

	c.Header("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' http://127.0.0.1:*; frame-ancestors 'none'; base-uri 'none'")
	c.Header("X-Frame-Options", "DENY")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Content-Type", "text/html; charset=utf-8")
	_ = dshConsentPage.Execute(c.Writer, struct{ Name, Redirect, CSRF string }{
		identity.Account.DisplayName(), req.redirect, dshConsentCSRF(flow, identity.Principal.SessionID),
	})
}

func (h dshAuthHandler) resume(c *gin.Context) {
	query, err := h.pendingQuery(c, dshFlowCookie(c.Request, h.cookies.Secure), time.Now().UTC())
	if err != nil {
		h.flowError(c, err)
		return
	}
	if _, ok := parseDSHAuthorizeQuery(query); !ok {
		h.flowError(c, dshauth.ErrNotFound)
		return
	}
	c.Redirect(http.StatusFound, dshAuthorizePath+"?"+query)
}

func (h dshAuthHandler) pendingQuery(c *gin.Context, flow string, now time.Time) (string, error) {
	if flow == "" {
		return "", dshauth.ErrNotFound
	}
	return h.store.BrowserFlow(c.Request.Context(), hashOAuthState(flow), now)
}

func (h dshAuthHandler) flowError(c *gin.Context, err error) {
	if errors.Is(err, dshauth.ErrNotFound) {
		abortAuthorizationError(c, http.StatusBadRequest, "invalid_flow", "授权请求已失效，请在 DeepSeek Harness 中重新发起连接")
	} else {
		authError(c, err)
	}
}

func (h dshAuthHandler) consent(c *gin.Context) {
	if site := c.GetHeader("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		abortAuthorizationError(c, http.StatusForbidden, "invalid_csrf", "无法验证授权请求")
		return
	}
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, dshRequestBodyLimit)
	if err := c.Request.ParseForm(); err != nil || len(c.Request.PostForm["csrf"]) != 1 || len(c.Request.PostForm["decision"]) != 1 {
		authBadRequest(c)
		return
	}
	identity, err := h.browserIdentity(c)
	if err != nil {
		authError(c, err)
		return
	}
	flow := dshFlowCookie(c.Request, h.cookies.Secure)
	if flow == "" || !hmac.Equal([]byte(c.PostForm("csrf")), []byte(dshConsentCSRF(flow, identity.Principal.SessionID))) {
		abortAuthorizationError(c, http.StatusForbidden, "invalid_csrf", "无法验证授权请求")
		return
	}
	now := time.Now().UTC()
	query, err := h.pendingQuery(c, flow, now)
	if err != nil {
		h.flowError(c, err)
		return
	}
	req, ok := parseDSHAuthorizeQuery(query)
	if !ok {
		h.flowError(c, dshauth.ErrNotFound)
		return
	}
	result := url.Values{"state": {req.state}}
	var grant *dshauth.Grant
	switch c.PostForm("decision") {
	case "deny":
		result.Set("error", "access_denied")
	case "approve":
		code, err := randomOAuthState()
		if err != nil {
			authError(c, err)
			return
		}
		grant = &dshauth.Grant{CodeHash: hashOAuthState(code), UserID: identity.Account.UserID,
			RedirectURI: req.redirect, Challenge: req.challenge, ExpiresAt: now.Add(dshCodeTTL)}
		result.Set("code", code)
	default:
		authBadRequest(c)
		return
	}
	if err := h.store.FinishBrowserFlow(c.Request.Context(), hashOAuthState(flow), grant, now); err != nil {
		h.flowError(c, err)
		return
	}
	h.setFlowCookie(c, "", -1)
	c.Redirect(http.StatusSeeOther, req.redirect+"?"+result.Encode())
}

func (h dshAuthHandler) token(c *gin.Context) {
	var req struct {
		GrantType    string `json:"grant_type"`
		Code         string `json:"code"`
		RedirectURI  string `json:"redirect_uri"`
		CodeVerifier string `json:"code_verifier"`
	}
	media, _, _ := mime.ParseMediaType(c.GetHeader("Content-Type"))
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, dshRequestBodyLimit)
	decoder := json.NewDecoder(c.Request.Body)
	decoder.DisallowUnknownFields()
	if media != "application/json" || decoder.Decode(&req) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		req.GrantType != "authorization_code" || !validBase64URL32(req.Code) || !validDSHRedirect(req.RedirectURI) || !dshVerifierPattern.MatchString(req.CodeVerifier) {
		authBadRequest(c)
		return
	}
	secret, err := randomOAuthState()
	if err != nil {
		authError(c, err)
		return
	}
	id, err := randomOAuthState()
	if err != nil {
		authError(c, err)
		return
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	token := dshTokenPrefix + secret
	credential := dshauth.Credential{ID: "dsh_" + id, Hash: hashOAuthState(token), ExpiresAt: now.Add(dshCredentialTTL)}
	ctx := c.Request.Context()
	account, err := h.store.Exchange(ctx, hashOAuthState(req.Code), req.RedirectURI, pkceChallenge(req.CodeVerifier), credential, now)
	if errors.Is(err, dshauth.ErrNotFound) {
		abortAuthorizationError(c, http.StatusBadRequest, "invalid_grant", "授权码无效或已失效")
		return
	}
	if err != nil {
		authError(c, err)
		return
	}
	if h.logger != nil {
		h.logger.Info("DSH model credential issued", zap.String("user_id", account.UserID), zap.String("credential_id", credential.ID), zap.String("request_id", requestIDFromContext(ctx)))
	}
	c.JSON(http.StatusOK, gin.H{"data": gin.H{
		"access_token": token, "token_type": "Bearer", "expires_at": credential.ExpiresAt.Format(time.RFC3339Nano),
		"account": account,
	}})
}

func (h dshAuthHandler) revoke(c *gin.Context) {
	token := bearerToken(c.Request)
	if token == "" || strings.ContainsAny(token, " ,\t") || len(c.Request.Header.Values("Authorization")) != 1 {
		c.Header("WWW-Authenticate", "Bearer")
		abortAuthorizationError(c, http.StatusUnauthorized, "unauthorized", "需要 Bearer 凭据")
		return
	}
	if strings.HasPrefix(token, dshTokenPrefix) && validBase64URL32(strings.TrimPrefix(token, dshTokenPrefix)) {
		if err := h.store.Revoke(c.Request.Context(), hashOAuthState(token), time.Now().UTC()); err != nil {
			authError(c, err)
			return
		}
	}
	c.Status(http.StatusNoContent)
}

func dshRateLimit(trustedProxies []string) gin.HandlerFunc {
	const minute = time.Minute
	var mu sync.Mutex
	var reset time.Time
	counts := map[string]int{}
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Header("Pragma", "no-cache")
		c.Header("Referrer-Policy", "no-referrer")
		key := feedbackClientIP(c.Request, trustedProxies)
		now := time.Now()
		mu.Lock()
		if !now.Before(reset) {
			clear(counts)
			reset = now.Add(minute)
		}
		_, known := counts[key]
		allowed := counts[key] < 60 && (known || len(counts) < 4096)
		if allowed {
			counts[key]++
		}
		mu.Unlock()
		if !allowed {
			c.Header("Retry-After", "60")
			abortAuthorizationError(c, http.StatusTooManyRequests, "rate_limit_exceeded", "请求过于频繁，请稍后重试")
			return
		}
		c.Next()
	}
}

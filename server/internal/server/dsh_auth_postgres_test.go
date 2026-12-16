package server_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/krillinai/Clawee/server/internal/accounts"
	"github.com/krillinai/Clawee/server/internal/activity"
	"github.com/krillinai/Clawee/server/internal/agentprovisioning"
	"github.com/krillinai/Clawee/server/internal/dataaccess"
	"github.com/krillinai/Clawee/server/internal/dingtalk"
	"github.com/krillinai/Clawee/server/internal/dshauth"
	"github.com/krillinai/Clawee/server/internal/mcpgateway"
	"github.com/krillinai/Clawee/server/internal/office/dashboard"
	"github.com/krillinai/Clawee/server/internal/office/httpapi"
	officestore "github.com/krillinai/Clawee/server/internal/office/store"
	"github.com/krillinai/Clawee/server/internal/rbac"
	"github.com/krillinai/Clawee/server/internal/server"
	"github.com/krillinai/Clawee/server/internal/store"
	"github.com/krillinai/Clawee/server/internal/testpostgres"
)

const (
	dshTestPath = "/api/v1/auth/dsh"
	dshCallback = "http://127.0.0.1:49153/oauth/aigateway/callback"
	dshState    = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	dshVerifier = "test-verifier-0123456789012345678901234567890"
)

var dshCSRFField = regexp.MustCompile(`name="csrf" value="([A-Za-z0-9_-]{43})"`)

func dshFlowURL() string {
	return dshFlowURLFor(dshCallback)
}

func dshFlowURLFor(callback string) string {
	challenge := sha256.Sum256([]byte(dshVerifier))
	return dshTestPath + "/authorize?" + url.Values{
		"redirect_uri": {callback}, "state": {dshState},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(challenge[:])}, "code_challenge_method": {"S256"},
	}.Encode()
}

func dshRequest(router http.Handler, method, path, body, mediaType, token string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if mediaType != "" {
		r.Header.Set("Content-Type", mediaType)
	}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	for _, cookie := range cookies {
		r.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func dshExpectStatus(t *testing.T, w *httptest.ResponseRecorder, want int) {
	t.Helper()
	if w.Code != want {
		t.Fatalf("status = %d, want %d: %s", w.Code, want, w.Body.String())
	}
}

func dshConsentProof(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	dshExpectStatus(t, w, 200)
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" ||
		w.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(w.Body.String(), "批准访问") ||
		!strings.Contains(w.Body.String(), "账号资料（账号 ID、名称和头像）") {
		t.Fatalf("missing consent screen or security headers: %v", w.Header())
	}
	match := dshCSRFField.FindStringSubmatch(w.Body.String())
	if len(match) != 2 {
		t.Fatal("missing consent proof")
	}
	return match[1]
}

func dshConsentRequest(router http.Handler, proof, decision string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	return dshRequest(router, "POST", dshTestPath+"/authorize", url.Values{"csrf": {proof}, "decision": {decision}}.Encode(), "application/x-www-form-urlencoded", "", cookies...)
}

func dshExchangeRequest(router http.Handler, code, redirect, verifier string) *httptest.ResponseRecorder {
	payload, _ := json.Marshal(map[string]string{"grant_type": "authorization_code", "code": code, "redirect_uri": redirect, "code_verifier": verifier})
	return dshRequest(router, "POST", dshTestPath+"/token", string(payload), "application/json", "")
}

func TestDSHPostgresAuthorizationLifecycle(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testpostgres.New(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	accountStore := accounts.NewPostgresStore(pool)
	accountService := accounts.NewService(accounts.Config{Store: accountStore, JWTSigningKey: []byte(testJWTKey)})
	rbacService := rbac.NewService(rbac.Config{Store: rbac.NewPostgresStore(pool), Accounts: accountService})
	if err := rbacService.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	admin, err := accountService.Register(ctx, accounts.RegisterRequest{Email: "admin-dsh@example.com", Name: "Admin", Password: "test-passw0rd!"})
	if err != nil {
		t.Fatal(err)
	}
	if err := rbacService.BootstrapAdmin(ctx, admin.Account.UserID); err != nil {
		t.Fatal(err)
	}
	reg, err := accountService.Register(ctx, accounts.RegisterRequest{Email: "dsh@example.com", Name: "<DSH Tester>", Password: "test-passw0rd!"})
	if err != nil {
		t.Fatal(err)
	}
	if hasAdmin, err := rbacService.HasAnyPermission(ctx, reg.Account.UserID); err != nil || hasAdmin {
		t.Fatalf("expected an ordinary account: admin=%t err=%v", hasAdmin, err)
	}
	if err := accountService.BindExternalIdentity(ctx, reg.Account.UserID, accounts.AccountIdentity{
		ProviderType: "dingtalk", ProviderKey: "default", ProviderSubject: "dsh-staff", ExternalUserID: "staff-1", VerifiedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	upstreamRequests := make(chan string, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamRequests <- r.URL.Path + " " + r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-AI-Gateway-Auth-Status", "rejected")
		_, _ = io.WriteString(w, `{"id":"test-completion","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"完成"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
	}))
	defer upstream.Close()
	modelGroups := mcpgateway.NewMemoryModelGroupStore()
	cipher := mcpgateway.NewStaticTokenCipherForTest([]byte(testJWTKey[:32]))
	key, err := cipher.Encrypt([]byte("test-upstream-key"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := modelGroups.SaveModelUpstreamAccount(ctx, mcpgateway.ModelUpstreamAccount{ID: "dsh-test-upstream", Name: "test", BaseURL: upstream.URL + "/v1", APIKeyCiphertext: key,
		ManualModels: []string{"dsh-test-model"}, Status: mcpgateway.ModelGroupStatusActive, HealthStatus: "healthy", CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := modelGroups.SaveModelGroup(ctx, mcpgateway.ModelGroupConfig{
		ModelGroup: mcpgateway.ModelGroup{ID: "default", Name: "default", RouteStrategy: mcpgateway.ModelGroupRouteFailover, DefaultModel: "dsh-test-model", Status: mcpgateway.ModelGroupStatusActive, CreatedAt: now, UpdatedAt: now},
		Accounts:   []mcpgateway.ModelGroupAccount{{UpstreamAccountID: "dsh-test-upstream", Priority: 0, Weight: 1}},
	}); err != nil {
		t.Fatal(err)
	}

	gatewayStore := store.NewMCPGatewayStore(pool)
	proxy := mcpgateway.NewService(mcpgateway.Config{Store: gatewayStore, TokenCipher: cipher})
	officeDB := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = officeDB.Close() })
	officeStore := officestore.NewPostgresStore(officeDB)
	dashboardAPI := httpapi.NewDashboardAPI(officeStore, nil, nil)
	access := dataaccess.NewService(dataaccess.NewMemoryStore())
	activityService, err := activity.NewService(store.NewModelUsageSnapshotStore(pool), officeStore, store.NewMCPUsagePostgresStore(pool), "Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	opts := server.Options{AccountService: accountService, RBACService: rbacService, DSHAuthStore: dshauth.NewPostgresStore(pool), SessionCookieSecure: true,
		DataAccessService:        access,
		OfficeDashboardAPI:       dashboardAPI,
		OfficeUserDashboardAPI:   dashboardAPI.UserHandler(officeStore, officeStore),
		ActivityService:          activityService,
		AgentProvisioningService: agentprovisioning.NewService(accountService, proxy),
		ProxyGateway:             proxy, ModelGroupStore: modelGroups, ModelUpstreamStore: modelGroups, ModelCredentialCipher: cipher,
		MCPAuth: server.MCPAuthOptions{Enabled: true, RequiredScopes: []string{"mcp:call"}, AccountTokenStore: gatewayStore, AccountService: accountService},
		DingTalkAuth: server.DingTalkAuthOptions{Enabled: true, ProviderKey: "default", RedirectURL: "https://gateway.test/api/v1/auth/dingtalk/callback", StateTTL: 10 * time.Minute,
			Client: fakeDingTalkClient{member: dingtalk.Member{UnionID: "dsh-staff", UserID: "staff-1", Name: "DSH Tester", Email: "dsh@example.com"}}},
	}
	router := server.NewRouter(opts)
	preflight := dshRequest(router, "GET", dshTestPath, "", "", "")
	dshExpectStatus(t, preflight, 200)
	if preflight.Body.String() != `{"data":{"agent_session":true,"version":1}}` {
		t.Fatalf("preflight response: %s", preflight.Body.String())
	}

	unauthenticated := dshRequest(router, "GET", dshFlowURL(), "", "", "")
	dshExpectStatus(t, unauthenticated, 302)
	if unauthenticated.Header().Get("Location") != "/login?dsh=1" {
		t.Fatal("did not enter the existing login page")
	}
	flow := cookieByName(t, unauthenticated.Result().Cookies(), "__Host-claw_dsh_flow")
	if !flow.HttpOnly || !flow.Secure || flow.SameSite != http.SameSiteLaxMode {
		t.Fatalf("insecure flow cookie attributes")
	}
	dshExpectStatus(t, dshRequest(router, "GET", dshTestPath+"/resume?redirect=https://outside.invalid", "", "", ""), 400)

	dshExpectStatus(t, dshRequest(router, "POST", dshTestPath+"/authorize", "csrf=fake&decision=approve", "application/x-www-form-urlencoded", "", flow), 401)
	login := dshRequest(router, "POST", "/api/v1/auth/login", `{"email":"dsh@example.com","password":"test-passw0rd!"}`, "application/json", "", flow)
	dshExpectStatus(t, login, 200)
	web := cookieByName(t, login.Result().Cookies(), "claw_front_token")
	resume := dshRequest(router, "GET", dshTestPath+"/resume?redirect=https://outside.invalid", "", "", "", flow, web)
	dshExpectStatus(t, resume, 302)
	if resume.Header().Get("Location") != dshFlowURL() {
		t.Fatal("did not resume the exact pending authorize path")
	}
	consent := dshRequest(router, "GET", dshFlowURL(), "", "", "", flow, web)
	proof := dshConsentProof(t, consent)
	if strings.Contains(consent.Body.String(), "<DSH Tester>") {
		t.Fatal("account name was not escaped")
	}
	dshExpectStatus(t, dshConsentRequest(router, "wrong-proof", "approve", flow, web), 403)
	crossSite := httptest.NewRequest("POST", dshTestPath+"/authorize", strings.NewReader(url.Values{"csrf": {proof}, "decision": {"approve"}}.Encode()))
	crossSite.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	crossSite.AddCookie(flow)
	crossSite.AddCookie(web)
	blocked := httptest.NewRecorder()
	router.ServeHTTP(blocked, crossSite)
	dshExpectStatus(t, blocked, 403)
	newLogin := dshRequest(router, "POST", "/api/v1/auth/login", `{"email":"dsh@example.com","password":"test-passw0rd!"}`, "application/json", "", flow)
	dshExpectStatus(t, newLogin, 200)
	newWeb := cookieByName(t, newLogin.Result().Cookies(), "claw_front_token")
	dshExpectStatus(t, dshConsentRequest(router, proof, "approve", flow, newWeb), 403)

	approved := dshConsentRequest(router, proof, "approve", flow, web)
	dshExpectStatus(t, approved, 303)
	loc, err := url.Parse(approved.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	code := loc.Query().Get("code")
	if loc.Scheme+"://"+loc.Host+loc.Path != dshCallback || len(code) != 43 || loc.Query().Get("state") != dshState {
		t.Fatal("unexpected loopback response")
	}
	dshExpectStatus(t, dshConsentRequest(router, proof, "approve", flow, web), 400)
	dshExpectStatus(t, dshExchangeRequest(router, code, strings.Replace(dshCallback, "49153", "49154", 1), dshVerifier), 400)
	dshExpectStatus(t, dshExchangeRequest(router, code, dshCallback, dshVerifier+"x"), 400)

	// Two valid concurrent submissions must create only one usable credential.
	var wg sync.WaitGroup
	results := make(chan *httptest.ResponseRecorder, 2)
	for i := 0; i < cap(results); i++ {
		wg.Add(1)
		go func() { defer wg.Done(); results <- dshExchangeRequest(router, code, dshCallback, dshVerifier) }()
	}
	wg.Wait()
	close(results)
	var exchanged *httptest.ResponseRecorder
	for result := range results {
		if result.Code == 200 && exchanged == nil {
			exchanged = result
		} else {
			dshExpectStatus(t, result, 400)
		}
	}
	if exchanged == nil {
		t.Fatal("no successful exchange")
	}
	var response struct {
		Data struct {
			AccessToken string    `json:"access_token"`
			TokenType   string    `json:"token_type"`
			ExpiresAt   time.Time `json:"expires_at"`
			Account     struct {
				UserID string `json:"user_id"`
				Name   string `json:"name"`
			} `json:"account"`
		} `json:"data"`
	}
	if err := json.Unmarshal(exchanged.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	token := response.Data.AccessToken
	if !strings.HasPrefix(token, "dsh_v1_") || response.Data.TokenType != "Bearer" || response.Data.Account.UserID != reg.Account.UserID || response.Data.Account.Name != reg.Account.Name ||
		time.Until(response.Data.ExpiresAt) < 29*24*time.Hour || time.Until(response.Data.ExpiresAt) > 30*24*time.Hour || exchanged.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("unexpected token response")
	}
	var credentialID, tokenHash string
	if err := pool.QueryRow(ctx, `SELECT credential_id, token_hash FROM dsh_model_credentials WHERE user_id = $1`, reg.Account.UserID).Scan(&credentialID, &tokenHash); err != nil {
		t.Fatal(err)
	}
	if tokenHash != fmt.Sprintf("%x", sha256.Sum256([]byte(token))) {
		t.Fatal("credential was not stored as an SHA-256 hash")
	}
	var amount, codes int
	if err := pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM dsh_model_credentials), (SELECT count(*) FROM dsh_authorization_codes)`).Scan(&amount, &codes); err != nil {
		t.Fatal(err)
	}
	if amount != 1 || codes != 0 {
		t.Fatalf("expected one credential and zero codes: %d, %d", amount, codes)
	}
	if _, err := gatewayStore.GetAccountTokenByHash(ctx, mcpgateway.HashToken(token)); err != mcpgateway.ErrAccountTokenNotFound {
		t.Fatalf("DSH entered the account-token store: %v", err)
	}
	for _, path := range []string{"/api/v1/auth/me", "/api/v1/app/model-usage", "/api/v1/admin/model-proxy/audits"} {
		dshExpectStatus(t, dshRequest(router, "GET", path, "", "", token), 401)
	}
	adminLogin := dshRequest(router, "POST", "/api/v1/auth/login", `{"email":"admin-dsh@example.com","password":"test-passw0rd!"}`, "application/json", "")
	dshExpectStatus(t, adminLogin, 200)
	adminCookie := cookieByName(t, adminLogin.Result().Cookies(), "claw_admin_token")
	adminCookie.Value = token
	dshExpectStatus(t, dshRequest(router, "GET", "/api/v1/admin/model-proxy/audits", "", "", "", adminCookie), 401)
	dshExpectStatus(t, dshRequest(router, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "application/json", token), 401)
	dshExpectStatus(t, dshRequest(router, "GET", "/v1/models", "", "", web.Value), 401)
	const profilePath = "/api/v1/dsh/me"
	dshExpectStatus(t, dshRequest(router, "GET", profilePath, "", "", "", web), 401)
	profile := dshRequest(router, "GET", profilePath, "", "", token)
	dshExpectStatus(t, profile, 200)
	var profileResponse struct {
		Data struct {
			UserID string `json:"user_id"`
			Name   string `json:"name"`
			Avatar struct {
				ContentType string `json:"content_type"`
				Data        []byte `json:"data_base64"`
			} `json:"avatar"`
		} `json:"data"`
	}
	if err := json.Unmarshal(profile.Body.Bytes(), &profileResponse); err != nil {
		t.Fatal(err)
	}
	if profileResponse.Data.UserID != reg.Account.UserID || profileResponse.Data.Name != reg.Account.Name || profile.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("installation credential did not return the expected private account profile")
	}
	defaultAvatar := accounts.GeneratedAvatar(reg.Account)
	if avatar := profileResponse.Data.Avatar; avatar.ContentType != defaultAvatar.ContentType || !bytes.Equal(avatar.Data, defaultAvatar.Data) {
		t.Fatal("installation credential did not return the account's generated avatar")
	}
	fake := dshRequest(router, "GET", "/v1/models", "", "", "dsh_v1_"+dshState)
	dshExpectStatus(t, fake, 401)
	if fake.Header().Get("X-AI-Gateway-Auth-Status") != "rejected" {
		t.Fatal("unknown DSH credential missing rejection marker")
	}
	models := dshRequest(router, "GET", "/v1/models", "", "", token)
	dshExpectStatus(t, models, 200)
	if !strings.Contains(models.Body.String(), "dsh-test-model") {
		t.Fatal("model catalog did not use account routing")
	}
	for _, subpath := range []string{"/chat/completions", "/responses"} {
		completion := dshRequest(router, "POST", "/v1"+subpath, `{"model":"dsh-test-model"}`, "application/json", token)
		dshExpectStatus(t, completion, 200)
		if completion.Header().Get("X-AI-Gateway-Auth-Status") != "" {
			t.Fatal("upstream was able to spoof local rejection marker")
		}
		select {
		case request := <-upstreamRequests:
			if request != "/v1"+subpath+" Bearer test-upstream-key" {
				t.Fatal("unexpected model upstream request")
			}
		default:
			t.Fatal("model upstream was not called")
		}
	}
	page, err := gatewayStore.ListModelProxyAuditRecords(ctx, mcpgateway.ModelProxyAuditFilter{Limit: 10})
	if err != nil || len(page.Items) != 3 {
		t.Fatalf("model audit count = %d, err %v", len(page.Items), err)
	}
	for _, audit := range page.Items {
		encoded, _ := json.Marshal(audit)
		if audit.APIKeyID != credentialID || audit.UserID != reg.Account.UserID || audit.Status != mcpgateway.ModelProxyAuditSucceeded || strings.Contains(string(encoded), token) {
			t.Fatal("model audit attribution/redaction failed")
		}
	}

	if _, err := pool.Exec(ctx, `UPDATE dsh_model_credentials SET created_at = now() - interval '2 days', expires_at = now() - interval '1 day' WHERE credential_id = $1`, credentialID); err != nil {
		t.Fatal(err)
	}
	dshExpectStatus(t, dshRequest(router, "GET", "/v1/models", "", "", token), 403)
	if _, err := pool.Exec(ctx, `UPDATE dsh_model_credentials SET expires_at = now() + interval '1 day' WHERE credential_id = $1`, credentialID); err != nil {
		t.Fatal(err)
	}
	dshExpectStatus(t, dshRequest(router, "POST", dshTestPath+"/revoke", "", "", "", web), 401)
	dshExpectStatus(t, dshRequest(router, "POST", dshTestPath+"/revoke", "", "", web.Value), 204)
	dshExpectStatus(t, dshRequest(router, "GET", "/api/v1/auth/me", "", "", "", web), 200)
	for i := 0; i < 2; i++ {
		dshExpectStatus(t, dshRequest(router, "POST", dshTestPath+"/revoke", "", "", token), 204)
	}
	revoked := dshRequest(router, "GET", "/v1/models", "", "", token)
	dshExpectStatus(t, revoked, 403)
	if revoked.Header().Get("X-AI-Gateway-Auth-Status") != "rejected" {
		t.Fatal("revoked credential missing rejection marker")
	}
	profile = dshRequest(router, "GET", profilePath, "", "", token)
	dshExpectStatus(t, profile, 401)
	if profile.Header().Get("X-AI-Gateway-Auth-Status") != "rejected" {
		t.Fatal("profile response did not identify the revoked credential")
	}

	t.Run("shared agent session", func(t *testing.T) {
		callback := dshCallback + "/agent-session"
		authorize := dshRequest(router, "GET", dshFlowURLFor(callback), "", "", "", web)
		dshExpectStatus(t, authorize, 200)
		match := dshCSRFField.FindStringSubmatch(authorize.Body.String())
		if len(match) != 2 || !strings.Contains(authorize.Body.String(), "MCP 工具") {
			t.Fatal("missing consent for the shared Agent session")
		}
		approved := dshConsentRequest(router, match[1], "approve",
			cookieByName(t, authorize.Result().Cookies(), "__Host-claw_dsh_flow"), web)
		dshExpectStatus(t, approved, 303)
		location, err := url.Parse(approved.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		code := location.Query().Get("code")
		dshExpectStatus(t, dshExchangeRequest(router, code, dshCallback, dshVerifier), 400)
		exchanged := dshExchangeRequest(router, code, callback, dshVerifier)
		dshExpectStatus(t, exchanged, 200)
		dshExpectStatus(t, dshExchangeRequest(router, code, callback, dshVerifier), 400)

		var login struct {
			Data struct {
				Token string `json:"access_token"`
			} `json:"data"`
		}
		if err := json.Unmarshal(exchanged.Body.Bytes(), &login); err != nil {
			t.Fatal(err)
		}
		session := login.Data.Token
		identity, err := accountService.AuthenticateToken(ctx, session, accounts.AudienceFrontend)
		if err != nil || identity.Principal.ClientID != accounts.ClientDSH ||
			identity.Account.UserID != reg.Account.UserID || identity.Principal.AgentID == "" {
			t.Fatalf("unexpected Agent session: %v", err)
		}
		me := dshRequest(router, "GET", "/api/v1/auth/me", "", "", session)
		dshExpectStatus(t, me, 200)
		if !strings.Contains(me.Body.String(), identity.Principal.AgentID) {
			t.Fatal("missing DSH Agent binding")
		}
		model := dshRequest(router, "POST", "/api/v1/app/model-configuration", "", "", session)
		dshExpectStatus(t, model, 200)
		var modelConfig struct {
			Data struct {
				Key string `json:"api_key"`
			} `json:"data"`
		}
		if err := json.Unmarshal(model.Body.Bytes(), &modelConfig); err != nil {
			t.Fatal(err)
		}
		key := modelConfig.Data.Key
		dshExpectStatus(t, dshRequest(router, "GET", "/v1/models", "", "", key), 200)
		for i := 0; i < 2; i++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"dsh-test-model","messages":[{"role":"user","content":"任务"}]}`))
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Claw-Agent-ID", identity.Principal.AgentID)
			req.Header.Set("X-Claw-Session-ID", "dsh-session")
			req.Header.Set("X-Claw-Turn-ID", "1")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			dshExpectStatus(t, rec, 200)
		}
		overview := dshRequest(router, "GET", "/api/v1/admin/activity/model-overview?client_type=dsh", "", "", "",
			cookieByName(t, adminLogin.Result().Cookies(), "claw_admin_token"))
		dshExpectStatus(t, overview, 200)
		var activityResponse struct {
			Data mcpgateway.ModelActivityOverview `json:"data"`
		}
		if err := json.Unmarshal(overview.Body.Bytes(), &activityResponse); err != nil {
			t.Fatal(err)
		}
		agents := activityResponse.Data.Agents
		if len(agents) != 1 || agents[0].AgentID != identity.Principal.AgentID || agents[0].AgentName != "DeepSeek Harness" ||
			agents[0].UserID != reg.Account.UserID || agents[0].ClientType != "dsh" ||
			agents[0].SessionCount != 1 || agents[0].TurnCount != 1 || agents[0].RequestCount != 2 ||
			agents[0].TotalTokens == nil || *agents[0].TotalTokens != 4 {
			t.Fatalf("unexpected DSH activity: %+v", agents)
		}
		activityPath := "/api/v1/app/activity"
		dshExpectStatus(t, dshRequest(router, "GET", activityPath+"/runtime", "", "", session), 403)
		grantView := func(userID string) {
			t.Helper()
			if _, err := access.Create(ctx, dataaccess.SetInput{UserID: userID, ResourceType: dataaccess.ResourceDataView,
				ResourceID: dataaccess.ViewAgentActivity, Actions: []string{dataaccess.ActionRead}, CreatedBy: admin.Account.UserID}); err != nil {
				t.Fatal(err)
			}
		}
		grantView(reg.Account.UserID)
		grantView(admin.Account.UserID)
		runtime := dshRequest(router, "GET", activityPath+"/runtime", "", "", session)
		dshExpectStatus(t, runtime, 200)
		var runtimeResponse struct{ Data dashboard.OfficeSnapshot }
		if err := json.Unmarshal(runtime.Body.Bytes(), &runtimeResponse); err != nil {
			t.Fatal(err)
		}
		state := runtimeResponse.Data
		if state.Summary.TotalAgents != 1 || state.Summary.OnlineAgents != 1 || state.Summary.WorkingAgents != 0 ||
			len(state.Agents) != 1 || state.Agents[0].AgentID != identity.Principal.AgentID {
			t.Fatalf("unexpected DSH runtime: %+v", state)
		}
		stats := dshRequest(router, "GET", activityPath+"/statistics?range=7d", "", "", session)
		dshExpectStatus(t, stats, 200)
		var statistics struct{ Data activity.Statistics }
		if err := json.Unmarshal(stats.Body.Bytes(), &statistics); err != nil {
			t.Fatal(err)
		}
		org := statistics.Data.Organization
		if org.ActiveEmployees != 1 || org.ActiveAgents != 1 || org.CompletedTurns != 1 ||
			org.PlatformActivity.ActiveUsers != 0 || org.PlatformActivity.TotalUsers != 2 || org.Usage.TotalTokens < 4 ||
			len(statistics.Data.Agents) != 1 || statistics.Data.Agents[0].Name != "DeepSeek Harness" ||
			statistics.Data.Agents[0].SessionCount != 1 || statistics.Data.Agents[0].TurnCount != 1 {
			t.Fatalf("unexpected DSH statistics: %+v", statistics.Data)
		}
		query := "?collector_id=dsh&agent_id=" + url.QueryEscape(identity.Principal.AgentID)
		detail := dshRequest(router, "GET", activityPath+"/detail"+query+"&include_history=false", "", "", session)
		dshExpectStatus(t, detail, 200)
		if !strings.Contains(detail.Body.String(), `"last_assistant_message":"完成"`) {
			t.Fatal("missing Harness turn details")
		}
		dshExpectStatus(t, dshRequest(router, "GET", activityPath+"/agent-usage"+query+"&range=7d", "", "", session), 200)
		otherTokens, err := accountService.IssueTokens(ctx, admin.Account, []accounts.TokenRequest{{Audience: accounts.AudienceFrontend, ClientID: accounts.ClientWeb}})
		if err != nil {
			t.Fatal(err)
		}
		other := otherTokens.Token(accounts.AudienceFrontend).Token
		dshExpectStatus(t, dshRequest(router, "GET", activityPath+"/detail"+query, "", "", other), 404)
		dshExpectStatus(t, dshRequest(router, "GET", activityPath+"/agent-usage"+query+"&range=7d", "", "", other), 404)
		shanghai, err := time.LoadLocation("Asia/Shanghai")
		if err != nil {
			t.Fatal(err)
		}
		today := time.Now().In(shanghai)
		for day := 1; day < 7; day++ {
			at := time.Date(today.Year(), today.Month(), today.Day()-day, 12, 0, 0, 0, shanghai)
			audit := mcpgateway.ModelProxyAuditRecord{
				AuditID: fmt.Sprintf("history-%d", day), UserID: reg.Account.UserID, AgentID: identity.Principal.AgentID,
				ClientType: mcpgateway.ModelActivityClientDSH, SessionID: fmt.Sprintf("session-%d", day), TurnID: "1",
				Method: "POST", Endpoint: "/v1/chat/completions", Model: "dsh-test-model",
				Status: mcpgateway.ModelProxyAuditSucceeded, UpstreamStatus: 200, CreatedAt: at, CompletedAt: at.Add(time.Second),
				ResponseBody: mcpgateway.JSONMap{"events": []any{
					map[string]any{"choices": []any{map[string]any{"index": 0, "finish_reason": "stop"}}},
					"[DONE]",
				}},
			}
			if err := gatewayStore.CreateModelProxyAuditRecord(ctx, audit); err != nil {
				t.Fatal(err)
			}
		}
		stats = dshRequest(router, "GET", activityPath+"/statistics?range=7d", "", "", session)
		dshExpectStatus(t, stats, 200)
		if err := json.Unmarshal(stats.Body.Bytes(), &statistics); err != nil {
			t.Fatal(err)
		}
		if statistics.Data.Organization.PlatformActivity.ActiveUsers != 1 || statistics.Data.Organization.CompletedTurns != 7 ||
			statistics.Data.IncompleteUsageRequests != 6 || statistics.Data.DataStatus["model_usage"] != "partial" ||
			statistics.Data.Organization.Usage.TotalTokens != org.Usage.TotalTokens {
			t.Fatalf("unexpected historical DSH statistics: %+v", statistics.Data)
		}
		reveal := dshRequest(router, "POST", "/api/v1/app/mcp/token/reveal", "", "", session)
		dshExpectStatus(t, reveal, 200)
		if key == "" || !strings.Contains(reveal.Body.String(), key) {
			t.Fatal("model and MCP clients did not receive the same account key")
		}
		initialize := func(token string) *httptest.ResponseRecorder {
			body := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"dsh-test","version":"v1"}}}`)
			req := httptest.NewRequest(http.MethodPost, "/mcp", body)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Claw-Agent-ID", identity.Principal.AgentID)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}
		dshExpectStatus(t, initialize(key), 200)
		dshExpectStatus(t, initialize(session), 401)
		renewed := dshRequest(router, "POST", "/api/v1/auth/session/renew", "", "", session)
		dshExpectStatus(t, renewed, 200)
		if err := json.Unmarshal(renewed.Body.Bytes(), &login); err != nil {
			t.Fatal(err)
		}
		dshExpectStatus(t, dshRequest(router, "POST", "/api/v1/auth/logout", "", "", login.Data.Token), 204)
		runtime = dshRequest(router, "GET", activityPath+"/runtime", "", "", other)
		dshExpectStatus(t, runtime, 200)
		if err := json.Unmarshal(runtime.Body.Bytes(), &runtimeResponse); err != nil {
			t.Fatal(err)
		}
		if runtimeResponse.Data.Summary.TotalAgents != 1 || runtimeResponse.Data.Summary.OnlineAgents != 0 {
			t.Fatalf("unexpected DSH runtime after logout: %+v", runtimeResponse.Data)
		}
		dshExpectStatus(t, dshRequest(router, "GET", "/api/v1/auth/me", "", "", session), 401)
		dshExpectStatus(t, dshRequest(router, "GET", "/api/v1/auth/me", "", "", login.Data.Token), 401)
		dshExpectStatus(t, dshRequest(router, "GET", "/api/v1/auth/me", "", "", "", web), 200)
		var legacyCredentials int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM dsh_model_credentials`).Scan(&legacyCredentials); err != nil || legacyCredentials != 1 {
			t.Fatalf("shared Agent exchange created a legacy credential: %d, %v", legacyCredentials, err)
		}
	})

	// Returning from existing DingTalk login also lands on consent, not issuance.
	second := dshRequest(router, "GET", dshFlowURL(), "", "", "")
	flow = cookieByName(t, second.Result().Cookies(), "__Host-claw_dsh_flow")
	start := dshRequest(router, "GET", "/api/v1/auth/dingtalk/start?redirect="+url.QueryEscape(dshTestPath+"/resume"), "", "", "", flow)
	dshExpectStatus(t, start, 302)
	dingCookie := cookieByName(t, start.Result().Cookies(), "claw_dingtalk_oauth_state")
	ding := dshRequest(router, "GET", "/api/v1/auth/dingtalk/callback?code=test-code&state="+dingCookie.Value, "", "", "", flow, dingCookie)
	dshExpectStatus(t, ding, 302)
	if ding.Header().Get("Location") != dshTestPath+"/resume" {
		t.Fatal("DingTalk login did not resume DSH")
	}
	web = cookieByName(t, ding.Result().Cookies(), "claw_front_token")
	proof = dshConsentProof(t, dshRequest(router, "GET", dshFlowURL(), "", "", "", flow, web))
	denied := dshConsentRequest(router, proof, "deny", flow, web)
	dshExpectStatus(t, denied, 303)
	if denied.Header().Get("Location") != dshCallback+"?error=access_denied&state="+dshState {
		t.Fatal("unexpected denial callback")
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM dsh_authorization_codes`).Scan(&codes); err != nil || codes != 0 {
		t.Fatalf("denial created a code: %d, %v", codes, err)
	}

	approveAgain := func() string {
		t.Helper()
		consent := dshRequest(router, "GET", dshFlowURL(), "", "", "", web)
		flow := cookieByName(t, consent.Result().Cookies(), "__Host-claw_dsh_flow")
		approved := dshConsentRequest(router, dshConsentProof(t, consent), "approve", flow, web)
		dshExpectStatus(t, approved, 303)
		loc, err := url.Parse(approved.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		return loc.Query().Get("code")
	}
	live := dshExchangeRequest(router, approveAgain(), dshCallback, dshVerifier)
	dshExpectStatus(t, live, 200)
	if err := json.Unmarshal(live.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	liveToken := response.Data.AccessToken
	if liveToken == token {
		t.Fatal("installations reused a credential")
	}
	dshExpectStatus(t, dshRequest(router, "GET", "/v1/models", "", "", liveToken), 200)
	unusedCode := approveAgain()
	if _, err := accountService.UpdateAccountStatus(ctx, reg.Account.UserID, accounts.StatusDisabled); err != nil {
		t.Fatal(err)
	}
	dshExpectStatus(t, dshRequest(router, "GET", "/v1/models", "", "", liveToken), 403)
	if _, err := accountService.UpdateAccountStatus(ctx, reg.Account.UserID, accounts.StatusActive); err != nil {
		t.Fatal(err)
	}
	dshExpectStatus(t, dshRequest(router, "GET", "/v1/models", "", "", liveToken), 403)
	dshExpectStatus(t, dshExchangeRequest(router, unusedCode, dshCallback, dshVerifier), 400)
}

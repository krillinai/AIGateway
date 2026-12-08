package server

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestDSHAuthorizeOnlyAcceptsExactLoopbackCallbackAndPKCE(t *testing.T) {
	for _, redirect := range []string{
		"https://127.0.0.1:49153/oauth/aigateway/callback", "http://localhost:49153/oauth/aigateway/callback",
		"http://127.0.0.2:49153/oauth/aigateway/callback", "http://127.0.0.1/oauth/aigateway/callback",
		"http://127.0.0.1:0/oauth/aigateway/callback", "http://127.0.0.1:65536/oauth/aigateway/callback",
		"http://127.0.0.1:049153/oauth/aigateway/callback", "http://user@127.0.0.1:49153/oauth/aigateway/callback",
		"http://127.0.0.1:49153/%6fauth/aigateway/callback", "http://127.0.0.1:49153/oauth/aigateway/callback?",
		"http://127.0.0.1:49153/oauth/aigateway/callback#", "http://127.0.0.1:49153/oauth/aigateway/callback\n",
	} {
		if validDSHRedirect(redirect) {
			t.Errorf("accepted invalid loopback URI %q", redirect)
		}
	}
	query := url.Values{"redirect_uri": {"http://127.0.0.1:65535/oauth/aigateway/callback"}, "code_challenge": {pkceChallenge(strings.Repeat("a", 43))}, "state": {strings.Repeat("A", 43)}, "code_challenge_method": {"S256"}}
	if _, ok := parseDSHAuthorizeQuery(query.Encode()); !ok {
		t.Fatal("rejected valid authorization request")
	}
	for _, addition := range []string{"&state=second", "&redirect_uri=second", "&code_challenge_method=plain", "&extra=argument"} {
		if _, ok := parseDSHAuthorizeQuery(query.Encode() + addition); ok {
			t.Errorf("accepted %q", addition)
		}
	}
	query.Set("code_challenge_method", "plain")
	if _, ok := parseDSHAuthorizeQuery(query.Encode()); ok {
		t.Fatal("accepted a plaintext challenge")
	}
}

func TestDSHRateLimitIgnoresUntrustedForwardedIP(t *testing.T) {
	router := gin.New()
	router.GET(dshAuthPath, dshRateLimit(nil, "no-store"), func(c *gin.Context) { c.Status(http.StatusNoContent) })
	for i := 0; i <= 60; i++ {
		r := httptest.NewRequest("GET", dshAuthPath, nil)
		r.Header.Set("X-Forwarded-For", "192.0.2."+string(rune('A'+i)))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if i < 60 && w.Code != 204 || i == 60 && (w.Code != 429 || w.Header().Get("Retry-After") != "60") {
			t.Fatalf("response %d: %d %v", i+1, w.Code, w.Header())
		}
	}
}

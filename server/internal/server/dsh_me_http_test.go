package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/krillinai/Clawee/server/internal/accounts"
	"github.com/krillinai/Clawee/server/internal/dshauth"
	"github.com/krillinai/Clawee/server/internal/mcpgateway"
)

const (
	dshMePath   = "/api/v1/dsh/me"
	dshMeToken  = "dsh_v1_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	dshMeUserID = "usr-dsh-test"
)

type dshMeCredentialStore struct {
	dshauth.Store
	credential        dshauth.Credential
	lookupErr, useErr error
	used              []string
}

func (s *dshMeCredentialStore) Credential(_ context.Context, hash string) (dshauth.Credential, error) {
	if s.lookupErr != nil {
		return dshauth.Credential{}, s.lookupErr
	}
	if hash != s.credential.Hash {
		return dshauth.Credential{}, dshauth.ErrNotFound
	}
	return s.credential, nil
}

func (s *dshMeCredentialStore) UseCredential(_ context.Context, id string, _ time.Time) error {
	s.used = append(s.used, id)
	return s.useErr
}

type dshMeAccountStore struct {
	*accounts.MemoryStore
	accountErr, avatarErr error
}

func (s *dshMeAccountStore) GetAccount(ctx context.Context, id string) (accounts.Account, error) {
	if s.accountErr != nil {
		return accounts.Account{}, s.accountErr
	}
	return s.MemoryStore.GetAccount(ctx, id)
}

func (s *dshMeAccountStore) GetAccountAvatar(ctx context.Context, id string) (accounts.AccountAvatar, error) {
	if s.avatarErr != nil {
		return accounts.AccountAvatar{}, s.avatarErr
	}
	return s.MemoryStore.GetAccountAvatar(ctx, id)
}

func newDSHMeTest(t *testing.T) (Options, *dshMeAccountStore, *dshMeCredentialStore, *mcpgateway.MemoryStore) {
	t.Helper()
	accountStore := &dshMeAccountStore{MemoryStore: accounts.NewMemoryStore()}
	if err := accountStore.SaveAccount(context.Background(), accounts.Account{
		UserID: dshMeUserID, Name: "测试账户", Email: "dsh-test@example.invalid", Phone: "13800000000", Status: accounts.StatusActive,
	}); err != nil {
		t.Fatal(err)
	}
	credentialStore := &dshMeCredentialStore{credential: dshauth.Credential{
		ID: "dsh_installation_test", Hash: hashOAuthState(dshMeToken), UserID: dshMeUserID, ExpiresAt: time.Now().Add(time.Hour),
	}}
	modelStore := mcpgateway.NewMemoryStore()
	return Options{
		DSHAuthStore: credentialStore, AccountService: accounts.NewService(accounts.Config{Store: accountStore}),
		ProxyGateway: mcpgateway.NewService(mcpgateway.Config{Store: modelStore}),
	}, accountStore, credentialStore, modelStore
}

func dshMeTestRequest(path string, values ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	for _, value := range values {
		r.Header.Add("Authorization", value)
	}
	return r
}

func serveDSHMeTestRequest(router http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func TestDSHMeBearerRejection(t *testing.T) {
	backendErr := errors.New("private backend detail")
	for _, tc := range []struct {
		name         string
		request      *http.Request
		modify       func(*dshMeAccountStore, *dshMeCredentialStore)
		status, uses int
	}{
		{name: "missing", request: dshMeTestRequest(dshMePath), status: 401},
		{name: "query token", request: dshMeTestRequest(dshMePath + "?access_token=" + dshMeToken), status: 401},
		{name: "account token", request: dshMeTestRequest(dshMePath, "Bearer account-token"), status: 401},
		{name: "non-Bearer", request: dshMeTestRequest(dshMePath, "Basic "+dshMeToken), status: 401},
		{name: "malformed", request: dshMeTestRequest(dshMePath, "Bearer dsh_v1_invalid"), status: 401},
		{name: "duplicate Authorization", request: dshMeTestRequest(dshMePath, "Bearer "+dshMeToken, "Bearer "+dshMeToken), status: 401},
		{name: "merged Authorization", request: dshMeTestRequest(dshMePath, "Bearer "+dshMeToken+", Bearer "+dshMeToken), status: 401},
		{name: "unknown", modify: func(_ *dshMeAccountStore, s *dshMeCredentialStore) { s.credential.Hash = "other" }, status: 401},
		{name: "revoked", modify: func(_ *dshMeAccountStore, s *dshMeCredentialStore) { s.credential.Revoked = true }, status: 401},
		{name: "expired", modify: func(_ *dshMeAccountStore, s *dshMeCredentialStore) {
			s.credential.ExpiresAt = time.Now().Add(-time.Second)
		}, status: 401},
		{name: "account missing", modify: func(s *dshMeAccountStore, _ *dshMeCredentialStore) { s.accountErr = accounts.ErrAccountNotFound }, status: 401},
		{name: "account disabled", modify: func(s *dshMeAccountStore, _ *dshMeCredentialStore) {
			ctx := context.Background()
			a, _ := s.MemoryStore.GetAccount(ctx, dshMeUserID)
			a.Status = accounts.StatusDisabled
			if err := s.MemoryStore.SaveAccount(ctx, a); err != nil {
				t.Fatal(err)
			}
		}, status: 401},
		{name: "revoked concurrently", modify: func(_ *dshMeAccountStore, s *dshMeCredentialStore) { s.useErr = dshauth.ErrNotFound }, status: 401, uses: 1},
		{name: "credential backend unavailable", modify: func(_ *dshMeAccountStore, s *dshMeCredentialStore) { s.lookupErr = backendErr }, status: 503},
		{name: "account backend unavailable", modify: func(s *dshMeAccountStore, _ *dshMeCredentialStore) { s.accountErr = backendErr }, status: 503},
		{name: "credential use backend unavailable", modify: func(_ *dshMeAccountStore, s *dshMeCredentialStore) { s.useErr = backendErr }, status: 503, uses: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, accountStore, credentialStore, _ := newDSHMeTest(t)
			if tc.modify != nil {
				tc.modify(accountStore, credentialStore)
			}
			r := tc.request
			if r == nil {
				r = dshMeTestRequest(dshMePath, "Bearer "+dshMeToken)
			}
			w := serveDSHMeTestRequest(NewRouter(opts), r)
			if w.Code != tc.status || len(credentialStore.used) != tc.uses || strings.Contains(w.Body.String(), backendErr.Error()) || w.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatalf("status=%d headers=%v uses=%v body=%s", w.Code, w.Header(), credentialStore.used, w.Body.String())
			}
			wantMarker := ""
			if tc.status == http.StatusUnauthorized {
				wantMarker = "rejected"
				if w.Header().Get("WWW-Authenticate") != "Bearer" {
					t.Fatalf("missing Bearer challenge: %v", w.Header())
				}
			}
			if w.Header().Get("X-AI-Gateway-Auth-Status") != wantMarker {
				t.Fatalf("wrong authentication marker: %v", w.Header())
			}
		})
	}
}

func TestDSHMeProfileAndAvatar(t *testing.T) {
	pngData := dshMeImage(t, "image/png", 320, 160)
	jpegData := dshMeImage(t, "image/jpeg", 49, 12)
	oversizedDimensions := bytes.Clone(pngData)
	binary.BigEndian.PutUint32(oversizedDimensions[16:20], 12000)
	binary.BigEndian.PutUint32(oversizedDimensions[29:33], crc32.ChecksumIEEE(oversizedDimensions[12:29]))
	oversizedPixels := dshMeImage(t, "image/png", 3000, 1500)
	for _, tc := range []struct {
		name, mime    string
		data          []byte
		failRead      bool
		width, height int
	}{
		{name: "scaled png", mime: "image/png", data: pngData, width: 96, height: 48},
		{name: "jpeg", mime: "image/jpeg", data: jpegData, width: 49, height: 12},
		{name: "generated SVG", mime: "image/svg+xml", width: 96, height: 96},
		{name: "avatar store unavailable", failRead: true},
		{name: "invalid jpg", mime: "image/jpeg", data: []byte("not an image")},
		{name: "truncated png", mime: "image/png", data: pngData[:33]},
		{name: "oversized bytes", mime: "image/png", data: append(bytes.Clone(pngData), make([]byte, 2<<20)...)},
		{name: "oversized dimensions", mime: "image/png", data: oversizedDimensions},
		{name: "oversized pixel count", mime: "image/png", data: oversizedPixels},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts, accountStore, credentialStore, modelStore := newDSHMeTest(t)
			ctx := context.Background()
			if tc.failRead {
				accountStore.avatarErr = errors.New("unavailable")
			}
			if tc.data != nil {
				err := opts.AccountService.SaveAccountAvatar(ctx, dshMeUserID, accounts.AccountAvatar{ContentType: tc.mime, Data: tc.data})
				if err != nil {
					t.Fatal(err)
				}
			}
			// The profile is always derived from the Bearer, not from request parameters.
			w := serveDSHMeTestRequest(NewRouter(opts), dshMeTestRequest(dshMePath+"?user_id=other", "bEaReR "+dshMeToken))
			var response struct {
				Data map[string]json.RawMessage `json:"data"`
			}
			if w.Code != 200 || w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("X-AI-Gateway-Auth-Status") != "" {
				t.Fatalf("status=%d headers=%v body=%s", w.Code, w.Header(), w.Body.String())
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if len(response.Data) != 3 || string(response.Data["user_id"]) != `"usr-dsh-test"` || string(response.Data["name"]) != `"测试账户"` {
				t.Fatalf("incorrect profile fields: %s", w.Body.String())
			}
			if len(credentialStore.used) != 1 || credentialStore.used[0] != credentialStore.credential.ID {
				t.Fatalf("credential usage not recorded: %v", credentialStore.used)
			}
			page, err := modelStore.ListModelProxyAuditRecords(ctx, mcpgateway.ModelProxyAuditFilter{Limit: 10})
			if err != nil || len(page.Items) != 0 {
				t.Fatalf("profile access produced model audit: %v, %v", page, err)
			}
			rawAvatar := response.Data["avatar"]
			if tc.width == 0 {
				if string(rawAvatar) != "null" {
					t.Fatalf("expected null avatar, got %s", rawAvatar)
				}
				return
			}
			var avatar map[string]string
			if err := json.Unmarshal(rawAvatar, &avatar); err != nil {
				t.Fatal(err)
			}
			if len(avatar) != 2 || avatar["content_type"] != tc.mime {
				t.Fatalf("incorrect avatar properties: %s", rawAvatar)
			}
			data, err := base64.StdEncoding.DecodeString(avatar["data_base64"])
			if err != nil || len(data) > maxAccountAvatarBytes {
				t.Fatalf("incorrect base64 payload: err=%v size=%d", err, len(data))
			}
			if tc.mime == "image/svg+xml" {
				if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("<svg")) {
					t.Fatalf("incorrect SVG avatar: %q", data)
				}
				return
			}
			config, format, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil || "image/"+format != tc.mime || config.Width != tc.width || config.Height != tc.height {
				t.Fatalf("incorrect thumbnail: format=%s config=%+v err=%v", format, config, err)
			}
		})
	}
}

func TestDSHMeRateLimitAndRouting(t *testing.T) {
	opts, _, _, _ := newDSHMeTest(t)
	router := NewRouter(opts)
	for i := 0; i <= 60; i++ {
		r := dshMeTestRequest(dshMePath, "Bearer "+dshMeToken)
		r.Header.Set("X-Forwarded-For", "192.0.2."+string(rune('A'+i)))
		w := serveDSHMeTestRequest(router, r)
		if i < 60 && w.Code != 200 || i == 60 && (w.Code != 429 || w.Header().Get("Retry-After") != "60" || w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("X-AI-Gateway-Auth-Status") != "") {
			t.Fatalf("request %d: status=%d headers=%v", i, w.Code, w.Header())
		}
	}
	if w := serveDSHMeTestRequest(router, dshMeTestRequest(dshAuthPath)); w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("rate limit affected login: status=%d headers=%v", w.Code, w.Header())
	}
	if w := serveDSHMeTestRequest(router, dshMeTestRequest(dshMePath+"/avatar", "Bearer "+dshMeToken)); w.Code != 404 {
		t.Fatalf("unexpected avatar route: %d", w.Code)
	}
	opts.ModelAccessMode = ModelAccessEnterpriseManaged
	if w := serveDSHMeTestRequest(NewRouter(opts), dshMeTestRequest(dshMePath, "Bearer "+dshMeToken)); w.Code != 404 {
		t.Fatalf("unexpected profile route with DSH disabled: %d", w.Code)
	}
}

func dshMeImage(t *testing.T, mime string, width, height int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	img.SetNRGBA(0, 0, color.NRGBA{R: 255, A: 255})
	var buffer bytes.Buffer
	var err error
	if mime == "image/jpeg" {
		err = jpeg.Encode(&buffer, img, nil)
	} else {
		err = png.Encode(&buffer, img)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

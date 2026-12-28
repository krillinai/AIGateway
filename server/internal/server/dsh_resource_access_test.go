package server_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/krillinai/Clawee/server/internal/accounts"
	"github.com/krillinai/Clawee/server/internal/mcpgateway"
	"github.com/krillinai/Clawee/server/internal/server"
	"github.com/krillinai/Clawee/server/internal/sharedfiles"
	"github.com/krillinai/Clawee/server/internal/skillhub"
)

func TestDSHAgentCanUseGrantedSharedFilesAndUploadSkills(t *testing.T) {
	ctx := context.Background()
	accountService := newTestAccountService(accounts.NewMemoryStore())
	registered, err := accountService.Register(ctx, accounts.RegisterRequest{
		Email: "dsh-user@example.com", Name: "DSH 用户", Password: "passw0rd!",
	})
	if err != nil {
		t.Fatal(err)
	}
	userID := registered.Account.UserID
	agent := mcpgateway.AgentRegistration{AgentID: "dsh-resource-test", ClientID: accounts.ClientDSH, Status: mcpgateway.StatusActive}
	agentStore := mcpgateway.NewMemoryStore()
	if err := agentStore.SaveAgent(ctx, agent); err != nil {
		t.Fatal(err)
	}
	if err := accountService.BindAgent(ctx, userID, agent.AgentID); err != nil {
		t.Fatal(err)
	}
	tokens, err := accountService.IssueTokens(ctx, registered.Account, []accounts.TokenRequest{
		{Audience: accounts.AudienceFrontend, ClientID: accounts.ClientDSH, AgentID: agent.AgentID},
	})
	if err != nil {
		t.Fatal(err)
	}
	token := tokens.Token(accounts.AudienceFrontend).Token

	fileStore := sharedfiles.NewMemoryStore()
	fileStore.SetAccount(userID, registered.Account.Name, registered.Account.Email, accounts.StatusActive)
	fileStorage, err := sharedfiles.NewFileSystemStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fileService := sharedfiles.NewService(fileStore, fileStorage, nil)
	fileSpace, err := fileService.CreateSpace(ctx, "网盘空间", "", "owner")
	if err != nil {
		t.Fatal(err)
	}

	skillService := newTestSkillHubService(skillhub.Config{Store: skillhub.NewMemoryStore(), PackageRoot: t.TempDir()})
	skillSpace, err := skillService.CreateSpace(ctx, "技能空间", "", "owner")
	if err != nil {
		t.Fatal(err)
	}
	router := newTestRouter(t, server.Options{
		AccountService: accountService, ProxyGateway: testProxyGateway(agentStore),
		SharedFilesService: fileService, SkillHubService: skillService,
	})
	send := func(request *http.Request) *httptest.ResponseRecorder {
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	t.Run("网盘下载和上传遵守空间权限", func(t *testing.T) {
		const contents = "shared"
		filePath := "/api/v1/app/shared-files/content?space_id=" + url.QueryEscape(fileSpace.SpaceID) + "&logical_path=demo.txt"
		upload := func() *httptest.ResponseRecorder {
			request := httptest.NewRequest(http.MethodPost, filePath, strings.NewReader(contents))
			request.Header.Set("Content-Type", "text/plain")
			request.Header.Set("X-Content-SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte(contents))))
			return send(request)
		}
		if response := upload(); response.Code != http.StatusNotFound {
			t.Fatalf("upload without grant: status=%d body=%s", response.Code, response.Body.String())
		}
		if _, err := fileService.AddMember(ctx, fileSpace.SpaceID, userID, "owner"); err != nil {
			t.Fatal(err)
		}
		response := upload()
		if response.Code != http.StatusCreated {
			t.Fatalf("upload with grant: status=%d body=%s", response.Code, response.Body.String())
		}
		file := decodeAPIJSONResource[sharedfiles.UploadResult](t, response.Body.Bytes())
		response = send(httptest.NewRequest(http.MethodGet, "/api/v1/app/shared-files/content?file_id="+url.QueryEscape(file.FileID), nil))
		if response.Code != http.StatusOK || response.Body.String() != contents {
			t.Fatalf("download with grant: status=%d body=%s", response.Code, response.Body.String())
		}

		const jsonContents = `{"data":"工作流交付"}`
		request := httptest.NewRequest(http.MethodPost, "/api/v1/app/shared-files/content?space_id="+url.QueryEscape(fileSpace.SpaceID)+"&logical_path=result.json", strings.NewReader(jsonContents))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Content-SHA256", fmt.Sprintf("%x", sha256.Sum256([]byte(jsonContents))))
		response = send(request)
		if response.Code != http.StatusCreated {
			t.Fatalf("upload JSON with grant: status=%d body=%s", response.Code, response.Body.String())
		}
		file = decodeAPIJSONResource[sharedfiles.UploadResult](t, response.Body.Bytes())
		response = send(httptest.NewRequest(http.MethodGet, "/api/v1/app/shared-files/content?file_id="+url.QueryEscape(file.FileID), nil))
		if response.Code != http.StatusOK || response.Body.String() != jsonContents {
			t.Fatalf("download JSON bytes: status=%d body=%q", response.Code, response.Body.String())
		}
	})

	t.Run("Skill 上传遵守空间权限并记录 DSH Agent", func(t *testing.T) {
		upload := func() *httptest.ResponseRecorder {
			body, contentType := skillUploadBody(t, map[string]string{"space_id": skillSpace.SpaceID, "version": "1.0.0"}, true)
			request := httptest.NewRequest(http.MethodPost, "/api/v1/app/skills/versions", body)
			request.Header.Set("Content-Type", contentType)
			return send(request)
		}
		assertSkillError(t, upload(), http.StatusNotFound, "skill_space_not_found")
		if _, err := skillService.SetSpaceMember(ctx, skillSpace.SpaceID, userID, []string{skillhub.SpaceActionRead, skillhub.SpaceActionWrite}, "owner", false); err != nil {
			t.Fatal(err)
		}
		response := upload()
		if response.Code != http.StatusCreated {
			t.Fatalf("upload with grant: status=%d body=%s", response.Code, response.Body.String())
		}
		result := decodeAPIJSONResource[skillhub.MutationResult](t, response.Body.Bytes())
		if result.Version.UploadedByUserID != userID || result.Version.UploadedByAgentID != agent.AgentID {
			t.Fatalf("upload attribution = %q / %q", result.Version.UploadedByUserID, result.Version.UploadedByAgentID)
		}
		packageRequest := func(path string, fields map[string]string) *httptest.ResponseRecorder {
			body, contentType := skillUploadBody(t, fields, true)
			request := httptest.NewRequest(http.MethodPost, "/api/v1/app/skills/versions"+path, body)
			request.Header.Set("Content-Type", contentType)
			return send(request)
		}
		preview := packageRequest("/preview", nil)
		if preview.Code != http.StatusOK {
			t.Fatalf("DSH 同名预检失败 %d %s", preview.Code, preview.Body)
		}
		target := decodeAPIJSONResource[skillhub.UploadPreview](t, preview.Body.Bytes())
		if target.Match == nil || target.Match.SkillID != result.Skill.SkillID {
			t.Fatalf("预检未匹配原技能 %+v", target)
		}
		fields := map[string]string{"space_id": skillSpace.SpaceID, "confirm_existing": "1"}
		if conflict := packageRequest("", fields); conflict.Code != http.StatusConflict {
			t.Fatalf("未确认目标时应拒绝同名上传 %d %s", conflict.Code, conflict.Body)
		}
		fields["skill_id"] = target.Match.SkillID
		next := packageRequest("", fields)
		if next.Code != http.StatusCreated || decodeAPIJSONResource[skillhub.MutationResult](t, next.Body.Bytes()).Version.Version != "1.1" {
			t.Fatalf("DSH 定向上传失败 %d %s", next.Code, next.Body)
		}
	})
}

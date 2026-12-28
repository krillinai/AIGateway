package server_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/krillinai/Clawee/server/internal/accounts"
	"github.com/krillinai/Clawee/server/internal/mcpgateway"
	"github.com/krillinai/Clawee/server/internal/server"
	"github.com/krillinai/Clawee/server/internal/skillhub"
)

func TestSkillTagsHTTP(t *testing.T) {
	accountService := newTestAccountService(accounts.NewMemoryStore())
	service := newTestSkillHubService(skillhub.Config{Store: skillhub.NewMemoryStore(), PackageRoot: t.TempDir()})
	router := newTestRouter(t, server.Options{AccountService: accountService, SkillHubService: service, ProxyGateway: testProxyGateway(mcpgateway.NewMemoryStore())})
	admin := register(t, router, `{"email":"tag-admin@example.com","name":"管理员","password":"passw0rd!"}`)
	user := register(t, router, `{"email":"tag-user@example.com","name":"普通账户","password":"passw0rd!"}`)
	userID := nestedString(t, doJSON(t, router, http.MethodGet, "/api/v1/auth/me", "", user, http.StatusOK), "data", "account", "user_id")
	role := doJSON(t, router, http.MethodPost, "/api/v1/admin/rbac/roles", `{"code":"tag_reader","name":"标签查看者","permission_codes":["console:skill:read"]}`, admin, http.StatusCreated)
	doJSON(t, router, http.MethodPost, "/api/v1/admin/rbac/account-roles", fmt.Sprintf(`{"user_id":%q,"role_id":%q}`, userID, nestedString(t, role, "data", "role_id")), admin, http.StatusCreated)
	user = loginCookies(t, router, `{"email":"tag-user@example.com","password":"passw0rd!"}`)
	const catalog = "/api/v1/admin/skill-tags"
	const assignments = "/api/v1/admin/skills/tags"
	assertSkillError(t, sourceJSONRequest(t, router, http.MethodPost, catalog, `{"name":"财务"}`, user), http.StatusForbidden, "forbidden")
	created := doJSON(t, router, http.MethodPost, catalog, `{"name":"财务"}`, admin, http.StatusCreated)
	tagID := nestedString(t, created, "data", "tag_id")
	assertSkillError(t, sourceJSONRequest(t, router, http.MethodPost, catalog, `{"name":" 财务 "}`, admin), http.StatusConflict, "skill_tag_name_conflict")
	list := sourceJSONRequest(t, router, http.MethodGet, "/api/v1/app/skill-tags", "", user)
	if items := unwrapAPIListMaps(t, list.Body.Bytes()); list.Code != http.StatusOK || len(items) != 1 || items[0]["tag_id"] != tagID {
		t.Fatalf("catalog = %d %s", list.Code, list.Body.String())
	}

	upload := func(fields map[string]string) *httptest.ResponseRecorder {
		body, contentType := skillUploadBody(t, fields, true)
		request := httptest.NewRequest(http.MethodPost, "/api/v1/admin/skills/versions", body)
		request.Header.Set("Content-Type", contentType)
		request.AddCookie(adminCookie(t, admin))
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	assertSkillError(t, upload(map[string]string{"tag_ids": "missing"}), http.StatusBadRequest, "skill_tag_not_found")
	response := upload(map[string]string{"tag_ids": tagID})
	if response.Code != http.StatusCreated {
		t.Fatalf("upload = %d %s", response.Code, response.Body.String())
	}
	result := decodeAPIJSONResource[skillhub.MutationResult](t, response.Body.Bytes())
	skillID := result.Skill.SkillID
	approveAndPublishSkillHTTP(t, router, adminCookie(t, admin), result)
	assertSkillError(t, upload(map[string]string{"skill_id": skillID, "tag_ids": tagID}), http.StatusConflict, "skill_tags_on_existing_skill")
	if response := upload(map[string]string{"skill_id": skillID}); response.Code != http.StatusCreated {
		t.Fatalf("upload version = %d %s", response.Code, response.Body.String())
	}
	doJSON(t, router, http.MethodPut, catalog, fmt.Sprintf(`{"tag_id":%q,"name":"财务管理"}`, tagID), admin, http.StatusOK)
	detailPath := "/api/v1/app/skills/detail?skill_id=" + skillID
	detail := sourceJSONRequest(t, router, http.MethodGet, detailPath, "", admin)
	if item := decodeAPIJSONResource[skillhub.PublishedDetail](t, detail.Body.Bytes()); len(item.Tags) != 1 || item.Tags[0].TagID != tagID || item.Tags[0].Name != "财务管理" {
		t.Fatalf("published tags = %#v", item.Tags)
	}
	clear := fmt.Sprintf(`{"skill_id":%q,"tag_ids":[]}`, skillID)
	assertSkillError(t, sourceJSONRequest(t, router, http.MethodPut, assignments, clear, user), http.StatusForbidden, "forbidden")
	if response := sourceJSONRequest(t, router, http.MethodPut, assignments, clear, admin); response.Code != http.StatusNoContent {
		t.Fatalf("clear = %d %s", response.Code, response.Body.String())
	}
	detail = sourceJSONRequest(t, router, http.MethodGet, detailPath, "", admin)
	if item := decodeAPIJSONResource[skillhub.PublishedDetail](t, detail.Body.Bytes()); len(item.Tags) != 0 || item.VersionID != result.Version.VersionID {
		t.Fatalf("published detail after clearing = %#v", item)
	}
	if tags, err := service.SkillTags(context.Background(), skillID); err != nil || len(tags) != 0 {
		t.Fatalf("saved tags = %#v, %v", tags, err)
	}
}

func TestSkillUploadExistingTagsHTTP(t *testing.T) {
	ctx := context.Background()
	accountService := newTestAccountService(accounts.NewMemoryStore())
	service := newTestSkillHubService(skillhub.Config{Store: skillhub.NewMemoryStore(), PackageRoot: t.TempDir()})
	router := newTestRouter(t, server.Options{AccountService: accountService, SkillHubService: service, ProxyGateway: testProxyGateway(newClaweeOwnedAgentStore(accountService))})
	admin := register(t, router, `{"email":"tag-editor@example.com","name":"管理员","password":"passw0rd!"}`)
	user := register(t, router, `{"email":"tag-uploader@example.com","name":"上传者","password":"passw0rd!"}`)
	space, err := service.CreateSpace(ctx, "预检匹配空间", "", "管理员")
	if err != nil {
		t.Fatal(err)
	}
	spaceID := space.SpaceID
	for _, cookies := range [][]*http.Cookie{admin, user} {
		userID := nestedString(t, doJSON(t, router, http.MethodGet, "/api/v1/auth/me", "", cookies, http.StatusOK), "data", "account", "user_id")
		if _, err := service.SetSpaceMember(ctx, spaceID, userID, []string{skillhub.SpaceActionRead, skillhub.SpaceActionWrite}, "管理员", false); err != nil {
			t.Fatal(err)
		}
	}
	adminLogin := loginClawee(t, router, "tag-editor@example.com", "passw0rd!", "tag-editor-agent")
	userLogin := loginClawee(t, router, "tag-uploader@example.com", "passw0rd!", "tag-uploader-agent")
	if adminLogin.Status != http.StatusOK || userLogin.Status != http.StatusOK {
		t.Fatalf("login failed: %d, %d", adminLogin.Status, userLogin.Status)
	}
	for _, entry := range []struct {
		cookies []*http.Cookie
		canEdit bool
	}{{admin, true}, {user, false}} {
		response := sourceJSONRequest(t, router, http.MethodGet, "/api/v1/app/skill-tags", "", entry.cookies)
		var catalog struct {
			Meta struct {
				CanEdit *bool `json:"can_edit_skill_tags"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &catalog); err != nil || response.Code != http.StatusOK || catalog.Meta.CanEdit == nil || *catalog.Meta.CanEdit != entry.canEdit {
			t.Fatalf("catalog permissions = %d %s", response.Code, response.Body.String())
		}
	}
	firstTag, err := service.SaveTag(ctx, "", "财务")
	if err != nil {
		t.Fatal(err)
	}
	secondTag, err := service.SaveTag(ctx, "", "报告")
	if err != nil {
		t.Fatal(err)
	}
	post := func(path, token, name string, fields map[string]string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		body, contentType := skillUploadBodyWithPackage(t, fields, skillPackageNamed(t, name))
		request := httptest.NewRequest(http.MethodPost, path, body)
		request.Header.Set("Content-Type", contentType)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		for _, cookie := range cookies {
			request.AddCookie(cookie)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}
	const appVersions = "/api/v1/app/skills/versions"
	const adminVersions = "/api/v1/admin/skills/versions"
	upload := func(token, name string, fields map[string]string) *httptest.ResponseRecorder {
		fields["space_id"] = spaceID
		return post(appVersions, token, name, fields)
	}
	type uploadPreview struct {
		skillhub.UploadPreview
		CanEdit bool `json:"can_edit_skill_tags"`
	}
	const name = "tagged-upload"
	newPreview := post(appVersions+"/preview", userLogin.AccessToken, name, nil)
	if newPreview.Code != http.StatusOK {
		t.Fatalf("new upload preview = %d %s", newPreview.Code, newPreview.Body.String())
	}
	if result := decodeAPIJSONResource[uploadPreview](t, newPreview.Body.Bytes()); result.Name != name || result.Match != nil {
		t.Fatalf("new upload preview = %#v", result)
	}
	if items, err := service.ListAdmin(ctx); err != nil || len(items) != 0 {
		t.Fatalf("preview created skills: %#v, %v", items, err)
	}
	created := upload(userLogin.AccessToken, name, map[string]string{"confirm_existing": "1", "tag_ids": firstTag.TagID})
	if created.Code != http.StatusCreated {
		t.Fatalf("first upload = %d %s", created.Code, created.Body.String())
	}
	skillID := decodeAPIJSONResource[skillhub.MutationResult](t, created.Body.Bytes()).Skill.SkillID
	for _, entry := range []struct {
		response *httptest.ResponseRecorder
		canEdit  bool
	}{
		{post(appVersions+"/preview", userLogin.AccessToken, name, nil), false},
		{post(adminVersions+"/preview", "", name, nil, admin...), true},
	} {
		if entry.response.Code != http.StatusOK {
			t.Fatalf("existing upload preview = %d %s", entry.response.Code, entry.response.Body.String())
		}
		result := decodeAPIJSONResource[uploadPreview](t, entry.response.Body.Bytes())
		if result.CanEdit != entry.canEdit || result.Match == nil || result.Match.SkillID != skillID || result.Match.SpaceID != spaceID || result.Match.SpaceName != space.Name || len(result.Match.Tags) != 1 || result.Match.Tags[0] != firstTag {
			t.Fatalf("existing upload preview = %#v, match = %#v", result, result.Match)
		}
	}
	outsider := register(t, router, `{"email":"tag-outsider@example.com","name":"未授权用户","password":"passw0rd!"}`)
	denied := post(appVersions+"/preview", "", name, nil, outsider...)
	assertSkillError(t, denied, http.StatusForbidden, "skill_upload_target_forbidden")
	if strings.Contains(denied.Body.String(), space.Name) || strings.Contains(denied.Body.String(), firstTag.Name) {
		t.Fatalf("preview exposed a restricted space or tags: %s", denied.Body.String())
	}
	lookup := upload(userLogin.AccessToken, name, map[string]string{"confirm_existing": "1", "tag_ids": secondTag.TagID})
	assertSkillError(t, lookup, http.StatusConflict, "skill_upload_confirm_existing")
	var response struct {
		Error struct {
			Details []skillhub.ExistingSkillUploadError `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(lookup.Body.Bytes(), &response); err != nil || len(response.Error.Details) != 1 {
		t.Fatalf("lookup details = %s", lookup.Body.String())
	}
	matched := response.Error.Details[0]
	if matched.SkillID != skillID || matched.Name != name || len(matched.Tags) != 1 || matched.Tags[0] != firstTag {
		t.Fatalf("lookup skill = %#v", matched)
	}
	assertSkillError(t, upload(userLogin.AccessToken, name, map[string]string{"skill_id": skillID, "confirm_existing": "1", "replace_tags": "1"}), http.StatusForbidden, "skill_tag_edit_forbidden")
	assertSkillError(t, upload(adminLogin.AccessToken, "different-skill", map[string]string{"skill_id": skillID, "confirm_existing": "1", "replace_tags": "1"}), http.StatusConflict, "conflict")
	kept := upload(userLogin.AccessToken, name, map[string]string{"skill_id": skillID, "confirm_existing": "1"})
	if kept.Code != http.StatusCreated || decodeAPIJSONResource[skillhub.MutationResult](t, kept.Body.Bytes()).Version.Version != "1.1" {
		t.Fatalf("confirmed upload = %d %s", kept.Code, kept.Body.String())
	}
	if tags, err := service.SkillTags(ctx, skillID); err != nil || len(tags) != 1 || tags[0] != firstTag {
		t.Fatalf("preserved tags = %#v, %v", tags, err)
	}
	replaced := upload(adminLogin.AccessToken, name, map[string]string{"skill_id": skillID, "confirm_existing": "1", "replace_tags": "1", "tag_ids": secondTag.TagID})
	if replaced.Code != http.StatusCreated {
		t.Fatalf("replace tags = %d %s", replaced.Code, replaced.Body.String())
	}
	if tags, err := service.SkillTags(ctx, skillID); err != nil || len(tags) != 1 || tags[0] != secondTag {
		t.Fatalf("replaced tags = %#v, %v", tags, err)
	}
	cleared := post(adminVersions, "", name, map[string]string{"space_id": spaceID, "skill_id": skillID, "confirm_existing": "1", "replace_tags": "1"}, admin...)
	if cleared.Code != http.StatusCreated {
		t.Fatalf("admin clear tags = %d %s", cleared.Code, cleared.Body.String())
	}
	if tags, err := service.SkillTags(ctx, skillID); err != nil || len(tags) != 0 {
		t.Fatalf("cleared tags = %#v, %v", tags, err)
	}
}

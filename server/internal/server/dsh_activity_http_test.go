package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/krillinai/Clawee/server/internal/activity"
	"github.com/krillinai/Clawee/server/internal/dataaccess"
	"github.com/krillinai/Clawee/server/internal/office/dashboard"
	"github.com/krillinai/Clawee/server/internal/office/httpapi"
)

type dshActivityReader struct {
	httpapi.DashboardReader
	httpapi.UserDashboardReader
	snapshot     dashboard.OfficeSnapshot
	detailUserID string
}

func (r *dshActivityReader) UserAgentDetailWithOptions(_ context.Context, userID, collectorID, agentID string, now time.Time, _ dashboard.AgentDetailOptions) (dashboard.AgentDetail, error) {
	r.detailUserID = userID
	if userID != dshMeUserID || collectorID != "source" || agentID != "agent" {
		return dashboard.AgentDetail{}, httpapi.ErrNotFound
	}
	return dashboard.AgentDetail{
		SchemaVersion: dashboard.SchemaVersion, ServerTime: now,
		Agent: dashboard.AgentListItem{CollectorID: collectorID, AgentID: agentID},
		Turns: []dashboard.TurnItem{{TurnID: "turn", UserPrompt: "own prompt"}},
	}, nil
}

func TestDSHCredentialCanUseOnlySharedActivityReads(t *testing.T) {
	opts, _, credentials, _ := newDSHMeTest(t)
	opts.DataAccessService = dataaccess.NewService(dataaccess.NewMemoryStore())
	reader := &dshActivityReader{snapshot: dashboard.OfficeSnapshot{
		Agents: []dashboard.AgentListItem{{
			CollectorID: "source", AgentID: "agent", Status: "working",
			CurrentTurn: &dashboard.TurnItem{Title: "current task", UserPrompt: "unlisted prompt", Status: "working"},
		}},
	}}
	opts.OfficeDashboardAPI = httpapi.NewDashboardAPI(reader, nil, nil)
	opts.OfficeUserDashboardAPI = opts.OfficeDashboardAPI.UserHandler(nil, reader)
	var err error
	opts.ActivityService, err = activity.NewService(&activityHTTPSnapshotClient{}, activityHTTPStore{}, activityHTTPStore{}, "Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	router := NewRouter(opts)
	const activityPath = "/api/v1/app/activity/"
	request := func(path string) (int, string, string) {
		got := serveDSHMeTestRequest(router, dshMeTestRequest(path, "Bearer "+dshMeToken))
		return got.Code, got.Body.String(), got.Header().Get(dshAuthStatusHeader)
	}
	paths := map[string]string{
		"runtime":             "current task",
		"statistics?range=7d": `"range":"7d"`,
		"detail?collector_id=source&agent_id=agent":                  "own prompt",
		"agent-usage?collector_id=source&agent_id=agent&range=today": `"turn_count":123`,
	}
	for path := range paths {
		code, _, marker := request(activityPath + path)
		if code != 403 || marker != "" {
			t.Fatalf("%s before grant: status=%d rejected=%q", path, code, marker)
		}
	}
	grant := dataaccess.SetInput{UserID: dshMeUserID, ResourceType: dataaccess.ResourceDataView,
		ResourceID: dataaccess.ViewAgentActivity, Actions: []string{dataaccess.ActionRead}, CreatedBy: "admin"}
	if _, err := opts.DataAccessService.Create(context.Background(), grant); err != nil {
		t.Fatal(err)
	}
	for path, want := range paths {
		code, body, _ := request(activityPath + path)
		if code != 200 || !strings.Contains(body, want) || strings.Contains(body, "unlisted prompt") {
			t.Fatalf("%s with grant: status=%d body=%s", path, code, body)
		}
	}
	if reader.detailUserID != dshMeUserID {
		t.Fatalf("detail must receive the installation account, got %q", reader.detailUserID)
	}
	if code, _, _ := request(activityPath + "detail?collector_id=other&agent_id=agent"); code != 404 {
		t.Fatalf("other collector detail: status=%d", code)
	}
	for _, path := range []string{"/api/v1/app/data-views", activityPath + "overview", activityPath + "agents"} {
		if code, _, marker := request(path); code != 401 || marker != "" {
			t.Fatalf("DSH credential accepted outside activity allowlist: %s status=%d rejected=%q", path, code, marker)
		}
	}
	if err := opts.DataAccessService.Remove(context.Background(), dshMeUserID, grant.ResourceType, grant.ResourceID); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := request(activityPath + "runtime"); code != 403 {
		t.Fatalf("runtime after grant removal: status=%d", code)
	}
	credentials.credential.Revoked = true
	if code, _, marker := request(activityPath + "runtime"); code != 401 || marker != "rejected" {
		t.Fatalf("runtime after credential revocation: status=%d rejected=%q", code, marker)
	}
}

func (r *dshActivityReader) OfficeSnapshot(context.Context, time.Time) (dashboard.OfficeSnapshot, error) {
	return r.snapshot, nil
}

func TestDSHActivityUsesCurrentPermissionForExistingCredential(t *testing.T) {
	ctx := context.Background()
	opts, _, credentials, _ := newDSHMeTest(t)
	opts.DataAccessService = dataaccess.NewService(dataaccess.NewMemoryStore())
	reader := &dshActivityReader{snapshot: dashboard.OfficeSnapshot{
		Summary: dashboard.OfficeSummary{TotalAgents: 1, OnlineAgents: 1, WorkingAgents: 1, ActiveTurns: 1},
		Agents: []dashboard.AgentListItem{{
			CollectorID: "source", AgentID: "agent", Status: "working",
			LastSeenAt:  time.Date(2026, 12, 14, 1, 0, 0, 0, time.UTC),
			CurrentTurn: &dashboard.TurnItem{Title: "private title", UserPrompt: "private prompt"},
			OwnerEmail:  "private@example.invalid",
		}},
	}}
	opts.OfficeDashboardAPI = httpapi.NewDashboardAPI(reader, nil, nil)
	router := NewRouter(opts)
	const path = "/api/v1/dsh/activity/runtime"
	if got := serveDSHMeTestRequest(router, dshMeTestRequest(path)); got.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated response = %d %s", got.Code, got.Body)
	}
	request := func() *http.Response {
		return serveDSHMeTestRequest(router, dshMeTestRequest(path, "Bearer "+dshMeToken)).Result()
	}
	assertForbidden := func() {
		res := request()
		defer res.Body.Close()
		var body struct{ Error struct{ Code string } }
		if err := json.NewDecoder(res.Body).Decode(&body); err != nil || res.StatusCode != 403 ||
			body.Error.Code != "data_view_forbidden" || res.Header.Get(dshAuthStatusHeader) != "" {
			t.Fatalf("forbidden response = %d %+v, error=%v", res.StatusCode, body, err)
		}
	}
	assertForbidden()
	grant := dataaccess.SetInput{UserID: dshMeUserID, ResourceType: dataaccess.ResourceDataView,
		ResourceID: dataaccess.ViewAgentActivity, Actions: []string{dataaccess.ActionRead}, CreatedBy: "admin"}
	if _, err := opts.DataAccessService.Create(ctx, grant); err != nil {
		t.Fatal(err)
	}
	got := serveDSHMeTestRequest(router, dshMeTestRequest(path, "Bearer "+dshMeToken))
	want := `{"data":{"summary":{"total_agents":1,"online_agents":1,"working_agents":1,"blocked_agents":0,"error_agents":0},"agents":[{"collector_id":"source","agent_id":"agent","status":"working","last_seen_at":"2026-12-14T01:00:00Z"}]}}`
	if got.Code != http.StatusOK || strings.TrimSpace(got.Body.String()) != want || got.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("runtime response = %d %s", got.Code, got.Body)
	}
	if err := opts.DataAccessService.Remove(ctx, dshMeUserID, grant.ResourceType, grant.ResourceID); err != nil {
		t.Fatal(err)
	}
	assertForbidden()
	if _, err := resolveModelRequestBearer(dshMeTestRequest("/v1/models", "Bearer "+dshMeToken), opts); err != nil {
		t.Fatalf("model bearer after data permission removal: %v", err)
	}
	credentials.credential.Revoked = true
	res := request()
	defer res.Body.Close()
	if res.StatusCode != http.StatusUnauthorized || res.Header.Get(dshAuthStatusHeader) != "rejected" {
		t.Fatalf("revoked credential response = %d %v", res.StatusCode, res.Header)
	}
}

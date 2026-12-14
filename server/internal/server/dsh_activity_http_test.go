package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/krillinai/Clawee/server/internal/dataaccess"
	"github.com/krillinai/Clawee/server/internal/office/dashboard"
	"github.com/krillinai/Clawee/server/internal/office/httpapi"
)

type dshActivityReader struct {
	httpapi.DashboardReader
	snapshot dashboard.OfficeSnapshot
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

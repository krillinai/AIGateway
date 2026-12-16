package httpapi

import (
	"context"
	"net/http"
	"time"

	"github.com/krillinai/Clawee/server/internal/office/collectorapi"
	"github.com/krillinai/Clawee/server/internal/office/dashboard"
)

type runtimeReader interface {
	RuntimeSnapshot(context.Context, time.Time) (dashboard.OfficeSnapshot, error)
}

func (api *DashboardAPI) runtimeSnapshot(ctx context.Context) (dashboard.OfficeSnapshot, error) {
	now := api.receivedAt()
	if reader, ok := api.reader.(runtimeReader); ok {
		return reader.RuntimeSnapshot(ctx, now)
	}
	return api.reader.OfficeSnapshot(ctx, now)
}

// RuntimeHandler returns the organization status without conversation bodies or tool payloads.
// Its app route requires the same data-view grant as activity statistics.
func (api *DashboardAPI) RuntimeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !requireGet(w, r) {
			return
		}
		snapshot, err := api.runtimeSnapshot(r.Context())
		if err != nil {
			writeDashboardError(w, err)
			return
		}
		type runtimeAgent struct {
			CollectorID string    `json:"collector_id"`
			AgentID     string    `json:"agent_id"`
			Status      string    `json:"status"`
			CurrentTask string    `json:"current_task,omitempty"`
			LastSeenAt  time.Time `json:"last_seen_at"`
		}
		agents := make([]runtimeAgent, 0, len(snapshot.Agents))
		for _, agent := range snapshot.Agents {
			item := runtimeAgent{CollectorID: agent.CollectorID, AgentID: agent.AgentID,
				Status: agent.Status, LastSeenAt: agent.LastSeenAt}
			if turn := agent.CurrentTurn; turn != nil && turn.CompletedAt == nil &&
				agent.Status != string(collectorapi.StatusIdle) && agent.Status != string(collectorapi.StatusOffline) &&
				turn.Status != string(collectorapi.StatusIdle) && turn.Status != string(collectorapi.StatusOffline) {
				title := []rune(turn.Title)
				if len(title) > 120 {
					title = title[:120]
				}
				item.CurrentTask = string(title)
			}
			agents = append(agents, item)
		}
		writeJSON(w, http.StatusOK, struct {
			SchemaVersion string                  `json:"schema_version"`
			Scope         string                  `json:"scope"`
			ServerTime    time.Time               `json:"server_time"`
			Summary       dashboard.OfficeSummary `json:"summary"`
			Agents        []runtimeAgent          `json:"agents"`
		}{dashboard.SchemaVersion, "organization", snapshot.ServerTime, snapshot.Summary, agents})
	})
}

type dshRuntimeSummary struct {
	TotalAgents   int `json:"total_agents"`
	OnlineAgents  int `json:"online_agents"`
	WorkingAgents int `json:"working_agents"`
	BlockedAgents int `json:"blocked_agents"`
	ErrorAgents   int `json:"error_agents"`
}

type dshRuntimeAgent struct {
	CollectorID string    `json:"collector_id"`
	AgentID     string    `json:"agent_id"`
	Status      string    `json:"status"`
	LastSeenAt  time.Time `json:"last_seen_at"`
}

// DSHRuntimeHandler projects the organization snapshot to the fields shown in DSH.
func (api *DashboardAPI) DSHRuntimeHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snapshot, err := api.runtimeSnapshot(r.Context())
		if err != nil {
			writeDashboardError(w, err)
			return
		}
		agents := make([]dshRuntimeAgent, 0, len(snapshot.Agents))
		for _, agent := range snapshot.Agents {
			agents = append(agents, dshRuntimeAgent{
				CollectorID: agent.CollectorID, AgentID: agent.AgentID,
				Status: agent.Status, LastSeenAt: agent.LastSeenAt,
			})
		}
		summary := snapshot.Summary
		writeJSON(w, http.StatusOK, map[string]any{"data": struct {
			Summary dshRuntimeSummary `json:"summary"`
			Agents  []dshRuntimeAgent `json:"agents"`
		}{
			Summary: dshRuntimeSummary{
				TotalAgents: summary.TotalAgents, OnlineAgents: summary.OnlineAgents,
				WorkingAgents: summary.WorkingAgents, BlockedAgents: summary.BlockedAgents,
				ErrorAgents: summary.ErrorAgents,
			},
			Agents: agents,
		}})
	})
}

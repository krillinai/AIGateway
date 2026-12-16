package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/krillinai/Clawee/server/internal/activity"
	"github.com/krillinai/Clawee/server/internal/office/dashboard"
)

const dshCollectorID = "dsh"
const dshAgentName = "DeepSeek Harness"

// An audit is attributed by the Gateway after it verifies the Agent's owner.
// The clawee_agent case covers records made before DSH had its own client type.
const dshActivityCTEs = `
dsh_agents AS (
  SELECT a.agent_id, aa.user_id, a.created_at, a.status,
    COALESCE(NULLIF(owner.name, ''), NULLIF(owner.email, ''), NULLIF(owner.phone, ''), owner.user_id) AS owner_name,
    owner.status AS owner_status
  FROM mcp_agents a
  JOIN account_agents aa ON aa.agent_id = a.agent_id
  JOIN accounts owner ON owner.user_id = aa.user_id
  WHERE a.client_id = 'dsh'
), dsh_requests AS (
  SELECT a.audit_id, a.agent_id, a.user_id, a.session_id, a.turn_id, a.status, a.created_at, a.completed_at,
    CASE WHEN a.status = 'succeeded' AND a.completed_at IS NOT NULL THEN
      COALESCE(a.activity_content->>'finish_reason',
        a.response_body#>>'{choices,0,finish_reason}',
        jsonb_path_query_first(a.response_body, '$.events[*].choices[*] ? (@.index == 0 && @.finish_reason.type() == "string").finish_reason') #>> '{}'
      ) = 'stop'
    END AS finished_turn
  FROM model_proxy_audit_records a
  JOIN dsh_agents d ON d.agent_id = a.agent_id AND d.user_id = a.user_id
  WHERE a.client_type IN ('dsh', 'clawee_agent')
    AND a.method = 'POST' AND a.endpoint IN ('/v1/chat/completions', '/v1/responses')
    AND (a.status IN ('started', 'succeeded') OR
      (a.status IN ('failed', 'client_disconnected') AND (a.upstream_status > 0 OR a.usage_available)))
    AND a.created_at < $2 AND (a.created_at >= $1 OR a.completed_at >= $1)
), dsh_turns AS (
  SELECT agent_id, user_id, session_id, turn_id, MIN(created_at) AS started_at,
    (ARRAY_AGG(audit_id ORDER BY created_at, audit_id))[1] AS first_audit_id,
    (ARRAY_AGG(audit_id ORDER BY created_at DESC, audit_id DESC))[1] AS last_audit_id,
    (ARRAY_AGG(completed_at ORDER BY created_at DESC, audit_id DESC))[1] AS ended_at,
    (ARRAY_AGG(finished_turn ORDER BY created_at DESC, audit_id DESC))[1] AS finished_turn
  FROM dsh_requests
  WHERE session_id <> '' AND turn_id <> ''
  GROUP BY agent_id, user_id, session_id, turn_id
)`

func (s *PostgresStore) dshAgents(ctx context.Context, start, end time.Time) ([]activity.Agent, error) {
	rows, err := s.db.QueryContext(ctx, "WITH "+dshActivityCTEs+`
, requests AS (
  SELECT agent_id, user_id, COUNT(*) AS request_count, COUNT(DISTINCT NULLIF(session_id, '')) AS session_count,
    MAX(CASE WHEN completed_at < $2 THEN completed_at ELSE created_at END) AS last_activity_at
  FROM dsh_requests WHERE created_at >= $1 GROUP BY agent_id, user_id
), turns AS (
  SELECT agent_id, user_id, COUNT(*) AS turn_count
  FROM dsh_turns WHERE started_at >= $1 GROUP BY agent_id, user_id
)
SELECT d.agent_id, d.user_id, d.owner_name, COALESCE(r.request_count, 0),
  COALESCE(r.session_count, 0), COALESCE(t.turn_count, 0), r.last_activity_at
FROM dsh_agents d
LEFT JOIN requests r USING (agent_id, user_id)
LEFT JOIN turns t USING (agent_id, user_id)`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []activity.Agent
	for rows.Next() {
		item := activity.Agent{CollectorID: dshCollectorID, ClientType: dshCollectorID, Name: dshAgentName, Status: "offline"}
		if err := rows.Scan(&item.AgentID, &item.EmployeeID, &item.EmployeeName,
			&item.ModelRequestCount, &item.SessionCount, &item.TurnCount, &item.LastActivityAt); err != nil {
			return nil, err
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *PostgresStore) RuntimeSnapshot(ctx context.Context, now time.Time) (dashboard.OfficeSnapshot, error) {
	agents, err := s.dashboardAgents(ctx, "", "", now)
	if err != nil {
		return dashboard.OfficeSnapshot{}, err
	}
	dsh, err := s.dshRuntimeAgents(ctx, now, "", "")
	if err != nil {
		return dashboard.OfficeSnapshot{}, err
	}
	agents = append(agents, dsh...)
	metrics, err := s.officeSummaryMetrics(ctx, now)
	if err != nil {
		return dashboard.OfficeSnapshot{}, err
	}
	return dashboard.OfficeSnapshot{ServerTime: now, Agents: agents, Summary: buildOfficeSummary(agents, metrics)}, nil
}

func (s *PostgresStore) dshRuntimeAgents(ctx context.Context, now time.Time, userID, agentID string) ([]dashboard.AgentListItem, error) {
	rows, err := s.db.QueryContext(ctx, "WITH "+dshActivityCTEs+`
SELECT d.agent_id, d.user_id, d.owner_name,
  CASE WHEN d.status <> 'active' OR d.owner_status <> 'active' THEN 'offline'
    WHEN model.working THEN 'thinking'
    WHEN presence.last_seen >= $2 - interval '2 minutes'
      OR (presence.last_seen IS NOT NULL AND model.last_seen >= $2 - interval '2 minutes') THEN 'online'
    ELSE 'offline' END,
  GREATEST(d.created_at, presence.last_seen, model.last_seen)
FROM dsh_agents d
LEFT JOIN LATERAL (
  SELECT MAX(COALESCE(s.last_seen_at, s.created_at)) AS last_seen
  FROM account_sessions s WHERE s.agent_id = d.agent_id AND s.user_id = d.user_id AND s.expires_at > $2
) presence ON true
LEFT JOIN LATERAL (
  SELECT MAX(COALESCE(r.completed_at, r.created_at)) AS last_seen, BOOL_OR(r.status = 'started') AS working
  FROM dsh_requests r WHERE r.agent_id = d.agent_id AND r.user_id = d.user_id AND r.created_at >= $1
) model ON true
WHERE ($3 = '' OR d.user_id = $3) AND ($4 = '' OR d.agent_id = $4)
ORDER BY d.agent_id`, now.Add(-15*time.Minute), now, userID, agentID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []dashboard.AgentListItem
	for rows.Next() {
		item := dashboard.AgentListItem{CollectorID: dshCollectorID, AgentType: dshCollectorID, DisplayName: dshAgentName}
		if err := rows.Scan(&item.AgentID, &item.OwnerUserID, &item.OwnerName, &item.Status, &item.LastSeenAt); err != nil {
			return nil, err
		}
		item.UpdatedAt = item.LastSeenAt
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *PostgresStore) dshAgentDetail(ctx context.Context, userID, agentID string, now time.Time) (dashboard.AgentDetail, error) {
	result := dashboard.AgentDetail{SchemaVersion: dashboard.SchemaVersion, ServerTime: now}
	agents, err := s.dshRuntimeAgents(ctx, now, userID, agentID)
	if err != nil {
		return result, err
	}
	if agentID == "" || len(agents) != 1 {
		return result, sql.ErrNoRows
	}
	result.Agent = agents[0]
	result.Stats.BusinessRiskLevel = "unknown"
	sessionRows, err := s.db.QueryContext(ctx, "WITH "+dshActivityCTEs+`
SELECT session_id, MIN(created_at), MAX(completed_at)
FROM dsh_requests
WHERE user_id = $3 AND agent_id = $4 AND session_id <> ''
GROUP BY session_id ORDER BY MAX(created_at) DESC, session_id LIMIT 50`, time.Time{}, now, result.Agent.OwnerUserID, agentID)
	if err != nil {
		return result, err
	}
	defer sessionRows.Close()
	for sessionRows.Next() {
		item := dashboard.SessionItem{Status: "idle"}
		var lastResponse *time.Time
		if err := sessionRows.Scan(&item.SessionID, &item.StartedAt, &lastResponse); err != nil {
			return result, err
		}
		if lastResponse != nil {
			item.DurationMS = max(0, lastResponse.Sub(item.StartedAt).Milliseconds())
		}
		result.Sessions = append(result.Sessions, item)
	}
	if err := sessionRows.Err(); err != nil {
		return result, err
	}
	sessionRows.Close()

	rows, err := s.db.QueryContext(ctx, "WITH "+dshActivityCTEs+`
SELECT t.session_id, t.turn_id, t.started_at,
  CASE WHEN t.finished_turn THEN t.ended_at END AS completed_at,
  CASE WHEN t.finished_turn THEN 'completed' WHEN last.status = 'started' THEN 'running'
    WHEN last.status = 'failed' THEN 'error' WHEN last.status = 'client_disconnected' THEN 'canceled' ELSE 'idle' END,
  COALESCE(first.activity_content->>'input_text', ''), COALESCE(last.activity_content->>'output_text', '')
FROM dsh_turns t
JOIN model_proxy_audit_records first ON first.audit_id = t.first_audit_id
JOIN model_proxy_audit_records last ON last.audit_id = t.last_audit_id
WHERE t.user_id = $3 AND t.agent_id = $4
ORDER BY t.started_at DESC, t.session_id, t.turn_id LIMIT 100`, time.Time{}, now, result.Agent.OwnerUserID, agentID)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var item dashboard.TurnItem
		if err := rows.Scan(&item.SessionID, &item.TurnID, &item.StartedAt, &item.CompletedAt,
			&item.Status, &item.UserPrompt, &item.LastAssistantMessage); err != nil {
			return result, err
		}
		item.UpdatedAt = item.StartedAt
		if item.CompletedAt != nil {
			item.UpdatedAt = *item.CompletedAt
		}
		result.Turns = append(result.Turns, item)
	}
	return result, rows.Err()
}

package store

import (
	"context"
	"database/sql"
	"sort"
	"time"

	"github.com/krillinai/Clawee/server/internal/activity"
)

func (s *PostgresStore) Statistics(ctx context.Context, start, end time.Time) (activity.ActivitySnapshot, error) {
	var result activity.ActivitySnapshot
	err := s.db.QueryRowContext(ctx, "WITH "+dshActivityCTEs+`
, active_employees AS (
  SELECT ct.user_id
  FROM office_agent_turns t
  JOIN office_collector_tokens ct ON ct.collector_id = t.collector_id
  WHERE ct.user_id IS NOT NULL AND t.started_at >= $1 AND t.started_at < $2
  UNION
  SELECT user_id FROM dsh_requests WHERE created_at >= $1
)
SELECT
  (SELECT COUNT(*) FROM active_employees),
  COUNT(DISTINCT (t.collector_id, t.agent_id)) FILTER (WHERE t.started_at >= $1 AND t.started_at < $2),
  COUNT(DISTINCT (t.collector_id, t.agent_id, t.turn_id)) FILTER (WHERE t.completed_at >= $1 AND t.completed_at < $2)
    + (SELECT COUNT(*) FROM dsh_turns WHERE finished_turn AND ended_at >= $1 AND ended_at < $2)
FROM office_agent_turns t
JOIN office_collector_tokens ct ON ct.collector_id = t.collector_id
WHERE ct.user_id IS NOT NULL
`, start, end).Scan(&result.ActiveEmployees, &result.ActiveAgents, &result.CompletedTurns)
	if err != nil {
		return activity.ActivitySnapshot{}, err
	}
	location := start.Location()
	requiredDays := calendarDayCount(start, end)
	timezone := location.String()
	if timezone == "" {
		timezone = "UTC"
	}
	var activeUsers, totalUsers int64
	err = s.db.QueryRowContext(ctx, "WITH "+dshActivityCTEs+`
, daily_sessions AS (
  SELECT ct.user_id, (t.started_at AT TIME ZONE $3)::date AS activity_date
  FROM office_agent_turns t
  JOIN office_collector_tokens ct ON ct.collector_id = t.collector_id
  JOIN accounts a ON a.user_id = ct.user_id AND a.status = 'active'
  WHERE ct.user_id IS NOT NULL
    AND t.session_id <> ''
    AND t.status <> 'error'
    AND t.started_at >= $1
    AND t.started_at < $2
  UNION
  SELECT r.user_id, (r.created_at AT TIME ZONE $3)::date
  FROM dsh_requests r
  JOIN accounts a ON a.user_id = r.user_id AND a.status = 'active'
  WHERE r.session_id <> '' AND r.status = 'succeeded' AND r.created_at >= $1
), user_activity AS (
  SELECT user_id, COUNT(*) AS active_days
  FROM daily_sessions
  GROUP BY user_id
)
SELECT
  COUNT(*) FILTER (WHERE active_days = $4),
  (SELECT COUNT(*) FROM accounts WHERE status = 'active')
FROM user_activity
`, start, end, timezone, requiredDays).Scan(&activeUsers, &totalUsers)
	if err != nil {
		return activity.ActivitySnapshot{}, err
	}
	result.PlatformActivity = activity.PlatformActivity{
		ActiveUsers: activeUsers,
		TotalUsers:  totalUsers,
		Rate:        platformActivityRate(activeUsers, totalUsers),
	}
	agentRows, err := s.db.QueryContext(ctx, `
SELECT a.collector_id, a.agent_id, COALESCE(NULLIF(ma.name, ''), NULLIF(a.display_name, ''), a.agent_id), a.status,
	   COALESCE(ct.user_id, ''), COALESCE(owner.name, ''),
       COUNT(DISTINCT se.session_id), COUNT(DISTINCT t.turn_id), MAX(COALESCE(t.completed_at, t.started_at))
FROM office_agents a
LEFT JOIN mcp_agents ma ON ma.agent_id = a.mcp_agent_id
LEFT JOIN office_collector_tokens ct ON ct.collector_id = a.collector_id
LEFT JOIN accounts owner ON owner.user_id = ct.user_id
	LEFT JOIN office_agent_sessions se ON se.collector_id = a.collector_id AND se.agent_id = a.agent_id AND se.started_at >= $1 AND se.started_at < $2
	LEFT JOIN office_agent_turns t ON t.collector_id = a.collector_id AND t.agent_id = a.agent_id AND t.started_at >= $1 AND t.started_at < $2
	GROUP BY a.collector_id, a.agent_id, ma.name, a.display_name, a.status, ct.user_id, owner.name
	ORDER BY MAX(COALESCE(t.completed_at, t.started_at)) DESC NULLS LAST, a.collector_id, a.agent_id
	`, start, end)
	if err != nil {
		return activity.ActivitySnapshot{}, err
	}
	defer agentRows.Close()
	result.Agents = []activity.Agent{}
	for agentRows.Next() {
		var item activity.Agent
		var lastActivity sql.NullTime
		if err := agentRows.Scan(&item.CollectorID, &item.AgentID, &item.Name, &item.Status, &item.EmployeeID, &item.EmployeeName, &item.SessionCount, &item.TurnCount, &lastActivity); err != nil {
			return activity.ActivitySnapshot{}, err
		}
		if lastActivity.Valid {
			value := lastActivity.Time
			item.LastActivityAt = &value
		}
		result.Agents = append(result.Agents, item)
	}
	if err := agentRows.Err(); err != nil {
		return activity.ActivitySnapshot{}, err
	}
	agentRows.Close()
	dshAgents, err := s.dshAgents(ctx, start, end)
	if err != nil {
		return activity.ActivitySnapshot{}, err
	}
	for _, agent := range dshAgents {
		if agent.ModelRequestCount > 0 {
			result.ActiveAgents++
		}
	}
	result.Agents = append(result.Agents, dshAgents...)
	externalAgents, err := s.externalAgentActivities(ctx, start, end)
	if err != nil {
		return activity.ActivitySnapshot{}, err
	}
	result.ActiveAgents += int64(len(externalAgents))
	result.Agents = append(result.Agents, externalAgents...)
	sort.SliceStable(result.Agents, func(i, j int) bool {
		left, right := result.Agents[i], result.Agents[j]
		if left.LastActivityAt == nil || right.LastActivityAt == nil {
			return left.LastActivityAt != nil
		}
		if !left.LastActivityAt.Equal(*right.LastActivityAt) {
			return left.LastActivityAt.After(*right.LastActivityAt)
		}
		if left.CollectorID != right.CollectorID {
			return left.CollectorID < right.CollectorID
		}
		return left.AgentID < right.AgentID
	})
	err = s.db.QueryRowContext(ctx, `
SELECT COUNT(DISTINCT source_event_key) FILTER (WHERE event_type = 'skill.created'),
       COUNT(DISTINCT source_event_key) FILTER (WHERE event_type = 'skill.version_uploaded')
FROM employee_ai_activity_facts
WHERE occurred_at >= $1 AND occurred_at < $2 AND actor_kind = 'user'
  AND origin IN ('app_upload', 'admin_upload')`, start, end).Scan(
		&result.SkillContributions.CreatedCount, &result.SkillContributions.UpdatedCount)
	if err != nil {
		return activity.ActivitySnapshot{}, err
	}
	result.SkillUsage, result.SkillUsageTotals, err = s.skillUsage(ctx, start, end, "", "")
	if err != nil {
		return result, err
	}
	result.EmployeeSkillUsage, err = s.employeeSkillUsage(ctx, start, end)
	return result, err
}

func (s *PostgresStore) externalAgentActivities(ctx context.Context, start, end time.Time) ([]activity.Agent, error) {
	rows, err := s.db.QueryContext(ctx, `
WITH model_source AS (
  SELECT
    CASE WHEN a.agent_id LIKE 'external:%' THEN a.agent_id ELSE 'external:' || a.client_type || ':' || a.user_id END AS agent_id,
    a.user_id,
    CASE WHEN a.agent_id LIKE 'external:%:%' THEN split_part(a.agent_id, ':', 2) ELSE a.client_type END AS client_type,
    a.session_id,
    a.turn_id,
    a.created_at
  FROM model_proxy_audit_records a
  WHERE a.created_at >= $1
    AND a.created_at < $2
    AND a.method = 'POST'
    AND a.endpoint IN ('/v1/responses', '/v1/chat/completions')
    AND a.status NOT IN ('rejected_api_key', 'rejected_scope', 'rejected_account')
    AND a.activity_content IS NOT NULL
    AND a.user_id <> ''
    AND (a.client_type IN ('codex_cli', 'claude_code', 'workbuddy', 'generic', 'account_token')
      OR (a.agent_id LIKE 'external:%:%' AND split_part(a.agent_id, ':', 2) IN ('codex_cli', 'claude_code', 'workbuddy', 'generic', 'account_token')))
), model_agents AS (
  SELECT agent_id, MAX(user_id) AS user_id, MAX(client_type) AS client_type,
    COUNT(*) AS model_request_count,
    COUNT(DISTINCT NULLIF(session_id, '')) AS session_count,
    COUNT(DISTINCT (session_id, turn_id)) FILTER (WHERE session_id <> '' AND turn_id <> '') AS turn_count,
    MAX(created_at) AS last_activity_at
  FROM model_source
  GROUP BY agent_id
), mcp_agents AS (
  SELECT a.agent_id,
    split_part(a.agent_id, ':', 2) AS client_type,
    split_part(a.agent_id, ':', 3) AS user_id,
    COUNT(*) AS mcp_call_count,
    MAX(a.created_at) AS last_activity_at
  FROM mcp_proxy_audit_records a
  WHERE a.created_at >= $1
    AND a.created_at < $2
    AND a.capability_type = 'tool'
    AND a.decision IN ('allowed', 'confirmation_completed')
    AND a.agent_id LIKE 'external:%:%'
    AND split_part(a.agent_id, ':', 2) IN ('codex_cli', 'claude_code', 'workbuddy', 'generic', 'account_token')
    AND split_part(a.agent_id, ':', 3) <> ''
  GROUP BY a.agent_id
), external_ids AS (
  SELECT agent_id FROM model_agents
  UNION
  SELECT agent_id FROM mcp_agents
)
SELECT ids.agent_id,
  COALESCE(model.client_type, mcp.client_type),
  COALESCE(model.user_id, mcp.user_id),
  COALESCE(NULLIF(owner.name, ''), NULLIF(owner.email, ''), NULLIF(owner.phone, ''), owner.user_id, model.user_id, mcp.user_id),
  COALESCE(owner.status, 'active'),
  COALESCE(model.session_count, 0),
  COALESCE(model.turn_count, 0),
  COALESCE(model.model_request_count, 0),
  COALESCE(mcp.mcp_call_count, 0),
  COALESCE(GREATEST(model.last_activity_at, mcp.last_activity_at), model.last_activity_at, mcp.last_activity_at)
FROM external_ids ids
LEFT JOIN model_agents model ON model.agent_id = ids.agent_id
LEFT JOIN mcp_agents mcp ON mcp.agent_id = ids.agent_id
LEFT JOIN accounts owner ON owner.user_id = COALESCE(model.user_id, mcp.user_id)
ORDER BY 10 DESC NULLS LAST, ids.agent_id`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := []activity.Agent{}
	for rows.Next() {
		var item activity.Agent
		var lastActivity sql.NullTime
		if err := rows.Scan(&item.AgentID, &item.ClientType, &item.EmployeeID, &item.EmployeeName, &item.Status,
			&item.SessionCount, &item.TurnCount, &item.ModelRequestCount, &item.MCPCallCount, &lastActivity); err != nil {
			return nil, err
		}
		item.External = true
		if lastActivity.Valid {
			value := lastActivity.Time
			item.LastActivityAt = &value
		}
		item.Name = externalAgentName(item.ClientType)
		result = append(result, item)
	}
	return result, rows.Err()
}

func externalAgentName(clientType string) string {
	switch clientType {
	case "codex_cli":
		return "Codex CLI"
	case "claude_code":
		return "Claude Code"
	case "workbuddy":
		return "WorkBuddy"
	case "account_token":
		return "账户级 MCP"
	case "generic":
		return "其他客户端"
	default:
		return clientType
	}
}

func calendarDayCount(start, end time.Time) int64 {
	if !end.After(start) {
		return 1
	}
	count := int64(0)
	location := start.Location()
	for current := start.In(location); current.Before(end.In(location)); current = current.AddDate(0, 0, 1) {
		count++
	}
	return count
}

func platformActivityRate(activeUsers, totalUsers int64) float64 {
	if totalUsers <= 0 {
		return 0
	}
	return float64(activeUsers) / float64(totalUsers)
}

func (s *PostgresStore) employeeSkillUsage(ctx context.Context, start, end time.Time) ([]activity.EmployeeSkillUsage, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT ct.user_id, COALESCE(NULLIF(owner.name, ''), ct.user_id),
  COUNT(DISTINCT (e.source, e.skill_key)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run')),
  COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id, e.skill_key)) FILTER (WHERE e.evidence = 'explicit_request'),
  COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id, e.skill_key)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run')),
  COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id, e.skill_key)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run') AND e.invocation = 'explicit'),
  COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id, e.skill_key)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run') AND e.invocation = 'implicit'),
  MAX(e.occurred_at) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run'))
FROM office_agent_skill_evidence e
JOIN office_collector_tokens ct ON ct.collector_id = e.collector_id
LEFT JOIN accounts owner ON owner.user_id = ct.user_id
WHERE ct.user_id IS NOT NULL AND e.occurred_at >= $1 AND e.occurred_at < $2
GROUP BY ct.user_id, owner.name
ORDER BY COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id, e.skill_key)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run')) DESC,
  COALESCE(NULLIF(owner.name, ''), ct.user_id), ct.user_id`, start, end)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []activity.EmployeeSkillUsage{}
	for rows.Next() {
		var item activity.EmployeeSkillUsage
		var lastObserved sql.NullTime
		if err := rows.Scan(&item.EmployeeID, &item.EmployeeName, &item.ObservedSkillCount,
			&item.RequestedSkillRuns, &item.ObservedSkillRuns, &item.ExplicitSkillRuns,
			&item.ImplicitSkillRuns, &lastObserved); err != nil {
			return nil, err
		}
		if lastObserved.Valid {
			value := lastObserved.Time
			item.LastObservedAt = &value
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *PostgresStore) skillUsage(ctx context.Context, start, end time.Time, collectorID, agentID string) ([]activity.SkillUsage, activity.SkillUsageTotals, error) {
	var result activity.ActivitySnapshot
	err := s.db.QueryRowContext(ctx, `
SELECT COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id, e.skill_key)) FILTER (WHERE e.evidence = 'explicit_request'),
       COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id, e.skill_key)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run')),
       COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id, e.skill_key)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run') AND e.invocation = 'explicit'),
       COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id, e.skill_key)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run') AND e.invocation = 'implicit')
FROM office_agent_skill_evidence e
JOIN office_collector_tokens ct ON ct.collector_id = e.collector_id
WHERE ct.user_id IS NOT NULL AND e.occurred_at >= $1 AND e.occurred_at < $2
  AND ($3 = '' OR e.collector_id = $3) AND ($4 = '' OR e.agent_id = $4)`, start, end, collectorID, agentID).Scan(
		&result.SkillUsageTotals.RequestedSkillRuns, &result.SkillUsageTotals.ObservedSkillRuns,
		&result.SkillUsageTotals.ExplicitSkillRuns, &result.SkillUsageTotals.ImplicitSkillRuns)
	if err != nil {
		return nil, activity.SkillUsageTotals{}, err
	}
	skillRows, err := s.db.QueryContext(ctx, `
SELECT MAX(e.skill_id), MAX(e.skill_name), e.skill_key, e.source,
  COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id)) FILTER (WHERE e.evidence = 'explicit_request'),
  COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run')),
  COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run') AND e.invocation = 'implicit')
FROM office_agent_skill_evidence e
JOIN office_collector_tokens ct ON ct.collector_id = e.collector_id
WHERE ct.user_id IS NOT NULL AND e.occurred_at >= $1 AND e.occurred_at < $2
  AND ($3 = '' OR e.collector_id = $3) AND ($4 = '' OR e.agent_id = $4)
GROUP BY e.skill_key, e.source
ORDER BY COUNT(DISTINCT (e.collector_id, e.agent_id, e.run_id)) FILTER (WHERE e.evidence IN ('skill_file_read', 'skill_resource_run')) DESC,
  MAX(e.skill_name), e.skill_key
LIMIT 100
`, start, end, collectorID, agentID)
	if err != nil {
		return nil, activity.SkillUsageTotals{}, err
	}
	defer skillRows.Close()
	result.SkillUsage = []activity.SkillUsage{}
	for skillRows.Next() {
		var item activity.SkillUsage
		if err := skillRows.Scan(&item.SkillID, &item.SkillName, &item.SkillKey, &item.Source,
			&item.RequestedRuns, &item.ObservedRuns, &item.ImplicitRuns); err != nil {
			return nil, activity.SkillUsageTotals{}, err
		}
		result.SkillUsage = append(result.SkillUsage, item)
	}
	return result.SkillUsage, result.SkillUsageTotals, skillRows.Err()
}

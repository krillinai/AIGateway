package mcpgateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

const workflowCredentialPrefix = "workflow-mcp-v1:"
const workflowGateTaskKey = ":clawee-workflow-task"
const workflowGateKnowledgeKey = ":clawee-workflow-knowledge"

func (s *Service) SetWorkflowGateResourceResolver(resolve func(context.Context, string, string) ([]string, []string, error)) {
	s.workflowGateResources = resolve
}

func WorkflowGateTaskID(gate GateRequest) string {
	id, _ := gate.RequestHeaders[workflowGateTaskKey].(string)
	return id
}

func workflowGateKnowledgeIDs(gate GateRequest) []string {
	return knowledgeBaseIDsFromResolvedScope(JSONMap{"knowledge_base_ids": gate.RequestHeaders[workflowGateKnowledgeKey]})
}

func (s *Service) resolveWorkflowGateScope(ctx context.Context, gate GateRequest) ([]string, error) {
	taskID := WorkflowGateTaskID(gate)
	if taskID == "" {
		return nil, nil
	}
	unavailable := errors.New("工作流节点的资源已不可用")
	if s.workflowGateResources == nil {
		return nil, unavailable
	}
	knowledgeIDs, serverIDs, err := s.workflowGateResources(ctx, taskID, gate.UserID)
	if err != nil {
		return nil, unavailable
	}
	if !isKnowledgeSearchGate(gate) {
		if gate.UpstreamServerID == KnowledgeAdapterServerID || !slices.Contains(serverIDs, gate.UpstreamServerID) {
			return nil, unavailable
		}
		return nil, nil
	}
	knowledgeIDs, err = s.WorkflowKnowledgeIDs(ctx, gate.UserID, knowledgeIDs)
	if err != nil {
		return nil, unavailable
	}
	original := workflowGateKnowledgeIDs(gate)
	original = slices.DeleteFunc(original, func(id string) bool { return !slices.Contains(knowledgeIDs, id) })
	if len(original) == 0 {
		return nil, unavailable
	}
	return original, nil
}

type workflowCredential struct {
	TaskID       string
	AgentID      string
	AccountToken string
	ExpiresAt    time.Time
}

func (s *Service) IssueWorkflowCredential(taskID, agentID, accountToken string) (string, error) {
	if taskID == "" || agentID == "" || accountToken == "" {
		return "", errors.New("missing workflow credential context")
	}
	payload, err := json.Marshal(workflowCredential{taskID, agentID, accountToken, s.clock().Add(4 * time.Hour)})
	if err != nil {
		return "", err
	}
	ciphertext, err := s.encryptTokenPlaintext(workflowCredentialPrefix + string(payload))
	return base64.RawURLEncoding.EncodeToString(ciphertext), err
}

func (s *Service) OpenWorkflowCredential(token, taskID string) (agentID, accountToken string, valid bool) {
	if len(token) > 4096 || taskID == "" {
		return "", "", false
	}
	ciphertext, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", "", false
	}
	plaintext, err := s.decryptTokenPlaintext(ciphertext)
	payload, hasPrefix := strings.CutPrefix(string(plaintext), workflowCredentialPrefix)
	var credential workflowCredential
	if err != nil || !hasPrefix || json.Unmarshal([]byte(payload), &credential) != nil || credential.TaskID != taskID || !credential.ExpiresAt.After(s.clock()) {
		return "", "", false
	}
	return credential.AgentID, credential.AccountToken, true
}

func (s *Service) WorkflowKnowledgeIDs(ctx context.Context, userID string, selected []string) ([]string, error) {
	if len(selected) == 0 {
		return nil, nil
	}
	ids, err := s.resolveMCPKnowledgeBaseIDs(ctx, userID)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ids, func(id string) bool {
		if !slices.Contains(selected, id) || s.knowledgeResolver == nil {
			return true
		}
		_, err := s.knowledgeResolver.ResolveKnowledgeBinding(ctx, id)
		return err != nil
	}), nil
}

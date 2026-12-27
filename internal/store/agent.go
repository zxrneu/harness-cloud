package store

import (
	"fmt"
	"strings"
)

// AgentType identifies the container runtime engine for a tenant workspace instance.
type AgentType string

const (
	AgentDSH AgentType = "dsh"
	AgentPi  AgentType = "pi"
)

// WorkspaceKind identifies a user-facing web workspace surface.
type WorkspaceKind string

const (
	WorkspaceDSH    WorkspaceKind = "dsh"
	WorkspacePiWeb  WorkspaceKind = "pi-web"
	WorkspacePiRoam WorkspaceKind = "pi-roam"
)

// InstanceKey uniquely identifies one tenant's runtime instance for a specific AgentType.
type InstanceKey struct {
	TenantID  string
	AgentType AgentType
}

// String formats InstanceKey as "<tenantID>:<agentType>" for map keys and logs.
func (k InstanceKey) String() string {
	return k.TenantID + ":" + string(NormalizeAgentTypeOrDefault(string(k.AgentType)))
}

// NormalizeAgentType validates and normalizes an AgentType string. Empty defaults to AgentDSH.
func NormalizeAgentType(raw string) (AgentType, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" || v == string(AgentDSH) {
		return AgentDSH, nil
	}
	if v == string(AgentPi) {
		return AgentPi, nil
	}
	return "", fmt.Errorf("unsupported agent type %q (expected dsh or pi)", raw)
}

// NormalizeAgentTypeOrDefault returns AgentPi when raw is "pi", otherwise AgentDSH.
func NormalizeAgentTypeOrDefault(raw string) AgentType {
	if strings.EqualFold(strings.TrimSpace(raw), string(AgentPi)) {
		return AgentPi
	}
	return AgentDSH
}

// NormalizeWorkspaceKind validates and normalizes a WorkspaceKind string. Empty defaults to WorkspaceDSH.
func NormalizeWorkspaceKind(raw string) (WorkspaceKind, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "", string(WorkspaceDSH):
		return WorkspaceDSH, nil
	case string(WorkspacePiWeb):
		return WorkspacePiWeb, nil
	case string(WorkspacePiRoam):
		return WorkspacePiRoam, nil
	default:
		return "", fmt.Errorf("unsupported workspace %q (expected dsh, pi-web, or pi-roam)", raw)
	}
}

// NormalizeWorkspaceKindOrDefault returns a valid WorkspaceKind, falling back to WorkspaceDSH.
func NormalizeWorkspaceKindOrDefault(raw string) WorkspaceKind {
	ws, err := NormalizeWorkspaceKind(raw)
	if err != nil {
		return WorkspaceDSH
	}
	return ws
}

// AgentForWorkspace maps a user-facing WorkspaceKind to its underlying AgentType container engine.
func AgentForWorkspace(ws WorkspaceKind) AgentType {
	switch NormalizeWorkspaceKindOrDefault(string(ws)) {
	case WorkspacePiWeb, WorkspacePiRoam:
		return AgentPi
	default:
		return AgentDSH
	}
}

// IsPiWorkspace reports whether ws runs on the Pi Agent engine.
func IsPiWorkspace(ws WorkspaceKind) bool {
	return AgentForWorkspace(ws) == AgentPi
}

package gateway

import (
	_ "embed"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/store"
)

//go:embed assets/waking.html
var wakingPageTemplate string

//go:embed assets/waking_guest.html
var wakingGuestPageTemplate string

func serveWakingPage(w http.ResponseWriter, tenantID string) {
	serveWakingPageForWorkspace(w, tenantID, store.WorkspaceDSH, "/u/"+tenantID+"/")
}

func serveWakingPageForWorkspace(w http.ResponseWriter, tenantID string, ws store.WorkspaceKind, targetURL string) {
	ws = store.NormalizeWorkspaceKindOrDefault(string(ws))
	agent := store.AgentForWorkspace(ws)
	if !isSafeRelativeRedirect(targetURL) {
		switch ws {
		case store.WorkspaceDSH:
			targetURL = "/u/" + tenantID + "/"
		case store.WorkspaceSuperAgent:
			targetURL = "/s/" + tenantID + "/"
		case store.WorkspacePiRoam:
			targetURL = "/w/pi-roam"
		default:
			targetURL = "/"
		}
	}

	title := "DeepSeek Harness"
	volumeHint := "/workspace & /home/harness/.dsh"
	serviceLabel := "DSH"
	switch ws {
	case store.WorkspacePiWeb:
		title = "Pi Agent (Pi Web)"
		volumeHint = "/workspace & /home/harness/.pi"
		serviceLabel = "Pi Agent"
	case store.WorkspacePiRoam:
		title = "Pi Agent (Pi Roam)"
		volumeHint = "/workspace & /home/harness/.pi"
		serviceLabel = "Pi Agent"
	case store.WorkspaceSuperAgent:
		title = "DeepSeek Super-agent"
		volumeHint = "/workspace & /home/harness/.dsh/superagent-state"
		serviceLabel = "SuperAgent"
	}

	tenantJSON, _ := json.Marshal(tenantID)
	agentJSON, _ := json.Marshal(string(agent))
	targetJSON, _ := json.Marshal(targetURL)

	r := strings.NewReplacer(
		"{{TENANT_ID}}", html.EscapeString(tenantID),
		"{{AGENT_TYPE}}", html.EscapeString(string(agent)),
		"{{WORKSPACE_TITLE}}", html.EscapeString(title),
		"{{VOLUME_HINT}}", html.EscapeString(volumeHint),
		"{{SERVICE_LABEL}}", html.EscapeString(serviceLabel),
		"{{TARGET_URL}}", html.EscapeString(targetURL),
		"{{TENANT_ID_JSON}}", string(tenantJSON),
		"{{AGENT_TYPE_JSON}}", string(agentJSON),
		"{{TARGET_URL_JSON}}", string(targetJSON),
	)
	rendered := r.Replace(wakingPageTemplate)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, rendered)
}

func serveGuestWakingPage(w http.ResponseWriter, tenantID, targetURL string) {
	if !isSafeRelativeRedirect(targetURL) {
		targetURL = "/r/" + tenantID + "/"
	}
	serveTargetStatusWakingPage(w, tenantID, "/r/"+tenantID+"/_status", targetURL)
}

func serveSuperAgentCollabWakingPage(w http.ResponseWriter, tenantID, targetURL string) {
	if !isSafeRelativeRedirect(targetURL) {
		targetURL = "/s/" + tenantID + "/"
	}
	serveTargetStatusWakingPage(w, tenantID, "/s/"+tenantID+"/_status", targetURL)
}

func serveTargetStatusWakingPage(w http.ResponseWriter, tenantID, statusURL, targetURL string) {
	tenantJSON, _ := json.Marshal(tenantID)
	statusURLJSON, _ := json.Marshal(statusURL)
	targetURLJSON, _ := json.Marshal(targetURL)
	r := strings.NewReplacer(
		"{{TENANT_ID}}", html.EscapeString(tenantID),
		"{{TENANT_ID_JSON}}", string(tenantJSON),
		"{{STATUS_URL_JSON}}", string(statusURLJSON),
		"{{TARGET_URL_JSON}}", string(targetURLJSON),
	)
	rendered := r.Replace(wakingGuestPageTemplate)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, rendered)
}

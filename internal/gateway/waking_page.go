package gateway

import (
	_ "embed"
	"html"
	"io"
	"net/http"
	"strings"
)

//go:embed assets/waking.html
var wakingPageTemplate string

func serveWakingPage(w http.ResponseWriter, tenantID string) {
	safeTenant := html.EscapeString(tenantID)
	rendered := strings.ReplaceAll(wakingPageTemplate, "{{TENANT_ID}}", safeTenant)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, rendered)
}

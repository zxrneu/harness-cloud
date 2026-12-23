package portal

import (
	"embed"
	"html"
	"net/http"
	"strings"
)

//go:embed assets/account.html
var accountAssets embed.FS

func serveAccountPage(w http.ResponseWriter, username string) {
	raw, err := accountAssets.ReadFile("assets/account.html")
	if err != nil {
		http.Error(w, "account ui unavailable", http.StatusInternalServerError)
		return
	}
	rendered := strings.ReplaceAll(string(raw), "{{USERNAME}}", html.EscapeString(username))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(rendered))
}

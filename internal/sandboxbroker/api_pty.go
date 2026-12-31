package sandboxbroker

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"syscall"

	"github.com/zxrneu/harness-cloud/internal/httputil"
)

type ptyClientMessage struct {
	Type       string `json:"type"`
	Data       string `json:"data,omitempty"`
	DataBase64 string `json:"dataBase64,omitempty"`
	Cols       int    `json:"cols,omitempty"`
	Rows       int    `json:"rows,omitempty"`
	Signal     string `json:"signal,omitempty"`
}

type ptyReadyFrame struct {
	Type       string `json:"type"`
	TerminalID string `json:"terminalId"`
	PID        int    `json:"pid"`
}

type ptyStdoutFrame struct {
	Type       string `json:"type"`
	Data       string `json:"data"`
	DataBase64 string `json:"dataBase64"`
}

type ptyActivityFrame struct {
	Type           string `json:"type"`
	TerminalID     string `json:"terminalId"`
	State          string `json:"state"`
	ForegroundPGID int    `json:"foregroundPgid"`
}

type ptySignaledFrame struct {
	Type   string `json:"type"`
	Signal string `json:"signal"`
	PGID   int    `json:"pgid"`
}

type ptyExitFrame struct {
	Type     string `json:"type"`
	ExitCode int    `json:"exitCode"`
	Signal   string `json:"signal,omitempty"`
}

type ptyErrorFrame struct {
	Type  string `json:"type"`
	Error string `json:"error"`
}

func clampPTYDim(raw string, def uint16) uint16 {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return def
	}
	if n > 500 {
		n = 500
	}
	return uint16(n)
}

func parseSignalName(raw string) (syscall.Signal, string, bool) {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "SIGINT", "INT":
		return syscall.SIGINT, "SIGINT", true
	case "SIGTERM", "TERM":
		return syscall.SIGTERM, "SIGTERM", true
	case "SIGKILL", "KILL":
		return syscall.SIGKILL, "SIGKILL", true
	case "SIGTSTP", "TSTP":
		return syscall.SIGTSTP, "SIGTSTP", true
	case "SIGHUP", "HUP":
		return syscall.SIGHUP, "SIGHUP", true
	default:
		return 0, "", false
	}
}

func (b *Broker) handlePTYActivity(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodGet {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	tenantID, ok := authorizeTenantParam(w, authedTenantID, r.URL.Query().Get("tenantId"))
	if !ok {
		return
	}
	snap, err := b.InspectPTYActivity(r.Context(), tenantID)
	if err != nil {
		writeBrokerError(w, err)
		return
	}
	if snap.Terminals == nil {
		snap.Terminals = make([]TerminalActivityItem, 0)
	}
	httputil.WriteJSON(w, http.StatusOK, snap)
}

var (
	// ErrInvalidPTYShell indicates the requested PTY shell is not on the interactive shell allowlist.
	ErrInvalidPTYShell = errors.New("sandboxbroker: unsupported pty shell")
	// ErrInvalidPTYTerm indicates the requested PTY TERM value contains disallowed characters.
	ErrInvalidPTYTerm = errors.New("sandboxbroker: invalid pty term value")
)

var allowedPTYShells = map[string]string{
	"/bin/bash":     "/bin/bash",
	"/usr/bin/bash": "/usr/bin/bash",
	"bash":          "/bin/bash",
	"/bin/sh":       "/bin/sh",
	"/usr/bin/sh":   "/usr/bin/sh",
	"sh":            "/bin/sh",
	"/bin/zsh":      "/bin/zsh",
	"/usr/bin/zsh":  "/usr/bin/zsh",
	"zsh":           "/bin/zsh",
	"/bin/dash":     "/bin/dash",
	"/usr/bin/dash": "/usr/bin/dash",
	"dash":          "/bin/dash",
	"/bin/ash":      "/bin/ash",
	"/usr/bin/ash":  "/usr/bin/ash",
	"ash":           "/bin/ash",
}

func validateAllowedPTYShell(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	canonical, ok := allowedPTYShells[trimmed]
	if !ok {
		return "", ErrInvalidPTYShell
	}
	return canonical, nil
}

func validatePTYTerm(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 64 {
		return "", ErrInvalidPTYTerm
	}
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '+' {
			continue
		}
		return "", ErrInvalidPTYTerm
	}
	return trimmed, nil
}

func (b *Broker) handlePTYWebSocket(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	if r.Method != http.MethodGet {
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}
	q := r.URL.Query()
	if _, ok := authorizeTenantParam(w, authedTenantID, q.Get("tenantId")); !ok {
		return
	}
	leaseID := strings.TrimSpace(q.Get("leaseId"))
	cols := clampPTYDim(q.Get("cols"), 80)
	rows := clampPTYDim(q.Get("rows"), 24)
	cwd := strings.TrimSpace(q.Get("cwd"))
	shellBin, shellErr := validateAllowedPTYShell(q.Get("shell"))
	if shellErr != nil {
		writeBrokerError(w, shellErr)
		return
	}
	termType, termErr := validatePTYTerm(q.Get("term"))
	if termErr != nil {
		writeBrokerError(w, termErr)
		return
	}

	// Open PTY BEFORE hijacking the HTTP connection so any authz/lease/backend errors return clean JSON HTTP responses!
	ptyHandle, err := b.OpenPTY(r.Context(), authedTenantID, leaseID, PTYOpenSpec{
		Shell: shellBin,
		Term:  termType,
		Cols:  cols,
		Rows:  rows,
		Cwd:   cwd,
	})
	if err != nil {
		writeBrokerError(w, err)
		return
	}

	ws, err := UpgradeWebSocket(w, r)
	if err != nil {
		_ = ptyHandle.Close()
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, err.Error())
		return
	}
	stdoutDone := make(chan struct{})
	stdoutStarted := false
	defer func() {
		_ = ws.Close()
		_ = ptyHandle.Close()
		if stdoutStarted {
			<-stdoutDone
		}
	}()

	// Close WS promptly if server shuts down.
	doneSession := make(chan struct{})
	defer close(doneSession)
	go func() {
		select {
		case <-b.shutdownCtx.Done():
			_ = ws.Close()
		case <-doneSession:
		}
	}()

	if err := ws.WriteJSON(ptyReadyFrame{
		Type:       "ready",
		TerminalID: ptyHandle.ID(),
		PID:        ptyHandle.PID(),
	}); err != nil {
		return
	}

	// Goroutine 1: PTY master stdout -> WebSocket JSON frames.
	stdoutStarted = true
	go func() {
		defer close(stdoutDone)
		buf := make([]byte, 8192)
		for {
			n, rErr := ptyHandle.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				if wErr := ws.WriteJSON(ptyStdoutFrame{
					Type:       "stdout",
					Data:       string(chunk),
					DataBase64: base64.StdEncoding.EncodeToString(chunk),
				}); wErr != nil {
					return
				}
			}
			if rErr != nil {
				return
			}
		}
	}()

	// Goroutine 2: Watch PTY shell exit -> emit {"type": "exit", "exitCode": ...} and close WS cleanly.
	go func() {
		select {
		case st, ok := <-ptyHandle.Done():
			if ok {
				<-stdoutDone
				_ = ws.WriteJSON(ptyExitFrame{
					Type:     "exit",
					ExitCode: st.ExitCode,
					Signal:   st.Signal,
				})
				_ = ws.WriteClose(1000, "process exited")
			}
		case <-doneSession:
		}
	}()

	// Main loop: WebSocket client frames -> PTY stdin / resize / signal / inspect / terminate.
	for {
		op, payload, rErr := ws.ReadMessage()
		if rErr != nil {
			if !errors.Is(rErr, io.EOF) {
				_ = ws.Close()
			}
			return
		}

		if op == wsOpcodeBinary {
			if len(payload) > 0 {
				_, _ = ptyHandle.Write(payload)
			}
			continue
		}

		var msg ptyClientMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			_ = ws.WriteJSON(ptyErrorFrame{Type: "error", Error: "invalid json frame"})
			continue
		}

		switch strings.ToLower(strings.TrimSpace(msg.Type)) {
		case "stdin", "input":
			var rawIn []byte
			if msg.DataBase64 != "" {
				decoded, dErr := base64.StdEncoding.DecodeString(msg.DataBase64)
				if dErr != nil {
					_ = ws.WriteJSON(ptyErrorFrame{Type: "error", Error: "invalid dataBase64"})
					continue
				}
				rawIn = decoded
			} else {
				rawIn = []byte(msg.Data)
			}
			if len(rawIn) > 0 {
				_, _ = ptyHandle.Write(rawIn)
			}

		case "resize":
			c := msg.Cols
			rw := msg.Rows
			if c < 1 {
				c = 80
			} else if c > 500 {
				c = 500
			}
			if rw < 1 {
				rw = 24
			} else if rw > 500 {
				rw = 500
			}
			_ = ptyHandle.Resize(uint16(c), uint16(rw))

		case "signal":
			sig, sigName, ok := parseSignalName(msg.Signal)
			if !ok {
				_ = ws.WriteJSON(ptyErrorFrame{Type: "error", Error: "unsupported signal"})
				continue
			}
			pgid, sErr := ptyHandle.SignalForeground(sig)
			if sErr != nil {
				_ = ws.WriteJSON(ptyErrorFrame{Type: "error", Error: sErr.Error()})
				continue
			}
			_ = ws.WriteJSON(ptySignaledFrame{
				Type:   "signaled",
				Signal: sigName,
				PGID:   pgid,
			})

		case "inspect":
			item := ptyHandle.Inspect()
			_ = ws.WriteJSON(ptyActivityFrame{
				Type:           "activity",
				TerminalID:     item.ID,
				State:          item.State,
				ForegroundPGID: item.ForegroundPGID,
			})

		case "terminate", "close":
			_ = ptyHandle.Close()
			return
		}
	}
}

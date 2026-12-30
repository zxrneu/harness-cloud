package sandboxbroker

import (
	"bytes"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const defaultVirtualCwd = "/workspace/default"

var validEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// shellContext tracks persistent per-(tenantId, sessionId) virtual working directory, environment variables,
// and umask across remote Exec invocations without ever calling os.Chdir in the control plane.
type shellContext struct {
	mu         sync.Mutex
	virtualCwd string
	umask      string
	env        map[string]string
}

func newShellContext() *shellContext {
	return &shellContext{
		virtualCwd: defaultVirtualCwd,
		umask:      "0022",
		env:        make(map[string]string),
	}
}

func (s *shellContext) Reset() {
	s.mu.Lock()
	s.virtualCwd = defaultVirtualCwd
	s.umask = "0022"
	s.env = make(map[string]string)
	s.mu.Unlock()
}

func (s *shellContext) Snapshot(overrideCwd string, overrideEnv map[string]string) (cwd string, umask string, mergedEnv map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cwd = s.virtualCwd
	if trimmed := strings.TrimSpace(overrideCwd); trimmed != "" {
		if strings.HasPrefix(trimmed, "/") {
			cwd = path.Clean(trimmed)
		} else {
			cwd = path.Clean(cwd + "/" + trimmed)
		}
	}
	if cwd == "" || !strings.HasPrefix(cwd, "/") {
		cwd = defaultVirtualCwd
	}
	umask = s.umask
	if umask == "" {
		umask = "0022"
	}

	mergedEnv = make(map[string]string, len(s.env)+len(overrideEnv))
	for k, v := range s.env {
		mergedEnv[k] = v
	}
	for k, v := range overrideEnv {
		if validEnvNamePattern.MatchString(k) {
			mergedEnv[k] = v
		}
	}
	return cwd, umask, mergedEnv
}

func (s *shellContext) ApplyCaptured(capturedCwd, capturedUmask string, capturedEnv map[string]string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if trimmed := strings.TrimSpace(capturedCwd); strings.HasPrefix(trimmed, "/") {
		s.virtualCwd = path.Clean(trimmed)
	}
	if trimmedUmask := strings.TrimSpace(capturedUmask); len(trimmedUmask) >= 3 && len(trimmedUmask) <= 4 {
		validOctal := true
		for _, r := range trimmedUmask {
			if r < '0' || r > '7' {
				validOctal = false
				break
			}
		}
		if validOctal {
			s.umask = trimmedUmask
		}
	}
	if len(capturedEnv) > 0 {
		next := make(map[string]string, len(capturedEnv))
		for k, v := range capturedEnv {
			if isPersistableSessionEnvKey(k) {
				next[k] = v
			}
		}
		s.env = next
	}
	return s.virtualCwd
}

func (s *shellContext) CurrentCwd() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.virtualCwd == "" {
		return defaultVirtualCwd
	}
	return s.virtualCwd
}

func isPersistableSessionEnvKey(k string) bool {
	if !validEnvNamePattern.MatchString(k) {
		return false
	}
	switch k {
	case "_", "PWD", "OLDPWD", "SHLVL", "RANDOM", "SECONDS", "LINENO",
		"BASH_EXECUTION_STRING", "BASH_COMMAND", "EUID", "UID", "PPID",
		"DSH_EGRESS_TOKEN", "DSH_LEASE_ID", "DSH_SANDBOX_ID", "DSH_EXEC_ID", "DSH_EPILOGUE_FILE",
		"HOME", "TMPDIR", "HOSTNAME":
		return false
	}
	if strings.HasPrefix(k, "BASH_") || strings.HasPrefix(k, "DSH_CLOUD_") || strings.HasPrefix(k, "HARNESS_CLOUD_") {
		return false
	}
	return true
}

// IsShellCommand reports whether cmd + args represents a POSIX/Bash shell command string (e.g. bash -lc "...").
func IsShellCommand(cmd string, args []string) (shellBin string, loginFlag bool, script string, ok bool) {
	base := path.Base(strings.TrimSpace(cmd))
	if base != "sh" && base != "bash" && base != "dash" {
		return "", false, "", false
	}
	// Match patterns like ["-c", "..."], ["-lc", "..."], ["-l", "-c", "..."], ["--noprofile", "--norc", "-c", "..."].
	login := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-l" || a == "--login" {
			login = true
			continue
		}
		if a == "--noprofile" || a == "--norc" {
			continue
		}
		if a == "-c" && i+2 == len(args) {
			return cmd, login, args[i+1], true
		}
		if (a == "-lc" || a == "-cl") && i+2 == len(args) {
			return cmd, true, args[i+1], true
		}
		return "", false, "", false
	}
	return "", false, "", false
}

// BuildCapturedShellScript wraps a shell script with umask initialization and an EXIT trap writing NUL-delimited
// cwd, umask, and environment snapshot into epiloguePath so `cd`, `export`, and `umask` persist across session Exec calls.
func BuildCapturedShellScript(umask, userScript, epiloguePath string) string {
	var b strings.Builder
	if umask != "" {
		b.WriteString("umask ")
		b.WriteString(umask)
		b.WriteByte('\n')
	}
	b.WriteString("__dsh_ep_file=")
	b.WriteString(shellSingleQuote(epiloguePath))
	b.WriteByte('\n')
	b.WriteString(`__dsh_ep_capture() {
  __dsh_rc=$?
  {
    printf 'CWD=%s\0' "$(pwd -P 2>/dev/null || pwd)"
    printf 'UMASK=%s\0' "$(umask 2>/dev/null || echo 0022)"
    env -0 2>/dev/null || true
  } > "$__dsh_ep_file" 2>/dev/null || true
  exit $__dsh_rc
}
trap __dsh_ep_capture EXIT
`)
	b.WriteString(userScript)
	b.WriteByte('\n')
	return b.String()
}

// ParseShellEpilogue parses the NUL-delimited epilogue emitted by BuildCapturedShellScript.
func ParseShellEpilogue(raw []byte) (cwd string, umask string, envMap map[string]string) {
	if len(raw) == 0 {
		return "", "", nil
	}
	envMap = make(map[string]string)
	tokens := bytes.Split(raw, []byte{0})
	for idx, tok := range tokens {
		if len(tok) == 0 {
			continue
		}
		s := string(tok)
		eq := strings.IndexByte(s, '=')
		if eq <= 0 {
			continue
		}
		k := s[:eq]
		v := s[eq+1:]
		if idx == 0 && k == "CWD" {
			cwd = v
			continue
		}
		if idx == 1 && k == "UMASK" {
			umask = v
			continue
		}
		if isPersistableSessionEnvKey(k) {
			envMap[k] = v
		}
	}
	return cwd, umask, envMap
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func sortedEnvSlice(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+m[k])
	}
	return out
}

// cappedOutputCollector enforces a combined byte cap across stdout and stderr streams without closing pipes
// (preventing SIGPIPE on verbose child processes while bounding memory and reporting truncated=true).
type cappedOutputCollector struct {
	mu        sync.Mutex
	maxBytes  int
	totalUsed int
	truncated bool
}

func newCappedOutputCollector(maxBytes int) *cappedOutputCollector {
	if maxBytes <= 0 {
		maxBytes = 1 << 20 // 1 MiB default
	}
	if maxBytes > 16<<20 {
		maxBytes = 16 << 20 // 16 MiB hard ceiling
	}
	return &cappedOutputCollector{maxBytes: maxBytes}
}

func (c *cappedOutputCollector) Writer() *cappedStreamWriter {
	return &cappedStreamWriter{parent: c}
}

func (c *cappedOutputCollector) Truncated() bool {
	c.mu.Lock()
	t := c.truncated
	c.mu.Unlock()
	return t
}

type cappedStreamWriter struct {
	parent *cappedOutputCollector
	mu     sync.Mutex
	buf    bytes.Buffer
}

func (w *cappedStreamWriter) Write(p []byte) (int, error) {
	origLen := len(p)
	if origLen == 0 {
		return 0, nil
	}
	w.parent.mu.Lock()
	rem := w.parent.maxBytes - w.parent.totalUsed
	var keep []byte
	if rem > 0 {
		if origLen <= rem {
			keep = p
			w.parent.totalUsed += origLen
		} else {
			keep = p[:rem]
			w.parent.totalUsed += rem
			w.parent.truncated = true
		}
	} else {
		w.parent.truncated = true
	}
	w.parent.mu.Unlock()

	if len(keep) > 0 {
		w.mu.Lock()
		_, _ = w.buf.Write(keep)
		w.mu.Unlock()
	}
	// Always report origLen consumed so io.Copy continues draining without SIGPIPE.
	return origLen, nil
}

func (w *cappedStreamWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

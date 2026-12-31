//go:build linux

package sandboxbroker

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

type linuxWinsize struct {
	Row    uint16
	Col    uint16
	Xpixel uint16
	Ypixel uint16
}

func openLinuxPTYPair(cols, rows uint16) (master *os.File, slave *os.File, err error) {
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	master, err = os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("pty: open /dev/ptmx: %w", err)
	}

	var unlock int32 = 0
	if _, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		master.Fd(),
		uintptr(syscall.TIOCSPTLCK),
		uintptr(unsafe.Pointer(&unlock)),
	); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("pty: TIOCSPTLCK: %w", errno)
	}

	var ptyNum uint32
	if _, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		master.Fd(),
		uintptr(syscall.TIOCGPTN),
		uintptr(unsafe.Pointer(&ptyNum)),
	); errno != 0 {
		_ = master.Close()
		return nil, nil, fmt.Errorf("pty: TIOCGPTN: %w", errno)
	}

	ws := linuxWinsize{Row: rows, Col: cols}
	_, _, _ = syscall.Syscall(
		syscall.SYS_IOCTL,
		master.Fd(),
		uintptr(syscall.TIOCSWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	)

	slavePath := fmt.Sprintf("/dev/pts/%d", ptyNum)
	slave, err = os.OpenFile(slavePath, os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, fmt.Errorf("pty: open %s: %w", slavePath, err)
	}
	return master, slave, nil
}

type localLinuxPTYHandle struct {
	id         string
	master     *os.File
	cmd        *exec.Cmd
	shellPID   int
	onCloseFn  func()
	doneCh     chan PTYExitStatus
	closeOnce  sync.Once
	closedMu   sync.RWMutex
	closedFlag bool
}

func startLocalLinuxPTY(id string, cmd *exec.Cmd, cols, rows uint16, onClose func()) (*localLinuxPTYHandle, error) {
	master, slave, err := openLinuxPTYPair(cols, rows)
	if err != nil {
		return nil, err
	}
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setsid:  true,
		Setctty: true,
		Ctty:    0,
	}

	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		return nil, fmt.Errorf("pty: start shell: %w", err)
	}
	_ = slave.Close()

	h := &localLinuxPTYHandle{
		id:        id,
		master:    master,
		cmd:       cmd,
		shellPID:  cmd.Process.Pid,
		onCloseFn: onClose,
		doneCh:    make(chan PTYExitStatus, 1),
	}

	go func() {
		waitErr := cmd.Wait()
		status := PTYExitStatus{ExitCode: 0}
		if waitErr != nil {
			var exitErr *exec.ExitError
			if errors.As(waitErr, &exitErr) {
				if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok {
					if ws.Signaled() {
						status.Signal = ws.Signal().String()
						status.ExitCode = 128 + int(ws.Signal())
					} else {
						status.ExitCode = ws.ExitStatus()
					}
				} else {
					status.ExitCode = exitErr.ExitCode()
				}
			} else {
				status.ExitCode = 1
			}
		}
		h.doneCh <- status
		close(h.doneCh)
		_ = h.Close()
	}()

	return h, nil
}

func (h *localLinuxPTYHandle) ID() string                 { return h.id }
func (h *localLinuxPTYHandle) PID() int                   { return h.shellPID }
func (h *localLinuxPTYHandle) Done() <-chan PTYExitStatus { return h.doneCh }

func (h *localLinuxPTYHandle) Read(p []byte) (int, error) {
	n, err := h.master.Read(p)
	if err != nil && errors.Is(err, syscall.EIO) {
		return n, os.ErrClosed
	}
	return n, err
}

func (h *localLinuxPTYHandle) Write(p []byte) (int, error) {
	return h.master.Write(p)
}

func (h *localLinuxPTYHandle) Resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	h.closedMu.RLock()
	defer h.closedMu.RUnlock()
	if h.closedFlag {
		return os.ErrClosed
	}
	ws := linuxWinsize{Row: rows, Col: cols}
	if _, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		h.master.Fd(),
		uintptr(syscall.TIOCSWINSZ),
		uintptr(unsafe.Pointer(&ws)),
	); errno != 0 {
		return errno
	}
	return nil
}

func (h *localLinuxPTYHandle) queryForegroundPGID() int {
	h.closedMu.RLock()
	defer h.closedMu.RUnlock()
	if h.closedFlag {
		return 0
	}
	var fgPgid int32
	if _, _, errno := syscall.Syscall(
		syscall.SYS_IOCTL,
		h.master.Fd(),
		uintptr(syscall.TIOCGPGRP),
		uintptr(unsafe.Pointer(&fgPgid)),
	); errno != 0 {
		return 0
	}
	return int(fgPgid)
}

func readProcCommLinux(pid int) string {
	if pid <= 1 {
		return ""
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// resolveActualShellPID resolves the inner interactive shell host PID when launched via `nsenter -p`
// (which forks the shell into the target PID namespace as the single child of nsenter).
func (h *localLinuxPTYHandle) resolveActualShellPID() int {
	if h.shellPID <= 1 {
		return h.shellPID
	}
	if readProcCommLinux(h.shellPID) == "nsenter" {
		kids := listNonZombieChildPIDsLinux(h.shellPID)
		if len(kids) == 1 {
			return kids[0]
		}
	}
	return h.shellPID
}

// SignalForeground sends sig to the PTY's active foreground process group (or the shell PGID if at prompt).
func (h *localLinuxPTYHandle) SignalForeground(sig syscall.Signal) (int, error) {
	actualShellPID := h.resolveActualShellPID()
	fg := h.queryForegroundPGID()
	if fg <= 1 {
		fg = actualShellPID
	}
	if fg <= 1 {
		return 0, errors.New("pty: invalid foreground pgid")
	}
	err := syscall.Kill(-fg, sig)
	if errors.Is(err, syscall.ESRCH) {
		return fg, nil
	}
	return fg, err
}

// Inspect classifies whether the PTY is sitting at an idle shell prompt ("idle") or executing any foreground
// or background child process ("busy") via kernel TIOCGPGRP + /proc/<pid>/task/*/children inspection.
func (h *localLinuxPTYHandle) Inspect() TerminalActivityItem {
	actualShellPID := h.resolveActualShellPID()
	fg := h.queryForegroundPGID()
	reportFG := fg
	if reportFG <= 0 {
		reportFG = actualShellPID
	}
	var liveChildren []int
	if actualShellPID != h.shellPID || readProcCommLinux(h.shellPID) != "nsenter" {
		liveChildren = listNonZombieChildPIDsLinux(actualShellPID)
	}
	busy := (fg > 0 && fg != actualShellPID && fg != h.shellPID) || len(liveChildren) > 0
	state := "idle"
	if busy {
		state = "busy"
	}
	return TerminalActivityItem{
		ID:             h.id,
		State:          state,
		ForegroundPGID: reportFG,
	}
}

func (h *localLinuxPTYHandle) Close() error {
	h.closeOnce.Do(func() {
		fg := h.queryForegroundPGID()
		actualShellPID := h.resolveActualShellPID()

		h.closedMu.Lock()
		h.closedFlag = true
		h.closedMu.Unlock()

		_ = h.master.Close()
		if fg > 1 && fg != actualShellPID && fg != h.shellPID {
			killProcessGroupLinux(fg, 80*time.Millisecond)
		}
		if actualShellPID > 1 && actualShellPID != h.shellPID {
			killProcessGroupLinux(actualShellPID, 100*time.Millisecond)
		}
		if h.shellPID > 1 {
			killProcessGroupLinux(h.shellPID, 100*time.Millisecond)
		}
		if h.onCloseFn != nil {
			h.onCloseFn()
		}
	})
	return nil
}

func listNonZombieChildPIDsLinux(pid int) []int {
	return listNonZombieChildPIDsInProcRoot("/proc", pid)
}

func listNonZombieChildPIDsInProcRoot(procRoot string, pid int) []int {
	if pid <= 1 {
		return nil
	}
	taskDir := filepath.Join(procRoot, strconv.Itoa(pid), "task")
	tasks, err := os.ReadDir(taskDir)
	if err != nil {
		return listNonZombieChildPIDsByProcScan(procRoot, pid)
	}
	var out []int
	seen := make(map[int]struct{})
	childrenReadable := false
	for _, td := range tasks {
		raw, rErr := os.ReadFile(filepath.Join(taskDir, td.Name(), "children"))
		if rErr != nil {
			continue
		}
		childrenReadable = true
		for _, field := range strings.Fields(string(raw)) {
			cpid, pErr := strconv.Atoi(field)
			if pErr != nil || cpid <= 1 {
				continue
			}
			if _, dup := seen[cpid]; dup {
				continue
			}
			seen[cpid] = struct{}{}
			if !isZombieProcessInProcRoot(procRoot, cpid) {
				out = append(out, cpid)
			}
		}
	}
	if !childrenReadable {
		// Some container kernels disable CONFIG_PROC_CHILDREN so /proc/<pid>/task/<tid>/children
		// does not exist; fall back to scanning /proc/<cand>/stat PPID entries instead of degrading silently.
		return listNonZombieChildPIDsByProcScan(procRoot, pid)
	}
	return out
}

func listNonZombieChildPIDsByProcScan(procRoot string, parentPID int) []int {
	entries, err := os.ReadDir(procRoot)
	if err != nil {
		return nil
	}
	var out []int
	for _, de := range entries {
		if !de.IsDir() {
			continue
		}
		cpid, pErr := strconv.Atoi(de.Name())
		if pErr != nil || cpid <= 1 || cpid == parentPID {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(procRoot, de.Name(), "stat"))
		if rErr != nil {
			continue
		}
		state, ppid, ok := parseProcStatStateAndPPID(raw)
		if !ok || ppid != parentPID || state == 'Z' {
			continue
		}
		out = append(out, cpid)
	}
	return out
}

func parseProcStatStateAndPPID(raw []byte) (byte, int, bool) {
	s := string(raw)
	rparen := strings.LastIndexByte(s, ')')
	if rparen < 0 || rparen+2 >= len(s) {
		return 0, 0, false
	}
	fields := strings.Fields(s[rparen+1:])
	if len(fields) < 2 || len(fields[0]) == 0 {
		return 0, 0, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, 0, false
	}
	return fields[0][0], ppid, true
}

func isZombieProcessLinux(pid int) bool {
	return isZombieProcessInProcRoot("/proc", pid)
}

func isZombieProcessInProcRoot(procRoot string, pid int) bool {
	raw, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "stat"))
	if err != nil {
		return true
	}
	state, _, ok := parseProcStatStateAndPPID(raw)
	if !ok {
		return false
	}
	return state == 'Z'
}

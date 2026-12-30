//go:build linux

package sandboxbroker

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type sandboxProcMatcher struct {
	sandboxID   string
	pidNS       string
	mntNS       string
	ownedPGIDs  map[int]struct{}
	excludePIDs map[int]struct{}
}

// killProcessGroupLinux sends SIGTERM to -pgid, waits up to grace for all members of the process group
// to exit, and escalates to SIGKILL on -pgid so grandchild trees cannot survive cancellation or timeout.
func killProcessGroupLinux(pgid int, grace time.Duration) {
	if pgid <= 1 {
		return
	}
	if grace <= 0 {
		grace = 200 * time.Millisecond
	}
	if grace > 10*time.Second {
		grace = 10 * time.Second
	}
	err := syscall.Kill(-pgid, syscall.SIGTERM)
	if errors.Is(err, syscall.ESRCH) {
		return
	}

	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if probeErr := syscall.Kill(-pgid, 0); errors.Is(probeErr, syscall.ESRCH) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = syscall.Kill(-pgid, syscall.SIGKILL)
}

func readProcessGroupIDLinux(pid int) int {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	s := string(raw)
	rparen := strings.LastIndexByte(s, ')')
	if rparen < 0 || rparen+2 >= len(s) {
		return 0
	}
	fields := strings.Fields(s[rparen+1:])
	// fields[0]=state, fields[1]=ppid, fields[2]=pgrp
	if len(fields) < 3 {
		return 0
	}
	pgrp, _ := strconv.Atoi(fields[2])
	return pgrp
}

// readNamespacePIDAndPGIDLinux extracts the innermost PID-namespace PID and PGID from /proc/<hostPID>/status.
func readNamespacePIDAndPGIDLinux(hostPID int) (nsPID int, nsPGID int) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", hostPID))
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, "NSpid:") {
			fields := strings.Fields(line)
			if len(fields) >= 3 {
				nsPID, _ = strconv.Atoi(fields[len(fields)-1])
			}
		} else if strings.HasPrefix(line, "NSpgid:") {
			fields := strings.Fields(line)
			if len(fields) >= 3 {
				nsPGID, _ = strconv.Atoi(fields[len(fields)-1])
			}
		}
	}
	return nsPID, nsPGID
}

func readProcEnvValueLinux(hostPID int, key string) (string, bool) {
	envRaw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", hostPID))
	if err != nil || len(envRaw) == 0 {
		return "", false
	}
	prefix := []byte(key + "=")
	for _, kv := range bytes.Split(envRaw, []byte{0}) {
		if bytes.HasPrefix(kv, prefix) {
			return string(kv[len(prefix):]), true
		}
	}
	return "", false
}

// findSandboxOwnedPIDsLinux enumerates host /proc PIDs strictly belonging to a sandbox (matching PID/Mount
// namespace symlinks, membership in ownedPGIDs, or DSH_SANDBOX_ID=<sandboxID> in fallback mode), preventing
// cross-tenant PID or port leakage even after pivot_root sets /proc/<pid>/root to "/".
func findSandboxOwnedPIDsLinux(m sandboxProcMatcher) []int {
	procEntries, err := os.ReadDir("/proc")
	if err != nil {
		return nil
	}
	var envNeedle []byte
	if m.sandboxID != "" {
		envNeedle = []byte("DSH_SANDBOX_ID=" + m.sandboxID)
	}

	var matched []int
	for _, de := range procEntries {
		if !de.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(de.Name())
		if err != nil || pid <= 1 {
			continue
		}
		if _, excluded := m.excludePIDs[pid]; excluded {
			continue
		}

		belongs := false
		if m.pidNS != "" {
			if ns, rErr := os.Readlink(fmt.Sprintf("/proc/%d/ns/pid", pid)); rErr == nil && ns == m.pidNS {
				belongs = true
			}
		}
		if !belongs && m.mntNS != "" {
			if ns, rErr := os.Readlink(fmt.Sprintf("/proc/%d/ns/mnt", pid)); rErr == nil && ns == m.mntNS {
				belongs = true
			}
		}
		if !belongs && len(m.ownedPGIDs) > 0 {
			if pgrp := readProcessGroupIDLinux(pid); pgrp > 1 {
				if _, ok := m.ownedPGIDs[pgrp]; ok {
					belongs = true
				}
			}
		}
		if !belongs && m.pidNS == "" && len(envNeedle) > 0 {
			if envRaw, eErr := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid)); eErr == nil {
				for _, kv := range bytes.Split(envRaw, []byte{0}) {
					if bytes.Equal(kv, envNeedle) {
						belongs = true
						break
					}
				}
			}
		}
		if belongs {
			matched = append(matched, pid)
		}
	}
	return matched
}

// killSandboxExecProcessesLinux terminates both primaryPGID (-pgid) and any double-forking / setsid()
// daemon descendants inside the sandbox carrying DSH_EXEC_ID=<execID>, escalating SIGTERM -> grace -> SIGKILL.
func killSandboxExecProcessesLinux(m sandboxProcMatcher, primaryPGID int, execID string, grace time.Duration) {
	if grace <= 0 {
		grace = 200 * time.Millisecond
	}
	if grace > 10*time.Second {
		grace = 10 * time.Second
	}

	collectTargets := func() (pgids []int, pids []int) {
		pgidSet := make(map[int]struct{})
		pidSet := make(map[int]struct{})

		if primaryPGID > 1 {
			if _, excluded := m.excludePIDs[primaryPGID]; !excluded {
				if !errors.Is(syscall.Kill(-primaryPGID, 0), syscall.ESRCH) {
					pgidSet[primaryPGID] = struct{}{}
				}
				if !errors.Is(syscall.Kill(primaryPGID, 0), syscall.ESRCH) && !isZombieProcessLinux(primaryPGID) {
					pidSet[primaryPGID] = struct{}{}
				}
			}
		}

		for _, pid := range findSandboxOwnedPIDsLinux(m) {
			if isZombieProcessLinux(pid) {
				continue
			}
			pgrp := readProcessGroupIDLinux(pid)
			match := primaryPGID > 1 && (pid == primaryPGID || pgrp == primaryPGID)
			if !match && execID != "" {
				if val, ok := readProcEnvValueLinux(pid, "DSH_EXEC_ID"); ok && val == execID {
					match = true
				}
			}
			if match {
				pidSet[pid] = struct{}{}
				if pgrp > 1 {
					if _, excluded := m.excludePIDs[pgrp]; !excluded {
						pgidSet[pgrp] = struct{}{}
					}
				}
			}
		}

		for pg := range pgidSet {
			pgids = append(pgids, pg)
		}
		for pid := range pidSet {
			pids = append(pids, pid)
		}
		return pgids, pids
	}

	pgids, pids := collectTargets()
	if len(pgids) == 0 && len(pids) == 0 {
		return
	}

	seenPGIDs := make(map[int]struct{}, len(pgids))
	seenPIDs := make(map[int]struct{}, len(pids))
	for _, pg := range pgids {
		seenPGIDs[pg] = struct{}{}
		_ = syscall.Kill(-pg, syscall.SIGTERM)
	}
	for _, pid := range pids {
		seenPIDs[pid] = struct{}{}
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}

	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		curPGIDs, curPIDs := collectTargets()
		if len(curPGIDs) == 0 && len(curPIDs) == 0 {
			return
		}
		for _, pg := range curPGIDs {
			if _, ok := seenPGIDs[pg]; !ok {
				seenPGIDs[pg] = struct{}{}
				_ = syscall.Kill(-pg, syscall.SIGTERM)
			}
		}
		for _, pid := range curPIDs {
			if _, ok := seenPIDs[pid]; !ok {
				seenPIDs[pid] = struct{}{}
				_ = syscall.Kill(pid, syscall.SIGTERM)
			}
		}
		time.Sleep(15 * time.Millisecond)
	}

	finalPGIDs, finalPIDs := collectTargets()
	for pg := range seenPGIDs {
		_ = syscall.Kill(-pg, syscall.SIGKILL)
	}
	for _, pg := range finalPGIDs {
		_ = syscall.Kill(-pg, syscall.SIGKILL)
	}
	for pid := range seenPIDs {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	for _, pid := range finalPIDs {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

type procSocketOwner struct {
	process string
	command string
}

// discoverSandboxPortsLinux inspects /proc/net/tcp{,6} listening sockets and returns only allowed app ports
// whose socket inode is owned by a process belonging to the sandbox.
func discoverSandboxPortsLinux(m sandboxProcMatcher, extraBlocked map[int]struct{}) []DiscoveredPort {
	pids := findSandboxOwnedPIDsLinux(m)
	if len(pids) == 0 {
		return make([]DiscoveredPort, 0)
	}

	inodeOwners := make(map[string]procSocketOwner)
	for _, pid := range pids {
		fdDir := fmt.Sprintf("/proc/%d/fd", pid)
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		var owner procSocketOwner
		ownerLoaded := false
		maxFD := len(fds)
		if maxFD > 128 {
			maxFD = 128
		}
		for i := 0; i < maxFD; i++ {
			link, lErr := os.Readlink(filepath.Join(fdDir, fds[i].Name()))
			if lErr != nil || !strings.HasPrefix(link, "socket:[") || !strings.HasSuffix(link, "]") {
				continue
			}
			inode := link[len("socket:[") : len(link)-1]
			if _, exists := inodeOwners[inode]; exists {
				continue
			}
			if !ownerLoaded {
				owner = readProcOwnerInfoLinux(pid)
				ownerLoaded = true
			}
			inodeOwners[inode] = owner
		}
	}
	if len(inodeOwners) == 0 {
		return make([]DiscoveredPort, 0)
	}

	byPort := make(map[int]DiscoveredPort)
	parseProcNetTCPFile("/proc/net/tcp", false, inodeOwners, extraBlocked, byPort)
	parseProcNetTCPFile("/proc/net/tcp6", true, inodeOwners, extraBlocked, byPort)

	out := make([]DiscoveredPort, 0, len(byPort))
	for _, item := range byPort {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

func readProcOwnerInfoLinux(pid int) procSocketOwner {
	commRaw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", pid))
	procName := strings.TrimSpace(string(commRaw))
	cmdRaw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	var parts []string
	for _, tok := range bytes.Split(cmdRaw, []byte{0}) {
		if len(tok) > 0 {
			parts = append(parts, string(tok))
		}
	}
	cmdStr := strings.Join(parts, " ")
	if len(cmdStr) > 120 {
		cmdStr = cmdStr[:120]
	}
	return procSocketOwner{process: procName, command: cmdStr}
}

func parseProcNetTCPFile(procPath string, isIPv6 bool, inodeOwners map[string]procSocketOwner, extraBlocked map[int]struct{}, dst map[int]DiscoveredPort) {
	raw, err := os.ReadFile(procPath)
	if err != nil {
		return
	}
	lines := strings.Split(string(raw), "\n")
	for idx, line := range lines {
		if idx == 0 {
			continue
		}
		cols := strings.Fields(line)
		if len(cols) < 10 {
			continue
		}
		// cols[3] == "0A" means TCP_LISTEN
		if cols[3] != "0A" {
			continue
		}
		inode := cols[9]
		owner, ok := inodeOwners[inode]
		if !ok {
			continue
		}
		addrHex, portHex, found := strings.Cut(cols[1], ":")
		if !found {
			continue
		}
		port64, pErr := strconv.ParseInt(portHex, 16, 32)
		if pErr != nil {
			continue
		}
		port := int(port64)
		if !ValidateSandboxPreviewPort(port, extraBlocked) {
			continue
		}
		if _, already := dst[port]; already {
			continue
		}
		dst[port] = DiscoveredPort{
			Port:    port,
			Address: decodeProcNetHexIP(addrHex, isIPv6),
			Process: owner.process,
			Command: owner.command,
		}
	}
}

func decodeProcNetHexIP(addrHex string, isIPv6 bool) string {
	b, err := hex.DecodeString(addrHex)
	if err != nil {
		return "127.0.0.1"
	}
	if !isIPv6 && len(b) == 4 {
		ip := net.IPv4(b[3], b[2], b[1], b[0])
		return ip.String()
	}
	if isIPv6 && len(b) == 16 {
		var ip net.IP = make([]byte, 16)
		for word := 0; word < 4; word++ {
			off := word * 4
			ip[off+0] = b[off+3]
			ip[off+1] = b[off+2]
			ip[off+2] = b[off+1]
			ip[off+3] = b[off+0]
		}
		return ip.String()
	}
	return "127.0.0.1"
}

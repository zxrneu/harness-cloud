// Command sandbox-bench executes reproducible latency and resource-efficiency benchmarks
// comparing Baseline (monolithic 2 GiB instance + 10m IdleTimeout + idle-PTY lock) against
// Solution 1 Phase 0 (Plan C+ hot-freeze + idle-PTY fix + 90s pause) and Solution 1 Full
// (Slim DSH Host + SandboxBroker Warm Pool + 75s hot-window Auto-Pause + Tier-2 cold reads).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/artifactstore"
	"github.com/zxrneu/harness-cloud/internal/runtime"
	"github.com/zxrneu/harness-cloud/internal/sandboxbroker"
	"github.com/zxrneu/harness-cloud/internal/store"
)

type latencyStats struct {
	Samples int     `json:"samples"`
	MinMs   float64 `json:"minMs"`
	P50Ms   float64 `json:"p50Ms"`
	P95Ms   float64 `json:"p95Ms"`
	MaxMs   float64 `json:"maxMs"`
	AvgMs   float64 `json:"avgMs"`
}

type workloadResourceSummary struct {
	ProfileName               string  `json:"profileName"`
	Tenants                   int     `json:"tenants"`
	HorizonMinutes            float64 `json:"horizonMinutes"`
	AvgActiveHeavySandboxes   float64 `json:"avgActiveHeavySandboxes"`
	PeakActiveHeavySandboxes  int     `json:"peakActiveHeavySandboxes"`
	AvgClusterMemoryMiB       float64 `json:"avgClusterMemoryMiB"`
	PeakClusterMemoryMiB      float64 `json:"peakClusterMemoryMiB"`
	SandboxComputeMinutes     float64 `json:"sandboxComputeMinutes"`
	MemoryReductionVsBasePct  float64 `json:"memoryReductionVsBasePct"`
	ComputeReductionVsBasePct float64 `json:"computeReductionVsBasePct"`
}

type benchmarkReport struct {
	GeneratedAt       string                    `json:"generatedAt"`
	Iterations        int                       `json:"iterations"`
	ColdBuildMs       latencyStats              `json:"coldBuildMs"`
	WarmPoolClaimMs   latencyStats              `json:"warmPoolClaimMs"`
	PausedResumeMs    latencyStats              `json:"pausedResumeMs"`
	ExecSimpleMs      latencyStats              `json:"execSimpleMs"`
	Tier2ColdReadMs   latencyStats              `json:"tier2ColdReadMs"`
	ArtifactPromoteMs latencyStats              `json:"artifactPromoteMs"`
	Workloads         []workloadResourceSummary `json:"workloads"`
}

func computeStats(samples []time.Duration) latencyStats {
	if len(samples) == 0 {
		return latencyStats{}
	}
	cp := append([]time.Duration(nil), samples...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	var sum float64
	for _, d := range cp {
		sum += float64(d.Microseconds()) / 1000.0
	}
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000.0 }
	pIdx := func(p float64) int {
		idx := int(float64(len(cp)-1) * p)
		if idx < 0 {
			return 0
		}
		if idx >= len(cp) {
			return len(cp) - 1
		}
		return idx
	}
	return latencyStats{
		Samples: len(cp),
		MinMs:   ms(cp[0]),
		P50Ms:   ms(cp[pIdx(0.50)]),
		P95Ms:   ms(cp[pIdx(0.95)]),
		MaxMs:   ms(cp[len(cp)-1]),
		AvgMs:   sum / float64(len(cp)),
	}
}

// simulateMixedWorkload models 20 tenants over a 60-minute workday window (1-second resolution):
//   - 8 pure-chat / history-browsing tenants (0 tool calls)
//   - 6 burst-coding tenants (4 bursts of 30s active tool execution spaced 12m apart)
//   - 4 idle-terminal tenants (1 early 30s tool burst, then leave an empty shell tab open for 60m)
//   - 2 heavy active builders (continuous tool bursts every 2m)
func simulateMixedWorkload() []workloadResourceSummary {
	const (
		totalSec  = 3600
		tenants   = 20
		heavyMiB  = 2048.0
		slimMiB   = 200.0
		warmMiB   = 180.0
		warmSlots = 2
	)

	type tenantKind int
	const (
		kindPureChat tenantKind = iota
		kindBurstCode
		kindIdleTerminal
		kindHeavyBuilder
	)

	kinds := make([]tenantKind, tenants)
	for i := 0; i < 8; i++ {
		kinds[i] = kindPureChat
	}
	for i := 8; i < 14; i++ {
		kinds[i] = kindBurstCode
	}
	for i := 14; i < 18; i++ {
		kinds[i] = kindIdleTerminal
	}
	for i := 18; i < 20; i++ {
		kinds[i] = kindHeavyBuilder
	}

	isToolActive := func(k tenantKind, sec int) bool {
		switch k {
		case kindPureChat:
			return false
		case kindBurstCode:
			for _, start := range []int{120, 840, 1560, 2280} {
				if sec >= start && sec < start+30 {
					return true
				}
			}
			return false
		case kindIdleTerminal:
			return sec >= 60 && sec < 90
		case kindHeavyBuilder:
			return (sec % 120) < 40
		default:
			return false
		}
	}

	isWebOpen := func(k tenantKind, sec int) bool {
		switch k {
		case kindPureChat:
			return (sec % 900) < 300 // periodic chat sessions
		case kindBurstCode:
			return sec >= 60 && sec < 2800
		case kindIdleTerminal:
			return sec >= 30 // tab left open with idle shell
		case kindHeavyBuilder:
			return true
		default:
			return false
		}
	}

	evalProfile := func(name string, idleTimeoutSec int, idlePTYBlocks bool, decoupled bool) workloadResourceSummary {
		lastActive := make([]int, tenants)
		for i := range lastActive {
			lastActive[i] = -999999
		}
		openedPTY := make([]bool, tenants)

		var sumHeavy float64
		var peakHeavy int
		var sumMem float64
		var peakMem float64

		for sec := 0; sec < totalSec; sec++ {
			activeHeavy := 0
			activeSlim := 0
			for i, k := range kinds {
				web := isWebOpen(k, sec)
				tool := isToolActive(k, sec)
				if k == kindIdleTerminal && sec >= 60 {
					openedPTY[i] = true
				}
				if decoupled {
					if web {
						activeSlim++
					}
					if tool {
						lastActive[i] = sec
					}
					if sec-lastActive[i] < idleTimeoutSec {
						activeHeavy++
					}
				} else {
					if web || tool {
						lastActive[i] = sec
					}
					if (idlePTYBlocks && openedPTY[i]) || sec-lastActive[i] < idleTimeoutSec {
						activeHeavy++
					}
				}
			}
			if activeHeavy > peakHeavy {
				peakHeavy = activeHeavy
			}
			sumHeavy += float64(activeHeavy)

			mem := float64(activeHeavy) * heavyMiB
			if decoupled {
				mem += float64(activeSlim)*slimMiB + float64(warmSlots)*warmMiB
			}
			sumMem += mem
			if mem > peakMem {
				peakMem = mem
			}
		}

		return workloadResourceSummary{
			ProfileName:              name,
			Tenants:                  tenants,
			HorizonMinutes:           float64(totalSec) / 60.0,
			AvgActiveHeavySandboxes:  sumHeavy / float64(totalSec),
			PeakActiveHeavySandboxes: peakHeavy,
			AvgClusterMemoryMiB:      sumMem / float64(totalSec),
			PeakClusterMemoryMiB:     peakMem,
			SandboxComputeMinutes:    sumHeavy / 60.0,
		}
	}

	base := evalProfile("Baseline (Monolithic 2GiB + 10m Idle + Idle-PTY Lock)", 600, true, false)
	phase0 := evalProfile("Solution 1 Phase 0 (Plan C+ Freeze + Idle-PTY Fix + 90s Pause)", 90, false, false)
	full := evalProfile("Solution 1 Full (Slim Host 200MiB + SandboxBroker 75s HotWindow)", 75, false, true)

	for _, p := range []*workloadResourceSummary{&phase0, &full} {
		p.MemoryReductionVsBasePct = (1.0 - p.AvgClusterMemoryMiB/base.AvgClusterMemoryMiB) * 100.0
		p.ComputeReductionVsBasePct = (1.0 - p.SandboxComputeMinutes/base.SandboxComputeMinutes) * 100.0
	}
	return []workloadResourceSummary{base, phase0, full}
}

func main() {
	iterations := flag.Int("iterations", 10, "Number of iterations per latency benchmark")
	jsonOut := flag.Bool("json", false, "Emit JSON report instead of Markdown")
	flag.Parse()

	ctx := context.Background()
	tmpDir, err := os.MkdirTemp("", "harness-sandbox-bench-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(tmpDir)

	st, err := store.Open(filepath.Join(tmpDir, "bench.sqlite"))
	if err != nil {
		panic(err)
	}
	defer st.Close()

	artStore, err := artifactstore.New(artifactstore.Options{
		DataDir:               tmpDir,
		Store:                 st,
		DefaultDiskQuotaBytes: 1 << 30,
	})
	if err != nil {
		panic(err)
	}

	backend, err := sandboxbroker.NewLocalProcessSandboxBackend(sandboxbroker.LocalBackendConfig{
		DataDir: tmpDir,
		NodeID:  "bench-node",
	})
	if err != nil {
		panic(err)
	}

	broker, err := sandboxbroker.NewBroker(sandboxbroker.BrokerOptions{
		Config: sandboxbroker.BrokerConfig{
			DataDir:             tmpDir,
			NodeID:              "bench-node",
			WarmPoolSize:        *iterations,
			HotWindow:           50 * time.Millisecond,
			DestroyTTL:          time.Hour,
			MaxRunningSandboxes: 64,
			MaxPerTenant:        8,
		},
		Backend:       backend,
		Store:         st,
		Artifacts:     artStore,
		EgressTokens:  sandboxbroker.NewMemoryEgressTokenManager(),
		Authenticator: sandboxbroker.NewBrokerAuthenticator("bench-hmac-secret"),
	})
	if err != nil {
		panic(err)
	}
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = broker.Shutdown(sCtx)
		cancel()
	}()

	// Wait briefly for WarmPool replenishment.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		snap := broker.AdminSnapshot(ctx)
		if snap.WarmPoolCount >= *iterations {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}

	var (
		warmClaimSamples []time.Duration
		coldBuildSamples []time.Duration
		resumeSamples    []time.Duration
		execSamples      []time.Duration
		tier2ReadSamples []time.Duration
		promoteSamples   []time.Duration
	)

	// 1. Warm Pool Claim + Exec + Artifact Promote + Pause + Resume benchmarks.
	for i := 0; i < *iterations; i++ {
		tenantID := fmt.Sprintf("bench-warm-%d", i)
		_, _ = st.EnsureTenant(ctx, store.TenantRecord{TenantID: tenantID, NodeID: "bench-node", Driver: "local", DiskQuotaBytes: 1 << 30})

		// Seed workspace file for Tier-2 cold read benchmark (0 sandbox wake!).
		wh, err := broker.WorkspaceCoordinator().OpenFS(ctx, tenantID)
		if err != nil {
			panic(err)
		}
		_, _ = wh.SaveFile("/default/readme.txt", strings.NewReader("benchmark-payload-v1\n"), runtime.SaveFileOptions{Conflict: runtime.ConflictOverwrite})
		_ = wh.Close()

		tRead0 := time.Now()
		whRead, err := broker.WorkspaceCoordinator().OpenFS(ctx, tenantID)
		if err != nil {
			panic(err)
		}
		rc, _, err := whRead.OpenFileForDownload("/default/readme.txt")
		if err != nil {
			panic(err)
		}
		_ = rc.Close()
		_ = whRead.Close()
		tier2ReadSamples = append(tier2ReadSamples, time.Since(tRead0))

		tClaim0 := time.Now()
		acq, err := broker.AcquireLease(ctx, sandboxbroker.AcquireRequest{
			TenantID:  tenantID,
			SessionID: "sess-bench",
		})
		if err != nil {
			panic(err)
		}
		warmClaimSamples = append(warmClaimSamples, time.Since(tClaim0))

		tExec0 := time.Now()
		execRes, err := broker.Exec(ctx, tenantID, sandboxbroker.ExecRequest{
			LeaseID: acq.LeaseID,
			Cmd:     "/bin/sh",
			Args:    []string{"-c", "echo bench-ok > /artifacts/out.txt && echo ok"},
		})
		if err != nil || execRes.ExitCode != 0 {
			panic(fmt.Sprintf("exec failed: %v exit=%d", err, execRes.ExitCode))
		}
		execSamples = append(execSamples, time.Since(tExec0))

		tProm0 := time.Now()
		if _, err := broker.PromoteArtifact(ctx, tenantID, artifactstore.PromoteRequest{
			LeaseID:     acq.LeaseID,
			TenantID:    tenantID,
			SessionID:   "sess-bench",
			SandboxPath: "/artifacts/out.txt",
		}); err != nil {
			panic(err)
		}
		promoteSamples = append(promoteSamples, time.Since(tProm0))

		// Release lease -> wait HotWindow (50ms) -> trigger ReapOnce -> sandbox enters StatePaused!
		if _, err := broker.ReleaseLease(ctx, tenantID, acq.LeaseID); err != nil {
			panic(err)
		}
		time.Sleep(70 * time.Millisecond)
		broker.ReapOnce(ctx)

		// Measure Paused -> Active Resume latency!
		tRes0 := time.Now()
		acq2, err := broker.AcquireLease(ctx, sandboxbroker.AcquireRequest{
			TenantID:  tenantID,
			SessionID: "sess-bench",
		})
		if err != nil {
			panic(err)
		}
		resumeSamples = append(resumeSamples, time.Since(tRes0))
		_, _ = broker.ReleaseLease(ctx, tenantID, acq2.LeaseID)
	}

	// 2. Cold build benchmark (WarmPoolSize=0).
	coldDir, err := os.MkdirTemp("", "harness-sandbox-cold-*")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(coldDir)
	coldSt, _ := store.Open(filepath.Join(coldDir, "cold.sqlite"))
	defer coldSt.Close()
	coldBackend, _ := sandboxbroker.NewLocalProcessSandboxBackend(sandboxbroker.LocalBackendConfig{DataDir: coldDir, NodeID: "bench-cold"})
	coldBroker, _ := sandboxbroker.NewBroker(sandboxbroker.BrokerOptions{
		Config: sandboxbroker.BrokerConfig{
			DataDir: coldDir, NodeID: "bench-cold", WarmPoolSize: 0, HotWindow: time.Second, DestroyTTL: time.Hour, MaxRunningSandboxes: 64, MaxPerTenant: 8,
		},
		Backend: coldBackend, Store: coldSt, EgressTokens: sandboxbroker.NewMemoryEgressTokenManager(), Authenticator: sandboxbroker.NewBrokerAuthenticator("cold"),
	})
	defer func() {
		sCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = coldBroker.Shutdown(sCtx)
		cancel()
	}()
	for i := 0; i < *iterations; i++ {
		tid := fmt.Sprintf("bench-cold-%d", i)
		_, _ = coldSt.EnsureTenant(ctx, store.TenantRecord{TenantID: tid, NodeID: "bench-cold", Driver: "local", DiskQuotaBytes: 1 << 30})
		t0 := time.Now()
		acq, err := coldBroker.AcquireLease(ctx, sandboxbroker.AcquireRequest{TenantID: tid, SessionID: "s-cold"})
		if err != nil {
			panic(err)
		}
		coldBuildSamples = append(coldBuildSamples, time.Since(t0))
		_, _ = coldBroker.ReleaseLease(ctx, tid, acq.LeaseID)
	}

	report := benchmarkReport{
		GeneratedAt:       time.Now().UTC().Format(time.RFC3339),
		Iterations:        *iterations,
		ColdBuildMs:       computeStats(coldBuildSamples),
		WarmPoolClaimMs:   computeStats(warmClaimSamples),
		PausedResumeMs:    computeStats(resumeSamples),
		ExecSimpleMs:      computeStats(execSamples),
		Tier2ColdReadMs:   computeStats(tier2ReadSamples),
		ArtifactPromoteMs: computeStats(promoteSamples),
		Workloads:         simulateMixedWorkload(),
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
		return
	}

	fmt.Printf("# Sandbox-as-Tool Benchmark Report (%s, N=%d)\n\n", report.GeneratedAt, report.Iterations)
	fmt.Println("## 1. Measured Control-Plane & SandboxBroker Latency (ms)")
	fmt.Println("| Operation | Min (ms) | P50 (ms) | P95 (ms) | Avg (ms) |")
	fmt.Println("|---|---:|---:|---:|---:|")
	row := func(name string, s latencyStats) {
		fmt.Printf("| %s | %.2f | %.2f | %.2f | %.2f |\n", name, s.MinMs, s.P50Ms, s.P95Ms, s.AvgMs)
	}
	row("Cold Sandbox Create (WarmPool=0)", report.ColdBuildMs)
	row("Warm Pool Claim (Untainted -> Active)", report.WarmPoolClaimMs)
	row("Paused -> Active Resume", report.PausedResumeMs)
	row("Tier-2 Cold Read (WorkspaceFS, 0 Wake)", report.Tier2ColdReadMs)
	row("Broker Exec + Auto-Promote", report.ExecSimpleMs)
	row("Explicit Artifact Promote (Idempotent)", report.ArtifactPromoteMs)

	fmt.Println("\n## 2. 20-Tenant / 60-Minute Mixed Workload Resource Comparison")
	fmt.Println("| Architecture Profile | Avg Active Heavy Sandboxes | Peak Heavy Sandboxes | Avg Cluster Memory (MiB) | Peak Memory (MiB) | Memory Saved | Heavy Compute Saved |")
	fmt.Println("|---|---:|---:|---:|---:|---:|---:|")
	for _, w := range report.Workloads {
		fmt.Printf("| %s | %.2f | %d | %.0f | %.0f | **%.1f%%** | **%.1f%%** |\n",
			w.ProfileName, w.AvgActiveHeavySandboxes, w.PeakActiveHeavySandboxes,
			w.AvgClusterMemoryMiB, w.PeakClusterMemoryMiB,
			w.MemoryReductionVsBasePct, w.ComputeReductionVsBasePct)
	}
}

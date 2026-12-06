// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/ownershipgate"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/stretchr/testify/require"
)

// BenchmarkOwnershipGateFollowsUnit measures how long N shared jobs of one
// unit take to start after their member gains the unit (takeover-ms) and to
// return to standby after it loses the unit (loss-ms).
//
// With the fake consumer the time is the job manager's alone, from the
// consumer's change notification to the last status frame. With the memory
// provider it runs over the real consumer and transport, and adds up to one
// renewal interval (1 s here) before the consumer learns the change.
// The times are dev-machine trend indicators, not a CI gate.
func BenchmarkOwnershipGateFollowsUnit(b *testing.B) {
	for _, jobs := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("jobs=%d/consumer=fake", jobs), func(b *testing.B) {
			h := newGateHarness(b, sharedJobConfigs(jobs)...)
			benchmarkFollowUnit(b, h, jobs,
				func() { h.consumer.grant(gateUnitID) },
				func() { h.consumer.lose(gateUnitID) })
		})
		b.Run(fmt.Sprintf("jobs=%d/provider=memory", jobs), func(b *testing.B) {
			provider := ownership.NewMemoryProvider()
			provider.SetTiming(2*time.Second, time.Second)
			provider.SetGroups("dc1")
			provider.SetVerdict("dc1", gateUnitID, ownership.StatusStandby)
			gate := startMemoryProviderGate(b, provider)
			h := startGateHarness(b, gate, nil, nil, sharedJobConfigs(jobs)...)
			benchmarkFollowUnit(b, h, jobs,
				func() { provider.SetVerdict("dc1", gateUnitID, ownership.StatusOwned) },
				func() { provider.SetVerdict("dc1", gateUnitID, ownership.StatusStandby) })
		})
	}
}

func benchmarkFollowUnit(b *testing.B, h *gateHarness, jobs int, grant, lose func()) {
	waitStatusFrames(b, h, 0, "standby", jobs)
	var takeover, loss time.Duration
	b.ResetTimer()
	for b.Loop() {
		mark := h.output.Len()
		start := time.Now()
		grant()
		waitStatusFrames(b, h, mark, "running", jobs)
		takeover += time.Since(start)

		mark = h.output.Len()
		start = time.Now()
		lose()
		waitStatusFrames(b, h, mark, "standby", jobs)
		loss += time.Since(start)
	}
	b.ReportMetric(float64(takeover.Milliseconds())/float64(b.N), "takeover-ms/op")
	b.ReportMetric(float64(loss.Milliseconds())/float64(b.N), "loss-ms/op")
}

// sharedJobConfigs returns n discovered jobs sharing one unit.
func sharedJobConfigs(n int) []confgroup.Config {
	configs := make([]confgroup.Config, 0, n)
	for i := range n {
		configs = append(configs, confgroup.Config{
			"module":          "test",
			"name":            fmt.Sprintf("shared%d", i),
			"update_every":    1,
			"ha":              map[string]any{"name": gateUnitName},
			"__source_type__": "user",
			"__source__":      "test",
			"__provider__":    "test",
		})
	}
	return configs
}

// waitStatusFrames waits until every shared job published status after the
// output offset mark. Each poll scans only the complete lines written since
// the previous poll, so the wait does not grow with the output.
func waitStatusFrames(b *testing.B, h *gateHarness, mark int, status string, jobs int) {
	b.Helper()
	deadline := time.Now().Add(60 * time.Second)
	published := 0
	for {
		output := h.output.From(mark)
		if end := strings.LastIndexByte(output, '\n'); end >= 0 {
			for line := range strings.Lines(output[:end+1]) {
				if strings.HasPrefix(line, "CONFIG go.d:collector:test:shared") &&
					(strings.Contains(line, " status "+status) || strings.Contains(line, " create "+status+" ")) {
					published++
				}
			}
			mark += end + 1
		}
		if published >= jobs {
			return
		}
		if time.Now().After(deadline) {
			b.Fatalf("%d of %d jobs published %s", published, jobs, status)
		}
		time.Sleep(time.Millisecond)
	}
}

// startMemoryProviderGate serves provider on a private run directory and
// returns a gate whose consumer talks to it.
func startMemoryProviderGate(t testing.TB, provider *ownership.MemoryProvider) *ownershipgate.Gate {
	t.Helper()
	const token = 0x5eed
	runDir := shortRunDir(t)
	log := logger.New()
	log.Mute()
	server := ownership.NewServer(runDir, token, provider, log)
	done := make(chan error, 1)
	go func() { done <- server.Run() }()
	select {
	case <-server.Listening():
	case err := <-done:
		t.Fatalf("ownership server stopped before listening: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("ownership server not listening after 10s")
	}
	t.Cleanup(func() { server.Stop(); <-done })
	gate, err := ownershipgate.New(ownershipgate.Config{
		PluginName: "go.d",
		RunDir:     runDir,
		AuthToken:  token,
		Log:        log,
	})
	require.NoError(t, err)
	return gate
}

// shortRunDir is a run directory short enough for a Unix socket path;
// t.TempDir() follows $TMPDIR, which on macOS can exceed the limit.
func shortRunDir(t testing.TB) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp("/tmp", "nd_gate_")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

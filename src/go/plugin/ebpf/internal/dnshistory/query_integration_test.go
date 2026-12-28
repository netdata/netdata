// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/dns"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// Pause at the socket, preserving the real admission, journal and SDK checks.
type queryBarrier struct {
	net.Conn
	request, response chan chan struct{}
}

func (b queryBarrier) Read(p []byte) (int, error) {
	n, err := b.Conn.Read(p)
	select {
	case release := <-b.request:
		<-release
	default:
	}
	return n, err
}

func (b queryBarrier) Write(p []byte) (int, error) {
	select {
	case release := <-b.response:
		<-release
	default:
	}
	return b.Conn.Write(p)
}

func TestIsolatedHistoryQuery(t *testing.T) {
	synctest.Test(t, testIsolatedHistoryQuery)
}

func testIsolatedHistoryQuery(t *testing.T) {
	s := dns.NewHistory()
	require.True(t, s.Isolated())
	h := dns.HistoryProvider(s).NewHandler().(funcapi.RawMethodHandler)
	req := funcapi.RawMethodRequest{
		Method:      dnshistory.QueryMethod,
		Info:        true,
		Permissions: "0x0003",
	}
	require.Equal(t, 403, h.HandleRaw(t.Context(), req).Status)
	req.Permissions = "0x0013"
	require.Equal(t, 503, h.HandleRaw(t.Context(), req).RawResponse["status"])

	request, response := make(chan chan struct{}, 1), make(chan chan struct{}, 1)
	dnshistory.LaunchTestOwner(
		t,
		s,
		func(ctx context.Context, conn net.Conn, session uint64, store *dnshistory.Store) error {
			return dns.ServeHistoryQueries(ctx, queryBarrier{conn, request, response}, session, store)
		},
	)
	ctx, cancel := context.WithCancel(t.Context())
	go s.Run(ctx)
	defer func() {
		cancel()
		deadline, done := context.WithTimeout(context.Background(), 3*time.Second)
		defer done()
		require.NoError(t, s.Finalize(deadline))
	}()
	synctest.Wait()
	absent := h.HandleRaw(ctx, req).RawResponse
	require.Equal(t, 503, absent["status"])
	require.True(t, absent["dns_coverage"].(dnshistory.Coverage).StreamAbsent)

	policy := eventjournal.Policy{
		MaxDuration:      dnshistory.DefaultMaxDuration,
		MaxSize:          dnshistory.DefaultMaxSize,
		RotationSize:     dnshistory.DefaultMaxSize / 4,
		RotationDuration: dnshistory.DefaultRotationDuration,
	}
	run, err := s.BeginCapture(ctx, policy, func(native.HistorySink) {})
	require.NoError(t, err)
	synctest.Wait()
	require.Equal(t, 200, h.HandleRaw(ctx, req).RawResponse["status"])
	req.Info = false
	req.Payload = []byte("[]")
	require.Equal(t, 400, h.HandleRaw(ctx, req).RawResponse["status"])

	time.Sleep(time.Duration(native.QueryTimeoutUsec+1) * time.Microsecond)
	at := time.Now().UnixMicro()
	run.Record(native.Event{
		StartUsec:     at - 5,
		TimestampUsec: at,
		LatencyUsec:   5,
		MonotonicUsec: 10,
		Domain:        "observed.example",
		Protocol:      17,
		IPVersion:     4,
		QueryType:     1,
	})
	time.Sleep(25 * time.Millisecond)
	req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d,"query":"missing.example"}`, at, at))
	search := func() map[string]any {
		return h.HandleRaw(ctx, req).RawResponse
	}
	pause := func(channel chan chan struct{}, action func()) map[string]any {
		t.Helper()
		release := make(chan struct{})
		channel <- release
		result := make(chan map[string]any, 1)
		go func() { result <- search() }()
		synctest.Wait()
		action()
		close(release)
		return <-result
	}
	const title = "No matching DNS queries"
	// Even a successful checkpoint before the child begins reading cannot
	// extend the proof available when the request entered the parent.
	early := pause(request, func() {
		run.Checkpoint(native.HistoryCheckpoint{
			AtUsec:              at + 1,
			VerifiedThroughUsec: at + 1,
		})
		synctest.Wait()
	})
	require.Equal(t, 200, early["status"])
	require.Equal(t, dnshistory.StateUnknown, early["dns_coverage"].(dnshistory.Coverage).State)
	require.NotEqual(t, title, early["message"].(map[string]any)["title"])
	quiet := search()
	require.Equal(t, dnshistory.StateVerified, quiet["dns_coverage"].(dnshistory.Coverage).State)
	require.Equal(t, title, quiet["message"].(map[string]any)["title"])
	require.Equal(t, 0, quiet["expires"])
	req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d}`, at, at))
	match := search()
	require.Equal(t, dnshistory.StateVerified, match["dns_coverage"].(dnshistory.Coverage).State)
	require.Contains(t, string(match["data"].(json.RawMessage)), "observed.example")

	// Loss seen after the SDK and its inventory have finished must still
	// revoke the conclusion, while leaving the independently safe row.
	late := pause(response, func() {
		now := time.Now().UnixMicro()
		run.Checkpoint(
			native.HistoryCheckpoint{
				AtUsec:              now,
				VerifiedThroughUsec: now,
				Stats: native.Stats{
					SocketDrops: 1,
				},
			},
		)
		synctest.Wait()
	})
	require.Equal(t, match["data"], late["data"])
	require.Equal(t, dnshistory.StateUnknown, late["dns_coverage"].(dnshistory.Coverage).State)
	require.Equal(t, true, late["partial"])
	run.End()
	off := time.Now().UnixMicro()
	time.Sleep(time.Millisecond)
	req.Payload = []byte(fmt.Sprintf(`{"after":%d,"before":%d}`, off, off))
	disabled := search()
	require.Equal(t, dnshistory.StateDisabled, disabled["dns_coverage"].(dnshistory.Coverage).State)
}

func TestReplacementPreservesMissingQuestionHorizon(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := dns.NewHistory()
		var first net.Conn
		dnshistory.LaunchTestOwner(t, s, func(ctx context.Context, conn net.Conn, id uint64, owner *dnshistory.Store) error {
			if id == 1 {
				first = conn
			}
			return dns.ServeHistoryQueries(ctx, conn, id, owner)
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); _ = s.Finalize(t.Context()) }()
		go s.Run(ctx)
		policy := eventjournal.Policy{MaxSize: dnshistory.DefaultMaxSize, MaxDuration: dnshistory.DefaultMaxDuration,
			RotationSize: dnshistory.DefaultMaxSize / 4, RotationDuration: dnshistory.DefaultRotationDuration}
		run, err := s.BeginCapture(ctx, policy, func(native.HistorySink) {})
		require.NoError(t, err)
		synctest.Wait()
		time.Sleep(7 * time.Second)
		base := time.Now().Unix()
		at := time.Now().UnixMicro()
		run.Record(native.Event{StartUsec: at - 5, TimestampUsec: at, LatencyUsec: 5, MonotonicUsec: 1,
			Domain: "baseline.example", Protocol: 17, IPVersion: 4, QueryType: 1})
		time.Sleep(25 * time.Millisecond)
		// Simulate a clock step back after the drop sample. The replacement
		// becomes ready before this sample, but a missed timeout can fall at T+9.
		stats := native.Stats{SocketDrops: 1}
		checkpoint := func(sample int64, through int64) {
			run.Checkpoint(native.HistoryCheckpoint{AtUsec: sample, VerifiedThroughUsec: sample, SocketStatsThroughUsec: through, Stats: stats})
			synctest.Wait()
		}
		checkpoint(at+4e6, at+5e6)
		require.NoError(t, first.Close())
		synctest.Wait()
		time.Sleep(13 * time.Second)
		checkpoint(time.Now().UnixMicro(), time.Now().UnixMicro())
		h := dns.HistoryProvider(s).NewHandler().(funcapi.RawMethodHandler)
		search := func(sec int64) map[string]any {
			res := h.HandleRaw(ctx, funcapi.RawMethodRequest{Method: dnshistory.QueryMethod, Permissions: "0x0013",
				Payload: []byte(fmt.Sprintf(`{"after":%d,"before":%d}`, sec, sec))})
			require.Equal(t, 200, res.RawResponse["status"])
			return res.RawResponse
		}
		gap := search(base + 8)
		require.NotEqual(t, dnshistory.StateVerified, gap["dns_coverage"].(dnshistory.Coverage).State)
		require.Equal(t, dnshistory.StateVerified, search(base + 11)["dns_coverage"].(dnshistory.Coverage).State)
		cancel()
		require.NoError(t, s.Finalize(t.Context()))
	})
}

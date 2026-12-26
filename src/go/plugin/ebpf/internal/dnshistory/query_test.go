// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/framework/functions"
)

func queryPair(t *testing.T, scan QueryScan) (*Store, net.Conn) {
	t.Helper()
	parent, child := NewIsolated(), New()
	parent.session, parent.ready = 1, true
	child.session, child.ready = 1, true
	p, c := net.Pipe()
	go func() {
		defer p.Close()
		_ = parent.connectQueries(t.Context(), p, 1)
	}()
	go func() {
		defer c.Close()
		_ = child.ServeQueries(t.Context(), c, 1, scan)
	}()
	synctest.Wait()
	return parent, p
}

func TestQueryCancellationRetainsSlotUntilReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var started, canceled int
		s, conn := queryPair(t, func(ctx context.Context, req funcapi.RawMethodRequest) QueryResult {
			started++
			if started == 1 {
				<-ctx.Done()
				canceled++
				<-release
			}
			return QueryResult{
				Response: funcapi.RawResponse(map[string]any{"status": 200, "data": []any{started}}),
			}
		})
		defer conn.Close()
		req := funcapi.RawMethodRequest{
			Method:      QueryMethod,
			Permissions: "0x13",
			Info:        true,
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		busy := func(r QueryResult) {
			t.Helper()
			require.Equal(t, 503, r.Response.RawResponse["status"])
			require.Equal(t, ReasonRecorderBusy, r.Response.RawResponse["dns_coverage"].(Coverage).Reason)
		}
		busy(s.Query(ctx, req))
		synctest.Wait()
		require.Zero(t, started)

		ctx, cancel = context.WithCancel(t.Context())
		result := make(chan QueryResult, 1)
		go func() { result <- s.Query(ctx, req) }()
		synctest.Wait()
		require.Equal(t, 1, started)
		busy(s.Query(t.Context(), req))
		cancel()
		busy(<-result)
		synctest.Wait()
		require.Equal(t, 1, canceled)
		busy(s.Query(t.Context(), req))
		close(release)
		synctest.Wait()
		fresh := s.Query(t.Context(), req).Response.RawResponse
		require.Equal(t, 200, fresh["status"])
		require.JSONEq(t, "[2]", string(fresh["data"].(json.RawMessage)))
	})
}

func TestQueryTimeoutAndDisconnect(t *testing.T) {
	for name, tc := range map[string]struct {
		timeout, deadline, limit time.Duration
		disconnect               bool
	}{
		"advertised default": {limit: time.Minute},
		"caller budget":      {timeout: 12 * time.Second, limit: 12 * time.Second},
		"earlier deadline":   {timeout: time.Minute, deadline: time.Second, limit: time.Second},
		"disconnected":       {disconnect: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var timeout time.Duration
				s, conn := queryPair(t, func(ctx context.Context, req funcapi.RawMethodRequest) QueryResult {
					timeout = req.Timeout
					<-ctx.Done()
					return QueryResult{
						Response: funcapi.ErrorResponse(400, "stale"),
					}
				})
				defer conn.Close()
				ctx := t.Context()
				if tc.deadline > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.deadline)
					defer cancel()
				}
				start := time.Now()
				if tc.disconnect {
					time.AfterFunc(time.Second, func() { _ = conn.Close() })
				}
				req := funcapi.RawMethodRequest{
					Method:      QueryMethod,
					Permissions: "0x13",
					Timeout:     tc.timeout,
				}
				raw := s.Query(ctx, req).Response.RawResponse
				elapsed := time.Since(start)
				synctest.Wait()
				require.Equal(t, 503, raw["status"])
				coverage := raw["dns_coverage"].(Coverage)
				if tc.disconnect {
					require.Equal(t, time.Second, elapsed)
					require.Equal(t, ReasonStorage, coverage.Reason)
				} else {
					require.Equal(t, ReasonRecorderBusy, coverage.Reason)
					require.Less(t, elapsed, tc.limit)
					require.GreaterOrEqual(t, elapsed, tc.limit-time.Second/10)
					require.Equal(t, elapsed, timeout)
				}
			})
		})
	}
}

func TestQueryChildEnforcesAccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		child := New()
		child.session, child.ready = 1, true
		p, c := net.Pipe()
		defer p.Close()
		var scans int
		go func() {
			defer c.Close()
			_ = child.ServeQueries(t.Context(), c, 1, func(context.Context, funcapi.RawMethodRequest) QueryResult {
				scans++
				return QueryResult{
					Response: funcapi.ErrorResponse(500, "unexpected"),
				}
			})
		}()
		require.NoError(t, exchangeQueryHello(p, 1, true))
		for i, mask := range []uint64{0, 3, 0x11, 0x12} {
			h := queryHeader{
				Magic:   queryMagic,
				Session: 1,
				Kind:    queryStart,
				ID:      uint64(i + 1),
			}
			require.NoError(t, writeQuery(p, h, queryParams{
				Info:    1,
				Access:  mask,
				Timeout: time.Minute,
			}, nil))
			var reply queryHeader
			require.NoError(t, binary.Read(p, binary.LittleEndian, &reply))
			require.Equal(t, h.ID, reply.ID)
			result, err := readQueryResult(p, reply.Size)
			require.NoError(t, err)
			require.Equal(t, 403, result.Response.RawResponse["status"])
		}
		synctest.Wait()
		require.Zero(t, scans)
	})
}

func TestQueryProtocolBounds(t *testing.T) {
	_, _, err := readQueryRequest(bytes.NewReader(nil), functions.MaximumInputBodyBytes+1)
	require.ErrorIs(t, err, errProtocol)
	_, err = readQueryResult(bytes.NewReader(nil), lifecycle.FunctionPayloadBytes+1)
	require.ErrorIs(t, err, errProtocol)
	_, err = readQueryResult(bytes.NewReader(nil), 0)
	require.ErrorIs(t, err, errProtocol)
	_, err = readQueryResult(bytes.NewReader(encodeControl(queryEvidence{
		Empty: 1,
	})), 1)
	require.ErrorIs(t, err, errProtocol)
	_, err = readQueryResult(bytes.NewReader(append(encodeControl(queryEvidence{}), '{')), 2)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	_, _, err = readQueryRequest(bytes.NewReader(encodeControl(queryParams{
		Timeout: time.Second,
		Info:    2,
	})), 0)
	require.ErrorIs(t, err, errProtocol)
}

func TestQueryResponsePreservesNumbersAndStatus(t *testing.T) {
	const payload = `{"status":503,"last_modified":18446744073709551615,"data":[[9007199254740993,1e9]],"message":{"title":"Retry"}}`
	raw, err := decodeQueryResponse([]byte(payload))
	require.NoError(t, err)
	require.Equal(t, 503, raw["status"])
	body, err := json.Marshal(raw)
	require.NoError(t, err)
	require.Contains(t, string(body), `"last_modified":18446744073709551615`)
	require.Contains(t, string(body), `"data":[[9007199254740993,1e9]]`)
	for name, body := range map[string]string{
		"no object":     "[]",
		"missing":       "{}",
		"duplicate":     `{"status":503,"status":200}`,
		"status string": `{"status":"503"}`,
		"invalid code":  `{"status":600}`,
		"fraction":      `{"status":503.5}`,
		"extra object":  `{"status":200}{}`,
		"depth":         `{"status":200,"data":` + strings.Repeat("[", 10000) + strings.Repeat("]", 10000) + "}",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeQueryResponse([]byte(body))
			require.ErrorIs(t, err, errProtocol)
		})
	}
}

func TestQueryRejectsMismatchedReply(t *testing.T) {
	for name, edit := range map[string]func(*queryHeader){
		"version":    func(h *queryHeader) { h.Magic++ },
		"direction":  func(h *queryHeader) { h.Kind = queryStart },
		"session":    func(h *queryHeader) { h.Session++ },
		"request":    func(h *queryHeader) { h.ID-- },
		"generation": func(h *queryHeader) { h.Generation++ },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := NewIsolated()
				s.session, s.ready = 1, true
				p, c := net.Pipe()
				defer p.Close()
				defer c.Close()
				failure := make(chan error, 1)
				go func() { failure <- s.connectQueries(t.Context(), p, 1) }()
				require.NoError(t, exchangeQueryHello(c, 1, false))
				synctest.Wait()
				result := make(chan QueryResult, 1)
				go func() {
					result <- s.Query(t.Context(), funcapi.RawMethodRequest{
						Method:      QueryMethod,
						Permissions: "0x13",
					})
				}()
				var h queryHeader
				require.NoError(t, binary.Read(c, binary.LittleEndian, &h))
				_, _, err := readQueryRequest(c, h.Size)
				require.NoError(t, err)
				h.Kind = queryReply
				edit(&h)
				require.NoError(t, binary.Write(c, binary.LittleEndian, h))
				require.ErrorIs(t, <-failure, errProtocol)
				raw := (<-result).Response.RawResponse
				require.Equal(t, 503, raw["status"])
				require.Equal(t, ReasonStorage, raw["dns_coverage"].(Coverage).Reason)
			})
		})
	}
}

func TestCaptureClockAfterHistoryQuery(t *testing.T) {
	for name, tc := range map[string]struct {
		rollback bool
		reply    bool
		tied     bool
	}{
		"delayed checkpoint":          {},
		"delayed reply":               {reply: true},
		"rollback at checkpoint":      {rollback: true},
		"rollback at reply":           {rollback: true, reply: true},
		"tied checkpoint":             {tied: true},
		"tied reply":                  {tied: true, reply: true},
		"rollback at tied checkpoint": {tied: true, rollback: true},
		"rollback at tied reply":      {tied: true, rollback: true, reply: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := NewIsolated()
				c := newClock()
				s.now = c.now
				LaunchTestOwner(t, s, func(ctx context.Context, conn net.Conn, id uint64, owner *Store) error {
					return owner.ServeQueries(ctx, conn, id, func(context.Context, funcapi.RawMethodRequest) QueryResult {
						return QueryResult{Response: funcapi.RawResponse(map[string]any{"status": 200})}
					})
				})
				stop := startStore(t, s)
				defer stop()
				run := s.Begin(defaultPolicy())
				start := c.afterWarmup()
				baseline := c.step(time.Second)
				run.checkpointAt(baseline, dns.Stats{})
				time.Sleep(10 * time.Second)
				synctest.Wait()
				require.True(t, s.Proof().covers(start, baseline))
				sample := c.step(time.Second)
				if !tc.tied {
					c.step(time.Second)
				}
				result := s.Query(t.Context(), funcapi.RawMethodRequest{Method: QueryMethod, Permissions: "0x13", Info: true})
				require.Equal(t, 200, result.Response.RawResponse["status"])

				// The callback carries the same timestamp either way. Only a
				// fresh sample can distinguish a delayed callback from a repeat.
				if tc.rollback {
					c.step(-time.Second)
				}
				if tc.reply {
					run.Record(transaction(sample, "observed.example"))
				} else {
					run.checkpointAt(sample, dns.Stats{})
				}
				require.Equal(t, !tc.rollback, s.Proof().covers(start, baseline))
				recovery := c.step(2 * time.Second)
				run.checkpointAt(recovery, dns.Stats{})
				end := c.step(time.Second)
				run.checkpointAt(end, dns.Stats{})
				time.Sleep(25 * time.Millisecond) // let the event batch reach the owner
				synctest.Wait()
				require.True(t, s.Proof().covers(recovery, end))
				require.Equal(t, !tc.rollback, s.Proof().covers(sample, sample+1))
			})
		})
	}
}

func TestRejectedDeadlinesDuringOneClockOverlap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewIsolated()
		s.queue = make(chan message, 1)
		c := newClock()
		s.now = c.now
		owners := make(chan *Store, 1)
		LaunchTestOwner(t, s, func(ctx context.Context, conn net.Conn, id uint64, owner *Store) error {
			owners <- owner
			return serveIdle(ctx, conn, id, owner)
		})
		stop := startStore(t, s)
		defer stop()
		run := s.Begin(defaultPolicy())
		owner := <-owners
		start := c.afterWarmup()
		first := c.step(time.Second)
		second := c.step(time.Second)
		// A forward step puts both pending deadlines before the wall sample.
		high := c.step(5 * time.Second)
		run.Checkpoint(dns.HistoryCheckpoint{AtUsec: high, VerifiedThroughUsec: first})
		time.Sleep(15 * time.Second)
		synctest.Wait()
		require.True(t, s.Proof().covers(start, first))

		reject := func(wall, deadline int64) {
			t.Helper()
			run.Record(transaction(wall, "batch.example"))
			synctest.Wait() // pump is waiting for the batch timer
			run.Record(transaction(wall, "queued.example"))
			timeout := transaction(deadline, "rejected.example")
			timeout.StartUsec, timeout.TimedOut = deadline-dns.QueryTimeoutUsec, true
			run.Record(timeout)
			time.Sleep(25 * time.Millisecond)
			synctest.Wait()
		}
		reject(high, first)
		repeated := c.step(-3 * time.Second)
		run.Checkpoint(dns.HistoryCheckpoint{AtUsec: repeated, VerifiedThroughUsec: second})
		synctest.Wait()
		require.Equal(t, ReasonKnownLoss, owner.Coverage(t.Context(), first, first+1).Reason)

		reject(repeated, second)
		run.checkpointAt(c.step(time.Second), dns.Stats{})
		synctest.Wait()
		counts, _, _ := historySnapshot(s)
		require.EqualValues(t, 2, counts.full)
		for _, deadline := range []int64{first, second} {
			loss := owner.Coverage(t.Context(), deadline, deadline+1)
			require.Equal(t, StatePartial, loss.State)
			require.Equal(t, ReasonKnownLoss, loss.Reason)
		}
		require.Equal(t, ReasonNoCheckpoint, owner.Coverage(t.Context(), first+1, second).Reason)
		require.Equal(t, ReasonClockOverlap, owner.Coverage(t.Context(), repeated, high).Reason)

		// A separate clock repeat replaces both loss observations.
		run.checkpointAt(c.step(4*time.Second), dns.Stats{})
		synctest.Wait()
		run.checkpointAt(c.step(-time.Second), dns.Stats{})
		synctest.Wait()
		require.Equal(t, ReasonNoCheckpoint, owner.Coverage(t.Context(), first, second+1).Reason)
	})
}

func TestQuerySeesClockRegressionBeforeCapture(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewIsolated()
		clock := newClock()
		s.now = clock.now
		var after, before int64
		LaunchTestOwner(t, s, func(ctx context.Context, c net.Conn, id uint64, owner *Store) error {
			return owner.ServeQueries(ctx, c, id, func(ctx context.Context, _ funcapi.RawMethodRequest) QueryResult {
				proof := owner.Proof()
				coverage := owner.CoverageAt(ctx, after, before, proof)
				return QueryResult{
					Response: funcapi.RawResponse(map[string]any{"status": 200, "dns_coverage": coverage}),
					Window:   true,
					Proof:    proof,
					After:    after,
					Before:   before,
				}
			})
		})
		stop := startStore(t, s)
		defer stop()
		run := s.Begin(defaultPolicy())
		after = clock.afterWarmup()
		before = clock.step(time.Second)
		time.Sleep(7 * time.Second)
		run.checkpointAt(before, dns.Stats{})
		synctest.Wait()
		query := func() Coverage {
			resp := s.Query(t.Context(), funcapi.RawMethodRequest{
				Method:      QueryMethod,
				Permissions: "0x13",
			})
			return resp.Response.RawResponse["dns_coverage"].(Coverage)
		}
		require.Equal(t, StateVerified, query().State)

		clock.step(750 * time.Millisecond)
		require.Equal(t, StateVerified, query().State)
		// Two queries can observe both ends of a rollback with no intervening
		// capture sample. A quiet checkpoint in the repeated range proves nothing.
		revisit := clock.step(-400 * time.Millisecond)
		require.Equal(t, StateUnknown, query().State)
		run.checkpointAt(clock.step(200*time.Millisecond), dns.Stats{})
		synctest.Wait()
		after, before = revisit, revisit+1
		require.NotEqual(t, StateVerified, query().State)
		// The last query also saw the rollback. Flush that observation
		// before extending the next clean interval.
		time.Sleep(2 * time.Second)
		after = clock.step(time.Second)
		run.checkpointAt(after, dns.Stats{})
		before = clock.step(time.Second)
		run.checkpointAt(before, dns.Stats{})
		synctest.Wait()
		require.Equal(t, StateVerified, query().State)

		clock.step(-time.Second)
		require.Equal(t, StateUnknown, query().State)
		require.Empty(t, s.Proof())
		clock.step(time.Second)
		run.checkpointAt(before, dns.Stats{})
		synctest.Wait()
		require.NotEqual(t, StateVerified, query().State)

		time.Sleep(2 * time.Second)
		after, before = before+1, clock.step(2*time.Second)
		run.checkpointAt(before, dns.Stats{})
		synctest.Wait()
		require.Equal(t, StateVerified, query().State)

		// A reply advances the high-water mark beyond the last checkpoint.
		// The query observes a repeat before the next checkpoint arrives.
		prior := before
		high := clock.step(2 * time.Second)
		run.Record(transaction(high, "clock.example"))
		repeated := clock.step(-time.Second)
		require.Equal(t, StateUnknown, query().State)
		require.Empty(t, s.Proof())
		// Checkpoints during the repeat must retain the first observation.
		for range 2 {
			run.checkpointAt(clock.step(250*time.Millisecond), dns.Stats{})
			synctest.Wait()
		}
		time.Sleep(3 * time.Second)
		run.checkpointAt(clock.step(1500*time.Millisecond), dns.Stats{})
		synctest.Wait()
		require.NotEqual(t, StateVerified, query().State)
		after, before = prior, repeated
		require.Equal(t, ReasonNoCheckpoint, query().Reason)
		after, before = repeated, repeated+1
		require.Equal(t, ReasonClockOverlap, query().Reason)
	})
}

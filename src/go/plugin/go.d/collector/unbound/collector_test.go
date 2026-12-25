// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		configure func(*Collector)
		wantErr   string
	}{
		"without TLS": {
			configure: func(c *Collector) { c.UseTLS = false },
		},
		"a Unix socket ignores TLS": {
			configure: func(c *Collector) { c.Address = "/run/unbound.ctl" },
		},
		"TLS without a certificate": {
			configure: func(c *Collector) { c.TLSCert = "" },
			wantErr:   "TLS needs both 'tls_cert' and 'tls_key'",
		},
		"TLS without a key": {
			configure: func(c *Collector) { c.TLSKey = "" },
			wantErr:   "TLS needs both 'tls_cert' and 'tls_key'",
		},
		"TLS certificate that cannot be read": {
			configure: func(c *Collector) { c.TLSCert = "testdata/missing.pem" },
			wantErr:   "testdata/missing.pem",
		},
		"remote control disabled in unbound.conf": {
			configure: func(c *Collector) { c.ConfPath = "testdata/unbound_disabled.conf" },
			wantErr:   "remote control is disabled in 'testdata/unbound_disabled.conf'",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.ConfPath = ""
			tc.configure(c)
			err := c.Init(t.Context())
			if tc.wantErr != "" {
				assert.ErrorContains(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Check(t *testing.T) {
	for name, cumulative := range map[string]bool{
		"polls reset the counters": false,
		"cumulative counters":      true,
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeUnbound(t, "total.num.queries=1\n")
			c := newTestCollector(t, server, cumulative)
			require.NoError(t, c.Check(t.Context()))
			assert.Equal(t, []string{"UBCT1 stats_noreset"}, server.received())
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		reply string
		want  map[string]metrix.SampleValue
	}{
		"one thread has the same statistics as the totals": {
			reply: "thread0.num.queries=5\ntotal.num.queries=5\ntime.up=88.434983\n",
			want: map[string]metrix.SampleValue{
				"total.num.queries": 5,
				"time.up":           88.434983,
			},
		},
		"several threads": {
			reply: "thread0.num.queries=2\nthread0.recursion.time.avg=0.5\n" +
				"thread1.num.queries=3\nthread1.recursion.time.avg=0.25\n" +
				"thread10.num.queries=4\nthread10.recursion.time.avg=0\n" +
				"total.num.queries=9\ntotal.recursion.time.avg=0.375\n",
			want: map[string]metrix.SampleValue{
				"thread0.num.queries":         2,
				"thread0.recursion.time.avg":  500,
				"thread1.num.queries":         3,
				"thread1.recursion.time.avg":  250,
				"thread10.num.queries":        4,
				"thread10.recursion.time.avg": 0,
				"total.num.queries":           9,
				"total.recursion.time.avg":    375,
			},
		},
		"averages in thousandths": {
			reply: "total.requestlist.avg=0.5\ntotal.requestlist.max=6\ntotal.recursion.time.median=0.125\n",
			want: map[string]metrix.SampleValue{
				"total.requestlist.avg":       500,
				"total.requestlist.max":       6,
				"total.recursion.time.median": 125,
			},
		},
		"extended statistics": {
			reply: "total.num.queries=4\nmem.cache.rrset=178642\nmsg.cache.count=81\n" +
				"num.query.type.AAAA=3\nnum.query.type.TYPE65400=1\nnum.query.class.IN=4\n" +
				"num.query.opcode.QUERY=4\nnum.query.flags.RD=4\n" +
				"num.answer.rcode.NOERROR=4\nnum.answer.rcode.nodata=1\n",
			want: map[string]metrix.SampleValue{
				"total.num.queries":                4,
				"mem.cache.rrset":                  178642,
				"msg.cache.count":                  81,
				`num.query.type{name="AAAA"}`:      3,
				`num.query.type{name="TYPE65400"}`: 1,
				`num.query.class{name="IN"}`:       4,
				`num.query.opcode{name="QUERY"}`:   4,
				"num.query.flags.RD":               4,
				`num.answer.rcode{name="NOERROR"}`: 4,
				`num.answer.rcode{name="nodata"}`:  1,
			},
		},
		"statistics without charts": {
			reply: "thread0.query.queue_time_us.max=7\nthreads.num.queries=1\ntotal.num.queries=4\n" +
				"total.num.queries_timed_out=1\ntime.now=1574094836.941149\nhistogram.000000.000000.to.000000.000001=1\n" +
				"num.query.tcp=1\nnum.answer.secure=1\n",
			want: map[string]metrix.SampleValue{"total.num.queries": 4},
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeUnbound(t, tc.reply)
			c := newTestCollector(t, server, false)
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, []string{"UBCT1 stats"}, server.received())
		})
	}
}

// Unbound omits the DNS counts that are zero. Cumulative counters come with averages since the start of Unbound, which
// say nothing about a poll without new cache misses.
func TestCollector_CollectModes(t *testing.T) {
	const (
		busy = "total.num.queries=9\ntotal.num.cachemiss=3\ntotal.requestlist.avg=2\ntotal.recursion.time.avg=0.5\n" +
			"total.recursion.time.median=0.25\nnum.query.type.A=8\nnum.query.type.MX=1\nnum.answer.rcode.NOERROR=9\n"
		onlyCacheHits = "total.num.queries=10\ntotal.num.cachemiss=3\ntotal.requestlist.avg=2\n" +
			"total.recursion.time.avg=0.5\ntotal.recursion.time.median=0.25\nnum.query.type.A=9\nnum.query.type.MX=1\n" +
			"num.answer.rcode.NOERROR=10\n"
		idle = "total.num.queries=0\ntotal.num.cachemiss=0\ntotal.requestlist.avg=0\ntotal.recursion.time.avg=0.000000\n" +
			"total.recursion.time.median=0\nnum.answer.rcode.NOERROR=0\n"
		notExtended = "total.num.queries=2\n"
	)
	type series = map[string]metrix.SampleValue
	want := map[string]series{
		busy: {
			"total.num.queries": 9, "total.num.cachemiss": 3, "total.requestlist.avg": 2000,
			"total.recursion.time.avg": 500, "total.recursion.time.median": 250,
			`num.query.type{name="A"}`: 8, `num.query.type{name="MX"}`: 1, `num.answer.rcode{name="NOERROR"}`: 9,
		},
		onlyCacheHits: {
			"total.num.queries": 10, "total.num.cachemiss": 3, "total.requestlist.avg": 0,
			"total.recursion.time.avg": 0, "total.recursion.time.median": 0,
			`num.query.type{name="A"}`: 9, `num.query.type{name="MX"}`: 1, `num.answer.rcode{name="NOERROR"}`: 10,
		},
		idle: {
			"total.num.queries": 0, "total.num.cachemiss": 0, "total.requestlist.avg": 0,
			"total.recursion.time.avg": 0, "total.recursion.time.median": 0,
			`num.query.type{name="A"}`: 0, `num.query.type{name="MX"}`: 0, `num.answer.rcode{name="NOERROR"}`: 0,
		},
		notExtended: {"total.num.queries": 2},
	}

	for name, tc := range map[string]struct {
		cumulative  bool
		replies     []string // the first one is for the check
		wantCommand string
	}{
		"polls reset the counters": {
			replies:     []string{busy, busy, idle, busy, notExtended, idle},
			wantCommand: "UBCT1 stats",
		},
		"cumulative counters": {
			cumulative: true,
			// Unbound restarts before the idle reply.
			replies:     []string{busy, onlyCacheHits, idle, busy, onlyCacheHits, notExtended, idle},
			wantCommand: "UBCT1 stats_noreset",
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeUnbound(t, tc.replies[0])
			c := newTestCollector(t, server, tc.cumulative)
			require.NoError(t, c.Check(t.Context()))
			for i, reply := range tc.replies[1:] {
				server.setReply(reply)
				got, err := collecttest.CollectScalarSeries(c)
				require.NoError(t, err)
				assert.Equal(t, want[reply], got, "poll %d", i+1)
			}
			for _, command := range server.received()[1:] {
				assert.Equal(t, tc.wantCommand, command)
			}
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	for name, tc := range map[string]struct {
		reply   string
		wantErr string
	}{
		"rejected command":      {reply: "error version mismatch\n", wantErr: `unexpected reply: "error version mismatch"`},
		"no reply":              {reply: "", wantErr: "the reply has no statistics"},
		"no charted statistics": {reply: "histogram.000000.000000.to.000000.000001=1\n", wantErr: "the reply has no statistics"},
		"text after statistics": {reply: "total.num.queries=1\nerror out of memory\n", wantErr: "error out of memory"},
		"value is not a number": {reply: "total.num.queries=many\n", wantErr: `unexpected value: "total.num.queries=many"`},
		"value is not finite":   {reply: "total.num.queries=Inf\n", wantErr: `unexpected value: "total.num.queries=Inf"`},
		"average is not finite": {
			reply:   "total.requestlist.avg=1e308\n",
			wantErr: `unexpected value: "total.requestlist.avg=1e308"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			server := newFakeUnbound(t, tc.reply)
			c := newTestCollector(t, server, false)
			assert.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, tc.wantErr)

			server.setReply("total.num.queries=1\n")
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]metrix.SampleValue{"total.num.queries": 1}, got)
		})
	}

	t.Run("connection refused", func(t *testing.T) {
		server := newFakeUnbound(t, "total.num.queries=1\n")
		c := newTestCollector(t, server, false)
		require.NoError(t, server.listener.Close())
		assert.ErrorContains(t, c.Check(t.Context()), "read the Unbound statistics")
	})

	t.Run("canceled", func(t *testing.T) {
		server := newFakeUnbound(t, "total.num.queries=1\n")
		c := newTestCollector(t, server, false)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.ErrorIs(t, c.Check(ctx), context.Canceled)
		assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
		assert.Empty(t, server.received())
	})

	t.Run("canceled during the read", func(t *testing.T) {
		server := newFakeUnbound(t, "total.num.queries=1\n")
		c := newTestCollector(t, server, false)
		ctx, cancel := context.WithCancel(t.Context())
		server.onCommand = cancel
		assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	})
}

// fakeUnbound is a remote control interface without TLS.
type fakeUnbound struct {
	listener  net.Listener
	onCommand func()

	mu       sync.Mutex
	reply    string
	commands []string
}

func newFakeUnbound(t *testing.T, reply string) *fakeUnbound {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	server := &fakeUnbound{
		listener:  listener,
		onCommand: func() {},
		reply:     reply,
	}
	go server.serve()
	return server
}

func (s *fakeUnbound) serve() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.handle(conn)
	}
}

// handle closes the connection after its reply, like Unbound.
func (s *fakeUnbound) handle(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	command, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.commands = append(s.commands, strings.TrimSuffix(command, "\n"))
	s.onCommand()
	_, _ = io.WriteString(conn, s.reply)
}

func (s *fakeUnbound) setReply(reply string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reply = reply
}

func (s *fakeUnbound) received() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.commands
}

func newTestCollector(t *testing.T, server *fakeUnbound, cumulative bool) *Collector {
	t.Helper()
	c := New()
	c.Address = server.listener.Addr().String()
	c.ConfPath = ""
	c.Timeout = confopt.Duration(30 * time.Second) // for slow machines
	c.Cumulative = cumulative
	c.UseTLS = false
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}

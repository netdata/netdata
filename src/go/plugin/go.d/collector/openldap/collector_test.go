// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/go-ldap/ldap/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	jsonData, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yamlData, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), jsonData, yamlData)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config  Config
		wantErr string
	}{
		"url and username": {
			config: Config{
				URL:      "ldap://127.0.0.1:389",
				Username: "cn=reader",
			},
		},
		"no url": {
			config: Config{
				Username: "cn=reader",
			},
			wantErr: "url is not set",
		},
		"no username": {
			config: Config{
				URL: "ldap://127.0.0.1:389",
			},
			wantErr: "username is not set",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = test.config
			err := c.Init(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCollector_Check(t *testing.T) {
	conn := newMockConn()
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	assert.Equal(t, mockCalls{connects: 1, searches: 2}, conn.calls)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq, "Check must not write metrics")
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		counters   []*ldap.Entry
		operations []*ldap.Entry
		want       map[string]float64
	}{
		"complete": {
			counters:   monitorCounters(),
			operations: monitorOperations(),
			want: map[string]float64{
				"monitor_current_connections":          11,
				"monitor_total_connections":            37,
				"monitor_bytes_sent":                   4294967297,
				"monitor_entries_sent":                 28,
				"monitor_referrals_sent":               4,
				"monitor_read_waiters":                 2,
				"monitor_write_waiters":                0,
				"monitor_initiated_operations":         98,
				"monitor_completed_operations":         28,
				"monitor_completed_bind_operations":    1,
				"monitor_completed_unbind_operations":  2,
				"monitor_completed_search_operations":  3,
				"monitor_completed_add_operations":     4,
				"monitor_completed_delete_operations":  5,
				"monitor_completed_modify_operations":  6,
				"monitor_completed_compare_operations": 7,
			},
		},
		"missing, malformed and unknown readings": {
			counters: []*ldap.Entry{
				counter("Current,cn=Connections", "invalid"),
				counter("Total,cn=Connections", "9223372036854775808"),
				counter("Bytes,cn=Statistics", "0"),
				counter("PDU,cn=Statistics", "66"),
				ldap.NewEntry("cn=Read,cn=Waiters,cn=Monitor", nil),
			},
			operations: []*ldap.Entry{
				operation("Bind", "11", "bad"),
				operation("Search", "", "7"),
				operation("Add", "5", "0"),
				operation("Extended", "42", "41"),
			},
			want: map[string]float64{
				"monitor_bytes_sent":                  0,
				"monitor_initiated_operations":        16,
				"monitor_completed_operations":        7,
				"monitor_completed_search_operations": 7,
				"monitor_completed_add_operations":    0,
			},
		},
		"a zero is the only reading": {
			operations: []*ldap.Entry{operation("Bind", "0", "")},
			want: map[string]float64{
				"monitor_initiated_operations": 0,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			conn := newMockConn()
			conn.counters, conn.operations = test.counters, test.operations
			c := newTestCollector(t, conn)
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, test.want, readings(c))
			// Every chart exists from the first poll, with gaps for the missing readings.
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectKeepsConnection(t *testing.T) {
	conn := newMockConn()
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	conn.counters = []*ldap.Entry{counter("Current,cn=Connections", "12")}
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, 12.0, readings(c)["monitor_current_connections"], "Collect must read the server again after Check")
	assert.Equal(t, mockCalls{connects: 1, searches: 4}, conn.calls)

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, mockCalls{connects: 1, searches: 4, disconnects: 1}, conn.calls)
}

func TestCollector_Failure(t *testing.T) {
	methods := map[string]func(context.Context, *Collector) error{
		"Check":   func(ctx context.Context, c *Collector) error { return c.Check(ctx) },
		"Collect": collectCycle,
	}
	tests := map[string]struct {
		prepare    func(*mockConn)
		wantErr    string
		wantPublic string
		wantCalls  mockCalls
	}{
		"connect": {
			prepare:   func(m *mockConn) { m.connectErr = errors.New("dial failed") },
			wantErr:   "dial failed",
			wantCalls: mockCalls{connects: 1},
		},
		"counter search": {
			prepare:   func(m *mockConn) { m.failSearch = "cn=Monitor" },
			wantErr:   "search cn=Monitor failed",
			wantCalls: mockCalls{connects: 1, searches: 1, disconnects: 1},
		},
		"operation search": {
			prepare:   func(m *mockConn) { m.failSearch = "cn=Operations,cn=Monitor" },
			wantErr:   "search cn=Operations,cn=Monitor failed",
			wantCalls: mockCalls{connects: 1, searches: 2, disconnects: 1},
		},
		"no entries": {
			prepare:    func(m *mockConn) { m.counters, m.operations = nil, nil },
			wantErr:    "no metrics collected",
			wantPublic: "no metrics collected",
			wantCalls:  mockCalls{connects: 1, searches: 2},
		},
		"no usable readings": {
			prepare: func(m *mockConn) {
				m.counters = []*ldap.Entry{counter("Current,cn=Connections", "bad"), counter("Unknown", "1")}
				m.operations = []*ldap.Entry{operation("Bind", "", "invalid"), operation("Extended", "5", "4")}
			},
			wantErr:    "no metrics collected",
			wantPublic: "no metrics collected",
			wantCalls:  mockCalls{connects: 1, searches: 2},
		},
	}
	for name, test := range tests {
		for method, run := range methods {
			t.Run(name+"/"+method, func(t *testing.T) {
				conn := newMockConn()
				test.prepare(conn)
				c := newTestCollector(t, conn)
				err := run(t.Context(), c)
				require.ErrorContains(t, err, test.wantErr)
				public, _ := dyncfg.PublicMessage(err)
				assert.Equal(t, test.wantPublic, public)
				assert.Equal(t, test.wantCalls, conn.calls)
				assert.Empty(t, readings(c))
			})
		}
	}
}

func TestCollector_CollectReconnectsAfterFailedSearch(t *testing.T) {
	first, second := newMockConn(), newMockConn()
	c := newTestCollector(t, first)
	require.NoError(t, collectCycle(t.Context(), c))
	first.failSearch = "cn=Operations,cn=Monitor"
	require.Error(t, collectCycle(t.Context(), c))

	second.counters = []*ldap.Entry{counter("Current,cn=Connections", "802")}
	c.newConn = func(Config) ldapConn { return second }
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, 802.0, readings(c)["monitor_current_connections"])
	assert.Equal(t, mockCalls{connects: 1, searches: 4, disconnects: 1}, first.calls)
	assert.Equal(t, mockCalls{connects: 1, searches: 2}, second.calls)
}

func TestCollector_CollectCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := newMockConn()
	conn.onSearch = cancel
	c := newTestCollector(t, conn)
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Equal(t, mockCalls{connects: 1, searches: 1}, conn.calls)
	assert.Empty(t, readings(c))
}

func newTestCollector(t *testing.T, conn ldapConn) *Collector {
	t.Helper()
	c := New()
	c.Username = "cn=reader"
	c.newConn = func(Config) ldapConn { return conn }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	if !ok {
		return errors.New("expected a cycle-managed store")
	}
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// readings returns the values of the last successful poll, without the missing ones.
func readings(c *Collector) map[string]float64 {
	got := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		if !math.IsNaN(value) {
			got[name] = value
		}
	})
	return got
}

func monitorCounters() []*ldap.Entry {
	return []*ldap.Entry{
		counter("Current,cn=Connections", "11"),
		counter("Total,cn=Connections", "37"),
		counter("Bytes,cn=Statistics", "4294967297"),
		counter("Entries,cn=Statistics", "28"),
		counter("Referrals,cn=Statistics", "4"),
		counter("Read,cn=Waiters", "2"),
		counter("Write,cn=Waiters", "0"),
	}
}

func monitorOperations() []*ldap.Entry {
	return []*ldap.Entry{
		operation("Bind", "11", "1"),
		operation("Unbind", "12", "2"),
		operation("Search", "13", "3"),
		operation("Add", "14", "4"),
		operation("Delete", "15", "5"),
		operation("Modify", "16", "6"),
		operation("Compare", "17", "7"),
	}
}

func counter(dn, value string) *ldap.Entry {
	return ldap.NewEntry("cn="+dn+",cn=Monitor", map[string][]string{
		"monitorCounter": {value},
	})
}

func operation(name, initiated, completed string) *ldap.Entry {
	return ldap.NewEntry("cn="+name+",cn=Operations,cn=Monitor", map[string][]string{
		"monitorOpInitiated": {initiated},
		"monitorOpCompleted": {completed},
	})
}

// mockConn answers a search with the entries of the requested object class, as slapd does.
type mockConn struct {
	counters   []*ldap.Entry
	operations []*ldap.Entry
	connectErr error
	failSearch string // base DN
	onSearch   func()
	calls      mockCalls
}

type mockCalls struct {
	connects, searches, disconnects int
}

func newMockConn() *mockConn {
	return &mockConn{
		counters:   monitorCounters(),
		operations: monitorOperations(),
	}
}

func (m *mockConn) connect(context.Context) error {
	m.calls.connects++
	return m.connectErr
}

func (m *mockConn) disconnect() {
	m.calls.disconnects++
}

func (m *mockConn) search(req *ldap.SearchRequest) ([]*ldap.Entry, error) {
	m.calls.searches++
	if m.onSearch != nil {
		m.onSearch()
	}
	if req.BaseDN == m.failSearch {
		return nil, fmt.Errorf("search %s failed", req.BaseDN)
	}
	switch {
	case isSubtreeSearch(req, "cn=Monitor", "(objectClass=monitorCounterObject)", "monitorCounter"):
		return m.counters, nil
	case isSubtreeSearch(req, "cn=Operations,cn=Monitor", "(objectClass=monitorOperation)",
		"monitorOpInitiated", "monitorOpCompleted"):
		return m.operations, nil
	}
	return nil, fmt.Errorf("unexpected search: %+v", req)
}

func isSubtreeSearch(req *ldap.SearchRequest, baseDN, filter string, attributes ...string) bool {
	return req.BaseDN == baseDN &&
		req.Scope == ldap.ScopeWholeSubtree &&
		req.Filter == filter &&
		slices.Equal(req.Attributes, attributes)
}

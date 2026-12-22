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
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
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
		prepare func(*Collector)
		wantErr string
	}{
		"default without username": {
			prepare: func(*Collector) {},
			wantErr: "username",
		},
		"missing URL": {
			prepare: func(c *Collector) {
				c.Username = "cn=reader"
				c.URL = ""
			},
			wantErr: "url",
		},
		"configured": {
			prepare: func(c *Collector) { c.Username = "cn=reader" },
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			test.prepare(c)
			err := c.Init(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context())

	conn := fullMonitor()
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, conn.disconnects)
}

func TestCollector_Collect(t *testing.T) {
	conn := fullMonitor()
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	assert.Equal(t, 2, conn.searches)

	// A scheduled poll reads the server again, even when Check already saw this field.
	conn.counters[0] = counter("Current,cn=Connections", "12")
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, 1, conn.connects)
	assert.Equal(t, 4, conn.searches)
	assert.Zero(t, conn.disconnects)

	assert.Equal(t, map[string]float64{
		"monitor_current_connections":          12,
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
	}, readings(c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, conn.disconnects)
}

func TestCollector_PartialResults(t *testing.T) {
	conn := fullMonitor()
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	var dimensions int
	for _, chart := range charts {
		dimensions += len(chart.Dimensions)
	}

	conn.counters = []*ldap.Entry{
		counter("Current,cn=Connections", "invalid"),
		counter("Bytes,cn=Statistics", "0"),
		counter("Total,cn=Connections", "9223372036854775808"),
		ldap.NewEntry("cn=Read,cn=Waiters,cn=Monitor", nil),
	}
	conn.operations = []*ldap.Entry{
		operation("Bind", "11", "bad"),
		operation("Search", "", "7"),
		operation("Add", "5", "0"),
		operation("Extended", "42", "41"),
	}
	plan := collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, map[string]float64{
		"monitor_bytes_sent":                  0,
		"monitor_initiated_operations":        16,
		"monitor_completed_operations":        7,
		"monitor_completed_search_operations": 7,
		"monitor_completed_add_operations":    0,
	}, readings(c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assertPlanReadings(t, plan, dimensions, []int64{0, 0, 7, 7, 16})

	// Keep only a real zero in the initiated total, past the default chart and series expiry.
	conn.counters = nil
	conn.operations = []*ldap.Entry{operation("Bind", "0", "")}
	for range 12 {
		plan = collecttest.CollectPlan(t, c, engine)
		assertPlanReadings(t, plan, dimensions, []int64{0})
	}
	assert.Equal(t, map[string]float64{"monitor_initiated_operations": 0}, readings(c))

	conn.operations = []*ldap.Entry{operation("Search", "", "3")}
	plan = collecttest.CollectPlan(t, c, engine)
	assertPlanReadings(t, plan, dimensions, []int64{3, 3})
	assert.Equal(t, map[string]float64{
		"monitor_completed_operations":        3,
		"monitor_completed_search_operations": 3,
	}, readings(c))
}

// Every static dimension must receive either a reading or an explicit gap.
func assertPlanReadings(t *testing.T, plan chartengine.Plan, dimensions int, want []int64) {
	t.Helper()
	var got []int64
	var gaps int
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
			t.Errorf("partial reply removed a static definition: %v", a)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if v.IsEmpty {
					gaps++
				} else {
					got = append(got, v.Int64)
				}
			}
		}
	}
	assert.ElementsMatch(t, want, got)
	assert.Equal(t, dimensions-len(want), gaps)
}

func readings(c *Collector) map[string]float64 {
	got := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		if !math.IsNaN(value) {
			got[name] = value
		}
	})
	return got
}

func TestCollector_Failures(t *testing.T) {
	tests := map[string]struct {
		prepare         func(*mockLDAP)
		wantErr         string
		wantDisconnects int
		wantSearches    int
	}{
		"connect": {
			prepare: func(m *mockLDAP) { m.connectErr = errors.New("dial failed") },
			wantErr: "dial failed",
		},
		"counter search": {
			prepare:         func(m *mockLDAP) { m.failSearch = "cn=Monitor" },
			wantErr:         "search cn=Monitor",
			wantDisconnects: 1,
			wantSearches:    1,
		},
		"operation search after successful counter search": {
			prepare:         func(m *mockLDAP) { m.failSearch = "cn=Operations,cn=Monitor" },
			wantErr:         "search cn=Operations,cn=Monitor",
			wantDisconnects: 1,
			wantSearches:    2,
		},
		"empty": {
			prepare:      func(m *mockLDAP) { m.counters, m.operations = nil, nil },
			wantErr:      "no metrics collected",
			wantSearches: 2,
		},
		"no usable readings": {
			prepare: func(m *mockLDAP) {
				m.counters = []*ldap.Entry{counter("Current,cn=Connections", "bad"), counter("Unknown", "1")}
				m.operations = []*ldap.Entry{operation("Bind", "", "invalid"), operation("Extended", "5", "4")}
			},
			wantErr:      "no metrics collected",
			wantSearches: 2,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			conn := fullMonitor()
			test.prepare(conn)
			c := newTestCollector(t, conn)
			require.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			assert.Equal(t, test.wantSearches, conn.searches)
			assert.Equal(t, test.wantDisconnects, conn.disconnects)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			require.ErrorContains(t, collectCycle(t.Context(), c), test.wantErr)
			assert.Equal(t, 2*test.wantDisconnects, conn.disconnects)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
			assert.Empty(t, readings(c))
		})
	}
}

func TestCollector_Reconnect(t *testing.T) {
	first := fullMonitor()
	second := fullMonitor()
	c := newTestCollector(t, first)
	require.NoError(t, collectCycle(t.Context(), c))
	first.failSearch = "cn=Operations,cn=Monitor"
	first.counters[0] = counter("Current,cn=Connections", "801")
	require.Error(t, collectCycle(t.Context(), c))
	assert.Equal(t, 1, first.disconnects)
	assert.Equal(t, uint64(1), c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	second.counters[0] = counter("Current,cn=Connections", "802")
	c.newConn = func(Config) ldapConn { return second }
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, 1, second.connects)
	assert.Equal(t, 802.0, readings(c)["monitor_current_connections"])
	c.Cleanup(t.Context())
	assert.Equal(t, 1, second.disconnects)
}

func TestCollector_CancelBetweenSearches(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := fullMonitor()
	conn.afterCounters = cancel
	c := newTestCollector(t, conn)
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Equal(t, 1, conn.searches)
	assert.Empty(t, readings(c))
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

func newTestCollector(t *testing.T, conn *mockLDAP) *Collector {
	t.Helper()
	c := New()
	c.Username = "cn=reader"
	c.newConn = func(Config) ldapConn { return conn }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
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

func fullMonitor() *mockLDAP {
	return &mockLDAP{
		counters: []*ldap.Entry{
			counter("Current,cn=Connections", "11"),
			counter("Total,cn=Connections", "37"),
			counter("Bytes,cn=Statistics", "4294967297"),
			counter("Entries,cn=Statistics", "28"),
			counter("Referrals,cn=Statistics", "4"),
			counter("Read,cn=Waiters", "2"),
			counter("Write,cn=Waiters", "0"),
		},
		operations: []*ldap.Entry{
			operation("Bind", "11", "1"),
			operation("Unbind", "12", "2"),
			operation("Search", "13", "3"),
			operation("Add", "14", "4"),
			operation("Delete", "15", "5"),
			operation("Modify", "16", "6"),
			operation("Compare", "17", "7"),
		},
	}
}

type mockLDAP struct {
	counters, operations            []*ldap.Entry
	connectErr                      error
	failSearch                      string
	afterCounters                   func()
	connects, searches, disconnects int
}

func (m *mockLDAP) connect(context.Context) error {
	m.connects++
	return m.connectErr
}

func (m *mockLDAP) disconnect() error {
	m.disconnects++
	return nil
}

func (m *mockLDAP) search(req *ldap.SearchRequest) (*ldap.SearchResult, error) {
	m.searches++
	if req.BaseDN == m.failSearch {
		return nil, errors.New("search failed")
	}
	if req.Scope != ldap.ScopeWholeSubtree {
		return nil, fmt.Errorf("unexpected scope: %d", req.Scope)
	}
	switch req.BaseDN {
	case "cn=Monitor":
		if req.Filter == "(objectclass=monitorCounterObject)" && slices.Equal(req.Attributes, []string{"monitorCounter"}) {
			if m.afterCounters != nil {
				m.afterCounters()
			}
			return &ldap.SearchResult{Entries: m.counters}, nil
		}
	case "cn=Operations,cn=Monitor":
		if req.Filter == "(objectclass=monitorOperation)" &&
			slices.Equal(req.Attributes, []string{"monitorOpInitiated", "monitorOpCompleted"}) {
			return &ldap.SearchResult{Entries: m.operations}, nil
		}
	}
	return nil, fmt.Errorf("unexpected LDAP search: %+v", req)
}

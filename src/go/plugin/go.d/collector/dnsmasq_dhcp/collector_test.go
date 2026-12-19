// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

const (
	testLeasesPath = "testdata/dnsmasq.leases"
	testConfPath   = "testdata/dnsmasq.conf"
	testConfDir    = "testdata/dnsmasq.d"
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		path    string
		wantErr bool
	}{
		"lease file":   {path: testLeasesPath},
		"empty path":   {wantErr: true},
		"missing file": {path: testLeasesPath + "!", wantErr: true},
		"directory":    {path: testConfDir, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.LeasesPath = tc.path
			err := c.Init(t.Context())
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	c := New()
	c.LeasesPath = testLeasesPath
	c.ConfPath = testConfPath
	c.ConfDir = testConfDir
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	want := map[string]float64{
		"ipv4_dhcp_ranges": 6,
		"ipv6_dhcp_ranges": 5,
		"ipv4_dhcp_hosts":  6,
		"ipv6_dhcp_hosts":  5,
	}
	// Each fixture range contains exactly 100 addresses.
	for network, allocated := range map[string]float64{
		"1230::1-1230::64":              7,
		"1231::1-1231::64":              1,
		"1232::1-1232::64":              1,
		"1233::1-1233::64":              1,
		"1234::1-1234::64":              1,
		"192.168.0.1-192.168.0.100":     6,
		"192.168.1.1-192.168.1.100":     5,
		"192.168.2.1-192.168.2.100":     4,
		"192.168.3.1-192.168.3.100":     1,
		"192.168.4.1-192.168.4.100":     1,
		"192.168.200.1-192.168.200.100": 1,
	} {
		labels := fmt.Sprintf(`{dhcp_range=%q}`, network)
		want["dhcp_range_allocated_leases"+labels] = allocated
		want["dhcp_range_utilization"+labels] = allocated
	}

	// A snapshot store needs fresh observations even on consecutive cache hits.
	for range 2 {
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_NoRanges(t *testing.T) {
	c := New()
	c.LeasesPath = testLeasesPath
	c.ConfPath = "testdata/dnsmasq3.conf"
	c.ConfDir = ""
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"ipv4_dhcp_ranges": 0,
		"ipv6_dhcp_ranges": 0,
		"ipv4_dhcp_hosts":  0,
		"ipv6_dhcp_hosts":  0,
	}, got)
}

const (
	testRange = "dhcp-range=192.0.2.1,192.0.2.3,12h\n"
	testLease = "1560300536 02:00:00:00:00:01 192.0.2.2 host *\n"
)

func newFileCollector(t *testing.T, config, leases string) *Collector {
	t.Helper()
	dir := t.TempDir()
	c := New()
	c.ConfPath = filepath.Join(dir, "dnsmasq.conf")
	c.ConfDir = ""
	c.LeasesPath = filepath.Join(dir, "dnsmasq.leases")
	require.NoError(t, os.WriteFile(c.ConfPath, []byte(config), 0600))
	require.NoError(t, os.WriteFile(c.LeasesPath, []byte(leases), 0600))
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func TestCollector_HostOnlyRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const config = testRange + "dhcp-range=192.0.2.2,192.0.2.4,12h\n"
		c := newFileCollector(t, config, testLease)
		require.NoError(t, c.Check(t.Context()))
		before, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, float64(33), before[`dhcp_range_utilization{dhcp_range="192.0.2.1-192.0.2.3"}`])

		// Static hosts and leases both count, each in the first matching range only.
		require.NoError(t, os.WriteFile(c.ConfPath, []byte(config+"dhcp-host=host,192.0.2.2\n"), 0600))
		unchanged, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, before, unchanged)

		time.Sleep(time.Minute + time.Second)
		after, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, map[string]float64{
			"ipv4_dhcp_ranges": 2,
			"ipv6_dhcp_ranges": 0,
			"ipv4_dhcp_hosts":  1,
			"ipv6_dhcp_hosts":  0,
			`dhcp_range_allocated_leases{dhcp_range="192.0.2.1-192.0.2.3"}`: 2,
			`dhcp_range_utilization{dhcp_range="192.0.2.1-192.0.2.3"}`:      67,
			`dhcp_range_allocated_leases{dhcp_range="192.0.2.2-192.0.2.4"}`: 0,
			`dhcp_range_utilization{dhcp_range="192.0.2.2-192.0.2.4"}`:      0,
		}, after)
	})
}

func TestCollector_RangeLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newFileCollector(t, testRange, testLease)
		engine := collecttest.NewChartEngine(t, c)
		chartsForRange := func(plan chartengine.Plan) []string {
			var ids []string
			for _, action := range plan.Actions {
				created, ok := action.(chartengine.CreateChartAction)
				if ok && created.Labels["dhcp_range"] == "192.0.2.1-192.0.2.3" {
					ids = append(ids, created.ChartID)
				}
			}
			return ids
		}
		ids := chartsForRange(collecttest.CollectPlan(t, c, engine))
		require.NotEmpty(t, ids)

		require.NoError(t, os.WriteFile(c.ConfPath, nil, 0600))
		time.Sleep(time.Minute + time.Second)
		// Stay absent beyond both chart expiry and metric retention.
		for poll := 1; poll <= 12; poll++ {
			if poll == 4 {
				// A failed poll must not shorten the five-success grace period.
				require.NoError(t, os.Rename(c.LeasesPath, c.LeasesPath+".old"))
				_, err := collecttest.CollectScalarSeries(c)
				require.ErrorIs(t, err, os.ErrNotExist)
				require.NoError(t, os.Rename(c.LeasesPath+".old", c.LeasesPath))
			}
			plan := collecttest.CollectPlan(t, c, engine)
			var removed []string
			for _, action := range plan.Actions {
				switch a := action.(type) {
				case chartengine.UpdateChartAction:
					assert.NotContains(t, ids, a.ChartID)
				case chartengine.RemoveChartAction:
					removed = append(removed, a.ChartID)
				}
			}
			if poll == 5 {
				assert.ElementsMatch(t, ids, removed)
			} else {
				assert.Empty(t, removed)
			}
		}

		require.NoError(t, os.WriteFile(c.ConfPath, []byte(testRange), 0600))
		time.Sleep(time.Minute + time.Second)
		assert.ElementsMatch(t, ids, chartsForRange(collecttest.CollectPlan(t, c, engine)))
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	})
}

func TestCollector_LeaseReadFailure(t *testing.T) {
	c := newFileCollector(t, testRange, testLease)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	store := c.MetricStore()
	managed, ok := metrix.AsCycleManagedStore(store)
	require.True(t, ok)
	cycle := managed.CycleController()
	before := store.Read().CollectMeta().LastSuccessSeq

	// Do not cache a partial snapshot or its mtime on scanner failure.
	const marker = "private_lease_marker"
	bad := testLease + marker + strings.Repeat("x", 70000)
	changed := time.Unix(1700000000, 0)
	writeLeases := func(data string) {
		t.Helper()
		require.NoError(t, os.WriteFile(c.LeasesPath, []byte(data), 0600))
		require.NoError(t, os.Chtimes(c.LeasesPath, changed, changed))
	}
	writeLeases(bad)
	cycle.BeginCycle()
	err := c.Collect(t.Context())
	cycle.AbortCycle()
	require.Error(t, err)
	assert.NotContains(t, err.Error(), marker)
	assert.Equal(t, before, store.Read().CollectMeta().LastSuccessSeq)

	writeLeases("")
	collecttest.CollectPlan(t, c, engine)
	value, ok := store.Read().Value("dhcp_range_allocated_leases", metrix.Labels{"dhcp_range": "192.0.2.1-192.0.2.3"})
	require.True(t, ok)
	assert.Zero(t, value)
}

func TestCollector_LeasesDisappearAfterCheck(t *testing.T) {
	c := newFileCollector(t, testRange, testLease)
	require.NoError(t, c.Check(t.Context()))
	require.NoError(t, os.Rename(c.LeasesPath, c.LeasesPath+".old"))
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, os.ErrNotExist)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	assert.ErrorIs(t, c.Check(t.Context()), os.ErrNotExist)
}

func TestCollector_Canceled(t *testing.T) {
	c := newFileCollector(t, testRange, testLease)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
}

func TestCollector_parseDHCPRangeValue(t *testing.T) {
	tests := map[string]struct {
		input    string
		wantFail bool
	}{
		"ipv4": {
			input: "192.168.0.50,192.168.0.150,12h",
		},
		"ipv4 with netmask": {
			input: "192.168.0.50,192.168.0.150,255.255.255.0,12h",
		},
		"ipv4 with netmask and tag": {
			input: "set:red,1.1.1.50,1.1.2.150, 255.255.252.0",
		},
		"ipv4 with iface": {
			input: "enp3s0, 172.16.1.2, 172.16.1.254, 1h",
		},
		"ipv4 with iface 2": {
			input: "enp2s0.100, 192.168.100.2, 192.168.100.254, 1h",
		},
		"ipv4 static": {
			wantFail: true,
			input:    "192.168.0.0,static",
		},
		"ipv6": {
			input: "1234::2,1234::500",
		},
		"ipv6 slacc": {
			input: "1234::2,1234::500, slaac",
		},
		"ipv6 with with prefix length and lease time": {
			input: "1234::2,1234::500, 64, 12h",
		},
		"ipv6 ra-only": {
			wantFail: true,
			input:    "1234::,ra-only",
		},
		"ipv6 ra-names": {
			wantFail: true,
			input:    "1234::,ra-names",
		},
		"ipv6 ra-stateless": {
			wantFail: true,
			input:    "1234::,ra-stateless",
		},
		"invalid": {
			wantFail: true,
			input:    "192.168.0.0",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			v := parseDHCPRangeValue(test.input)

			if test.wantFail {
				assert.Emptyf(t, v, "parsing '%s' must fail", test.input)
			} else {
				assert.NotEmptyf(t, v, "parsing '%s' must not fail", test.input)
			}
		})
	}
}

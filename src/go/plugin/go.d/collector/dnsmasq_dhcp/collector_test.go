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
		"lease file": {path: testLeasesPath},
		"empty path": {wantErr: true},
		// Check reports a missing lease file, so that autodetection_retry can retry it.
		"missing file": {path: testLeasesPath + "!"},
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

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		path    string
		wantErr bool
	}{
		"lease file":   {path: testLeasesPath},
		"missing file": {path: testLeasesPath + "!", wantErr: true},
		"directory":    {path: testConfDir, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.LeasesPath = tc.path
			c.ConfPath = testConfPath
			c.ConfDir = testConfDir
			require.NoError(t, c.Init(t.Context()))
			err := c.Check(t.Context())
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
	assert.Equal(t, noRanges, got)
}

var noRanges = map[string]float64{
	"ipv4_dhcp_ranges": 0,
	"ipv6_dhcp_ranges": 0,
	"ipv4_dhcp_hosts":  0,
	"ipv6_dhcp_hosts":  0,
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

		// A static host counts without a lease, in the first matching range only.
		require.NoError(t, os.WriteFile(c.ConfPath, []byte(config+"dhcp-host=host,192.0.2.3\n"), 0600))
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

func TestCollector_StaticHostWithLease(t *testing.T) {
	// Dnsmasq writes a lease line for a static host that is online: the address counts once.
	c := newFileCollector(t, testRange+"dhcp-host=host,192.0.2.2\n", testLease)
	require.NoError(t, c.Check(t.Context()))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"ipv4_dhcp_ranges": 1,
		"ipv6_dhcp_ranges": 0,
		"ipv4_dhcp_hosts":  1,
		"ipv6_dhcp_hosts":  0,
		`dhcp_range_allocated_leases{dhcp_range="192.0.2.1-192.0.2.3"}`: 1,
		`dhcp_range_utilization{dhcp_range="192.0.2.1-192.0.2.3"}`:      33,
	}, got)
}

func TestCollector_LeaseRewriteWithSameModTime(t *testing.T) {
	// A rewritten lease file can have the modification time of the settled file that was counted, for example after
	// the clock is set back. The size tells them apart.
	c := newFileCollector(t, testRange, "")
	settled := time.Now().Add(-time.Hour)
	require.NoError(t, os.Chtimes(c.LeasesPath, settled, settled))
	require.NoError(t, c.Check(t.Context()))

	require.NoError(t, os.WriteFile(c.LeasesPath, []byte(testLease), 0600))
	require.NoError(t, os.Chtimes(c.LeasesPath, settled, settled))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, float64(1), got[`dhcp_range_allocated_leases{dhcp_range="192.0.2.1-192.0.2.3"}`])
}

func TestCollector_RecentLeaseFileIsCountedAgain(t *testing.T) {
	// A read that overlaps a Dnsmasq rewrite counts other content than the file ends up with, and the rewritten file
	// can keep the modification time and size seen before the read. The count of a recently modified file is not
	// reused.
	const leaseOutsideRange = "1560300536 02:00:00:00:00:01 192.0.2.9 host *\n"
	require.Len(t, leaseOutsideRange, len(testLease))
	c := newFileCollector(t, testRange, leaseOutsideRange)
	recent := time.Now()
	require.NoError(t, os.Chtimes(c.LeasesPath, recent, recent))
	require.NoError(t, c.Check(t.Context()))

	require.NoError(t, os.WriteFile(c.LeasesPath, []byte(testLease), 0600))
	require.NoError(t, os.Chtimes(c.LeasesPath, recent, recent))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, float64(1), got[`dhcp_range_allocated_leases{dhcp_range="192.0.2.1-192.0.2.3"}`])
}

func TestCollector_RejectedLeaseFileIsClosed(t *testing.T) {
	c := New()
	c.LeasesPath = t.TempDir()
	require.NoError(t, c.Init(t.Context()))
	openFiles := func() int {
		entries, err := os.ReadDir("/proc/self/fd")
		require.NoError(t, err)
		return len(entries)
	}

	before := openFiles()
	for range 3 {
		require.ErrorContains(t, c.Check(t.Context()), "is not a regular file")
	}
	assert.Equal(t, before, openFiles())
}

func TestCollector_RangeRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newFileCollector(t, testRange, testLease)
		require.NoError(t, c.Check(t.Context()))
		withRange, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)

		// The lease file stays unchanged: the range goes with the next configuration read.
		require.NoError(t, os.WriteFile(c.ConfPath, nil, 0600))
		time.Sleep(time.Minute + time.Second)
		withoutRange, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, noRanges, withoutRange)

		require.NoError(t, os.WriteFile(c.ConfPath, []byte(testRange), 0600))
		time.Sleep(time.Minute + time.Second)
		restored, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, withRange, restored)
	})
}

func TestCollector_OverlappingRanges(t *testing.T) {
	// Fourteen nested IPv4 ranges that all contain the lease, interleaved with IPv6 ranges, are enough to make an
	// unstable sort reorder the IPv4 ranges.
	var config strings.Builder
	want := map[string]float64{
		"ipv4_dhcp_ranges": 14,
		"ipv6_dhcp_ranges": 7,
		"ipv4_dhcp_hosts":  0,
		"ipv6_dhcp_hosts":  0,
	}
	for i := range 14 {
		if i%2 == 1 {
			fmt.Fprintf(&config, "dhcp-range=2001:db8:%x::1,2001:db8:%x::ff\n", i, i)
			labels := fmt.Sprintf(`{dhcp_range="2001:db8:%x::1-2001:db8:%x::ff"}`, i, i)
			want["dhcp_range_allocated_leases"+labels] = 0
			want["dhcp_range_utilization"+labels] = 0
		}
		fmt.Fprintf(&config, "dhcp-range=192.0.2.%d,192.0.2.%d\n", 10+i, 200-i)
		labels := fmt.Sprintf(`{dhcp_range="192.0.2.%d-192.0.2.%d"}`, 10+i, 200-i)
		want["dhcp_range_allocated_leases"+labels] = 0
		want["dhcp_range_utilization"+labels] = 0
	}
	// The lease counts only in the first range of the configuration: 1 of 191 addresses rounds to 1%.
	want[`dhcp_range_allocated_leases{dhcp_range="192.0.2.10-192.0.2.200"}`] = 1
	want[`dhcp_range_utilization{dhcp_range="192.0.2.10-192.0.2.200"}`] = 1

	c := newFileCollector(t, config.String(), "1560300536 02:00:00:00:00:01 192.0.2.100 host *\n")
	require.NoError(t, c.Check(t.Context()))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestCollector_LeaseReadFailure(t *testing.T) {
	c := newFileCollector(t, testRange, testLease)
	require.NoError(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	before := c.MetricStore().Read().CollectMeta().LastSuccessSeq

	// Do not cache a partial snapshot or its mtime on scanner failure.
	const marker = "private_lease_marker"
	changed := time.Unix(1700000000, 0)
	writeLeases := func(data string) {
		t.Helper()
		require.NoError(t, os.WriteFile(c.LeasesPath, []byte(data), 0600))
		require.NoError(t, os.Chtimes(c.LeasesPath, changed, changed))
	}
	writeLeases(testLease + marker + strings.Repeat("x", 70000))
	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	collecttest.AssertErrorOmits(t, err, marker)
	assert.Equal(t, before, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	writeLeases("")
	_, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	value, ok := c.MetricStore().
		Read().
		Value("dhcp_range_allocated_leases", metrix.Labels{
			"dhcp_range": "192.0.2.1-192.0.2.3",
		})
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

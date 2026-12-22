// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), json, yaml)
}

func TestCollector_Init(t *testing.T) {
	const network = "192.0.2.0/24"
	for name, tc := range map[string]struct {
		pools   []PoolConfig
		noPath  bool
		wantErr bool
	}{
		"default without pools": {wantErr: true},
		"missing path":          {noPath: true, pools: []PoolConfig{{Name: "lan", Networks: network}}, wantErr: true},
		"missing name":          {pools: []PoolConfig{{Networks: network}}, wantErr: true},
		"missing networks":      {pools: []PoolConfig{{Name: "lan"}}, wantErr: true},
		"invalid networks":      {pools: []PoolConfig{{Name: "lan", Networks: "192.0.2./24"}}, wantErr: true},
		"invalid whitespace":    {pools: []PoolConfig{{Name: "a\tb", Networks: network}}, wantErr: true},
		"duplicate name": {
			pools:   []PoolConfig{{Name: "lan", Networks: network}, {Name: "lan", Networks: "10.0.0.0/8"}},
			wantErr: true,
		},
		"colliding chart IDs": {
			pools:   []PoolConfig{{Name: "a.b", Networks: network}, {Name: "a b", Networks: "10.0.0.0/8"}},
			wantErr: true,
		},
		"valid": {pools: []PoolConfig{{Name: "lan", Networks: network}}},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			if tc.noPath {
				c.LeasesPath = ""
			}
			c.Pools = tc.pools
			err := c.Init(t.Context())
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	ipv4 := []string{
		"192.168.3.0/25", "10.254.251.0/24", "10.254.252.0/24",
		"10.254.253.0/25", "10.254.254.0/25", "10.254.255.0/24",
	}
	// The overlapping /64 excludes the network address. Its size exceeds int64.
	ipv6 := []string{"2001:db8::-2001:db8::a", "2001:db8:0:1::-2001:db8:0:1::a", "2001:db8::/64"}
	type counts struct {
		active      float64
		utilization float64 // hundredths of a percent
	}
	for fixture, tc := range map[string]struct {
		networks []string
		total    float64
		pools    map[string]counts // omitted pools must report both zeros
	}{
		"empty":         {networks: ipv4},
		"ipv4_inactive": {networks: ipv4},
		"ipv4": {
			networks: ipv4,
			total:    5,
			pools:    map[string]counts{"net1": {2, 158}, "net2": {1, 39}, "net4": {1, 79}, "net6": {1, 39}},
		},
		"ipv4_backup": {
			networks: ipv4,
			total:    2,
			pools:    map[string]counts{"net1": {1, 79}, "net4": {1, 79}},
		},
		"ipv6": {
			networks: ipv6,
			total:    6,
			pools:    map[string]counts{"net1": {6, 5454}, "net3": {5, 0}},
		},
	} {
		t.Run(fixture, func(t *testing.T) {
			c := New()
			c.LeasesPath = "testdata/dhcpd.leases_" + fixture
			want := map[string]float64{"active_leases_total": tc.total}
			for i, network := range tc.networks {
				name := fmt.Sprintf("net%d", i+1)
				c.Pools = append(c.Pools, PoolConfig{
					Name:     name,
					Networks: network,
				})
				labels := fmt.Sprintf(`{dhcp_pool_name=%q}`, name)
				want["dhcp_pool_active_leases"+labels] = tc.pools[name].active
				want["dhcp_pool_utilization"+labels] = tc.pools[name].utilization
			}
			require.NoError(t, c.Init(t.Context()))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

			for range 2 {
				got, err := collecttest.CollectScalarSeries(c)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_LeaseFileReplacement(t *testing.T) {
	c := New()
	c.LeasesPath = filepath.Join(t.TempDir(), "dhcpd.leases")
	c.Pools = []PoolConfig{{Name: "lan", Networks: "192.0.2.1"}}
	require.NoError(t, c.Init(t.Context()))

	// dhcpd rotates the database by renaming a new file into place. Its size and mtime can match.
	stamp := time.Unix(1700000000, 0)
	replace := func(state string) {
		t.Helper()
		path := c.LeasesPath + ".new"
		data := "lease 192.0.2.1 {\n  binding state " + state + ";\n}\n"
		require.NoError(t, os.WriteFile(path, []byte(data), 0600))
		require.NoError(t, os.Chtimes(path, stamp, stamp))
		require.NoError(t, os.Rename(path, c.LeasesPath))
	}
	replace("active")
	require.NoError(t, c.Check(t.Context()))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, 1.0, got["active_leases_total"])

	replace("backup")
	got, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"active_leases_total":                           0,
		`dhcp_pool_active_leases{dhcp_pool_name="lan"}`: 0,
		`dhcp_pool_utilization{dhcp_pool_name="lan"}`:   0,
	}, got)
}

func TestCollector_LeaseReadFailure(t *testing.T) {
	var logs bytes.Buffer
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })
	c := New()
	c.Logger = logger.NewWithWriter(&logs)
	c.LeasesPath = filepath.Join(t.TempDir(), "dhcpd.leases")
	c.Pools = []PoolConfig{{Name: "lan", Networks: "192.0.2.1-192.0.2.4"}}
	require.NoError(t, c.Init(t.Context()))
	require.ErrorIs(t, c.Check(t.Context()), os.ErrNotExist)
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, os.ErrNotExist)

	// A partial scan must not replace the last successful snapshot or mark the file as processed.
	stamp := time.Unix(1700000000, 0)
	write := func(data string) {
		t.Helper()
		require.NoError(t, os.WriteFile(c.LeasesPath, []byte(data), 0600))
		require.NoError(t, os.Chtimes(c.LeasesPath, stamp, stamp))
	}
	const marker = "private_lease_marker"
	const lease = "lease 192.0.2.1 {\n  binding state active;\n  client-hostname \"" + marker + "\";\n}\n"
	write(lease)
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, 1.0, got["active_leases_total"])
	before := c.MetricStore().Read().CollectMeta().LastSuccessSeq

	bad := lease + marker + strings.Repeat("x", bufio.MaxScanTokenSize)
	write(bad)
	err = c.Check(t.Context())
	require.Error(t, err)
	collecttest.AssertErrorOmits(t, err, marker)
	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	collecttest.AssertErrorOmits(t, err, marker)
	assert.NotEmpty(t, logs.String())
	assert.NotContains(t, logs.String(), marker)
	assert.Equal(t, before, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	// The repaired file has the same timestamp and length as the failed read.
	write(strings.Repeat("\n", len(bad)))
	got, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Contains(t, got, "active_leases_total")
	assert.Zero(t, got["active_leases_total"])
}

func TestCollector_Canceled(t *testing.T) {
	c := New()
	c.LeasesPath = "testdata/dhcpd.leases_ipv4"
	c.Pools = []PoolConfig{{Name: "lan", Networks: "192.168.3.0/25"}}
	require.NoError(t, c.Init(t.Context()))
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

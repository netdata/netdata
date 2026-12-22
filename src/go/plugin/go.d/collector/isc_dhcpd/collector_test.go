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

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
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
	const network = "192.0.2.0/24"

	tests := map[string]struct {
		leasesPath string
		pools      []PoolConfig
		wantErr    bool
	}{
		"valid config": {
			leasesPath: "dhcpd.leases",
			pools:      []PoolConfig{{Name: "lan", Networks: network}},
		},
		"no leases path": {
			pools:   []PoolConfig{{Name: "lan", Networks: network}},
			wantErr: true,
		},
		"no pools": {
			leasesPath: "dhcpd.leases",
			wantErr:    true,
		},
		"pool without a name": {
			leasesPath: "dhcpd.leases",
			pools:      []PoolConfig{{Networks: network}},
			wantErr:    true,
		},
		"pool without networks": {
			leasesPath: "dhcpd.leases",
			pools:      []PoolConfig{{Name: "lan"}},
			wantErr:    true,
		},
		"pool with blank networks": {
			leasesPath: "dhcpd.leases",
			pools:      []PoolConfig{{Name: "lan", Networks: " "}},
			wantErr:    true,
		},
		"pool with invalid networks": {
			leasesPath: "dhcpd.leases",
			pools:      []PoolConfig{{Name: "lan", Networks: "192.0.2./24"}},
			wantErr:    true,
		},
		"pool name with a tab": {
			leasesPath: "dhcpd.leases",
			pools:      []PoolConfig{{Name: "a\tb", Networks: network}},
			wantErr:    true,
		},
		"pools with the same name": {
			leasesPath: "dhcpd.leases",
			pools:      []PoolConfig{{Name: "lan", Networks: network}, {Name: "lan", Networks: "10.0.0.0/8"}},
			wantErr:    true,
		},
		"pool names with the same chart ID": {
			leasesPath: "dhcpd.leases",
			pools:      []PoolConfig{{Name: "a.b", Networks: network}, {Name: "a b", Networks: "10.0.0.0/8"}},
			wantErr:    true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.LeasesPath = test.leasesPath
			c.Pools = test.pools

			err := c.Init(t.Context())

			if test.wantErr {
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
	// The /64 overlaps the first range without its first address, 2001:db8::, and its size does not fit in int64.
	ipv6 := []string{"2001:db8::-2001:db8::a", "2001:db8:0:1::-2001:db8:0:1::a", "2001:db8::/64"}

	type poolValues struct {
		activeLeases float64
		utilization  float64 // hundredths of a percent
	}
	tests := map[string]struct {
		leasesPath string
		networks   []string
		wantTotal  float64
		wantPools  map[string]poolValues // both values of a pool not listed here must be zero
	}{
		"empty file": {
			leasesPath: "testdata/dhcpd.leases_empty",
			networks:   ipv4,
		},
		"IPv4 without active leases": {
			leasesPath: "testdata/dhcpd.leases_ipv4_inactive",
			networks:   ipv4,
		},
		"IPv4": {
			leasesPath: "testdata/dhcpd.leases_ipv4",
			networks:   ipv4,
			wantTotal:  5,
			wantPools:  map[string]poolValues{"net1": {2, 158}, "net2": {1, 39}, "net4": {1, 79}, "net6": {1, 39}},
		},
		"IPv4 with backup leases": {
			leasesPath: "testdata/dhcpd.leases_ipv4_backup",
			networks:   ipv4,
			wantTotal:  2,
			wantPools:  map[string]poolValues{"net1": {1, 79}, "net4": {1, 79}},
		},
		"IPv6": {
			leasesPath: "testdata/dhcpd.leases_ipv6",
			networks:   ipv6,
			wantTotal:  6,
			wantPools:  map[string]poolValues{"net1": {6, 5454}, "net3": {5, 0}},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.LeasesPath = test.leasesPath
			want := map[string]float64{"active_leases_total": test.wantTotal}
			for i, networks := range test.networks {
				pool := fmt.Sprintf("net%d", i+1)
				c.Pools = append(c.Pools, PoolConfig{
					Name:     pool,
					Networks: networks,
				})
				labels := fmt.Sprintf(`{dhcp_pool_name=%q}`, pool)
				want["dhcp_pool_active_leases"+labels] = test.wantPools[pool].activeLeases
				want["dhcp_pool_utilization"+labels] = test.wantPools[pool].utilization
			}
			require.NoError(t, c.Init(t.Context()))
			require.NoError(t, c.Check(t.Context()))

			// The second collection reuses the counts of the unchanged file and must publish them again.
			for range 2 {
				got, err := collecttest.CollectScalarSeries(c)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_ChangedLeaseFile(t *testing.T) {
	const (
		active   = "lease 192.0.2.1 {\n  binding state active;\n}\n"
		inactive = "lease 192.0.2.1 {\n  binding state backup;\n}\n"
	)
	require.Len(t, inactive, len(active))

	tests := map[string]struct {
		change func(t *testing.T, path string)
		want   float64
	}{
		// dhcpd appends lease updates. Two updates can fall into the same modification time.
		"update appended with the same modification time": {
			change: func(t *testing.T, path string) { writeLeaseFile(t, path, active+inactive) },
			want:   0,
		},
		// dhcpd renames a new lease file into place, which can have the size and modification time of the old one.
		"file replaced with the same size and modification time": {
			change: func(t *testing.T, path string) {
				writeLeaseFile(t, path+".new", inactive)
				require.NoError(t, os.Rename(path+".new", path))
			},
			want: 0,
		},
		"file unchanged": {
			change: func(*testing.T, string) {},
			want:   1,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newFileCollector(t)
			writeLeaseFile(t, c.LeasesPath, active)
			require.NoError(t, c.Check(t.Context()))

			test.change(t, c.LeasesPath)
			got, err := collecttest.CollectScalarSeries(c)

			require.NoError(t, err)
			assert.Equal(t, map[string]float64{
				"active_leases_total":                           test.want,
				`dhcp_pool_active_leases{dhcp_pool_name="lan"}`: test.want,
				`dhcp_pool_utilization{dhcp_pool_name="lan"}`:   test.want * 2500,
			}, got)
		})
	}
}

// The last line of the file can be incomplete, for example while dhcpd writes it or after the disk became full.
func TestCollector_IncompleteLastLine(t *testing.T) {
	const active = "lease 192.0.2.1 {\n  binding state active;\n}\n"

	tests := map[string]string{
		"lease keyword":               "lease",
		"start of a lease address":    "lease 1",
		"lease address without brace": "lease 192.0.2.2",
		"iaaddr keyword":              "iaaddr",
		"start of an iaaddr address":  "iaaddr 2",
		"binding state keyword":       "lease 192.0.2.2 {\n  binding state",
		"start of a binding state":    "lease 192.0.2.2 {\n  binding state a",
		"binding state, no semicolon": "lease 192.0.2.2 {\n  binding state active",
	}

	for name, tail := range tests {
		t.Run(name, func(t *testing.T) {
			c := newFileCollector(t)
			writeLeaseFile(t, c.LeasesPath, active+tail)

			got, err := collecttest.CollectScalarSeries(c)

			require.NoError(t, err)
			assert.Equal(t, 1.0, got["active_leases_total"])
		})
	}
}

func TestCollector_MissingLeaseFile(t *testing.T) {
	c := newFileCollector(t)
	assert.ErrorIs(t, c.Check(t.Context()), os.ErrNotExist)

	writeLeaseFile(t, c.LeasesPath, "")
	require.NoError(t, c.Check(t.Context()))

	require.NoError(t, os.Rename(c.LeasesPath, c.LeasesPath+".old"))
	_, err := collecttest.CollectScalarSeries(c)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestCollector_LeaseReadFailure(t *testing.T) {
	const (
		marker = "private_lease_marker"
		lease  = "lease 192.0.2.1 {\n  binding state active;\n  client-hostname \"" + marker + "\";\n}\n"
	)
	// The scanner fails on the last line, after it has read a complete active lease.
	unreadable := lease + marker + strings.Repeat("x", bufio.MaxScanTokenSize)

	var logs bytes.Buffer
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })

	c := newFileCollector(t)
	c.Logger = logger.NewWithWriter(&logs)
	writeLeaseFile(t, c.LeasesPath, unreadable)

	checkErr := c.Check(t.Context())
	require.Error(t, checkErr)
	_, collectErr := collecttest.CollectScalarSeries(c)
	require.Error(t, collectErr)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	// The file after the failure has the size and modification time of the unreadable one and must be read again.
	writeLeaseFile(t, c.LeasesPath, lease+strings.Repeat("\n", len(unreadable)-len(lease)))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, 1.0, got["active_leases_total"])

	// Lease files hold client data, which must not reach errors or logs.
	collecttest.AssertErrorOmits(t, checkErr, marker)
	collecttest.AssertErrorOmits(t, collectErr, marker)
	assert.NotEmpty(t, logs.String())
	assert.NotContains(t, logs.String(), marker)
}

func TestCollector_Canceled(t *testing.T) {
	c := newFileCollector(t)
	writeLeaseFile(t, c.LeasesPath, "")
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

// newFileCollector returns an initialized collector with a pool of four addresses and no lease file yet.
func newFileCollector(t *testing.T) *Collector {
	t.Helper()
	c := New()
	c.LeasesPath = filepath.Join(t.TempDir(), "dhcpd.leases")
	c.Pools = []PoolConfig{{Name: "lan", Networks: "192.0.2.1-192.0.2.4"}}
	require.NoError(t, c.Init(t.Context()))
	return c
}

// writeLeaseFile gives every file the same modification time, so that tests do not depend on it to see a change.
func writeLeaseFile(t *testing.T, path, data string) {
	t.Helper()
	modTime := time.Unix(1700000000, 0)
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	require.NoError(t, os.Chtimes(path, modTime, modTime))
}

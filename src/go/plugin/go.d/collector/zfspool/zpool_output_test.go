// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"math"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParsePools(t *testing.T) {
	fixture, err := os.ReadFile("testdata/zpool-list.txt")
	require.NoError(t, err)

	type readings struct {
		health                                           string
		usedBytes, freeBytes, utilization, fragmentation any // nil when zpool has no value
	}
	tests := map[string]struct {
		output  string
		want    map[string]readings
		wantErr bool
	}{
		"healthy, degraded and unavailable pools": {
			output: string(fixture),
			want: map[string]readings{
				"my pool": {
					health:        "online",
					usedBytes:     152064.0,
					freeBytes:     117288448.0,
					utilization:   0.0,
					fragmentation: 4.0,
				},
				"tank": {
					health:        "degraded",
					usedBytes:     202752.0,
					freeBytes:     352118784.0,
					utilization:   0.0,
					fragmentation: 0.0,
				},
				"zion": {
					health: "faulted",
				},
			},
		},
		"no imported pools": {
			output: "no pools available\n",
			want:   map[string]readings{},
		},
		"column missing in the header": {
			output: "NAME  ALLOC  HEALTH\ntank  1  ONLINE\n",
			want: map[string]readings{
				"tank": {
					health:    "online",
					usedBytes: 1.0,
				},
			},
		},
		"empty":           {output: "", wantErr: true},
		"not a table":     {output: "unexpected message\n", wantErr: true},
		"missing columns": {output: "NAME  HEALTH\ntank\n", wantErr: true},
		"extra columns":   {output: "NAME  HEALTH\ntank  ONLINE  -\n", wantErr: true},
	}

	reading := func(v float64) any {
		if math.IsNaN(v) {
			return nil
		}
		return v
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			pools, err := parsePools([]byte(test.output))
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)

			got := make(map[string]readings)
			for name, pool := range pools {
				got[name] = readings{
					health:        pool.health,
					usedBytes:     reading(pool.usedBytes),
					freeBytes:     reading(pool.freeBytes),
					utilization:   reading(pool.utilization),
					fragmentation: reading(pool.fragmentation),
				}
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestParseVdevs(t *testing.T) {
	allClasses, err := os.ReadFile("testdata/zpool-list-vdev.txt")
	require.NoError(t, err)
	logsCache, err := os.ReadFile("testdata/zpool-list-vdev-logs-cache.txt")
	require.NoError(t, err)

	tests := map[string]struct {
		output  string
		want    map[string]string
		wantErr bool
	}{
		"captured with every vdev class and a spare in use": {
			output: string(allClasses),
			want: map[string]string{
				"tank/mirror-0":                 "degraded",
				"tank/mirror-0/loop101":         "online",
				"tank/mirror-0/spare-1":         "degraded",
				"tank/mirror-0/spare-1/loop102": "offline",
				"tank/mirror-0/spare-1/loop109": "online",
				"tank/dedup/loop105":            "online",
				"tank/special/mirror-1":         "online",
				"tank/special/mirror-1/loop103": "online",
				"tank/special/mirror-1/loop104": "online",
				"tank/logs/mirror-3":            "online",
				"tank/logs/mirror-3/loop106":    "online",
				"tank/logs/mirror-3/loop107":    "online",
				"tank/cache/loop108":            "unavail",
				"tank/spare/loop109":            "inuse",
			},
		},
		"captured with a missing log device": {
			output: string(logsCache),
			want: map[string]string{
				"rpool/mirror-0":                           "online",
				"rpool/mirror-0/sdc2":                      "online",
				"rpool/mirror-0/sdd2":                      "online",
				"rpool/logs/mirror-1":                      "degraded",
				"rpool/logs/mirror-1/sdb1":                 "online",
				"rpool/logs/mirror-1/14807975228228307538": "unavail",
				"rpool/cache/sdb2":                         "online",
				"rpool/cache/wwn-0x500151795954c095-part2": "unavail",
			},
		},
		"pool named as a vdev class": {
			output: "NAME  HEALTH\ncache  ONLINE\n  sda  ONLINE\ncache  -\n  sdb  ONLINE\n",
			want:   map[string]string{"cache/sda": "online", "cache/cache/sdb": "online"},
		},
		"pool name with a space": {
			output: "NAME  HEALTH\nmy pool  ONLINE\n  sda  ONLINE\n",
			want:   map[string]string{"my pool/sda": "online"},
		},
		// OpenZFS before 2.1.3 prints the groups of a pool without a number.
		"groups with the same name": {
			output: "NAME  HEALTH\ntank  DEGRADED\n" +
				"  mirror  ONLINE\n    sda  ONLINE\n    sdb  ONLINE\n" +
				"  mirror  DEGRADED\n    sdc  ONLINE\n    sdd  OFFLINE\n" +
				"  mirror  ONLINE\n    sde  ONLINE\n    sdf  ONLINE\n",
			want: map[string]string{
				"tank/mirror":     "degraded",
				"tank/mirror/sda": "online",
				"tank/mirror/sdb": "online",
				"tank/mirror/sdc": "online",
				"tank/mirror/sdd": "offline",
				"tank/mirror/sde": "online",
				"tank/mirror/sdf": "online",
			},
		},
		// OpenZFS before 0.8 lists the vdevs without a health column.
		"no vdev health": {
			output: "NAME  SIZE  HEALTH\ntank  10  ONLINE\n  sda  10\n",
			want:   map[string]string{},
		},
		"empty":         {output: "", wantErr: true},
		"not a table":   {output: "unexpected message\n", wantErr: true},
		"pool only":     {output: "NAME  HEALTH\ntank  ONLINE\n", wantErr: true},
		"extra columns": {output: "NAME  HEALTH\ntank  ONLINE\n  sda  ONLINE  -\n", wantErr: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseVdevs([]byte(test.output))
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

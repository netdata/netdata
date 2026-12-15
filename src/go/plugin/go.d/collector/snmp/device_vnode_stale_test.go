// SPDX-License-Identifier: GPL-3.0-or-later

package snmp

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/snmputils"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_DeviceVnodeStalePeriod(t *testing.T) {
	const updateEvery = 10
	staleLabel := func(threshold int) map[string]string {
		return map[string]string{"_node_stale_after_seconds": strconv.Itoa(threshold*updateEvery + 2)}
	}
	defaultStale := staleLabel(defaultConfig().VnodeDeviceDownThreshold)

	tests := map[string]struct {
		createVnode bool
		vnode       string
		threshold   int
		wantVnode   bool
		wantStale   map[string]string
	}{
		"default threshold": {
			createVnode: true,
			threshold:   defaultConfig().VnodeDeviceDownThreshold,
			wantVnode:   true,
			wantStale:   defaultStale,
		},
		"threshold 1": {
			createVnode: true,
			threshold:   1,
			wantVnode:   true,
			wantStale:   staleLabel(1),
		},
		"larger threshold": {
			createVnode: true,
			threshold:   7,
			wantVnode:   true,
			wantStale:   staleLabel(7),
		},
		"threshold 0 uses the default": {
			createVnode: true,
			threshold:   0,
			wantVnode:   true,
			wantStale:   defaultStale,
		},
		"negative threshold uses the default": {
			createVnode: true,
			threshold:   -2,
			wantVnode:   true,
			wantStale:   defaultStale,
		},
		"named vnode creates no device vnode": {
			createVnode: true,
			vnode:       "router",
			threshold:   0,
		},
		"create_vnode off creates no device vnode": {
			createVnode: false,
			threshold:   0,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New(ddsnmp.NewDeviceStore())
			collr.Hostname = "192.0.2.1"
			collr.UpdateEvery = updateEvery
			collr.CreateVnode = test.createVnode
			collr.Vnode = test.vnode
			collr.VnodeDeviceDownThreshold = test.threshold

			require.NoError(t, collr.applyDeviceMetadata(&snmputils.SysInfo{Name: "device"}, nil))

			if !test.wantVnode {
				assert.Nil(t, collr.vnode)
				return
			}
			require.NotNil(t, collr.vnode)
			gotStale := map[string]string{}
			if v, ok := collr.vnode.Labels["_node_stale_after_seconds"]; ok {
				gotStale["_node_stale_after_seconds"] = v
			}
			assert.Equal(t, test.wantStale, gotStale)
			assert.Equal(t, test.threshold, collr.VnodeDeviceDownThreshold, "the configuration keeps the written value")
		})
	}
}

func TestCollector_InitWarnsAboutThresholdBelowOne(t *testing.T) {
	tests := map[string]struct {
		createVnode bool
		vnode       string
		threshold   int
		wantWarning bool
	}{
		"device vnode with threshold 0": {
			createVnode: true,
			threshold:   0,
			wantWarning: true,
		},
		"device vnode with negative threshold": {
			createVnode: true,
			threshold:   -1,
			wantWarning: true,
		},
		"device vnode with default threshold": {
			createVnode: true,
			threshold:   defaultConfig().VnodeDeviceDownThreshold,
		},
		"named vnode with threshold 0": {
			createVnode: true,
			vnode:       "router",
			threshold:   0,
		},
		"create_vnode off with threshold 0": {
			createVnode: false,
			threshold:   0,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New(ddsnmp.NewDeviceStore())
			collr.Hostname = "192.0.2.1"
			collr.Ping.Enabled = false
			collr.CreateVnode = test.createVnode
			collr.Vnode = test.vnode
			collr.VnodeDeviceDownThreshold = test.threshold
			var logs bytes.Buffer
			collr.Logger = logger.NewWithWriter(&logs)

			require.NoError(t, collr.Init(context.Background()))
			t.Cleanup(func() { collr.Cleanup(context.Background()) })

			want := 0
			if test.wantWarning {
				want = 1
			}
			warnings := 0
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, "level=warn") && strings.Contains(line, "vnode_device_down_threshold") {
					warnings++
				}
			}
			assert.Equal(t, want, warnings, logs.String())
		})
	}
}

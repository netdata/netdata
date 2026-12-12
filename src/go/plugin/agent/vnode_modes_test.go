// SPDX-License-Identifier: GPL-3.0-or-later

package agent

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/safewriter"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type unusedVnodeAcquirer struct{}

func (unusedVnodeAcquirer) Acquire(context.Context, vnodes.SNMPConfig) (*vnodes.Metadata, error) {
	panic("loading must not acquire")
}
func TestSharedVnodeFilesDoNotBreakPluginsWithoutSNMPAcquisition(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "vnodes")
	require.NoError(t, os.Mkdir(dir, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "devices.yaml"), []byte(`
- hostname: static-node
  guid: 11111111-2222-3333-4444-555555555555
- name: snmp-device
  mode: snmp
  mode_snmp:
    address: device
    credentials:
      community: fixture
`), 0600))
	for _, name := range []string{"scripts.d", "ibm.d", "go.d"} {
		t.Run(name, func(t *testing.T) {
			config := Config{Name: name, PluginConfigDir: []string{root}}
			if name == "go.d" {
				config.SNMPVnodeAcquirer = unusedVnodeAcquirer{}
			}
			a := New(config)
			loaded := a.setupVnodeRegistry()
			require.Contains(t, loaded, "static-node")
			if name == "go.d" {
				require.Contains(t, loaded, "snmp-device")
			} else {
				require.NotContains(t, loaded, "snmp-device", "shared SNMP entries must not reach unsupported plugin startup")
			}
		})
	}
}

// With DisableVnodes the Agent neither loads 'vnodes/' nor passes the SNMP
// acquirer, so the process starts with no vnode template or entries.
func TestAgent_RunVnodeEntry(t *testing.T) {
	tests := map[string]struct {
		disable   bool
		wantEntry bool
	}{
		"default":         {wantEntry: true},
		"vnodes disabled": {disable: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(root, "vnodes"), 0755))
			require.NoError(t, os.WriteFile(filepath.Join(root, "vnodes", "nodes.yaml"), []byte(`
- hostname: static-node
  guid: 11111111-2222-3333-4444-555555555555
`), 0600))
			a := newLifecycleTestAgent()
			a.ConfigDir = []string{root}
			a.SNMPVnodeAcquirer = unusedVnodeAcquirer{}
			a.DisableVnodes = test.disable
			var buf bytes.Buffer
			a.Out = safewriter.New(&buf)
			reader, writer := io.Pipe()
			a.In = reader
			var mux sync.Mutex
			stats := make(map[string]int)
			a.ModuleRegistry = prepareRegistry(&mux, stats, "module1", "module2")

			runDone := make(chan error, 1)
			go func() { runDone <- a.run(context.Background()) }()
			waitForCollection(t, &mux, stats, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			require.NoError(t, a.Terminate(ctx))
			cancel()
			require.NoError(t, writer.Close())
			require.NoError(t, <-runDone)

			wire := buf.String()
			assert.Equal(t, test.wantEntry, strings.Contains(wire, "CONFIG test:vnode create "), "vnode template")
			assert.Equal(
				t,
				test.wantEntry,
				strings.Contains(wire, "CONFIG test:vnode:static-node create "),
				"vnode entry",
			)
		})
	}
}

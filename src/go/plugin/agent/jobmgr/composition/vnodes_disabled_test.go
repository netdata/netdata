// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentdiscovery "github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	filediscovery "github.com/netdata/netdata/go/plugins/plugin/agent/discovery/file"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type disabledVnodesTestAcquirer struct{}

func testRemoteVnode() *vnodes.Config {
	return &vnodes.Config{
		VirtualNode: vnodes.VirtualNode{
			Name:       "remote",
			Hostname:   "remote",
			GUID:       "22222222-2222-2222-2222-222222222222",
			SourceType: confgroup.TypeUser,
			Source:     "file=/etc/netdata/vnodes/remote.conf",
		},
	}
}

func (disabledVnodesTestAcquirer) Acquire(context.Context, vnodes.SNMPConfig) (*vnodes.Metadata, error) {
	return nil, nil
}

func TestNewProcessRejectsVnodeInputsWhenVnodesAreDisabled(t *testing.T) {
	tests := map[string]struct {
		initial  map[string]*vnodes.Config
		acquirer vnodes.SNMPAcquirer
	}{
		"initial vnodes": {
			initial: map[string]*vnodes.Config{
				"remote": testRemoteVnode(),
			},
		},
		"SNMP acquirer": {acquirer: disabledVnodesTestAcquirer{}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			config := testProductionProcessConfig(strings.NewReader(""), io.Discard)
			config.DisableVnodes = true
			config.InitialVnodes = tc.initial
			config.SNMPVnodeAcquirer = tc.acquirer

			_, err := NewProcess(config)

			assert.EqualError(t, err, "jobmgr composition: vnodes are disabled but vnode inputs are set")
		})
	}
}

// The vnode entry is registered by default; a process with vnodes disabled has
// no vnode template or entries, answers vnode commands as for any unknown
// prefix, and rejects a job that names a vnode: a DynCfg add with 400, a file
// job as any invalid discovered configuration (never published, logged).
func TestProcessVnodeEntry(t *testing.T) {
	const (
		template = "CONFIG go.d:vnode create accepted template /collectors/go.d/Vnodes "
		entry    = "CONFIG go.d:vnode:remote create "
		vnodeJob = `{"update_every":1,"vnode":"remote"}`
	)
	tests := map[string]struct {
		disable      bool
		wantEntry    bool
		schemaStatus int
		vnodeAddCode int
		vnodeJobCode int
	}{
		"default": {
			wantEntry:    true,
			schemaStatus: 200,
			vnodeAddCode: 202,
			vnodeJobCode: 202,
		},
		"vnodes disabled": {
			disable:      true,
			schemaStatus: 404,
			vnodeAddCode: 404,
			vnodeJobCode: 400,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			reader, writer := io.Pipe()
			output := newProcessSynchronizedBuffer()
			config := testProductionProcessConfig(reader, output)
			config.Secrets = nil
			config.AutoEnable = true
			config.DisableVnodes = tc.disable
			if !tc.disable {
				config.InitialVnodes = map[string]*vnodes.Config{
					"remote": testRemoteVnode(),
				}
			}
			config.Modules["test"] = collectorapi.Creator{
				Config: func() any { return &collectorapi.MockConfiguration{} },
				Create: func() collectorapi.CollectorV1 {
					return &collectorapi.MockCollectorV1{
						ChartsFunc: func() *collectorapi.Charts {
							return &collectorapi.Charts{
								&collectorapi.Chart{
									ID:    "chart",
									Title: "test",
									Units: "value",
									Dims: collectorapi.Dims{&collectorapi.Dim{
										ID: "value",
									}},
								},
							}
						},
						CollectFunc: func(context.Context) map[string]int64 { return map[string]int64{"value": 1} },
					}
				},
			}
			path := filepath.Join(t.TempDir(), "test.conf")
			jobs := "jobs:\n - name: file\n   update_every: 1\n   vnode: remote\n - name: plain\n   update_every: 1\n"
			require.NoError(t, os.WriteFile(path, []byte(jobs), 0o600))
			config.DiscoveryProviders = []agentdiscovery.ProviderFactory{
				agentdiscovery.NewProviderFactory(
					"file",
					func(build agentdiscovery.BuildContext) (agentdiscovery.Discoverer, bool, error) {
						discovery, err := filediscovery.NewDiscovery(filediscovery.Config{
							Registry: build.Registry,
							Read:     []string{path},
						})
						return discovery, true, err
					},
				),
			}
			process, err := NewProcess(config)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- process.Run(ctx) }()
			t.Cleanup(func() {
				defer cancel()
				defer reader.Close()
				defer writer.Close()
				shutdown, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				defer cancel()
				require.NoError(t, process.Terminate(shutdown))
				require.NoError(t, <-done)
			})
			call := func(uid, command, payload string, status int) string {
				t.Helper()
				return callProcessFunction(t, writer, output, uid, "config "+command, payload, status)
			}

			// Both file jobs come in one discovery batch.
			output.waitContains(t, "CONFIG go.d:collector:test:plain status running")
			if !tc.disable {
				output.waitContains(t, "CONFIG go.d:collector:test:file status running")
			}
			call("schema", "go.d:vnode schema", "", tc.schemaStatus)
			call(
				"add-vnode",
				"go.d:vnode add other",
				`{"hostname":"other","guid":"33333333-3333-3333-3333-333333333333"}`,
				tc.vnodeAddCode,
			)
			rejected := call("add-vnode-job", "go.d:collector:test add dynamic", vnodeJob, tc.vnodeJobCode)
			call("add-plain-job", "go.d:collector:test add other", `{"update_every":1}`, 202)

			wire := output.String()
			assert.Equal(t, tc.wantEntry, strings.Contains(wire, template), "vnode template")
			assert.Equal(t, tc.wantEntry, strings.Contains(wire, entry), "file vnode entry")
			if tc.disable {
				assert.NotContains(t, wire, "go.d:vnode")
				assert.NotContains(t, wire, "go.d:collector:test:file")
				assert.Contains(t, rejected, `vnode \"remote\": plugin \"go.d\" has no virtual nodes`)
			}
		})
	}
}

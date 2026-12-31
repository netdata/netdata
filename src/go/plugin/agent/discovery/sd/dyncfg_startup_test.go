// SPDX-License-Identifier: GPL-3.0-or-later

package sd

import (
	"errors"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/pipeline"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/functions"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// At a start, the Agent sends the saved settings while the plugin loads its files and starts pipelines.
// The Agent sends each command once, so a refusal would lose the settings of the user.
func TestServiceDiscoveryKeepsSavedConfigAtStartup(t *testing.T) {
	const key = testDiscovererTypeNetListeners + ":job"
	command := func(t *testing.T, d *ServiceDiscovery, name string) dyncfg.Function {
		fn := functions.Function{UID: name, Args: []string{d.dyncfgJobID(testDiscovererTypeNetListeners, "job"), name}}
		if name == "add" {
			fn.Args = []string{d.dyncfgTemplateID(testDiscovererTypeNetListeners), "add", "job"}
		}
		if name == "add" || name == "update" {
			fn.Source = "user=test"
			fn.Payload = []byte(
				`{"name":"job","discoverer":{"net_listeners":{}},"services":[{"id":"saved","match":"true"}]}`)
		}
		return dyncfg.NewFunction(t.Context(), fn)
	}
	requireSaved := func(t *testing.T, d *ServiceDiscovery) {
		require.Eventually(t, func() bool {
			entry, ok := d.exposed.LookupByKey(key)
			return ok && entry.Cfg.SourceType() == "dyncfg" && entry.Status == dyncfg.StatusRunning
		}, time.Second, time.Millisecond, "the saved settings must be in use")
	}

	tests := map[string]func(t *testing.T, d *ServiceDiscovery, configs chan confFile){
		"the file is loaded while the saved job is being added": func(t *testing.T, d *ServiceDiscovery, configs chan confFile) {
			add, err := d.prepareDyncfgCommand(command(t, d, "add"))
			require.NoError(t, err)
			configs <- prepareConfigFile("/etc/netdata/sd.d/job.conf", "job")
			require.Eventually(t, d.handler.WaitingForDecision, time.Second, time.Millisecond)

			applied, err := add.Apply(t.Context())
			require.NoError(t, err)
			applied.Published()

			assert.Equal(t, 202, applied.Result.Code)
			assert.Equal(t, 202, applyTestCommand(t, d, command(t, d, "enable")).Result.Code)
			requireSaved(t, d)
		},
		"the job from the file starts to run while it is being updated": func(t *testing.T, d *ServiceDiscovery, configs chan confFile) {
			configs <- prepareConfigFile("/etc/netdata/sd.d/job.conf", "job")
			require.Eventually(t, d.handler.WaitingForDecision, time.Second, time.Millisecond)
			enable, err := d.prepareDyncfgCommand(command(t, d, "enable"))
			require.NoError(t, err)
			enabled, err := enable.Apply(t.Context())
			require.NoError(t, err)

			update, err := d.prepareDyncfgCommand(command(t, d, "update"))
			require.NoError(t, err)
			enabled.Published()
			require.Eventually(t, func() bool {
				entry, ok := d.exposed.LookupByKey(key)
				return ok && entry.Status == dyncfg.StatusRunning
			}, time.Second, time.Millisecond)
			applied, err := update.Apply(t.Context())
			require.NoError(t, err)
			applied.Published()

			assert.Equal(t, 202, applied.Result.Code)
			requireSaved(t, d)
		},
		"the saved job is still being built when the same settings come again": func(t *testing.T, d *ServiceDiscovery, _ chan confFile) {
			building, release := make(chan struct{}, 2), make(chan struct{})
			d.newPipeline = func(cfg pipeline.Config) (sdPipeline, error) {
				building <- struct{}{}
				<-release
				return newWaitTestPipeline(cfg)
			}
			require.Equal(t, 202, applyTestCommand(t, d, command(t, d, "add")).Result.Code)
			require.Equal(t, 202, applyTestCommand(t, d, command(t, d, "enable")).Result.Code)
			<-building

			applied := applyTestCommand(t, d, command(t, d, "update"))
			close(release)

			assert.Equal(t, 202, applied.Result.Code)
			requireSaved(t, d)
			assert.Empty(t, building, "the same settings must not be built twice")
		},
		"the saved job fails to start while the same settings come again": func(t *testing.T, d *ServiceDiscovery, _ chan confFile) {
			release := make(chan error, 1)
			d.newPipeline = func(cfg pipeline.Config) (sdPipeline, error) {
				if err := <-release; err != nil {
					return nil, err
				}
				return newWaitTestPipeline(cfg)
			}
			require.Equal(t, 202, applyTestCommand(t, d, command(t, d, "add")).Result.Code)
			require.Equal(t, 202, applyTestCommand(t, d, command(t, d, "enable")).Result.Code)
			update, err := d.prepareDyncfgCommand(command(t, d, "update"))
			require.NoError(t, err)
			release <- errors.New("not reachable yet")
			require.Eventually(t, func() bool {
				entry, ok := d.exposed.LookupByKey(key)
				return ok && entry.Status == dyncfg.StatusFailed
			}, time.Second, time.Millisecond)

			applied, err := update.Apply(t.Context())
			require.NoError(t, err)
			applied.Published()
			close(release)

			assert.Equal(t, 202, applied.Result.Code)
			requireSaved(t, d)
		},
	}

	for name, run := range tests {
		t.Run(name, func(t *testing.T) {
			d, configs, cancel, done := newWaitTestServiceDiscovery(t)
			defer stopWaitTestServiceDiscovery(t, d, cancel, done)
			run(t, d, configs)
		})
	}
}

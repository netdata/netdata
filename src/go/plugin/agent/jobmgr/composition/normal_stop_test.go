// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	agentdiscovery "github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/model"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/containment"
	"github.com/netdata/netdata/go/plugins/plugin/agent/secrets/secretstore"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/stretchr/testify/require"
)

// A normal stop is no failure: it logs nothing above info and reports no failed pipeline.
func TestProcessNormalStopLogsNoErrors(t *testing.T) {
	for name, stop := range map[string]func(*testing.T, processControls, io.Writer){
		"terminate": func(_ *testing.T, controls processControls, _ io.Writer) {
			controls.sendTerminate(testProcessControl())
		},
		"QUIT": func(t *testing.T, _ processControls, input io.Writer) {
			_, err := io.WriteString(input, "QUIT\n")
			require.NoError(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The bubble's clock stands still while anything works, so a slow machine cannot use up the shutdown grace.
			synctest.Test(t, func(t *testing.T) {
				var starts atomic.Int32
				registry := sd.NewRegistry(sd.NewDescriptor("fixture", "{}",
					func(raw json.RawMessage) (sdIntegrationConfig, error) {
						var cfg sdIntegrationConfig
						err := json.Unmarshal(raw, &cfg)
						return cfg, err
					},
					func(sdIntegrationConfig, model.PipelineInfo) ([]model.Discoverer, error) {
						return []model.Discoverer{sdIntegrationDiscoverer{starts: &starts}}, nil
					},
				))
				discovery := sdIntegrationServices(t, registry)
				require.NoError(t, os.WriteFile(
					filepath.Join(discovery.BuildContext.Paths.ServiceDiscoveryConfigDir[0], "pipeline.conf"),
					[]byte(sdIntegrationPayload("initial")), 0o600,
				))
				p := startStoppableProcess(t, discovery, 3, func(context.Context) {})
				p.output.waitContains(t, "CONFIG go.d:sd:fixture:pipeline status running")
				waitProcessStarted(t, p.input)
				synctest.Wait()
				events, output := len(p.diagnostics.snapshot()), p.output.Len()

				stop(t, p.controls, p.input)

				// The plugin exits here, so every event has to be recorded by now.
				require.NoError(t, <-p.done)
				contained, released := map[string]int{}, map[string]int{}
				for _, event := range p.diagnostics.snapshot()[events:] {
					require.Equalf(t, jobmgr.DiagnosticInfo, event.Level, "%+v", event)
					switch event.Name {
					case "job manager attempt contained":
						contained[event.Resource]++
					case "job manager contained attempt released":
						released[event.Resource]++
					}
				}
				require.Equal(t, contained, released)
				// The pipeline holds two attempts, one for its name and one for its file. Stopping the first
				// also ends the second, which is contained only if the stop reaches it before it is gone.
				pipeline := released["service discovery pipeline"]
				require.Contains(t, []int{1, 2}, pipeline)
				require.Equal(t, map[string]int{
					"module_job0": 1, "module_job1": 1, "module_job2": 1, "service discovery pipeline": pipeline,
				}, released)
				require.NotContains(t, p.output.From(output), "status failed")
			})
		})
	}
}

// A job that ignores the stop is still an error, and it is logged before Netdata terminates the plugin.
func TestProcessStopReportsStuckJob(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		collecting, release := make(chan struct{}), make(chan struct{})
		var collects atomic.Int32
		p := startStoppableProcess(t, testRunDiscoveryServices(t), 2, func(context.Context) {
			if collects.Add(1) == 1 {
				close(collecting)
				<-release
			}
		})
		<-collecting
		synctest.Wait()
		events := len(p.diagnostics.snapshot())

		p.controls.sendTerminate(testProcessControl())

		problems := func() []jobmgr.DiagnosticEvent {
			return slices.DeleteFunc(p.diagnostics.snapshot()[events:], func(event jobmgr.DiagnosticEvent) bool {
				return event.Level == jobmgr.DiagnosticInfo
			})
		}
		time.Sleep(containment.ShutdownGrace - time.Millisecond)
		synctest.Wait()
		require.Empty(t, problems())
		time.Sleep(time.Millisecond)
		synctest.Wait()
		reported := problems()
		require.Len(t, reported, 2)
		require.Equal(t, "job manager process retained attempts", reported[0].Name)
		require.Equal(t, 1, reported[0].Count)
		require.Equal(t, jobmgr.DiagnosticError, reported[0].Level)
		require.Equal(t, "job manager process retained attempt", reported[1].Name)
		require.Regexp(t, "^module_job[01]$", reported[1].Resource)
		require.Equal(t, jobmgr.DiagnosticError, reported[1].Level)

		close(release)
		require.NoError(t, <-p.done)
		require.Equal(t, reported, problems())
	})
}

// A secret store that is still being acquired ends with its run. It did not fail.
func TestProcessStopDuringStoreAcquisitionIsNoFailure(t *testing.T) {
	for name, end := range map[string]func(processControls){
		"stop":   func(controls processControls) { controls.sendTerminate(testProcessControl()) },
		"reload": func(controls processControls) { controls.sendRestart(testProcessControl()) },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := newProcessBlockingStoreGate()
				creators, err := secretstore.NewCreatorCatalog([]secretstore.Creator{{
					Kind:   secretstore.KindVault,
					Schema: `{}`,
					Create: func() secretstore.Store { return &processBlockingSecretStore{gate: gate} },
				}})
				require.NoError(t, err)
				secrets := testRunSecrets(t)
				secrets.Providers.Creators = creators
				reader, writer := io.Pipe()
				defer reader.Close()
				defer writer.Close()
				output, diagnostics := newProcessSynchronizedBuffer(), &recordingCompositionDiagnosticObserver{}
				process, err := newProcessCore(processCoreConfig{
					Secrets:         secrets,
					Input:           reader,
					Output:          output,
					ShutdownTimeout: 10 * time.Second,
					Modules:         collectorapi.Registry{},
					Jobs:            testRunJobServices(t),
					Discovery:       testRunDiscoveryServices(t),
					Diagnostics:     diagnostics,
				})
				require.NoError(t, err)
				controls, done := newTestProcessControls(1), make(chan error, 1)
				go func() { done <- process.run(context.Background(), controls) }()
				output.waitContains(t, "CONFIG go.d:secretstore:vault create accepted template")
				_, err = io.WriteString(writer, "FUNCTION_PAYLOAD add 30 \"config go.d:secretstore:vault add main\" "+
					"0xFFFF \"user=test\" application/json\n{\"value\":\"blocked\"}\nFUNCTION_PAYLOAD_END\n")
				require.NoError(t, err)
				<-gate.entered
				output.waitContains(t, "FUNCTION_RESULT_BEGIN add 202 application/json")
				synctest.Wait()
				events, offset := len(diagnostics.snapshot()), output.Len()

				end(controls)
				synctest.Wait()
				gate.release()
				synctest.Wait()
				if name == "reload" {
					controls.sendTerminate(testProcessControl())
				}

				require.NoError(t, <-done)
				synctest.Wait()
				for _, event := range diagnostics.snapshot()[events:] {
					require.Equalf(t, jobmgr.DiagnosticInfo, event.Level, "%+v", event)
				}
				require.NotContains(t, output.From(offset), "status failed")
			})
		})
	}
}

type stoppableProcess struct {
	input       io.Writer
	output      *processSynchronizedBuffer
	diagnostics *recordingCompositionDiagnosticObserver
	controls    processControls
	done        <-chan error
}

// startStoppableProcess starts a process with this many collector jobs and waits until they run.
func startStoppableProcess(
	t *testing.T,
	discovery runDiscoveryServices,
	jobs int,
	collect func(context.Context),
) stoppableProcess {
	t.Helper()
	discovery.AutoEnable = true
	discovery.BuildContext.RunMode.AutoEnableDiscovered = true
	var configs []confgroup.Config
	for i := range jobs {
		configs = append(configs, confgroup.Config{
			"module":       "module",
			"name":         fmt.Sprintf("job%d", i),
			"update_every": 1,
		}.SetSourceType(confgroup.TypeUser).SetProvider(confgroup.TypeUser).SetSource("file=test"))
	}
	providers := []agentdiscovery.ProviderFactory{agentdiscovery.NewProviderFactory("test",
		func(agentdiscovery.BuildContext) (agentdiscovery.Discoverer, bool, error) {
			return runTestDiscoverer{configs: configs}, true, nil
		})}
	if provider, ok := discovery.Providers.Lookup("sd"); ok {
		providers = append(providers, provider)
	}
	var err error
	discovery.Providers, err = agentdiscovery.NewProviderCatalog(providers)
	require.NoError(t, err)

	reader, writer := io.Pipe()
	t.Cleanup(func() {
		_ = writer.Close()
		_ = reader.Close()
	})
	output, diagnostics := newProcessSynchronizedBuffer(), &recordingCompositionDiagnosticObserver{}
	process, err := newProcessCore(processCoreConfig{
		Secrets:         testRunSecrets(t),
		Input:           reader,
		Output:          output,
		ShutdownTimeout: 10 * time.Second,
		Modules: collectorapi.Registry{"module": {
			Create: func() collectorapi.CollectorV1 {
				return &collectorapi.MockCollectorV1{
					ChartsFunc: func() *collectorapi.Charts {
						return &collectorapi.Charts{
							{ID: "value", Title: "Value", Units: "value", Dims: collectorapi.Dims{{ID: "x"}}},
						}
					},
					CollectFunc: func(ctx context.Context) map[string]int64 {
						collect(ctx)
						return map[string]int64{"x": 1}
					},
				}
			},
			Config: func() any { return &collectorapi.MockConfiguration{} },
		}},
		Jobs:        testRunJobServices(t),
		Discovery:   discovery,
		Diagnostics: diagnostics,
	})
	require.NoError(t, err)

	controls, done := newTestProcessControls(1), make(chan error, 1)
	go func() { done <- process.run(context.Background(), controls) }()
	for i := range jobs {
		output.waitContains(t, fmt.Sprintf("CONFIG go.d:collector:module:job%d status running", i))
	}
	return stoppableProcess{
		input:       writer,
		output:      output,
		diagnostics: diagnostics,
		controls:    controls,
		done:        done,
	}
}

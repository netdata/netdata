// SPDX-License-Identifier: GPL-3.0-or-later

package chartemit

import (
	"bytes"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
)

func TestApplyPlanEmitsNetdataWire(t *testing.T) {
	var buf bytes.Buffer
	api := netdataapi.New(&buf)

	meta := chartengine.ChartMeta{
		Title:     "NIC traffic",
		Family:    "Net",
		Context:   "nic_traffic",
		Units:     "bytes/s",
		Algorithm: chartengine.AlgorithmIncremental,
		Type:      chartengine.ChartTypeLine,
		Priority:  1,
	}

	plan := Plan{
		Actions: []EngineAction{
			chartengine.CreateChartAction{
				ChartTemplateID: "g0c0",
				ChartID:         "win_nic_traffic_eth0",
				Meta:            meta,
			},
			chartengine.CreateDimensionAction{
				ChartID:    "win_nic_traffic_eth0",
				ChartMeta:  meta,
				Name:       "received",
				Hidden:     false,
				Float:      true,
				Algorithm:  chartengine.AlgorithmIncremental,
				Multiplier: 1,
				Divisor:    1,
			},
			chartengine.UpdateChartAction{
				ChartID: "win_nic_traffic_eth0",
				Values: []chartengine.UpdateDimensionValue{
					{
						Name:    "received",
						IsFloat: true,
						Float64: 123.5,
					},
				},
			},
			chartengine.RemoveDimensionAction{
				ChartID:    "win_nic_traffic_eth0",
				ChartMeta:  meta,
				Name:       "received",
				Hidden:     false,
				Float:      true,
				Algorithm:  chartengine.AlgorithmIncremental,
				Multiplier: 1,
				Divisor:    1,
			},
			chartengine.RemoveChartAction{
				ChartID: "win_nic_traffic_eth0",
				Meta:    meta,
			},
		},
	}

	err := ApplyPlan(api, plan, EmitEnv{
		CollectedAt: testSample,
		TypeID:      "collector.job",
		UpdateEvery: 5,
		Plugin:      "go.d.plugin",
		Module:      "windows",
		JobName:     "job01",
		JobLabels: map[string]string{
			"instance": "localhost",
		},
	})
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, `HOST ''

CHART 'collector.job.win_nic_traffic_eth0' '' 'NIC traffic' 'bytes/s' 'Net' 'nic_traffic' 'line' '1' '5' '' 'go.d.plugin' 'windows'
CLABEL 'instance' 'localhost' '2'
CLABEL '_collect_job' 'job01' '1'
CLABEL_COMMIT
DIMENSION 'received' 'received' 'incremental' '1' '1' 'type=float'
BEGIN 'collector.job.win_nic_traffic_eth0'
SET 'received' = 123.5
END 1700000000 250000 1

CHART 'collector.job.win_nic_traffic_eth0' '' 'NIC traffic' 'bytes/s' 'Net' 'nic_traffic' 'line' '1' '5' '' 'go.d.plugin' 'windows'
DIMENSION 'received' 'received' 'incremental' '1' '1' 'obsolete type=float'
CHART 'collector.job.win_nic_traffic_eth0' '' 'NIC traffic' 'bytes/s' 'Net' 'nic_traffic' 'line' '1' '5' 'obsolete' 'go.d.plugin' 'windows'
`, out)
}

func TestPercentageAlgorithmsOnWire(t *testing.T) {
	for _, algorithm := range []string{"percentage-of-absolute-row", "percentage-of-incremental-row"} {
		t.Run(algorithm, func(t *testing.T) {
			engine, err := chartengine.New()
			require.NoError(t, err)
			template := `version: v1
groups:
  - family: requests
    metrics: [counts]
    charts:
      - title: Request mix
        context: mix
        units: percent
        algorithm: ` + algorithm + `
        lifecycle:
          dimensions:
            expire_after_cycles: 1
        dimensions:
          - selector: counts
            name_from_label: method
`
			require.NoError(t, engine.LoadYAML([]byte(template), 1))
			store := metrix.NewCollectorStore()
			managed, ok := metrix.AsCycleManagedStore(store)
			require.True(t, ok)
			cycle := managed.CycleController()
			counts := store.Write().SnapshotMeter("").Vec("method").Gauge("counts")
			emit := func(includeWrite bool) string {
				t.Helper()
				cycle.BeginCycle()
				counts.WithLabelValues("read").Observe(8)
				if includeWrite {
					counts.WithLabelValues("write").Observe(2)
				}
				require.NoError(t, cycle.CommitCycleSuccess())
				attempt, err := engine.PreparePlan(store.Read(metrix.ReadFlatten()))
				require.NoError(t, err)
				var buf bytes.Buffer
				require.NoError(t, ApplyPlan(netdataapi.New(&buf), attempt.Plan(), EmitEnv{
					TypeID:      "test.job",
					UpdateEvery: 1,
					CollectedAt: testSample,
				}))
				require.NoError(t, attempt.Commit())
				return buf.String()
			}

			// The Agent computes the shares from the raw values.
			first := emit(true)
			assert.Contains(t, first, "DIMENSION 'read' 'read' '"+algorithm+"'")
			write := "DIMENSION 'write' 'write' '" + algorithm + "' '1' '1' '"
			assert.Contains(t, first, write+"type=int'")
			assert.Contains(t, first, "SET 'read' = 8")
			assert.Contains(t, first, "SET 'write' = 2")
			assert.Contains(t, emit(false), write+"obsolete type=int'")
			assert.Contains(t, emit(true), write+"type=int'")
		})
	}
}

func TestApplyPlanAutogenChartCreateUpdateRemove(t *testing.T) {
	var buf bytes.Buffer
	api := netdataapi.New(&buf)

	meta := chartengine.ChartMeta{
		Title:     `Metric "svc.errors_total"`,
		Family:    "svc_errors",
		Context:   "svc.errors_total",
		Units:     "events/s",
		Algorithm: chartengine.AlgorithmIncremental,
		Type:      chartengine.ChartTypeLine,
	}

	plan := Plan{
		Actions: []EngineAction{
			chartengine.CreateChartAction{
				ChartTemplateID: "__autogen__:svc.errors_total-method=GET",
				ChartID:         "svc.errors_total-method=GET",
				Meta:            meta,
				Labels: map[string]string{
					"method": "GET",
				},
			},
			chartengine.CreateDimensionAction{
				ChartID:    "svc.errors_total-method=GET",
				ChartMeta:  meta,
				Name:       "svc.errors_total",
				Algorithm:  chartengine.AlgorithmIncremental,
				Multiplier: 1,
				Divisor:    1,
			},
			chartengine.UpdateChartAction{
				ChartID: "svc.errors_total-method=GET",
				Values: []chartengine.UpdateDimensionValue{
					{
						Name:    "svc.errors_total",
						IsFloat: true,
						Float64: 10,
					},
				},
			},
			chartengine.RemoveChartAction{
				ChartID: "svc.errors_total-method=GET",
				Meta:    meta,
			},
		},
	}

	err := ApplyPlan(api, plan, EmitEnv{
		CollectedAt: testSample,
		TypeID:      "collector.job",
		UpdateEvery: 1,
		Plugin:      "go.d.plugin",
		Module:      "prometheus",
		JobName:     "job01",
	})
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, `HOST ''

CHART 'collector.job.svc.errors_total-method=GET' '' 'Metric "svc.errors_total"' 'events/s' 'svc_errors' 'svc.errors_total' 'line' '0' '1' '' 'go.d.plugin' 'prometheus'
CLABEL 'method' 'GET' '1'
CLABEL '_collect_job' 'job01' '1'
CLABEL_COMMIT
DIMENSION 'svc.errors_total' 'svc.errors_total' 'incremental' '1' '1' 'type=int'
BEGIN 'collector.job.svc.errors_total-method=GET'
SET 'svc.errors_total' = 10
END 1700000000 250000 1

CHART 'collector.job.svc.errors_total-method=GET' '' 'Metric "svc.errors_total"' 'events/s' 'svc_errors' 'svc.errors_total' 'line' '0' '1' 'obsolete' 'go.d.plugin' 'prometheus'
`, out)
}

func TestApplyPlanUsesIntegerSETForNonFloatUpdates(t *testing.T) {
	var buf bytes.Buffer
	api := netdataapi.New(&buf)

	meta := chartengine.ChartMeta{
		Title:     "Runtime jobs",
		Family:    "Runtime",
		Context:   "runtime.jobs",
		Units:     "jobs",
		Algorithm: chartengine.AlgorithmAbsolute,
		Type:      chartengine.ChartTypeLine,
	}

	plan := Plan{
		Actions: []EngineAction{
			chartengine.CreateChartAction{
				ChartTemplateID: "g0c0",
				ChartID:         "runtime_jobs",
				Meta:            meta,
			},
			chartengine.CreateDimensionAction{
				ChartID:    "runtime_jobs",
				ChartMeta:  meta,
				Name:       "total",
				Algorithm:  chartengine.AlgorithmAbsolute,
				Multiplier: 1,
				Divisor:    1,
			},
			chartengine.UpdateChartAction{
				ChartID: "runtime_jobs",
				Values: []chartengine.UpdateDimensionValue{
					{
						Name:    "total",
						IsFloat: false,
						Int64:   7,
						Float64: 7.9,
					},
				},
			},
		},
	}

	err := ApplyPlan(api, plan, EmitEnv{
		CollectedAt: testSample,
		TypeID:      "collector.job",
		UpdateEvery: 1,
		Plugin:      "go.d.plugin",
		Module:      "runtime",
		JobName:     "job01",
	})
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, `HOST ''

CHART 'collector.job.runtime_jobs' '' 'Runtime jobs' 'jobs' 'Runtime' 'runtime.jobs' 'line' '0' '1' '' 'go.d.plugin' 'runtime'
CLABEL '_collect_job' 'job01' '1'
CLABEL_COMMIT
DIMENSION 'total' 'total' 'absolute' '1' '1' 'type=int'
BEGIN 'collector.job.runtime_jobs'
SET 'total' = 7
END 1700000000 250000 1

`, out)
	assert.NotContains(t, out, "SET 'total' = 7.9")
}

func TestApplyPlanGapsNonFiniteFloatUpdate(t *testing.T) {
	var buf bytes.Buffer
	api := netdataapi.New(&buf)

	meta := chartengine.ChartMeta{
		Title:     "Latency",
		Family:    "Latency",
		Context:   "svc.latency",
		Units:     "ms",
		Algorithm: chartengine.AlgorithmAbsolute,
		Type:      chartengine.ChartTypeLine,
	}

	plan := Plan{
		Actions: []EngineAction{
			chartengine.CreateChartAction{
				ChartTemplateID: "g0c0",
				ChartID:         "svc_latency",
				Meta:            meta,
			},
			chartengine.CreateDimensionAction{
				ChartID:    "svc_latency",
				ChartMeta:  meta,
				Name:       "value",
				Float:      true,
				Algorithm:  chartengine.AlgorithmAbsolute,
				Multiplier: 1,
				Divisor:    1,
			},
			chartengine.UpdateChartAction{
				ChartID: "svc_latency",
				Values: []chartengine.UpdateDimensionValue{
					{Name: "value", IsFloat: true, Float64: math.NaN()},
				},
			},
		},
	}

	require.NoError(t, ApplyPlan(api, plan, EmitEnv{
		CollectedAt: testSample,
		TypeID:      "collector.job",
		UpdateEvery: 1,
		Plugin:      "go.d.plugin",
		Module:      "prometheus",
		JobName:     "job01",
	}))

	out := buf.String()
	// A non-finite float dimension is emitted as a gap (empty SET), never "SET = NaN" (which the C
	// agent would render as 0).
	assert.NotContains(t, out, "NaN")
	assert.Contains(t, out, "SET 'value' = \n")
}

func TestApplyPlanDimensionOnlyCreatePreservesExistingLabels(t *testing.T) {
	var buf bytes.Buffer
	api := netdataapi.New(&buf)

	meta := chartengine.ChartMeta{
		Title:     "Dimension-only chart",
		Family:    "Runtime",
		Context:   "runtime.dimension_only",
		Units:     "1",
		Algorithm: chartengine.AlgorithmAbsolute,
		Type:      chartengine.ChartTypeLine,
	}

	plan := Plan{
		Actions: []EngineAction{
			chartengine.CreateDimensionAction{
				ChartID:    "dimension_only_chart",
				ChartMeta:  meta,
				Name:       "value",
				Algorithm:  chartengine.AlgorithmAbsolute,
				Multiplier: 1,
				Divisor:    1,
			},
		},
	}

	err := ApplyPlan(api, plan, EmitEnv{
		CollectedAt: testSample,
		TypeID:      "collector.job",
		UpdateEvery: 1,
		Plugin:      "go.d.plugin",
		Module:      "runtime",
		JobName:     "job01",
		JobLabels: map[string]string{
			"instance": "localhost",
		},
	})
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, `HOST ''

CHART 'collector.job.dimension_only_chart' '' 'Dimension-only chart' '1' 'Runtime' 'runtime.dimension_only' 'line' '0' '1' '' 'go.d.plugin' 'runtime'
DIMENSION 'value' 'value' 'absolute' '1' '1' 'type=int'
`, out)
	assert.NotContains(t, out, "CLABEL")
}

func TestApplyPlanSanitizesWireValues(t *testing.T) {
	var buf bytes.Buffer
	api := netdataapi.New(&buf)

	meta := chartengine.ChartMeta{
		Title:     "Title'\n",
		Family:    "Family'\n",
		Context:   "Context'\n",
		Units:     "units'\n",
		Algorithm: chartengine.AlgorithmAbsolute,
		Type:      chartengine.ChartTypeLine,
	}

	plan := Plan{
		Actions: []EngineAction{
			chartengine.CreateChartAction{
				ChartTemplateID: "g0.c0",
				ChartID:         "chart'id\n",
				Meta:            meta,
				Labels: map[string]string{
					"la'bel\n": "va'lue\n",
				},
			},
			chartengine.CreateDimensionAction{
				ChartID:    "chart'id\n",
				ChartMeta:  meta,
				Name:       "dim'name\n",
				Algorithm:  chartengine.AlgorithmAbsolute,
				Multiplier: 1,
				Divisor:    1,
			},
			chartengine.UpdateChartAction{
				ChartID: "chart'id\n",
				Values: []chartengine.UpdateDimensionValue{
					{
						Name:    "dim'name\n",
						IsFloat: true,
						Float64: 5,
					},
				},
			},
		},
	}

	err := ApplyPlan(api, plan, EmitEnv{
		CollectedAt: testSample,
		TypeID:      "collector.'job\n",
		UpdateEvery: 1,
		Plugin:      "go.d'plugin\n",
		Module:      "mod'ule\n",
		JobName:     "job'01\n",
		JobLabels: map[string]string{
			"inst'ance\n": "local'host\n",
		},
	})
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, `HOST ''

CHART 'collector.job.chartid' '' 'Title ' 'units ' 'Family ' 'Context ' 'line' '0' '1' '' 'go.dplugin ' 'module '
CLABEL 'instance' 'localhost ' '2'
CLABEL 'label' 'value ' '1'
CLABEL '_collect_job' 'job01 ' '1'
CLABEL_COMMIT
DIMENSION 'dimname' 'dimname' 'absolute' '1' '1' 'type=int'
BEGIN 'collector.job.chartid'
SET 'dimname' = 5
END 1700000000 250000 1

`, out)
}

func TestApplyPlanRejectsEmptyTypeID(t *testing.T) {
	tests := map[string]struct {
		typeID  string
		wantErr string
	}{
		"rejects empty type id": {
			typeID:  "",
			wantErr: "type_id is required",
		},
		"rejects whitespace type id": {
			typeID:  "   \t",
			wantErr: "type_id is required",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			api := netdataapi.New(&buf)

			err := ApplyPlan(api, Plan{}, EmitEnv{
				CollectedAt: testSample,
				TypeID:      tc.typeID,
			})
			require.Error(t, err)
			assert.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestApplyPlanHostSelection(t *testing.T) {
	requests := chartengine.ChartMeta{
		Title:   "Requests",
		Family:  "Service",
		Context: "requests",
		Units:   "req/s",
		Type:    chartengine.ChartTypeLine,
	}
	workers := chartengine.ChartMeta{
		Title:   "Workers Busy",
		Family:  "Workers",
		Context: "workers_busy",
		Units:   "workers",
		Type:    chartengine.ChartTypeLine,
	}
	for name, tc := range map[string]struct {
		actions []EngineAction
		module  string
		host    *HostScope
		want    string
	}{
		"global creation": {
			actions: []EngineAction{chartengine.CreateChartAction{
				ChartID: "requests",
				Meta:    requests,
			}},
			module: "httpcheck",
			want: `HOST ''

CHART 'collector.job.requests' '' 'Requests' 'req/s' 'Service' 'requests' 'line' '0' '1' '' 'go.d.plugin' 'httpcheck'
CLABEL '_collect_job' 'job01' '1'
CLABEL_COMMIT
`,
		},
		"vnode creation": {
			actions: []EngineAction{chartengine.CreateChartAction{
				ChartID: "workers_busy",
				Meta:    workers,
			}},
			module: "apache",
			host: &HostScope{
				GUID: "node-guid",
			},
			want: `HOST 'node-guid'

CHART 'collector.job.workers_busy' '' 'Workers Busy' 'workers' 'Workers' 'workers_busy' 'line' '0' '1' '' 'go.d.plugin' 'apache'
CLABEL '_collect_job' 'job01' '1'
CLABEL_COMMIT
`,
		},
		"empty plan": {module: "runtime"},
		"remove-only batch": {
			actions: []EngineAction{chartengine.RemoveChartAction{
				ChartID: "requests",
				Meta:    requests,
			}},
			module: "httpcheck",
			want: `HOST ''

CHART 'collector.job.requests' '' 'Requests' 'req/s' 'Service' 'requests' 'line' '0' '1' 'obsolete' 'go.d.plugin' 'httpcheck'
`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			api := netdataapi.New(&buf)
			err := ApplyPlan(api, Plan{
				Actions: tc.actions,
			}, EmitEnv{
				CollectedAt: testSample,
				TypeID:      "collector.job",
				UpdateEvery: 1,
				Plugin:      "go.d.plugin",
				Module:      tc.module,
				JobName:     "job01",
				HostScope:   tc.host,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, buf.String())
		})
	}
}

func TestPrepareHostInfoScenarios(t *testing.T) {
	cases := map[string]struct {
		info    netdataapi.HostInfo
		want    netdataapi.HostInfo
		wantErr string
	}{
		"rejects unsafe guid": {
			info: netdataapi.HostInfo{
				GUID:     "node'\nguid",
				Hostname: "node-host",
			},
			wantErr: "unsupported characters",
		},
		"rejects unsafe hostname": {
			info: netdataapi.HostInfo{
				GUID:     "node-guid",
				Hostname: "node'\nhost",
			},
			wantErr: "unsupported characters",
		},
		"normalizes labels": {
			info: netdataapi.HostInfo{
				GUID:     "node-guid",
				Hostname: "node-host",
				Labels: map[string]string{
					"region'\n": "eu'\n",
					" ":         "ignored",
				},
			},
			want: netdataapi.HostInfo{
				GUID:     "node-guid",
				Hostname: "node-host",
				Labels: map[string]string{
					"_hostname": "node-host",
					"region":    "eu ",
				},
			},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, err := PrepareHostInfo(tc.info)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestApplyPlanValueUpdatesAllocs(t *testing.T) {
	plan := benchmarkChartValuePlan(100)
	api := netdataapi.New(io.Discard)
	env := EmitEnv{TypeID: "job", CollectedAt: testSample}
	var err error
	allocs := testing.AllocsPerRun(100, func() {
		err = ApplyPlan(api, plan, env)
	})
	require.NoError(t, err)
	assert.Zero(t, allocs)
}

func TestNormalizeActionsOrderingDeterminism(t *testing.T) {
	meta := chartengine.ChartMeta{
		Title:     "Requests",
		Family:    "Service",
		Context:   "requests",
		Units:     "requests/s",
		Algorithm: chartengine.AlgorithmIncremental,
		Type:      chartengine.ChartTypeLine,
	}

	tests := map[string]struct {
		actions []EngineAction
	}{
		"preserves update/remove order and groups create actions by chart id": {
			actions: []EngineAction{
				chartengine.UpdateChartAction{
					ChartID: "chart_b",
				},
				chartengine.RemoveDimensionAction{
					ChartID:   "chart_b",
					Name:      "dim_b",
					ChartMeta: meta,
				},
				chartengine.RemoveDimensionAction{
					ChartID:   "chart_a",
					Name:      "dim_a",
					ChartMeta: meta,
				},
				chartengine.RemoveChartAction{
					ChartID: "chart_b",
					Meta:    meta,
				},
				chartengine.RemoveChartAction{
					ChartID: "chart_a",
					Meta:    meta,
				},
				chartengine.CreateDimensionAction{
					ChartID:   "chart_b",
					Name:      "dim_b",
					ChartMeta: meta,
				},
				chartengine.CreateChartAction{
					ChartID: "chart_b",
					Meta:    meta,
				},
				chartengine.CreateDimensionAction{
					ChartID:   "chart_a",
					Name:      "dim_a",
					ChartMeta: meta,
				},
				chartengine.CreateChartAction{
					ChartID: "chart_a",
					Meta:    meta,
				},
				&chartengine.UpdateChartAction{ChartID: "ignored_pointer"},
				chartengine.UpdateChartAction{ChartID: "chart_a"},
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			normalized := normalizeActions(tc.actions)

			var wire bytes.Buffer
			env := EmitEnv{TypeID: "job", CollectedAt: testSample}
			require.NoError(t, ApplyPlan(netdataapi.New(&wire), Plan{Actions: tc.actions}, env))
			var updates []string
			for line := range strings.SplitSeq(wire.String(), "\n") {
				if strings.HasPrefix(line, "BEGIN ") {
					updates = append(updates, line)
				}
			}
			assert.Equal(t, []string{"BEGIN 'job.chart_b'", "BEGIN 'job.chart_a'"}, updates)

			require.Len(t, normalized.removeDimensions, 2)
			assert.Equal(t, "chart_b", normalized.removeDimensions[0].ChartID)
			assert.Equal(t, "chart_a", normalized.removeDimensions[1].ChartID)

			require.Len(t, normalized.removeCharts, 2)
			assert.Equal(t, "chart_b", normalized.removeCharts[0].ChartID)
			assert.Equal(t, "chart_a", normalized.removeCharts[1].ChartID)

			require.Len(t, normalized.createCharts, 2)
			assert.Contains(t, normalized.createCharts, "chart_a")
			assert.Contains(t, normalized.createCharts, "chart_b")
			require.Len(t, normalized.createDimsByID["chart_a"], 1)
			require.Len(t, normalized.createDimsByID["chart_b"], 1)
		})
	}
}

func TestApplyPlanBackslashesCannotEscapeFieldBoundaries(t *testing.T) {
	var out bytes.Buffer
	plan := Plan{Actions: []EngineAction{chartengine.CreateChartAction{
		ChartID: "check",
		Meta: chartengine.ChartMeta{
			Title:   `Service\Check\`,
			Context: "check.state",
			Units:   "state",
			Family:  "Checks",
			Type:    chartengine.ChartTypeLine,
		},
		Labels: map[string]string{"path": `C:\checks\`, "plain": "unchanged"},
	}}}
	require.NoError(t, ApplyPlan(netdataapi.New(&out), plan, EmitEnv{TypeID: "test", UpdateEvery: 1, JobName: "job", CollectedAt: testSample}))
	// The Agent already converts label backslashes to slashes. Leaving a trailing
	// backslash in a quoted field instead makes its splitter consume the closing
	// quote and merge label source into the value ("C:/checks/_", rather than this).
	assert.Contains(t, out.String(), "CLABEL 'path' 'C:/checks/' '1'\n")
	assert.Contains(t, out.String(), "CLABEL 'plain' 'unchanged' '1'\n")
	assert.Contains(t, out.String(), "'Service/Check/'")
}

// Every chart update ends with its collection time, so a plan with updates needs
// one; a plan without updates (for example cleanup obsoletion) does not.
func TestApplyPlanCollectionTimeRule(t *testing.T) {
	meta := chartengine.ChartMeta{Title: "Work", Units: "ops", Family: "Work", Context: "work", Type: chartengine.ChartTypeLine}
	tests := map[string]struct {
		actions []EngineAction
		sample  netdataapi.SampleTime
		wantErr bool
	}{
		"updates without a collection time": {
			actions: []EngineAction{UpdateChartAction{ChartID: "work", Values: []UpdateDimensionValue{{Name: "ops", Int64: 1}}}},
			wantErr: true,
		},
		"updates with a collection time": {
			actions: []EngineAction{UpdateChartAction{ChartID: "work", Values: []UpdateDimensionValue{{Name: "ops", Int64: 1}}}},
			sample:  testSample,
		},
		"removal without a collection time": {
			actions: []EngineAction{RemoveChartAction{ChartID: "work", Meta: meta}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			err := ApplyPlan(netdataapi.New(&buf), Plan{Actions: tc.actions}, EmitEnv{TypeID: "job", UpdateEvery: 1, CollectedAt: tc.sample})
			if tc.wantErr {
				require.Error(t, err)
				assert.Empty(t, buf.String())
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestBufferedUpdateWireAndPreflight(t *testing.T) {
	update := UpdateChartAction{
		ChartID:   "sample",
		Values:    []UpdateDimensionValue{{Name: "busy", Int64: 7}, {Name: "idle", IsEmpty: true}},
		Variables: []UpdateVariableValue{{Name: "limit", Value: 12.5}},
	}
	emit := func(action EngineAction, env EmitEnv) (string, error) {
		var wire bytes.Buffer
		plan := Plan{Actions: []EngineAction{action, CreateChartAction{ChartID: "definition"}}}
		err := ApplyPlan(netdataapi.New(&wire), plan, env)
		return wire.String(), err
	}
	env := EmitEnv{TypeID: "job", CollectedAt: testSample}
	want, err := emit(update, env)
	require.NoError(t, err)
	got, err := emit(&bufferedUpdate{Action: update}, env)
	require.NoError(t, err)
	require.Equal(t, want, got)

	got, err = emit(&bufferedUpdate{Action: update}, EmitEnv{TypeID: "job"})
	require.ErrorContains(t, err, "collection time")
	require.Empty(t, got)

	env.TypeID = strings.Repeat("x", maxTypeIDLen-2)
	got, err = emit(&bufferedUpdate{Action: update}, env)
	require.ErrorIs(t, err, ErrTypeIDBudgetExceeded)
	require.ErrorContains(t, err, ".sample")
	require.Empty(t, got)
}

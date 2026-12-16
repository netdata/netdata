// SPDX-License-Identifier: GPL-3.0-or-later

package intelgpu

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

var (
	dataConfigJSON, _      = os.ReadFile("testdata/config.json")
	dataConfigYAML, _      = os.ReadFile("testdata/config.yaml")
	dataIntelTopGpuJSON, _ = os.ReadFile("testdata/igt.json")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":      dataConfigJSON,
		"dataConfigYAML":      dataConfigYAML,
		"dataIntelTopGpuJSON": dataIntelTopGpuJSON,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	collr := New()
	require.NoError(t, collr.Init(t.Context()))
	defer collr.Cleanup(t.Context())

	topExec, ok := collr.exec.(*intelGpuTopExec)
	require.True(t, ok)
	assert.Nil(t, topExec.stopSource, "Init does not start intel_gpu_top")
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		exec     *mockIntelGpuTop
		wantFail bool
	}{
		"fresh sample": {
			exec: &mockIntelGpuTop{
				gpuSummaryJson: dataIntelTopGpuJSON,
			},
		},
		"not initialized": {wantFail: true},
		"start error": {
			exec: &mockIntelGpuTop{
				startErr:       errors.New("start failed"),
				gpuSummaryJson: dataIntelTopGpuJSON,
			},
			wantFail: true,
		},
		"query error": {
			exec: &mockIntelGpuTop{
				queryErr: errors.New("no fresh sample"),
			},
			wantFail: true,
		},
		"no engines": {
			exec: &mockIntelGpuTop{
				gpuSummaryJson: []byte(`{"engines":{}}`),
			},
			wantFail: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			if test.exec != nil {
				collr.exec = test.exec
			}
			err := collr.Check(t.Context())
			if test.wantFail {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Zero(t, collr.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	collr := New()
	collr.exec = &mockIntelGpuTop{
		gpuSummaryJson: dataIntelTopGpuJSON,
	}
	assertTopSample(t, collr)
	collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})
}

func assertTopSample(t *testing.T, collr *Collector) {
	t.Helper()
	got, err := collecttest.CollectScalarSeries(collr, metrix.ReadFlatten())
	require.NoError(t, err)
	want := map[string]float64{
		"frequency_actual": 125308,
		"power_gpu":        323,
		"power_package":    1665,
		`engine_busy{engine_class="Blitter",engine_instance="Blitter/0",measure_field="busy"}`:           0,
		`engine_busy{engine_class="Render/3D",engine_instance="Render/3D/0",measure_field="busy"}`:       9609,
		`engine_busy{engine_class="Video",engine_instance="Video/0",measure_field="busy"}`:               7295,
		`engine_busy{engine_class="Video",engine_instance="Video/1",measure_field="busy"}`:               7740,
		`engine_busy{engine_class="VideoEnhance",engine_instance="VideoEnhance/0",measure_field="busy"}`: 0,
	}
	assert.Equal(t, want, got)
}

func TestCollector_CollectFailureAndRecovery(t *testing.T) {
	for name, input := range map[string]mockIntelGpuTop{
		"query error":      {queryErr: errors.New("no fresh sample")},
		"empty sample":     {},
		"malformed sample": {gpuSummaryJson: []byte(`{"engines":`)},
		"missing engines":  {gpuSummaryJson: []byte(`{"frequency":{"actual":42}}`)},
		"empty engines":    {gpuSummaryJson: []byte(`{"engines":{}}`)},
	} {
		t.Run(name, func(t *testing.T) {
			collr := New()
			mock := &mockIntelGpuTop{
				gpuSummaryJson: dataIntelTopGpuJSON,
			}
			collr.exec = mock
			require.NoError(t, collectCycle(t.Context(), collr))
			before := collr.MetricStore().Read().CollectMeta()

			*mock = input
			require.Error(t, collectCycle(t.Context(), collr))
			reader := collr.MetricStore().Read()
			assert.Equal(t, before.LastSuccessSeq, reader.CollectMeta().LastSuccessSeq)
			assert.Equal(t, before.LastAttemptSeq+1, reader.CollectMeta().LastAttemptSeq)
			_, ok := reader.Value("frequency_actual", nil)
			assert.False(t, ok, "the previous sample must not appear fresh")

			*mock = mockIntelGpuTop{
				gpuSummaryJson: dataIntelTopGpuJSON,
			}
			assertTopSample(t, collr)
		})
	}
}

func TestCollector_CollectCanceled(t *testing.T) {
	collr := New()
	collr.exec = &mockIntelGpuTop{
		gpuSummaryJson: dataIntelTopGpuJSON,
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, collectCycle(ctx, collr), context.Canceled)
	assert.Zero(t, collr.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_Cleanup(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *Collector){
		"not initialized": func(*testing.T, *Collector) {},
		"after check": func(t *testing.T, c *Collector) {
			c.exec = &mockIntelGpuTop{
				gpuSummaryJson: dataIntelTopGpuJSON,
			}
			require.NoError(t, c.Check(t.Context()))
		},
		"after collect": func(t *testing.T, c *Collector) {
			c.exec = &mockIntelGpuTop{
				gpuSummaryJson: dataIntelTopGpuJSON,
			}
			require.NoError(t, collectCycle(t.Context(), c))
		},
	} {
		t.Run(name, func(t *testing.T) {
			collr := New()
			prepare(t, collr)
			mock, _ := collr.exec.(*mockIntelGpuTop)
			collr.Cleanup(t.Context())
			collr.Cleanup(t.Context())
			if mock != nil {
				assert.Equal(t, 1, mock.stopCalls)
			}
			assert.Error(t, collectCycle(t.Context(), collr))
		})
	}
}

func collectCycle(ctx context.Context, collr *Collector) error {
	store, ok := metrix.AsCycleManagedStore(collr.MetricStore())
	if !ok {
		return errors.New("expected a cycle-managed store")
	}
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := collr.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

type mockIntelGpuTop struct {
	startErr       error
	queryErr       error
	gpuSummaryJson []byte
	stopCalls      int
}

func (m *mockIntelGpuTop) start(context.Context) error {
	return m.startErr
}

func (m *mockIntelGpuTop) queryGPUSummaryJson() ([]byte, error) {
	return m.gpuSummaryJson, m.queryErr
}

func (m *mockIntelGpuTop) stop() {
	m.stopCalls++
}

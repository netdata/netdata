// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package intelgpu

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataSampleJSON, _ = os.ReadFile("testdata/igt.json") // intel_gpu_top before 1.28: one entry per physical engine
)

// sampleReadings are the readings of dataSampleJSON.
var sampleReadings = map[string]int64{
	"frequency_actual":                           125308,
	"power_gpu":                                  323,
	"power_package":                              1665,
	engineBusy("Render/3D/0", "Render/3D"):       9609,
	engineBusy("Blitter/0", "Blitter"):           0,
	engineBusy("Video/0", "Video"):               7295,
	engineBusy("Video/1", "Video"):               7740,
	engineBusy("VideoEnhance/0", "VideoEnhance"): 0,
}

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
		"dataSampleJSON": dataSampleJSON,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		top     fakeGPUTop
		wantErr string
	}{
		"sample": {
			top: fakeGPUTop{
				sample: dataSampleJSON,
			},
		},
		"intel_gpu_top does not start": {
			top: fakeGPUTop{
				sample:   dataSampleJSON,
				startErr: errors.New("start failed"),
			},
			wantErr: "start failed",
		},
		"no sample": {
			top: fakeGPUTop{
				sampleErr: errors.New("no fresh sample"),
			},
			wantErr: "no fresh sample",
		},
		"no engines": {
			top: fakeGPUTop{
				sample: []byte(`{"engines":{}}`),
			},
			wantErr: "intel_gpu_top reported no engines",
		},
	} {
		t.Run(name, func(t *testing.T) {
			err := newTestCollector(&tc.top).Check(t.Context())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		sample []byte
		want   map[string]int64
	}{
		"physical engines": {
			sample: dataSampleJSON,
			want:   sampleReadings,
		},
		"engine classes": {
			sample: []byte(`{
				"frequency": {"requested": 701.2, "actual": 699.999, "unit": "MHz"},
				"power": {"GPU": 0.015, "Package": 9.5, "unit": "W"},
				"engines": {
					"Render/3D": {"busy": 1.239, "sema": 0, "wait": 0, "unit": "%"},
					"Blitter": {"busy": 0, "sema": 0, "wait": 0, "unit": "%"},
					"Video": {"busy": 99.999, "sema": 0, "wait": 0, "unit": "%"},
					"VideoEnhance": {"busy": 50, "sema": 0, "wait": 0, "unit": "%"},
					"Compute": {"busy": 100, "sema": 0, "wait": 0, "unit": "%"},
					"[unknown]": {"busy": 7, "sema": 0, "wait": 0, "unit": "%"}
				}
			}`),
			want: map[string]int64{
				"frequency_actual":                         69999,
				"power_gpu":                                1,
				"power_package":                            950,
				engineBusy("Render/3D", "Render/3D"):       123,
				engineBusy("Blitter", "Blitter"):           0,
				engineBusy("Video", "Video"):               9999,
				engineBusy("VideoEnhance", "VideoEnhance"): 5000,
				engineBusy("Compute", "Compute"):           10000,
				engineBusy("[unknown]", "unknown"):         700,
			},
		},
		"discrete GPU without power readings": {
			sample: []byte(`{"frequency": {"actual": 2400}, "engines": {"Compute": {"busy": 1}}}`),
			want: map[string]int64{
				"frequency_actual":               240000,
				"power_gpu":                      0,
				"power_package":                  0,
				engineBusy("Compute", "Compute"): 100,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&fakeGPUTop{
				sample: tc.sample,
			})
			got, err := collectReadings(c)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_Collect_MissingEngineIsAGap(t *testing.T) {
	top := &fakeGPUTop{
		sample: []byte(`{"engines": {"Video/0": {"busy": 42}}}`),
	}
	c := newTestCollector(top)
	require.NoError(t, c.Check(t.Context()))

	for _, step := range []struct {
		name   string
		sample string
		want   map[string]int64
	}{
		{
			name:   "an engine seen only by Check",
			sample: `{"engines": {"Video/1": {"busy": 0}}}`,
			want: map[string]int64{
				engineBusy("Video/0", "Video"): gap,
				engineBusy("Video/1", "Video"): 0,
			},
		},
		{
			name:   "an engine seen by the previous collection",
			sample: `{"engines": {"Video/0": {"busy": 8.125}}}`,
			want: map[string]int64{
				engineBusy("Video/0", "Video"): 812,
				engineBusy("Video/1", "Video"): gap,
			},
		},
	} {
		top.sample = []byte(step.sample)
		got, err := collectReadings(c)
		require.NoError(t, err, step.name)
		for _, name := range []string{"frequency_actual", "power_gpu", "power_package"} {
			delete(got, name)
		}
		assert.Equal(t, step.want, got, step.name)
	}
}

func TestCollector_Collect_RecoversAfterFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		failure fakeGPUTop
		wantErr string
	}{
		"no fresh sample": {
			failure: fakeGPUTop{
				sampleErr: errors.New("no fresh sample"),
			},
			wantErr: "no fresh sample",
		},
		"malformed sample": {
			failure: fakeGPUTop{
				sample: []byte(`{"engines":`),
			},
			wantErr: "decode intel_gpu_top sample",
		},
		"sample without engines": {
			failure: fakeGPUTop{
				sample: []byte(`{"frequency": {"actual": 42}}`),
			},
			wantErr: "intel_gpu_top reported no engines",
		},
	} {
		t.Run(name, func(t *testing.T) {
			top := &fakeGPUTop{
				sample: dataSampleJSON,
			}
			c := newTestCollector(top)
			_, err := collectReadings(c)
			require.NoError(t, err)

			*top = tc.failure
			_, err = collectReadings(c)
			require.ErrorContains(t, err, tc.wantErr)

			*top = fakeGPUTop{
				sample: dataSampleJSON,
			}
			got, err := collectReadings(c)
			require.NoError(t, err)
			assert.Equal(t, sampleReadings, got)
		})
	}
}

func TestCollector_Collect_Canceled(t *testing.T) {
	c := newTestCollector(&fakeGPUTop{
		sample: dataSampleJSON,
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func TestCollector_Cleanup(t *testing.T) {
	t.Run("before Init", func(t *testing.T) {
		assert.NotPanics(t, func() { New().Cleanup(t.Context()) })
	})
	t.Run("before Check", func(t *testing.T) {
		c := New()
		require.NoError(t, c.Init(t.Context()))
		assert.NotPanics(t, func() { c.Cleanup(t.Context()) })
	})
	t.Run("after Check", func(t *testing.T) {
		top := &fakeGPUTop{
			sample: dataSampleJSON,
		}
		c := newTestCollector(top)
		require.NoError(t, c.Check(t.Context()))
		c.Cleanup(t.Context())
		assert.True(t, top.stopped)
	})
}

// fakeGPUTop answers with the same sample or error every time.
type fakeGPUTop struct {
	sample    []byte
	startErr  error
	sampleErr error
	stopped   bool
}

func (f *fakeGPUTop) start(context.Context) error   { return f.startErr }
func (f *fakeGPUTop) latestSample() ([]byte, error) { return f.sample, f.sampleErr }
func (f *fakeGPUTop) stop()                         { f.stopped = true }

func newTestCollector(top gpuTop) *Collector {
	c := New()
	c.top = top
	return c
}

// gap stands for a reading that is not available.
const gap = math.MinInt64

// collectReadings runs one collection and returns its series as integers, the way the Agent gets them.
func collectReadings(c *Collector) (map[string]int64, error) {
	series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	if err != nil {
		return nil, err
	}
	readings := make(map[string]int64)
	for name, value := range series {
		if math.IsNaN(value) {
			readings[name] = gap
			continue
		}
		readings[name] = int64(value)
	}
	return readings, nil
}

// engineBusy returns the series name of an engine's busy time.
func engineBusy(instance, class string) string {
	return fmt.Sprintf(`engine_busy{engine_class=%q,engine_instance=%q,measure_field="busy"}`, class, instance)
}

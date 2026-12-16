// SPDX-License-Identifier: GPL-3.0-or-later

package nvidia_smi

import (
	"context"
	"errors"
	"math"
	"os"
	"runtime"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")

	dataXMLRTX2080Win, _          = os.ReadFile("testdata/rtx-2080-win.xml")
	dataXMLRTX4090Driver535, _    = os.ReadFile("testdata/rtx-4090-driver-535.xml")
	dataXMLRTXPRO6000Driver580, _ = os.ReadFile("testdata/rtx-pro-6000-driver-580.xml")
	dataXMLRTX3060, _             = os.ReadFile("testdata/rtx-3060.xml")
	dataXMLTeslaP100, _           = os.ReadFile("testdata/tesla-p100.xml")

	dataXMLA100SXM4MIG, _ = os.ReadFile("testdata/a100-sxm4-mig.xml")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON":             dataConfigJSON,
		"dataConfigYAML":             dataConfigYAML,
		"dataXMLRTX2080Win":          dataXMLRTX2080Win,
		"dataXMLRTX4090Driver535":    dataXMLRTX4090Driver535,
		"dataXMLRTXPRO6000Driver580": dataXMLRTXPRO6000Driver580,
		"dataXMLRTX3060":             dataXMLRTX3060,
		"dataXMLTeslaP100":           dataXMLTeslaP100,
		"dataXMLA100SXM4MIG":         dataXMLA100SXM4MIG,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	creator, ok := collectorapi.DefaultRegistry.Lookup("nvidia_smi")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	assert.Nil(t, creator.Create)
	c := creator.CreateV2().(*Collector)
	assert.NotNil(t, c.MetricStore())
	assert.Equal(t, runtime.GOOS != "windows", c.LoopMode)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("ProgramFiles", t.TempDir())
	t.Setenv("SystemRoot", t.TempDir())
	require.Error(t, c.Init(t.Context()))
	c.Cleanup(t.Context())

	// Exercise path validation without executing anything on the host.
	if runtime.GOOS == "windows" {
		c.BinaryPath = collecttest.InstallFakeExecutable(t, "nvidia-smi")
		c.LoopMode = true
	} else {
		c.BinaryPath = "/bin/sh"
	}
	c.UpdateEvery = creator.Defaults.UpdateEvery
	require.NoError(t, c.Init(t.Context()))
	if runtime.GOOS == "windows" {
		assert.False(t, c.LoopMode)
	}
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		data    []byte
		err     error
		wantErr string
	}{
		"GPU":          {data: dataXMLRTX3060},
		"MIG":          {data: dataXMLA100SXM4MIG},
		"no GPU":       {data: []byte("<nvidia_smi_log/>"), wantErr: "no metrics"},
		"missing UUID": {data: []byte("<nvidia_smi_log><gpu><uuid>[N/A]</uuid></gpu></nvidia_smi_log>"), wantErr: "no metrics"},
		"query failed": {err: errors.New("device unavailable"), wantErr: "device unavailable"},
		"bad XML":      {data: []byte("<nvidia_smi_log>"), wantErr: "decode"},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &mockNvidiaSmi{
				gpuInfo: tc.data,
				err:     tc.err,
			}
			err := c.Check(t.Context())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		xml  []byte
		want map[string]float64
	}{
		"A100 with MIG": {
			xml: dataXMLA100SXM4MIG,
			want: map[string]float64{
				"gpu_pcie_rx":              0,
				"gpu_pcie_tx":              0,
				"gpu_pcie_rx_utilization":  0,
				"gpu_pcie_tx_utilization":  0,
				"gpu_graphics_clock":       1410,
				"gpu_video_clock":          1275,
				"gpu_sm_clock":             1410,
				"gpu_memory_clock":         1215,
				"gpu_memory_fb_free":       42273341440,
				"gpu_memory_fb_used":       39845888,
				"gpu_memory_fb_reserved":   634388480,
				"gpu_memory_bar1_free":     68718428160,
				"gpu_memory_bar1_used":     1048576,
				"gpu_temperature":          36,
				"gpu_voltage_value":        881,
				"gpu_power_draw_value":     66,
				"gpu_performance_state_P0": 1,
				"gpu_mig_enabled":          1,
				"gpu_mig_disabled":         0,
				"gpu_mig_devices":          2,
				"1/mig_memory_fb_free":     20916994048,
				"1/mig_memory_fb_used":     19922944,
				"1/mig_memory_fb_reserved": 0,
				"1/mig_memory_bar1_free":   34358689792,
				"1/mig_memory_bar1_used":   0,
				"2/mig_memory_fb_free":     20916994048,
				"2/mig_memory_fb_used":     19922944,
				"2/mig_memory_fb_reserved": 0,
				"2/mig_memory_bar1_free":   34358689792,
				"2/mig_memory_bar1_used":   0,
			},
		},
		"RTX 2080 Windows": {
			xml: dataXMLRTX2080Win,
			want: map[string]float64{
				"gpu_pcie_rx":                   93184000,
				"gpu_pcie_tx":                   13312000,
				"gpu_pcie_rx_utilization":       59,
				"gpu_pcie_tx_utilization":       8,
				"gpu_graphics_clock":            193,
				"gpu_video_clock":               539,
				"gpu_sm_clock":                  193,
				"gpu_memory_clock":              403,
				"gpu_memory_fb_free":            7494172672,
				"gpu_memory_fb_used":            903872512,
				"gpu_memory_fb_reserved":        190840832,
				"gpu_memory_bar1_free":          266338304,
				"gpu_memory_bar1_used":          2097152,
				"gpu_temperature":               29,
				"gpu_fan_speed_value":           37,
				"gpu_power_draw_value":          14,
				"gpu_performance_state_P8":      1,
				"gpu_utilization_value":         2,
				"gpu_memory_utilization_value":  7,
				"gpu_decoder_utilization_value": 0,
				"gpu_encoder_utilization_value": 0,
			},
		},
		"RTX 3060": {
			xml: dataXMLRTX3060,
			want: map[string]float64{
				"gpu_pcie_rx":                   0,
				"gpu_pcie_tx":                   0,
				"gpu_pcie_rx_utilization":       0,
				"gpu_pcie_tx_utilization":       0,
				"gpu_graphics_clock":            210,
				"gpu_video_clock":               555,
				"gpu_sm_clock":                  210,
				"gpu_memory_clock":              405,
				"gpu_memory_fb_free":            6228541440,
				"gpu_memory_fb_used":            5242880,
				"gpu_memory_fb_reserved":        206569472,
				"gpu_memory_bar1_free":          8586788864,
				"gpu_memory_bar1_used":          3145728,
				"gpu_temperature":               45,
				"gpu_voltage_value":             631,
				"gpu_power_draw_value":          8,
				"gpu_performance_state_P8":      1,
				"gpu_utilization_value":         0,
				"gpu_memory_utilization_value":  0,
				"gpu_decoder_utilization_value": 0,
				"gpu_encoder_utilization_value": 0,
			},
		},
		"RTX 4090 driver 535": {
			xml: dataXMLRTX4090Driver535,
			want: map[string]float64{
				"gpu_pcie_rx":                   0,
				"gpu_pcie_tx":                   0,
				"gpu_pcie_rx_utilization":       0,
				"gpu_pcie_tx_utilization":       0,
				"gpu_graphics_clock":            210,
				"gpu_video_clock":               1185,
				"gpu_sm_clock":                  210,
				"gpu_memory_clock":              405,
				"gpu_memory_fb_free":            25390219264,
				"gpu_memory_fb_used":            2097152,
				"gpu_memory_fb_reserved":        362807296,
				"gpu_memory_bar1_free":          267386880,
				"gpu_memory_bar1_used":          1048576,
				"gpu_temperature":               40,
				"gpu_voltage_value":             880,
				"gpu_power_draw_value":          26,
				"gpu_performance_state_P8":      1,
				"gpu_fan_speed_value":           0,
				"gpu_utilization_value":         0,
				"gpu_memory_utilization_value":  0,
				"gpu_decoder_utilization_value": 0,
				"gpu_encoder_utilization_value": 0,
			},
		},
		"RTX PRO 6000 driver 580": {
			xml: dataXMLRTXPRO6000Driver580,
			want: map[string]float64{
				"gpu_temperature":          37,
				"gpu_fan_speed_value":      40,
				"gpu_power_draw_value":     66,
				"gpu_performance_state_P8": 1,
			},
		},
		"Tesla P100": {
			xml: dataXMLTeslaP100,
			want: map[string]float64{
				"gpu_pcie_rx":                   0,
				"gpu_pcie_tx":                   0,
				"gpu_pcie_rx_utilization":       0,
				"gpu_pcie_tx_utilization":       0,
				"gpu_graphics_clock":            405,
				"gpu_video_clock":               835,
				"gpu_sm_clock":                  405,
				"gpu_memory_clock":              715,
				"gpu_memory_fb_free":            17070817280,
				"gpu_memory_fb_used":            0,
				"gpu_memory_fb_reserved":        108003328,
				"gpu_memory_bar1_free":          17177772032,
				"gpu_memory_bar1_used":          2097152,
				"gpu_temperature":               38,
				"gpu_power_draw_value":          26,
				"gpu_performance_state_P0":      1,
				"gpu_utilization_value":         0,
				"gpu_memory_utilization_value":  0,
				"gpu_decoder_utilization_value": 0,
				"gpu_encoder_utilization_value": 0,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &mockNvidiaSmi{
				gpuInfo: tc.xml,
			}
			require.NoError(t, c.Check(t.Context()))
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, tc.want, measuredValues(c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_PartialReadings(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want map[string]float64
	}{
		"known PCIe capacity with one transfer direction unavailable": {
			body: `<pci>
				<pci_gpu_link_info>
					<pcie_gen><max_link_gen>3</max_link_gen></pcie_gen>
					<link_widths><max_link_width>16x</max_link_width></link_widths>
				</pci_gpu_link_info>
				<tx_util>N/A</tx_util><rx_util>0 KB/s</rx_util>
			</pci>`,
			want: map[string]float64{
				"gpu_pcie_rx":             0,
				"gpu_pcie_rx_utilization": 0,
				"gpu_pcie_tx_utilization": 0,
			},
		},
		"compute instances share a GPU instance": {
			body: `<mig_mode><current_mig>Enabled</current_mig></mig_mode>
			<mig_devices>
				<mig_device>
					<gpu_instance_id>1</gpu_instance_id><compute_instance_id>0</compute_instance_id>
					<fb_memory_usage><used>12 MiB</used><free>10 MiB</free></fb_memory_usage>
				</mig_device>
				<mig_device>
					<gpu_instance_id>1</gpu_instance_id><compute_instance_id>1</compute_instance_id>
					<fb_memory_usage><used>14 MiB</used><free>N/A</free></fb_memory_usage>
				</mig_device>
			</mig_devices>`,
			want: map[string]float64{
				"gpu_mig_enabled":      1,
				"gpu_mig_disabled":     0,
				"gpu_mig_devices":      2,
				"1/mig_memory_fb_used": 14 * 1024 * 1024,
				"1/mig_memory_fb_free": 10 * 1024 * 1024,
			},
		},
		"average power is the last fallback": {
			body: `<gpu_power_readings>
				<power_draw>[N/A]</power_draw>
				<instant_power_draw>N/A</instant_power_draw>
				<average_power_draw>12.75 W</average_power_draw>
			</gpu_power_readings>`,
			want: map[string]float64{"gpu_power_draw_value": 12},
		},
		"legacy power reading takes precedence": {
			body: `<power_readings><power_draw>10.9 W</power_draw></power_readings>
			<gpu_power_readings><power_draw>20 W</power_draw></gpu_power_readings>`,
			want: map[string]float64{"gpu_power_draw_value": 10},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &mockNvidiaSmi{
				gpuInfo: []byte("<nvidia_smi_log><gpu><uuid>GPU-A</uuid>" + tc.body + "</gpu></nvidia_smi_log>"),
			}
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, tc.want, measuredValues(c))
		})
	}
}

func TestCollector_AbortAndRetry(t *testing.T) {
	c := New()
	require.Error(t, collectCycle(t.Context(), c))
	mock := &mockNvidiaSmi{
		gpuInfo: dataXMLRTX3060,
	}
	c.exec = mock
	require.NoError(t, collectCycle(t.Context(), c))
	want := measuredValues(c)
	seq := c.MetricStore().Read().CollectMeta().LastSuccessSeq

	for _, failure := range []mockNvidiaSmi{
		{err: errors.New("query failed")},
		{gpuInfo: []byte("<nvidia_smi_log><gpu>")},
		{gpuInfo: []byte("<unexpected/>")},
	} {
		*mock = failure
		require.Error(t, collectCycle(t.Context(), c))
		meta := c.MetricStore().Read().CollectMeta()
		assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
		assert.Equal(t, seq, meta.LastSuccessSeq)
		assert.Empty(t, measuredValues(c))
	}
	mock.gpuInfo = dataXMLRTX3060
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, want, measuredValues(c))
}

func collectCycle(ctx context.Context, c *Collector) error {
	managed, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := managed.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// The fixtures contain one GPU each. Include every numeric reading and only the active P-state.
func measuredValues(c *Collector) map[string]float64 {
	out := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		if math.IsNaN(value) {
			return
		}
		if state, ok := labels.Get("gpu_performance_state"); ok {
			if value == 0 {
				return
			}
			name += "_" + state
		}
		if id, ok := labels.Get("gpu_instance_id"); ok {
			name = id + "/" + name
		}
		out[name] = value
	})
	return out
}

type mockNvidiaSmi struct {
	gpuInfo []byte
	err     error
}

func (m *mockNvidiaSmi) start(context.Context) error                  { return nil }
func (m *mockNvidiaSmi) queryGPUInfo(context.Context) ([]byte, error) { return m.gpuInfo, m.err }
func (m *mockNvidiaSmi) stop() error                                  { return nil }

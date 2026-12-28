// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || windows

package nvidia_smi

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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
	dataXMLA100SXM4MIG, _         = os.ReadFile("testdata/a100-sxm4-mig.xml")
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

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		smi     fakeSMI
		wantErr string
	}{
		"GPU": {
			smi: fakeSMI{
				data: dataXMLRTX3060,
			},
		},
		"GPU with MIG": {
			smi: fakeSMI{
				data: dataXMLA100SXM4MIG,
			},
		},
		"no GPUs": {
			smi: fakeSMI{
				data: gpuListing(),
			},
			wantErr: "nvidia-smi lists no GPUs",
		},
		"GPU without a UUID": {
			smi: fakeSMI{
				data: gpuListing("<gpu><uuid>[N/A]</uuid></gpu>"),
			},
			wantErr: "nvidia-smi lists no GPUs",
		},
		"failed start": {
			smi: fakeSMI{
				startErr: errors.New("start failed"),
			},
			wantErr: "start failed",
		},
		"failed query": {
			smi: fakeSMI{
				queryErr: errors.New("query failed"),
			},
			wantErr: "query nvidia-smi: query failed",
		},
		"truncated XML": {
			smi: fakeSMI{
				data: []byte("<nvidia_smi_log><gpu>"),
			},
			wantErr: "decode nvidia-smi XML",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&tc.smi)
			err := c.Check(t.Context())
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
		xml  []byte
		want map[string]int64
	}{
		"A100 with MIG": {
			xml: dataXMLA100SXM4MIG,
			want: map[string]int64{
				"gpu_pcie_rx":              0,
				"gpu_pcie_tx":              0,
				"gpu_pcie_rx_utilization":  0,
				"gpu_pcie_tx_utilization":  0,
				"gpu_clock_graphics":       1410,
				"gpu_clock_video":          1275,
				"gpu_clock_sm":             1410,
				"gpu_clock_memory":         1215,
				"gpu_memory_fb_free":       42273341440,
				"gpu_memory_fb_used":       39845888,
				"gpu_memory_fb_reserved":   634388480,
				"gpu_memory_bar1_free":     68718428160,
				"gpu_memory_bar1_used":     1048576,
				"gpu_temperature_value":    36,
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
			want: map[string]int64{
				"gpu_pcie_rx":                   93184000,
				"gpu_pcie_tx":                   13312000,
				"gpu_pcie_rx_utilization":       59,
				"gpu_pcie_tx_utilization":       8,
				"gpu_clock_graphics":            193,
				"gpu_clock_video":               539,
				"gpu_clock_sm":                  193,
				"gpu_clock_memory":              403,
				"gpu_memory_fb_free":            7494172672,
				"gpu_memory_fb_used":            903872512,
				"gpu_memory_fb_reserved":        190840832,
				"gpu_memory_bar1_free":          266338304,
				"gpu_memory_bar1_used":          2097152,
				"gpu_temperature_value":         29,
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
			want: map[string]int64{
				"gpu_pcie_rx":                   0,
				"gpu_pcie_tx":                   0,
				"gpu_pcie_rx_utilization":       0,
				"gpu_pcie_tx_utilization":       0,
				"gpu_clock_graphics":            210,
				"gpu_clock_video":               555,
				"gpu_clock_sm":                  210,
				"gpu_clock_memory":              405,
				"gpu_memory_fb_free":            6228541440,
				"gpu_memory_fb_used":            5242880,
				"gpu_memory_fb_reserved":        206569472,
				"gpu_memory_bar1_free":          8586788864,
				"gpu_memory_bar1_used":          3145728,
				"gpu_temperature_value":         45,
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
			want: map[string]int64{
				"gpu_pcie_rx":                   0,
				"gpu_pcie_tx":                   0,
				"gpu_pcie_rx_utilization":       0,
				"gpu_pcie_tx_utilization":       0,
				"gpu_clock_graphics":            210,
				"gpu_clock_video":               1185,
				"gpu_clock_sm":                  210,
				"gpu_clock_memory":              405,
				"gpu_memory_fb_free":            25390219264,
				"gpu_memory_fb_used":            2097152,
				"gpu_memory_fb_reserved":        362807296,
				"gpu_memory_bar1_free":          267386880,
				"gpu_memory_bar1_used":          1048576,
				"gpu_temperature_value":         40,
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
			want: map[string]int64{
				"gpu_temperature_value":    37,
				"gpu_fan_speed_value":      40,
				"gpu_power_draw_value":     66,
				"gpu_performance_state_P8": 1,
			},
		},
		"Tesla P100": {
			xml: dataXMLTeslaP100,
			want: map[string]int64{
				"gpu_pcie_rx":                   0,
				"gpu_pcie_tx":                   0,
				"gpu_pcie_rx_utilization":       0,
				"gpu_pcie_tx_utilization":       0,
				"gpu_clock_graphics":            405,
				"gpu_clock_video":               835,
				"gpu_clock_sm":                  405,
				"gpu_clock_memory":              715,
				"gpu_memory_fb_free":            17070817280,
				"gpu_memory_fb_used":            0,
				"gpu_memory_fb_reserved":        108003328,
				"gpu_memory_bar1_free":          17177772032,
				"gpu_memory_bar1_used":          2097152,
				"gpu_temperature_value":         38,
				"gpu_power_draw_value":          26,
				"gpu_performance_state_P0":      1,
				"gpu_utilization_value":         0,
				"gpu_memory_utilization_value":  0,
				"gpu_decoder_utilization_value": 0,
				"gpu_encoder_utilization_value": 0,
			},
		},
		"different value in every element": {
			xml: gpuListing(`<gpu>
				<uuid>GPU-A</uuid>
				<performance_state>P3</performance_state>
				<fan_speed>11 %</fan_speed>
				<pci>
					<pci_gpu_link_info>
						<pcie_gen><max_link_gen>3</max_link_gen></pcie_gen>
						<link_widths><max_link_width>16x</max_link_width></link_widths>
					</pci_gpu_link_info>
					<rx_util>1000000 KB/s</rx_util><tx_util>2000000 KB/s</tx_util>
				</pci>
				<utilization>
					<gpu_util>12 %</gpu_util><memory_util>13 %</memory_util>
					<encoder_util>14 %</encoder_util><decoder_util>15 %</decoder_util>
				</utilization>
				<fb_memory_usage><reserved>1 MiB</reserved><used>2 MiB</used><free>3 MiB</free></fb_memory_usage>
				<bar1_memory_usage><used>4 MiB</used><free>5 MiB</free></bar1_memory_usage>
				<temperature><gpu_temp>16 C</gpu_temp></temperature>
				<clocks>
					<graphics_clock>17 MHz</graphics_clock><sm_clock>18 MHz</sm_clock>
					<mem_clock>19 MHz</mem_clock><video_clock>20 MHz</video_clock>
				</clocks>
				<power_readings><power_draw>21 W</power_draw></power_readings>
				<voltage><graphics_volt>22 mV</graphics_volt></voltage>
				<mig_mode><current_mig>Enabled</current_mig></mig_mode>
				<mig_devices><mig_device>
					<gpu_instance_id>7</gpu_instance_id>
					<fb_memory_usage><reserved>6 MiB</reserved><used>7 MiB</used><free>8 MiB</free></fb_memory_usage>
					<bar1_memory_usage><used>9 MiB</used><free>10 MiB</free></bar1_memory_usage>
				</mig_device></mig_devices>
			</gpu>`),
			want: map[string]int64{
				"gpu_pcie_rx":                   1_024_000_000,
				"gpu_pcie_tx":                   2_048_000_000,
				"gpu_pcie_rx_utilization":       655, // hundredths of a percent of 15.63 GB/s
				"gpu_pcie_tx_utilization":       1310,
				"gpu_clock_graphics":            17,
				"gpu_clock_sm":                  18,
				"gpu_clock_memory":              19,
				"gpu_clock_video":               20,
				"gpu_temperature_value":         16,
				"gpu_memory_fb_reserved":        1 << 20,
				"gpu_memory_fb_used":            2 << 20,
				"gpu_memory_fb_free":            3 << 20,
				"gpu_memory_bar1_used":          4 << 20,
				"gpu_memory_bar1_free":          5 << 20,
				"gpu_performance_state_P3":      1,
				"gpu_fan_speed_value":           11,
				"gpu_utilization_value":         12,
				"gpu_memory_utilization_value":  13,
				"gpu_encoder_utilization_value": 14,
				"gpu_decoder_utilization_value": 15,
				"gpu_power_draw_value":          21,
				"gpu_voltage_value":             22,
				"gpu_mig_enabled":               1,
				"gpu_mig_disabled":              0,
				"gpu_mig_devices":               1,
				"7/mig_memory_fb_reserved":      6 << 20,
				"7/mig_memory_fb_used":          7 << 20,
				"7/mig_memory_fb_free":          8 << 20,
				"7/mig_memory_bar1_used":        9 << 20,
				"7/mig_memory_bar1_free":        10 << 20,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(&fakeSMI{
				data: tc.xml,
			})
			require.NoError(t, c.Check(t.Context()))

			got, err := collectReadings(c)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_Collect_PartialReadings(t *testing.T) {
	for name, tc := range map[string]struct {
		body string
		want map[string]int64
	}{
		"PCIe transfer direction without a reading is idle when the link capacity is known": {
			body: `<pci>
				<pci_gpu_link_info>
					<pcie_gen><max_link_gen>3</max_link_gen></pcie_gen>
					<link_widths><max_link_width>16x</max_link_width></link_widths>
				</pci_gpu_link_info>
				<tx_util>N/A</tx_util><rx_util>0 KB/s</rx_util>
			</pci>`,
			want: map[string]int64{
				"gpu_pcie_rx":             0,
				"gpu_pcie_rx_utilization": 0,
				"gpu_pcie_tx_utilization": 0,
			},
		},
		"compute instances share the memory of their GPU instance": {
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
			want: map[string]int64{
				"gpu_mig_enabled":      1,
				"gpu_mig_disabled":     0,
				"gpu_mig_devices":      2,
				"1/mig_memory_fb_used": 14 * 1024 * 1024,
				"1/mig_memory_fb_free": 10 * 1024 * 1024,
			},
		},
		"MIG is disabled": {
			body: "<mig_mode><current_mig>Disabled</current_mig></mig_mode>",
			want: map[string]int64{
				"gpu_mig_enabled":  0,
				"gpu_mig_disabled": 1,
				"gpu_mig_devices":  0,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := collectReadings(newTestCollector(&fakeSMI{
				data: gpuListing("<gpu><uuid>GPU-A</uuid>" + tc.body + "</gpu>"),
			}))
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCollector_Collect_RecoversAfterFailure(t *testing.T) {
	for name, failure := range map[string]fakeSMI{
		"failed query":        {queryErr: errors.New("query failed")},
		"truncated XML":       {data: []byte("<nvidia_smi_log><gpu>")},
		"unexpected document": {data: []byte("<unexpected/>")},
	} {
		t.Run(name, func(t *testing.T) {
			smi := &fakeSMI{
				data: dataXMLRTX3060,
			}
			c := newTestCollector(smi)
			want, err := collectReadings(c)
			require.NoError(t, err)

			*smi = failure
			_, err = collectReadings(c)
			require.Error(t, err)

			*smi = fakeSMI{
				data: dataXMLRTX3060,
			}
			got, err := collectReadings(c)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

// fakeSMI answers every query with the same output or error.
type fakeSMI struct {
	data     []byte
	startErr error
	queryErr error
}

func (f *fakeSMI) start(context.Context) error           { return f.startErr }
func (f *fakeSMI) query(context.Context) ([]byte, error) { return f.data, f.queryErr }
func (f *fakeSMI) stop()                                 {}

func newTestCollector(smi smiExec) *Collector {
	c := New()
	c.smi = smi
	return c
}

func gpuListing(gpus ...string) []byte {
	return []byte("<nvidia_smi_log>" + strings.Join(gpus, "") + "</nvidia_smi_log>")
}

// collectReadings runs one collection and returns the available readings as integers, the way the Agent gets them. It
// is for listings with one GPU: the names have no GPU labels, only the GPU instance ID and the active performance state.
func collectReadings(c *Collector) (map[string]int64, error) {
	if _, err := collecttest.CollectScalarSeries(c); err != nil {
		return nil, err
	}
	readings := make(map[string]int64)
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
		readings[name] = int64(value)
	})
	return readings, nil
}

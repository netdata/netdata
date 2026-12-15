// SPDX-License-Identifier: GPL-3.0-or-later

package nvme

import (
	"context"
	"errors"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	// Windows resolves the binary directly. Other platforms use ndsudo.
	collecttest.InstallFakeExecutable(t, "nvme")
	creator, ok := collectorapi.DefaultRegistry.Lookup("nvme")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	assert.Nil(t, creator.Create)
	c := creator.CreateV2()
	require.NoError(t, c.Init(t.Context()))
	assert.NotNil(t, c.MetricStore())
	assert.Implements(t, (*collectorapi.StaticChartTemplateProvider)(nil), c)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	New().Cleanup(t.Context())
}

func TestCollector_Check(t *testing.T) {
	for name, test := range map[string]struct {
		listErr error
		failed  map[string]bool
		empty   bool
		wantErr string
	}{
		"readable":             {},
		"one controller fails": {failed: map[string]bool{"/dev/nvme0": true}},
		"empty inventory":      {empty: true, wantErr: "no NVMe devices"},
		"list failed":          {listErr: errors.New("list failed"), wantErr: "list failed"},
		"no readable controller": {
			failed:  map[string]bool{"/dev/nvme0": true, "/dev/nvme1": true},
			wantErr: "smart-log",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
			cli.listErr, cli.failed = test.listErr, test.failed
			if test.empty {
				cli.inventory = readFile(t, "testdata/nvme-list-empty.json")
			}
			err := c.Check(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	v23 := map[string]float64{
		"smart_available_spare":                              100,
		"smart_critical_comp_time":                           0,
		"smart_critical_warning_available_spare":             0,
		"smart_critical_warning_nvm_subsystem_reliability":   0,
		"smart_critical_warning_persistent_memory_read_only": 0,
		"smart_critical_warning_read_only":                   0,
		"smart_critical_warning_temp_threshold":              0,
		"smart_critical_warning_volatile_mem_backup_failed":  0,
		"smart_data_units_read":                              5068041216000,
		"smart_data_units_written":                           69712734208000,
		"smart_media_errors":                                 0,
		"smart_num_err_log_entries":                          110,
		"smart_percentage_used":                              2,
		"smart_power_cycles":                                 64,
		"smart_power_on_time":                                17906400,
		"smart_temperature":                                  36,
		"smart_thm_temp1_total_time":                         0,
		"smart_thm_temp1_trans_count":                        0,
		"smart_thm_temp2_total_time":                         0,
		"smart_thm_temp2_trans_count":                        0,
		"smart_unsafe_shutdowns":                             39,
		"smart_warning_temp_time":                            0,
	}
	v211 := map[string]float64{
		"smart_available_spare":                              100,
		"smart_critical_comp_time":                           0,
		"smart_critical_warning_available_spare":             0,
		"smart_critical_warning_nvm_subsystem_reliability":   0,
		"smart_critical_warning_persistent_memory_read_only": 0,
		"smart_critical_warning_read_only":                   0,
		"smart_critical_warning_temp_threshold":              0,
		"smart_critical_warning_volatile_mem_backup_failed":  0,
		"smart_data_units_read":                              91155062272000,
		"smart_data_units_written":                           987485941760000,
		"smart_media_errors":                                 0,
		"smart_num_err_log_entries":                          212,
		"smart_percentage_used":                              30,
		"smart_power_cycles":                                 99,
		"smart_power_on_time":                                87926400,
		"smart_temperature":                                  50,
		"smart_thm_temp1_total_time":                         1474,
		"smart_thm_temp1_trans_count":                        3,
		"smart_thm_temp2_total_time":                         0,
		"smart_thm_temp2_trans_count":                        0,
		"smart_unsafe_shutdowns":                             49,
		"smart_warning_temp_time":                            0,
	}

	for name, test := range map[string]struct {
		version string
		log     string
		want    map[string]map[string]float64
	}{
		"numeric": {
			version: "v2.3",
			log:     "nvme-smart-log.json",
			want:    map[string]map[string]float64{"nvme0": v23, "nvme1": v23},
		},
		"quoted": {
			version: "v2.3",
			log:     "nvme-smart-log-string.json",
			want:    map[string]map[string]float64{"nvme0": v23, "nvme1": v23},
		},
		"floating point": {
			version: "v2.3",
			log:     "nvme-smart-log-float.json",
			want:    map[string]map[string]float64{"nvme0": v23, "nvme1": v23},
		},
		"nested controllers and warnings": {
			version: "v2.11",
			log:     "nvme-smart-log.json",
			want:    map[string]map[string]float64{"nvme0": v211, "nvme1": v211, "nvme2": v211},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := fixtureCollector(t, test.version, test.log)
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, test.want, seriesByDevice(c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CriticalWarnings(t *testing.T) {
	// The critical warning bits in NVMe Base Specification order, from bit 0.
	bits := []string{
		"available_spare",
		"temp_threshold",
		"nvm_subsystem_reliability",
		"read_only",
		"volatile_mem_backup_failed",
		"persistent_memory_read_only",
	}
	for name, test := range map[string]struct {
		warning string
		active  []string
	}{
		"none":              {warning: "0"},
		"available spare":   {warning: "1", active: []string{"available_spare"}},
		"temperature":       {warning: "2", active: []string{"temp_threshold"}},
		"reliability":       {warning: "4", active: []string{"nvm_subsystem_reliability"}},
		"read only":         {warning: "8", active: []string{"read_only"}},
		"backup":            {warning: "16", active: []string{"volatile_mem_backup_failed"}},
		"persistent memory": {warning: "32", active: []string{"persistent_memory_read_only"}},
		"quoted":            {warning: `"18"`, active: []string{"temp_threshold", "volatile_mem_backup_failed"}},
		"nested":            {warning: `{"value":36}`, active: []string{"nvm_subsystem_reliability", "persistent_memory_read_only"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
			cli.inventory = []byte(`{"Devices":[{"DevicePath":"/dev/nvme0n1"}]}`)
			cli.log = []byte(`{"critical_warning":` + test.warning + `}`)
			require.NoError(t, collectCycle(t.Context(), c))

			want := make(map[string]float64)
			for _, bit := range bits {
				want["smart_critical_warning_"+bit] = 0
			}
			for _, bit := range test.active {
				want["smart_critical_warning_"+bit] = 1
			}
			got := make(map[string]float64)
			for name, value := range seriesByDevice(c)["nvme0"] {
				if strings.HasPrefix(name, "smart_critical_warning_") {
					got[name] = value
				}
			}
			assert.Equal(t, want, got)
		})
	}
}

// A field the log omits or cannot parse is a gap, not a zero.
func TestCollector_MissingFields(t *testing.T) {
	full, _ := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	require.NoError(t, collectCycle(t.Context(), full))

	c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	cli.log = []byte(`{"avail_spare":0,"temperature":"unavailable","critical_warning":null}`)
	require.NoError(t, collectCycle(t.Context(), c))

	got := seriesByDevice(c)["nvme0"]
	require.NotEmpty(t, got)
	assert.ElementsMatch(t, slices.Collect(maps.Keys(seriesByDevice(full)["nvme0"])), slices.Collect(maps.Keys(got)))
	for name, value := range got {
		if name == "smart_available_spare" {
			assert.Zero(t, value)
		} else {
			assert.True(t, math.IsNaN(value), "%s = %g", name, value)
		}
	}
}

func seriesByDevice(c *Collector) map[string]map[string]float64 {
	series := make(map[string]map[string]float64)
	c.MetricStore().
		Read(metrix.ReadFlatten()).
		ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
			dev, _ := labels.Get("device")
			if series[dev] == nil {
				series[dev] = make(map[string]float64)
			}
			series[dev][name] = value
		})
	return series
}

func TestCollector_AbortAndRetry(t *testing.T) {
	c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	require.NoError(t, collectCycle(t.Context(), c))
	seq := c.MetricStore().Read().CollectMeta().LastSuccessSeq

	cli.failed = map[string]bool{"/dev/nvme0": true, "/dev/nvme1": true}
	require.ErrorContains(t, collectCycle(t.Context(), c), "smart-log")
	assert.Equal(t, seq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	assert.Equal(t, 1, cli.lists)

	cli.listErr = errors.New("list failed")
	require.ErrorIs(t, collectCycle(t.Context(), c), cli.listErr)
	assert.Equal(t, seq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	assert.Equal(t, 2, cli.lists)

	// A list failure must not block polling the last known inventory.
	cli.failed = nil
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Greater(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq, seq)
	assert.Equal(t, 2, cli.lists)
}

func TestCollector_Cancellation(t *testing.T) {
	c, cli := fixtureCollector(t, "v2.3", "nvme-smart-log.json")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cli.onRead = cancel
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Len(t, cli.reads, 1)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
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

func fixtureCollector(t testing.TB, version, log string) (*Collector, *mockCLI) {
	t.Helper()
	cli := &mockCLI{
		inventory: readFile(t, "testdata/"+version+"/nvme-list.json"),
		log:       readFile(t, "testdata/"+version+"/"+log),
	}
	c := New()
	c.cli = cli
	return c, cli
}

type mockCLI struct {
	inventory []byte
	log       []byte
	listErr   error
	failed    map[string]bool
	lists     int
	reads     []string
	onRead    func()
}

func (m *mockCLI) list() (*nvmeList, error) {
	m.lists++
	if m.listErr != nil {
		return nil, m.listErr
	}
	return decodeJSON[nvmeList](m.inventory, nil)
}

func (m *mockCLI) smartLog(path string) (*nvmeSmartLog, error) {
	m.reads = append(m.reads, path)
	if m.onRead != nil {
		m.onRead()
	}
	if m.failed[path] {
		return nil, errors.New("device unavailable")
	}
	return decodeJSON[nvmeSmartLog](m.log, nil)
}

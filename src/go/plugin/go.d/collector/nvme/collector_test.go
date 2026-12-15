// SPDX-License-Identifier: GPL-3.0-or-later

package nvme

import (
	"context"
	"encoding/json"
	"errors"
	"os"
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
		"smart_controller_busy_time":                         497040,
		"smart_critical_comp_time":                           0,
		"smart_critical_warning_available_spare":             0,
		"smart_critical_warning_nvm_subsystem_reliability":   0,
		"smart_critical_warning_persistent_memory_read_only": 0,
		"smart_critical_warning_read_only":                   0,
		"smart_critical_warning_temp_threshold":              0,
		"smart_critical_warning_volatile_mem_backup_failed":  0,
		"smart_data_units_read":                              5068041216000,
		"smart_data_units_written":                           69712734208000,
		"smart_host_read_commands":                           313528805,
		"smart_host_write_commands":                          1928062610,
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
		"smart_controller_busy_time":                         4172940,
		"smart_critical_comp_time":                           0,
		"smart_critical_warning_available_spare":             0,
		"smart_critical_warning_nvm_subsystem_reliability":   0,
		"smart_critical_warning_persistent_memory_read_only": 0,
		"smart_critical_warning_read_only":                   0,
		"smart_critical_warning_temp_threshold":              0,
		"smart_critical_warning_volatile_mem_backup_failed":  0,
		"smart_data_units_read":                              91155062272000,
		"smart_data_units_written":                           987485941760000,
		"smart_host_read_commands":                           5808178366,
		"smart_host_write_commands":                          24273507789,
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
			got := make(map[string]map[string]float64)
			c.MetricStore().
				Read(metrix.ReadFlatten()).
				ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
					dev, _ := labels.Get("device")
					if got[dev] == nil {
						got[dev] = make(map[string]float64)
					}
					got[dev][name] = value
				})
			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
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
	c.exec = cli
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

func (m *mockCLI) list() (*nvmeDeviceList, error) {
	m.lists++
	if m.listErr != nil {
		return nil, m.listErr
	}
	var list nvmeDeviceList
	if err := json.Unmarshal(m.inventory, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

func (m *mockCLI) smartLog(path string) (*nvmeDeviceSmartLog, error) {
	m.reads = append(m.reads, path)
	if m.onRead != nil {
		m.onRead()
	}
	if m.failed[path] {
		return nil, errors.New("device unavailable")
	}
	var log nvmeDeviceSmartLog
	if err := json.Unmarshal(m.log, &log); err != nil {
		return nil, err
	}
	return &log, nil
}

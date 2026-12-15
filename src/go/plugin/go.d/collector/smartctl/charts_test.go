// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Keep one engine for the job so that gaps, removal and recreation cross real
// collection and plan commits.
type testJob struct {
	collector *Collector
	engine    *chartengine.Engine
	source    *collectorapi.ChartTemplateSource
}

func newTestJob(t *testing.T, c *Collector) *testJob {
	t.Helper()
	engine, err := chartengine.New(chartengine.WithRuntimeStore(nil))
	require.NoError(t, err)
	source, err := collectorapi.NewChartTemplateSource(c)
	require.NoError(t, err)
	return &testJob{collector: c, engine: engine, source: source}
}

type publication struct {
	created map[string]chartengine.CreateChartAction
	removed []string
	values  map[string]int64
	actions []chartengine.EngineAction
}

func (job *testJob) collect(t *testing.T) publication {
	t.Helper()
	set, err := job.cycle(t)
	require.NoError(t, err)
	reader := job.collector.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten())
	attempt, err := job.engine.PreparePlanWithOptions(reader, chartengine.PlanOptions{TemplateSet: set})
	require.NoError(t, err)
	defer attempt.Abort()
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())

	out := publication{
		created: make(map[string]chartengine.CreateChartAction),
		values:  make(map[string]int64),
		actions: plan.Actions,
	}
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			out.created[a.ChartID] = a
		case chartengine.RemoveChartAction:
			out.removed = append(out.removed, a.ChartID)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					out.values[a.ChartID+"/"+v.Name] = v.Int64
				}
			}
		}
	}
	return out
}

func (job *testJob) cycle(t *testing.T) (*chartengine.TemplateSet, error) {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(job.collector.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := job.collector.Collect(t.Context()); err != nil {
		cycle.AbortCycle()
		return nil, err
	}
	set, err := job.source.Capture()
	if err != nil {
		cycle.AbortCycle()
		return nil, err
	}
	return set, cycle.CommitCycleSuccess()
}

// Captured from the V1 collector at 4d466761d2 using the same device fixtures.
// Include dimension order and distinguish an empty sample from a measured zero.
func (out publication) parityRows(t *testing.T, fixture string) []string {
	t.Helper()
	var rows []string
	dims := make(map[[2]string]chartengine.CreateDimensionAction)
	for _, action := range out.actions {
		switch a := action.(type) {
		case chartengine.CreateDimensionAction:
			dims[[2]string{a.ChartID, a.Name}] = a
		case chartengine.UpdateChartAction:
			chart := out.created[a.ChartID].Meta
			for i, v := range a.Values {
				require.False(t, v.IsEmpty, "%s/%s", a.ChartID, v.Name)
				d := dims[[2]string{a.ChartID, v.Name}]
				rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%s\t%s\t%d\t%d\t%t\t%t\t%d",
					fixture, a.ChartID, chart.Context, chart.Family, chart.Title, chart.Type, chart.Units, chart.Priority,
					i, v.Name, d.Algorithm, d.Multiplier, d.Divisor, d.Hidden, d.Float, v.Int64))
			}
		}
	}
	slices.Sort(rows)
	return rows
}

func TestCollector_Collect(t *testing.T) {
	data, err := os.ReadFile("testdata/v1-charts.tsv")
	require.NoError(t, err)
	want := make(map[string][]string)
	for row := range strings.SplitSeq(strings.TrimSpace(string(data)), "\n") {
		key, _, _ := strings.Cut(row, "\t")
		want[key] = append(want[key], row)
	}
	sata := map[string][]byte{"sda": dataTypeSataDeviceHDDSda, "sdc": dataTypeSataDeviceSSDSdc}
	nvme := map[string][]byte{"nvme0": dataTypeNvmeDeviceNvme0, "nvme1": dataTypeNvmeDeviceNvme1}
	scsi := map[string][]byte{"sda": dataTypeScsiDeviceSda}
	ssd := map[string][]byte{"sda": []byte(ataSSD), "sdb": []byte(sasSSD)}
	tests := map[string]struct {
		fixture    string
		mock       func() *mockSmartctlCliExec
		concurrent int
		devices    map[string][]byte
		wantCharts int
	}{
		"sata":                   {"sata", prepareMockOkTypeSata, 0, sata, 68},
		"concurrent sata":        {"sata", prepareMockOkTypeSata, 2, sata, 68},
		"nonfatal exit":          {"sata", prepareMockOkTypeSataNonFatalExitStatus, 0, sata, 68},
		"nvme with extra device": {"nvme", prepareMockOkTypeNvme, 0, nvme, 8},
		"scsi":                   {"scsi", prepareMockOkTypeScsi, 0, scsi, 7},
		"ata and sas endurance":  {"ssd", prepareMockSSD, 2, ssd, 3},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = test.mock()
			c.ConcurrentScans = test.concurrent
			switch test.fixture {
			case "nvme":
				c.ExtraDevices = []ConfigExtraDevice{{Name: "/dev/nvme1", Type: "nvme"}}
			case "ssd":
				c.NoCheckPowerMode = "never"
			}
			clock := setManualClock(c)
			job := newTestJob(t, c)
			first := job.collect(t)
			require.Len(t, first.created, test.wantCharts)
			assert.Equal(t, want[test.fixture], first.parityRows(t, test.fixture))
			for _, chart := range first.created {
				name, _, ok := strings.Cut(strings.TrimPrefix(chart.ChartID, "device_"), "_type_")
				require.True(t, ok, chart.ChartID)
				raw, ok := test.devices[name]
				require.True(t, ok, name)
				resp := gjson.ParseBytes(raw)
				model := resp.Get("model_name").String()
				if model == "" {
					model = resp.Get("scsi_model_name").String()
				}
				if model == "" {
					model = "unknown"
				}
				assert.Equal(t, map[string]string{
					"device_name":   strings.TrimPrefix(resp.Get("device.name").String(), "/dev/"),
					"device_type":   resp.Get("device.type").String(),
					"model_name":    model,
					"serial_number": resp.Get("serial_number").String(),
				}, chart.Labels, chart.ChartID)
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			initial := c.ChartTemplateSet()
			clock.advance(c.ScanEvery.Duration() + time.Second)
			next := job.collect(t)
			assert.Same(t, initial, c.ChartTemplateSet())
			assert.Empty(t, next.created)
			assert.Empty(t, next.removed)
			assert.Equal(t, first.values, next.values)
		})
	}
}

func TestCollector_Metadata(t *testing.T) {
	// The V1 fixture comparison covers vendor-specific contexts and units.
	fixed := make(map[string]charttpl.Chart)
	for _, mock := range []*mockSmartctlCliExec{prepareMockOkTypeSata(), prepareMockOkTypeScsi(), prepareMockSSD()} {
		c := New()
		c.exec = mock
		c.NoCheckPowerMode = "never"
		newTestJob(t, c).collect(t)
		for _, entry := range c.ChartTemplateSet().Entries() {
			for _, group := range entry.Groups {
				for _, chart := range group.Charts {
					if !strings.HasPrefix(chart.Context, "device_smart_attr_") {
						fixed[entry.ContextNamespace+"."+chart.Context] = chart
					}
				}
			}
		}
	}
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	mod, err := collecttest.DecodeMetadataModule(metadata, "")
	require.NoError(t, err)
	metrics := slices.DeleteFunc(mod.Metrics, func(m collecttest.MetadataMetric) bool { return strings.Contains(m.Name, "{attribute_name}") })
	require.NoError(t, collecttest.CheckMetadataMetricsMatchCharts(metrics, fixed, nil))
}

func TestCollector_DetectionAndGaps(t *testing.T) {
	c := New()
	clock := setManualClock(c)
	mock := prepareMockOkTypeNvme()
	c.exec = mock
	c.ExtraDevices = []ConfigExtraDevice{{Name: "/dev/nvme1", Type: "nvme"}}
	require.NoError(t, c.Check(t.Context()))
	job := newTestJob(t, c)
	initial, err := job.source.Capture()
	require.NoError(t, err)
	read := mock.deviceDataFunc
	mock.deviceDataFunc = func(name, typ, mode string) ([]byte, error) {
		if name == "/dev/nvme0" {
			return nil, fmt.Errorf("read failed")
		}
		return read(name, typ, mode)
	}
	first := job.collect(t)
	require.Len(t, first.created, 8)
	require.Equal(t, int64(39), first.values["device_nvme0_type_nvme_temperature/temperature"])
	clock.advance(c.PollDevicesEvery.Duration() + time.Second)
	for range 24 {
		out := job.collect(t)
		assert.Len(t, out.values, 5)
		assert.NotContains(t, out.values, "device_nvme0_type_nvme_temperature/temperature")
		assert.Equal(t, int64(36), out.values["device_nvme1_type_nvme_temperature/temperature"])
		assert.Empty(t, out.removed)
		assert.Empty(t, out.created)
	}
	mock.errOnScan = true
	clock.advance(c.ScanEvery.Duration() + time.Second)
	_, err = job.cycle(t)
	require.ErrorContains(t, err, "failed to scan devices")
	mock.errOnScan = false
	mock.deviceDataFunc = read
	recovery := job.collect(t)
	assert.Empty(t, recovery.created)
	assert.Empty(t, recovery.removed)
	assert.Equal(t, first.values, recovery.values)
	assert.Same(t, initial, c.ChartTemplateSet())
}

func TestCollector_EmptyScan(t *testing.T) {
	for name, mock := range map[string]*mockSmartctlCliExec{
		"unexpected response": prepareMockUnexpectedResponse(),
		"empty response":      prepareMockEmptyResponse(),
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = mock
			out := newTestJob(t, c).collect(t)
			assert.Empty(t, out.created)
			assert.Empty(t, out.values)
		})
	}
}

func TestCollector_EmptyPollAbortsUnlessAnAttachmentRetired(t *testing.T) {
	c := New()
	clock := setManualClock(c)
	mock := prepareMockOkTypeNvme()
	c.exec = mock
	job := newTestJob(t, c)
	first := job.collect(t)
	require.Len(t, first.created, 4)
	mock.deviceDataFunc = func(_, _, _ string) ([]byte, error) { return nil, fmt.Errorf("read failed") }
	clock.advance(c.PollDevicesEvery.Duration() + time.Second)
	_, err := job.cycle(t)
	require.ErrorContains(t, err, "no metrics collected")
	// A rescan dropping a disk still needs to retire its charts if the only
	// remaining disk is unreadable.
	mock.scanData = nvmeScanData(t, "/dev/nvme1")
	clock.advance(c.ScanEvery.Duration() + time.Second)
	out := job.collect(t)
	assert.Empty(t, out.values)
	assert.ElementsMatch(t, slices.Collect(maps.Keys(first.created)), out.removed)
}

func TestCollector_CheckPreservesMissingAttribute(t *testing.T) {
	c := New()
	clock := setManualClock(c)
	data := dataTypeSataDeviceHDDSda
	c.exec = &mockSmartctlCliExec{
		scanData:       deviceScanData(t, "sat", "ATA", "/dev/sda"),
		deviceDataFunc: func(_, _, _ string) ([]byte, error) { return data, nil },
	}
	require.NoError(t, c.Check(t.Context()))
	job := newTestJob(t, c)
	_, err := job.source.Capture()
	require.NoError(t, err)
	// The device still answers, but the first scheduled poll has no ATA table.
	data = []byte(`{"device":{"name":"/dev/sda","type":"sat"},"smart_status":{"passed":false}}`)
	clock.advance(c.PollDevicesEvery.Duration() + time.Second)
	out := job.collect(t)
	const chart = "device_sda_type_sat_smart_attr_raw_read_error_rate"
	require.Contains(t, out.created, chart)
	assert.Len(t, out.created, 39)
	assert.Equal(t, map[string]int64{
		"device_sda_type_sat_smart_status/failed": 1,
		"device_sda_type_sat_smart_status/passed": 0,
	}, out.values)
	data = dataTypeSataDeviceHDDSda
	clock.advance(c.PollDevicesEvery.Duration() + time.Second)
	out = job.collect(t)
	assert.NotContains(t, out.created, chart)
	assert.Contains(t, out.values, chart+"/raw_read_error_rate")
	assert.Equal(t, int64(100), out.values[chart+"_normalized/raw_read_error_rate"])
}

func TestCollector_SparseFirstSCSIPoll(t *testing.T) {
	c := New()
	clock := setManualClock(c)
	mock := prepareMockOkTypeScsi()
	c.exec = mock
	require.NoError(t, c.Check(t.Context()))
	job := newTestJob(t, c)
	read := mock.deviceDataFunc
	mock.deviceDataFunc = func(_, _, _ string) ([]byte, error) {
		return []byte(`{"device":{"name":"/dev/sda","type":"scsi"},"scsi_error_counter_log":{"read":{"total_errors_corrected":7}}}`), nil
	}
	clock.advance(c.PollDevicesEvery.Duration() + time.Second)
	first := job.collect(t)
	assert.Equal(t, map[string]int64{"device_sda_type_scsi_read_errors_rate/corrected": 7}, first.values)
	assert.Len(t, first.created, 7)
	var gaps int
	for _, action := range first.actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, value := range update.Values {
				if value.IsEmpty {
					gaps++
				}
			}
		}
	}
	assert.Equal(t, 10, gaps)
	mock.deviceDataFunc = read
	clock.advance(c.PollDevicesEvery.Duration() + time.Second)
	next := job.collect(t)
	assert.Empty(t, next.created)
	assert.Len(t, next.values, 11)
}

// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	// Windows resolves the binary during Init. Other platforms use ndsudo.
	collecttest.InstallFakeExecutable(t, "storcli")
	creator, ok := collectorapi.DefaultRegistry.Lookup("storcli")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	c := creator.CreateV2()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	drive := func(temp float64) map[string]float64 {
		return map[string]float64{
			"drive_media_errors": 0, "drive_other_errors": 0, "drive_predictive_failures": 0,
			"drive_smart_active": 0, "drive_smart_inactive": 1, "physical_drive_temperature": temp,
		}
	}
	for name, test := range map[string]struct {
		cli          *mockCLI
		driveQueries int
		want         map[string]map[string]float64
	}{
		"MegaRAID": {
			cli:          megaRAID(t),
			driveQueries: 2,
			want: map[string]map[string]float64{
				"controller 0": {
					"controller_health_healthy": 1, "controller_health_unhealthy": 0,
					"controller_optimal": 1, "controller_degraded": 0, "controller_partially_degraded": 0, "controller_failed": 0,
					"controller_bbu_healthy": 1, "controller_bbu_unhealthy": 0, "controller_bbu_na": 0,
				},
				"controller 0 bbu 0":  {"bbu_temperature": 34},
				"controller 0 slot 0": drive(28),
				"controller 0 slot 1": drive(27),
				"controller 0 slot 3": drive(28),
				"controller 0 slot 4": drive(28),
				"controller 0 slot 5": drive(28),
				"controller 0 slot 7": drive(28),
			},
		},
		"mpt3sas": {
			cli: &mockCLI{
				controllers: readFile(t, "testdata/mpt3sas-controllers-info.json"),
			},
			want: map[string]map[string]float64{
				"controller 0": {"controller_health_healthy": 1, "controller_health_unhealthy": 0, "controller_roc_temperature": 44},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = test.cli
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			assert.Empty(t, readings(t, c))
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, test.want, readings(t, c))
			assert.Equal(t, test.driveQueries, test.cli.driveQueries)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_ControllerStatus(t *testing.T) {
	for name, test := range map[string]struct {
		status         string
		bbu            int
		wantStatus     string
		wantHealthy    bool
		wantBBUHealthy bool
	}{
		"optimal while charging": {status: "OPTIMAL", bbu: 8, wantStatus: "optimal", wantHealthy: true, wantBBUHealthy: true},
		"degraded":               {status: "Degraded", bbu: 4096, wantStatus: "degraded", wantBBUHealthy: true},
		"partially degraded":     {status: "Partially_Degraded", bbu: 0, wantStatus: "partially_degraded", wantBBUHealthy: true},
		"failed":                 {status: "Failed", bbu: 1, wantStatus: "failed"},
		"unknown":                {status: "Other", bbu: 2},
	} {
		t.Run(name, func(t *testing.T) {
			cli := &mockCLI{
				controllers: []byte(fmt.Sprintf(`{"Controllers":[{
				"Command Status":{"Status":"Success"},
				"Response Data":{"Version":{"Driver Name":"megaraid_sas"},
				"Status":{"Controller Status":%q,"BBU Status":%d}}}]}`, test.status, test.bbu)),
			}
			c := New()
			c.exec = cli
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Zero(t, cli.driveQueries)
			values := readings(t, c)["controller 0"]
			want := map[string]float64{
				"controller_optimal": 0, "controller_degraded": 0, "controller_partially_degraded": 0, "controller_failed": 0,
				"controller_health_healthy": 0, "controller_health_unhealthy": 1,
				"controller_bbu_healthy": 0, "controller_bbu_unhealthy": 1, "controller_bbu_na": 0,
			}
			if test.wantStatus != "" {
				want["controller_"+test.wantStatus] = 1
			}
			if test.wantHealthy {
				want["controller_health_healthy"], want["controller_health_unhealthy"] = 1, 0
			}
			if test.wantBBUHealthy {
				want["controller_bbu_healthy"], want["controller_bbu_unhealthy"] = 1, 0
			}
			assert.Equal(t, want, values)
		})
	}
}

func TestCollector_AbortAndRetry(t *testing.T) {
	valid := megaRAID(t)
	for name, bad := range map[string]*mockCLI{
		"controller command":  {controllerErr: errors.New("command failed")},
		"empty response":      {},
		"invalid JSON":        {controllers: []byte("not JSON")},
		"no controllers":      {controllers: []byte(`{"Controllers":[]}`)},
		"command status":      {controllers: []byte(`{"Controllers":[{"Command Status":{"Status":"Failure"}}]}`)},
		"unknown driver":      {controllers: bytes.ReplaceAll(valid.controllers, []byte("megaraid_sas"), []byte("unknown"))},
		"drive command":       {controllers: valid.controllers, driveErr: errors.New("drive command failed")},
		"drive response":      {controllers: valid.controllers, drives: []byte("not JSON")},
		"drive status":        {controllers: valid.controllers, drives: []byte(`{"Controllers":[{"Command Status":{"Status":"Failure"}}]}`)},
		"missing drive state": {controllers: valid.controllers, drives: bytes.ReplaceAll(valid.drives, []byte("s0 State"), []byte("s0 Missing"))},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = bad
			require.Error(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

			c.exec = valid
			require.NoError(t, collectCycle(t.Context(), c))
			before := readings(t, c)
			c.exec = bad
			require.Error(t, collectCycle(t.Context(), c))
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.EqualValues(t, 1, meta.LastSuccessSeq)
			assert.Empty(t, readings(t, c))
			assert.Equal(t, before, readings(t, c, metrix.ReadRaw()))

			c.exec = valid
			require.NoError(t, collectCycle(t.Context(), c))
			assert.EqualValues(t, 2, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			assert.Equal(t, before, readings(t, c))
		})
	}
}

func TestCollector_PartialControllerResponse(t *testing.T) {
	// A failed second entry without Response Data decodes to controller 0.
	// Its status must not discard the first entry's chart labels or readings.
	for name, test := range map[string]struct {
		cli  *mockCLI
		want map[string]float64
	}{
		"MegaRAID": {
			cli: megaRAID(t),
			want: map[string]float64{
				"controller_health_healthy": 0, "controller_health_unhealthy": 1,
				"controller_optimal": 0, "controller_degraded": 0, "controller_partially_degraded": 0, "controller_failed": 0,
				"controller_bbu_healthy": 1, "controller_bbu_unhealthy": 0, "controller_bbu_na": 0,
			},
		},
		"mpt3sas": {
			cli: &mockCLI{
				controllers: readFile(t, "testdata/mpt3sas-controllers-info.json"),
			},
			want: map[string]float64{
				"controller_health_healthy": 0, "controller_health_unhealthy": 1, "controller_roc_temperature": 44,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			test.cli.controllers = appendController(
				t,
				test.cli.controllers,
				[]byte(`{"Command Status":{"Controller":1,"Status":"Failure"}}`),
			)
			c := New()
			c.exec = test.cli
			require.NoError(t, c.Check(t.Context()))
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, test.want, readings(t, c)["controller 0"])
		})
	}
}

func appendController(t *testing.T, data, entry []byte) []byte {
	t.Helper()
	var response struct{ Controllers []json.RawMessage }
	require.NoError(t, json.Unmarshal(data, &response))
	response.Controllers = append(response.Controllers, entry)
	data, err := json.Marshal(response)
	require.NoError(t, err)
	return data
}

func TestCollector_Cancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cli := megaRAID(t)
	cli.afterControllers = cancel
	c := New()
	c.exec = cli
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Zero(t, cli.driveQueries)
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

// The captured drives occupy distinct slots in one enclosure.
func readings(t *testing.T, c *Collector, opts ...metrix.ReadOption) map[string]map[string]float64 {
	t.Helper()
	got := make(map[string]map[string]float64)
	reader := c.MetricStore().Read(append(opts, metrix.ReadFlatten())...)
	reader.ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		id, _ := labels.Get("controller_number")
		device := "controller " + id
		if slot, ok := labels.Get("slot_number"); ok {
			device += " slot " + slot
		}
		if bbu, ok := labels.Get("bbu_number"); ok {
			device += " bbu " + bbu
		}
		if got[device] == nil {
			got[device] = make(map[string]float64)
		}
		require.NotContains(t, got[device], name)
		got[device][name] = value
	})
	return got
}

func megaRAID(t *testing.T) *mockCLI {
	return &mockCLI{
		controllers: readFile(t, "testdata/megaraid-controllers-info.json"),
		drives:      readFile(t, "testdata/megaraid-drives-info.json"),
	}
}

type mockCLI struct {
	controllers      []byte
	drives           []byte
	controllerErr    error
	driveErr         error
	driveQueries     int
	afterControllers func()
}

func (m *mockCLI) controllersInfo() ([]byte, error) {
	if m.afterControllers != nil {
		m.afterControllers()
	}
	return m.controllers, m.controllerErr
}

func (m *mockCLI) drivesInfo() ([]byte, error) {
	m.driveQueries++
	return m.drives, m.driveErr
}

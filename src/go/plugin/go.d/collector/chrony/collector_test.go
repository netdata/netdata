// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import (
	"context"
	"errors"
	"math"
	"os"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/facebook/time/ntp/chrony"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		address string
		local   bool
		wantErr bool
	}{
		"default":   {address: New().Address, local: true},
		"localhost": {address: "localhost:323", local: true},
		"IPv6":      {address: "[::1]:323", local: true},
		"remote":    {address: "192.0.2.1:323"},
		"no port":   {address: "127.0.0.1"}, // connecting reports it
		"empty":     {wantErr: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Address = test.address
			err := c.Init(t.Context())
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.local, c.chronyc != nil)
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		client  *mockClient
		wantErr string
	}{
		"success": {client: &mockClient{}},
		"dial":    {wantErr: "connect to chronyd"},
		"tracking": {
			client: &mockClient{
				trackingErr: errors.New("timeout"),
			},
			wantErr: "tracking",
		},
		"activity": {
			client: &mockClient{
				activityErr: errors.New("timeout"),
			},
			wantErr: "activity",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cmd := &mockChronyc{
				output: serverStatsOutput,
			}
			c := newTestCollector(t, test.client, cmd)
			err := c.Check(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				assert.Zero(t, cmd.calls)
			} else {
				require.NoError(t, err)
				assert.Equal(t, 1, cmd.calls)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	client := &mockClient{}
	dials := 0
	c.newClient = func(Config) (chronydClient, error) {
		dials++
		return client, nil
	}
	c.Address = "192.0.2.1:323"
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	assert.Zero(t, dials)

	require.NoError(t, c.Check(t.Context()))
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, 1, dials)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, client.closes)
}

func TestCollector_Collect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &mockClient{
			track: chrony.Tracking{
				Stratum:            4,
				LeapStatus:         1,
				RefTime:            time.Now().Add(-47 * time.Second),
				CurrentCorrection:  -0.00015487267228309065,
				LastOffset:         -3.0953951863921247e-06,
				RMSOffset:          0.00013008920359425247,
				FreqPPM:            -51.051185607910156,
				ResidFreqPPM:       -0.0005717896274290979,
				SkewPPM:            0.0418219268321991,
				RootDelay:          0.05957617983222008,
				RootDispersion:     0.0010892755817621946,
				LastUpdateInterval: 1044.21923828125,
			},
			sources: chrony.Activity{
				Online:       8,
				Offline:      2,
				BurstOnline:  4,
				BurstOffline: 3,
				Unresolved:   1,
			},
		}
		c := newTestCollector(t, client, &mockChronyc{
			output: serverStatsOutput,
		})
		require.NoError(t, c.Check(t.Context()))
		require.NoError(t, collectCycle(t.Context(), c))
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

		// Compare the integer samples sent to the Agent before applying chart divisors.
		got := make(map[string]float64)
		c.store.Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
			if state, ok := labels.Get("leap_status"); ok {
				name += "_" + state
			}
			got[name] = math.Trunc(value)
		})
		assert.Equal(t, map[string]float64{
			"tracking_stratum":              4,
			"tracking_current_correction":   154872,
			"tracking_root_delay":           59576179,
			"tracking_root_dispersion":      1089275,
			"tracking_last_offset":          -3095,
			"tracking_rms_offset":           130089,
			"tracking_frequency":            51051185607,
			"tracking_residual_frequency":   -571789,
			"tracking_skew":                 41821926,
			"tracking_update_interval":      1044219238281,
			"tracking_ref_measurement_time": 47,
			"leap_status_normal":            0,
			"leap_status_insert_second":     1,
			"leap_status_delete_second":     0,
			"leap_status_unsynchronised":    0,
			"activity_online":               8,
			"activity_offline":              2,
			"activity_burst_online":         4,
			"activity_burst_offline":        3,
			"activity_unresolved":           1,
			"packets_ntp_received":          45,
			"packets_ntp_dropped":           0,
			"packets_command_received":      652,
			"packets_command_dropped":       1,
		}, got)
	})
}

func TestCollector_CollectAborts(t *testing.T) {
	tests := map[string]struct {
		client               *mockClient
		cancelDuringActivity bool
		wantErr              string
	}{
		"dial": {wantErr: "connect to chronyd"},
		"tracking": {
			client: &mockClient{
				trackingErr: errors.New("timeout"),
			},
			wantErr: "tracking",
		},
		"canceled during activity": {
			client: &mockClient{
				activityErr: errors.New("timeout"),
			},
			cancelDuringActivity: true,
			wantErr:              context.Canceled.Error(),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancelDuringActivity {
				test.client.onActivity = cancel
			}
			cmd := &mockChronyc{
				output: serverStatsOutput,
			}
			c := newTestCollector(t, test.client, cmd)
			require.ErrorContains(t, collectCycle(ctx, c), test.wantErr)
			meta := c.store.Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
			assert.Zero(t, cmd.calls)
		})
	}
}

func TestCollector_LeapStatus(t *testing.T) {
	client := &mockClient{}
	c := newTestCollector(t, client, nil)
	tests := map[uint16]string{
		0: "normal",
		1: "insert_second",
		2: "delete_second",
		3: "unsynchronised",
		4: "",
	}
	for code, active := range tests {
		client.track.LeapStatus = code
		require.NoError(t, collectCycle(t.Context(), c))
		point, ok := c.store.Read().StateSet("leap_status", nil)
		require.True(t, ok)
		if active != "" {
			assert.True(t, point.States[active], "leap indicator %d", code)
		}
		for state, enabled := range point.States {
			assert.Equal(t, active == state, enabled, "leap indicator %d, state %s", code, state)
		}
	}
}

func TestCollector_ServerStatsUnavailable(t *testing.T) {
	tests := map[string]struct {
		output string
		err    error
	}{
		"command failure": {err: errors.New("chronyc unavailable")},
		"no valid totals": {output: "NTP packets received : invalid\nClient log records dropped : 1\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cmd := &mockChronyc{
				output: test.output,
				err:    test.err,
			}
			c := newTestCollector(t, &mockClient{}, cmd)
			require.NoError(t, c.Check(t.Context()))
			require.NoError(t, collectCycle(t.Context(), c))
			_, ok := c.store.Read().MeasureSet("packets", nil)
			assert.False(t, ok)
			assert.Equal(t, 1, cmd.calls)
		})
	}
}

func TestCollector_PartialServerStats(t *testing.T) {
	cmd := &mockChronyc{
		output: serverStatsOutput,
	}
	c := newTestCollector(t, &mockClient{}, cmd)
	require.NoError(t, collectCycle(t.Context(), c))
	cmd.output = "unrelated\nNTP packets dropped : bad\nCommand packets received : 0\n"
	require.NoError(t, collectCycle(t.Context(), c))
	reader := c.store.Read(metrix.ReadFlatten())
	assert.Zero(t, readField(t, reader, "packets", "command_received"))
	for _, field := range []string{"ntp_received", "ntp_dropped", "command_dropped"} {
		assert.True(t, math.IsNaN(readField(t, reader, "packets", field)), field)
	}

	cmd.output = serverStatsOutput
	require.NoError(t, collectCycle(t.Context(), c))
	reader = c.store.Read(metrix.ReadFlatten())
	assert.Equal(t, 45.0, readField(t, reader, "packets", "ntp_received"))
	assert.Equal(t, 652.0, readField(t, reader, "packets", "command_received"))
}

func readField(t *testing.T, reader metrix.Reader, name, field string) float64 {
	t.Helper()
	v, ok := reader.Value(name+"_"+field, metrix.Labels{
		metrix.MeasureSetFieldLabel: field,
	})
	require.True(t, ok, "%s.%s", name, field)
	return v
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	if !ok {
		return errors.New("expected a cycle-managed store")
	}
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func newTestCollector(t *testing.T, client *mockClient, cmd *mockChronyc) *Collector {
	t.Helper()
	c := New()
	c.newClient = func(Config) (chronydClient, error) {
		if client == nil {
			return nil, errors.New("dial failed")
		}
		return client, nil
	}
	if cmd == nil {
		c.Address = "192.0.2.1:323"
	}
	require.NoError(t, c.Init(t.Context()))
	if cmd != nil {
		c.chronyc = cmd
	}
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

const serverStatsOutput = `
NTP packets received       : 45
NTP packets dropped        : 0
Command packets received   : 652
Command packets dropped    : 1
Client log records dropped : 1
NTS-KE connections accepted: 1
NTS-KE connections dropped : 1
Authenticated NTP packets  : 1
Interleaved NTP packets    : 1
NTP timestamps held        : 1
NTP timestamp span         : 0
`

type mockChronyc struct {
	output string
	err    error
	calls  int
}

func (m *mockChronyc) serverStats() ([]byte, error) {
	m.calls++
	return []byte(m.output), m.err
}

type mockClient struct {
	track       chrony.Tracking
	sources     chrony.Activity
	trackingErr error
	activityErr error
	onActivity  func()
	closes      int
}

func (m *mockClient) tracking() (*chrony.ReplyTracking, error) {
	return &chrony.ReplyTracking{
		Tracking: m.track,
	}, m.trackingErr
}

func (m *mockClient) activity() (*chrony.ReplyActivity, error) {
	if m.onActivity != nil {
		m.onActivity()
	}
	return &chrony.ReplyActivity{
		Activity: m.sources,
	}, m.activityErr
}

func (m *mockClient) close() { m.closes++ }

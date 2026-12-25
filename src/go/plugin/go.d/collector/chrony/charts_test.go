// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_MissingReadings(t *testing.T) {
	client := &mockClient{}
	client.track.RefTime = time.Now()
	cmd := &mockChronyc{
		output: serverStatsOutput,
	}
	c := newTestCollector(t, client, cmd)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// A restart and a failed activity query on the first poll leave only tracking data. The library returns the
	// reference time in the local zone; west of UTC, the zero reference time is in 1969.
	client.track.RefTime = time.Unix(0, 0).In(time.FixedZone("UTC-5", -5*60*60))
	client.track.Stratum = 3
	client.activityErr = errors.New("timeout")
	for i := range 20 { // longer than chart expiry and metric retention
		plan := collecttest.CollectPlan(t, c, engine)
		assertGapsSentAsEmpty(t, c, plan)
		if i > 0 {
			assertOnlyUpdates(t, plan)
		}
		reader := c.store.Read(metrix.ReadFlatten())
		assert.Equal(t, 3.0, readField(t, reader, "tracking", "stratum"))
		assertMissing(t, c, "activity")
		assertMissing(t, c, "packets")
		assert.True(t, math.IsNaN(readField(t, reader, "tracking", "ref_measurement_time")))
		assert.Equal(t, 1, cmd.calls)
	}

	client.track.RefTime = time.Now()
	client.activityErr = nil
	plan := collecttest.CollectPlan(t, c, engine)
	assertGapsSentAsEmpty(t, c, plan)
	assertOnlyUpdates(t, plan)
	reader := c.store.Read(metrix.ReadFlatten())
	assert.False(t, math.IsNaN(readField(t, reader, "tracking", "ref_measurement_time")))
	assert.Zero(t, readField(t, reader, "activity", "online"))
	assert.Equal(t, 45.0, readField(t, reader, "packets", "ntp_received"))
	assert.Equal(t, 2, cmd.calls)
}

func TestCollector_ServerStatsLostAfterCheck(t *testing.T) {
	cmd := &mockChronyc{
		output: serverStatsOutput,
	}
	c := newTestCollector(t, &mockClient{}, cmd)
	require.NoError(t, c.Check(t.Context()))

	cmd.err = errors.New("chronyc failed")
	for range 2 {
		require.NoError(t, collectCycle(t.Context(), c))
		assertMissing(t, c, "packets")
	}
	assert.Equal(t, 2, cmd.calls)
}

// assertGapsSentAsEmpty checks that each unavailable reading reaches the Agent as an empty value, including on the
// first poll.
func assertGapsSentAsEmpty(t *testing.T, c *Collector, plan chartengine.Plan) {
	t.Helper()
	var missing, empty int
	c.store.Read(metrix.ReadFlatten()).ForEachSeries(func(_ string, _ metrix.LabelView, value float64) {
		if math.IsNaN(value) {
			missing++
		}
	})
	for _, action := range plan.Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, value := range update.Values {
				if value.IsEmpty {
					empty++
				}
			}
		}
	}
	assert.Equal(t, missing, empty)
}

func assertOnlyUpdates(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	require.NotEmpty(t, plan.Actions)
	for _, action := range plan.Actions {
		require.IsType(t, chartengine.UpdateChartAction{}, action)
	}
}

func assertMissing(t *testing.T, c *Collector, name string) {
	t.Helper()
	point, ok := c.store.Read().MeasureSet(name, nil)
	require.True(t, ok)
	for _, v := range point.Values {
		assert.True(t, math.IsNaN(v), "%s should have a gap", name)
	}
}

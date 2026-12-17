// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const precision = 1_000_000

// The same variable order defines the measure set and fills its points.
var systemVariables = []string{
	"offset", "sys_jitter", "clk_jitter", "frequency", "clk_wander",
	"rootdelay", "rootdisp", "stratum", "tc", "mintc", "precision",
}

var peerVariables = []string{
	"offset", "delay", "dispersion", "jitter", "xleave", "rootdelay", "rootdisp",
	"stratum", "hmode", "pmode", "hpoll", "ppoll", "precision",
}

type ntpMetrics struct {
	meter  metrix.SnapshotMeter
	system metrix.SnapshotMeasureSetGauge
	peer   metrix.SnapshotMeasureSetGauge
}

func newNTPMetrics(store metrix.CollectorStore) ntpMetrics {
	meter := store.Write().SnapshotMeter("")
	gauge := func(name string, variables []string) metrix.SnapshotMeasureSetGauge {
		fields := make([]metrix.MeasureFieldSpec, len(variables))
		for i, v := range variables {
			fields[i].Name = v
		}
		return meter.MeasureSetGauge(name, metrix.WithMeasureSetFields(fields...))
	}
	return ntpMetrics{
		meter:  meter,
		system: gauge("system", systemVariables),
		peer:   gauge("peer", peerVariables),
	}
}

type peer struct {
	labels metrix.LabelSet
	values readings
}

func (c *Collector) newPeer(addr string) *peer {
	return &peer{
		labels: c.metrics.meter.LabelSet(metrix.Label{
			Key:   "peer_address",
			Value: addr,
		}),
		values: make(readings, len(peerVariables)),
	}
}

// A NaN keeps a discovered peer's charts alive without replaying old samples.
type readings []float64

func emptyReadings(variables []string) readings {
	values := make(readings, len(variables))
	values.reset()
	return values
}

func (r readings) reset() {
	for i := range r {
		r[i] = math.NaN()
	}
}

// Associations sharing an address contribute to the same point. Only a
// measured value replaces a reading from an earlier association this cycle.
func (r readings) read(variables []string, info map[string]string) bool {
	var measured bool
	for i, name := range variables {
		raw, ok := info[name]
		if !ok {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		scaled := v * precision
		if err != nil || math.IsNaN(scaled) || math.IsInf(scaled, 0) {
			continue
		}
		r[i] = math.Trunc(scaled)
		measured = true
	}
	return measured
}

func (c *Collector) writeMetrics(system readings) {
	c.metrics.system.ObservePoint(metrix.MeasureSetPoint{
		Values: system,
	})
	for _, p := range c.peers {
		c.metrics.peer.ObservePoint(metrix.MeasureSetPoint{
			Values: p.values,
		}, p.labels)
	}
}

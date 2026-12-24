// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package zfspool

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var healthStates = []string{"online", "degraded", "faulted", "offline", "unavail", "removed", "suspended"}

type poolMetrics struct {
	health metrix.StateSetInstrument
	space  metrix.SnapshotMeasureSetGauge
}

func newPoolMetrics(store metrix.CollectorStore, prefix, name string) poolMetrics {
	meter := store.Write().SnapshotMeter(prefix).WithLabels(metrix.Label{
		Key:   "pool",
		Value: name,
	})
	return poolMetrics{
		health: meter.StateSet("pool_health_state", metrix.WithStateSetStates(healthStates...)),
		space: meter.MeasureSetGauge("space", metrix.WithMeasureSetFields(
			metrix.MeasureFieldSpec{
				Name: "free",
			},
			metrix.MeasureFieldSpec{
				Name: "used",
			},
			metrix.MeasureFieldSpec{
				Name: "utilization",
			},
			metrix.MeasureFieldSpec{
				Name: "fragmentation",
			},
		)),
	}
}

func (m poolMetrics) write(pool zpoolEntry) {
	if slices.Contains(healthStates, pool.health) {
		m.health.Enable(pool.health)
	} else {
		// An unrecognized health token leaves every known state off.
		m.health.Enable()
	}
	m.space.ObservePoint(metrix.MeasureSetPoint{
		Values: []float64{
			spaceBytes(pool.freeBytes), spaceBytes(pool.allocBytes),
			percentage(pool.capPerc), percentage(pool.fragPerc),
		},
	})
}

func spaceBytes(s string) float64 {
	if s == "-" {
		return math.NaN()
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return math.NaN()
	}
	return float64(v)
}

func percentage(s string) float64 {
	if s == "-" {
		return math.NaN()
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(v, 0) {
		return math.NaN()
	}
	return math.Trunc(v)
}

// A vdev seen at detection may be unreadable even on the first poll.
// Unlike a StateSet, a snapshot gauge can publish a gap for every state.
func newVdevMetrics(store metrix.CollectorStore, prefix, path string) metrix.SnapshotMeasureSetGauge {
	pool, _, _ := strings.Cut(path, "/")
	meter := store.Write().SnapshotMeter(prefix).WithLabels(
		metrix.Label{
			Key:   "pool",
			Value: pool,
		},
		metrix.Label{
			Key:   "vdev",
			Value: path,
		},
	)
	fields := make([]metrix.MeasureFieldSpec, len(healthStates))
	for i, state := range healthStates {
		fields[i].Name = state
	}
	return meter.MeasureSetGauge("vdev", metrix.WithMeasureSetFields(fields...))
}

func vdevHealth(health string) metrix.MeasureSetPoint {
	values := make([]float64, len(healthStates))
	for i, state := range healthStates {
		switch health {
		case "":
			values[i] = math.NaN()
		case state:
			values[i] = 1
		}
	}
	return metrix.MeasureSetPoint{
		Values: values,
	}
}

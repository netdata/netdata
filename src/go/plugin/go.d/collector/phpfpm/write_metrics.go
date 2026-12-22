// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *collectorMetrics) observe(pool *poolStatus) {
	m.activeProcesses.Observe(float64(pool.ActiveProcesses))
	m.maxActiveProcesses.Observe(float64(pool.MaxActiveProcesses))
	m.idleProcesses.Observe(float64(pool.IdleProcesses))

	m.requests.ObserveTotal(float64(pool.AcceptedConns))
	m.maxChildrenReached.ObserveTotal(float64(pool.MaxChildrenReached))
	m.slowRequests.ObserveTotal(float64(pool.SlowRequests))

	m.observeLastRequests(pool.Processes)
}

// observeLastRequests summarizes the last request of each idle process. The CPU and memory of a request are known only
// after it ends.
func (m *collectorMetrics) observeLastRequests(processes []processStatus) {
	var duration, cpu, memory summary
	for _, p := range processes {
		if p.State != "Idle" {
			continue
		}
		duration.add(int64(p.RequestDuration))
		// The charts show whole percents, also in the average.
		cpu.add(int64(p.LastRequestCPU))
		memory.add(p.LastRequestMemory)
	}
	duration.observe(m.requestDuration)
	cpu.observe(m.requestCPU)
	memory.observe(m.requestMemory)
}

type summary struct {
	min, max, sum, count int64
}

func (s *summary) add(v int64) {
	if s.count == 0 {
		s.min, s.max = v, v
	} else {
		s.min = min(s.min, v)
		s.max = max(s.max, v)
	}
	s.sum += v
	s.count++
}

// observe writes NaN without values, so that the charts exist from the first collection and show a gap.
func (s *summary) observe(gauge metrix.SnapshotMeasureSetGauge) {
	low, high, avg := math.NaN(), math.NaN(), math.NaN()
	if s.count > 0 {
		low, high, avg = float64(s.min), float64(s.max), float64(s.sum/s.count)
	}
	gauge.ObserveFields(map[string]metrix.SampleValue{
		"min": low,
		"max": high,
		"avg": avg,
	})
}

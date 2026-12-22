// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

func (m *collectorMetrics) observe(st *status) {
	m.active.Observe(float64(st.Active))
	m.maxActive.Observe(float64(st.MaxActive))
	m.idle.Observe(float64(st.Idle))
	m.requests.ObserveTotal(float64(st.Requests))
	m.reached.ObserveTotal(float64(st.Reached))
	m.slow.ObserveTotal(float64(st.Slow))

	var duration, cpu, memory requestStats
	for _, p := range st.Processes {
		if p.State != "Idle" {
			continue
		}
		duration.add(int64(p.Duration))
		// Preserve the whole percentage per worker before averaging.
		cpu.add(int64(p.CPU))
		memory.add(p.Memory)
	}
	duration.observe(m.duration)
	cpu.observe(m.cpu)
	memory.observe(m.memory)
}

type requestStats struct {
	min, max, sum, count int64
}

func (s *requestStats) add(v int64) {
	if s.count == 0 {
		s.min, s.max = v, v
	} else {
		s.min = min(s.min, v)
		s.max = max(s.max, v)
	}
	s.sum += v
	s.count++
}

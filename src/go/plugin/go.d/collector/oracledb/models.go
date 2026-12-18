// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import "math"

// snapshot holds the readings of one poll, keyed by metric field, wait class or tablespace name.
type snapshot struct {
	sysMetrics  map[string]float64
	sysStat     map[string]float64
	waitClasses map[string]float64
	tablespaces map[string]tablespace
}

type tablespace struct {
	autoextend  string // enabled, disabled or mixed
	used        float64
	available   float64
	utilization float64 // percent of the size limit, times precision
}

func newSnapshot() *snapshot {
	return &snapshot{
		sysMetrics:  make(map[string]float64, len(sysMetricFields)),
		sysStat:     make(map[string]float64, len(sysStatFields)),
		waitClasses: make(map[string]float64),
		tablespaces: make(map[string]tablespace),
	}
}

func (s *snapshot) empty() bool {
	return len(s.sysMetrics)+len(s.sysStat)+len(s.waitClasses)+len(s.tablespaces) == 0
}

// addMissingEntities adds the wait classes and tablespaces of probe that s lacks, with unavailable readings, so their
// charts exist and show a gap. Only the names and the autoextend status of probe are used, never its readings.
func (s *snapshot) addMissingEntities(probe *snapshot) {
	for name, space := range probe.tablespaces {
		if _, ok := s.tablespaces[name]; !ok {
			s.tablespaces[name] = tablespace{
				autoextend:  space.autoextend,
				used:        math.NaN(),
				available:   math.NaN(),
				utilization: math.NaN(),
			}
		}
	}
	for name := range probe.waitClasses {
		if _, ok := s.waitClasses[name]; !ok {
			s.waitClasses[name] = math.NaN()
		}
	}
}

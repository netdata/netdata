// SPDX-License-Identifier: GPL-3.0-or-later

package samba

import (
	"iter"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Only snapshot gauge measure sets can report unavailable totals, including on the first poll.
// The template uses incremental dimensions for all of them.
func newProfileMetrics(store metrix.CollectorStore, counters iter.Seq2[[]byte, float64]) *profileMetrics {
	meter := store.Write().SnapshotMeter("")
	syscalls := meter.Vec("syscall")
	counts := syscalls.MeasureSetGauge("syscall", metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: "count"},
	))
	transfers := syscalls.MeasureSetGauge("syscall_io", metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: "bytes"},
	))
	smb2 := meter.Vec("smb2call").MeasureSetGauge("smb2", metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: "count"},
		metrix.MeasureFieldSpec{Name: "inbytes"},
		metrix.MeasureFieldSpec{Name: "outbytes"},
	))

	m := &profileMetrics{fields: make(map[string]int)}
	for raw := range counters {
		key := string(raw)
		if _, ok := m.fields[key]; ok {
			continue
		}
		group, field, _ := strings.Cut(key, "_")
		// Operation names can contain underscores, e.g. syscall_asys_pread_count.
		i := strings.LastIndexByte(field, '_')
		if i <= 0 {
			continue
		}
		name, suffix := field[:i], field[i+1:]
		switch {
		case group == "syscall" && suffix == "count":
			m.add(counts.WithLabelValues(name), key)
		case group == "syscall" && suffix == "bytes":
			m.add(transfers.WithLabelValues(name), key)
		case group == "smb2" && suffix == "count":
			// A count identifies an SMB2 operation even when either byte total is missing.
			m.add(smb2.WithLabelValues(name), key, "smb2_"+name+"_inbytes", "smb2_"+name+"_outbytes")
		}
	}
	return m
}

func (m *profileMetrics) add(gauge metrix.SnapshotMeasureSetGauge, keys ...string) {
	start := len(m.fields)
	for _, key := range keys {
		m.fields[key] = len(m.fields)
	}
	m.calls = append(m.calls, callMetric{gauge: gauge, start: start, end: len(m.fields)})
}

// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package nsd

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectorMetrics struct {
	types   metrix.SnapshotMeasureSetCounter
	opcodes metrix.SnapshotMeasureSetCounter
	classes metrix.SnapshotMeasureSetCounter
	rcodes  metrix.SnapshotMeasureSetCounter
	server  metrix.SnapshotMeasureSetGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		types:   meter.MeasureSetCounter("query_type", measureFields(queryTypes)),
		opcodes: meter.MeasureSetCounter("query_opcode", measureFields(queryOpcodes)),
		classes: meter.MeasureSetCounter("query_class", measureFields(queryClasses)),
		rcodes:  meter.MeasureSetCounter("answer_rcode", measureFields(answerRcodes)),
		// Only gauge measure sets can keep absent fields as gaps, including on the first poll.
		// The template marks the cumulative server counters as incremental.
		server: meter.MeasureSetGauge("server", measureFields(serverFields)),
	}
}

func measureFields(names []string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}

func (m collectorMetrics) write(s statistics) {
	m.types.ObserveTotalFields(s.types)
	m.opcodes.ObserveTotalFields(s.opcodes)
	m.classes.ObserveTotalFields(s.classes)
	m.rcodes.ObserveTotalFields(s.rcodes)
	m.server.ObserveFields(s.server)
}

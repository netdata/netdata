// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// newOperationProbes builds one probe per enabled operation. Each probe opens on its first collection.
func (c *Collector) newOperationProbes() []*operationProbe {
	meter := c.store.Write().SnapshotMeter("").Vec("destination", "request_size")
	var probes []*operationProbe
	for _, op := range c.enabledOperations() {
		probes = append(probes, &operationProbe{
			spec: probeSpec{
				destination: c.Destination,
				requestSize: int(c.RequestSize),
				op:          op,
				// Both mode never measures an existing file or device: each operation gets its own private file.
				requireDirectory: c.Mode.Normalized() == modeBoth,
			},
			latency: meter.Gauge(string(op)+"_latency_seconds", metrix.WithFloat(true)).
				WithLabelValues(c.Destination, c.RequestSize.String()),
		})
	}
	return probes
}

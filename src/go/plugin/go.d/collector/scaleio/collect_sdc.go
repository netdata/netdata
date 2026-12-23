// SPDX-License-Identifier: GPL-3.0-or-later

package scaleio

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/scaleio/client"
)

func (c *Collector) collectSDCs(stats map[string]client.SdcStatistics) {
	for id, metric := range c.sdcs {
		sdc, discovered := c.discovered.sdcs[id]
		s, reported := stats[id]
		if !discovered || !reported {
			metric.ObservePoint(missingSDC)
			continue
		}
		metric.ObserveFields(sdcValues(s, sdc))
	}
}

func sdcValues(s client.SdcStatistics, sdc client.Sdc) map[string]metrix.SampleValue {
	read, write := s.UserDataReadBwc, s.UserDataWriteBwc
	var connected float64
	if sdc.MdmConnectionState == "Connected" {
		connected = 1
	}
	return map[string]metrix.SampleValue{
		"bandwidth_read":        bandwidth(read) * ioPrecision,
		"bandwidth_write":       bandwidth(write) * ioPrecision,
		"iops_read":             iops(read) * ioPrecision,
		"iops_write":            iops(write) * ioPrecision,
		"io_size_read":          ioSize(read) * ioPrecision,
		"io_size_write":         ioSize(write) * ioPrecision,
		"num_of_mapped_volumes": float64(s.NumOfMappedVolumes),
		"mdm_connection_state":  connected,
	}
}

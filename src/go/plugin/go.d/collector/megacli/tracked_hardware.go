// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// trackedHardware is all the hardware reported since the job started, with the labels of its
// first report. It keeps its charts until the job stops: a reading missing from a later report
// is a gap.
type trackedHardware struct {
	adapters map[string]metrix.LabelSet // by adapter number
	drives   map[string]metrix.LabelSet // by WWN
	bbus     map[string]trackedBBU      // by adapter number
}

type trackedBBU struct {
	labels metrix.LabelSet
	// hasCapacity is whether the first report had both capacities. Only such a BBU gets the
	// capacity degradation chart.
	hasCapacity bool
}

func newTrackedHardware() trackedHardware {
	return trackedHardware{
		adapters: make(map[string]metrix.LabelSet),
		drives:   make(map[string]metrix.LabelSet),
		bbus:     make(map[string]trackedBBU),
	}
}

func (c *Collector) trackHardware(report *raidReport) {
	for number := range report.adapters {
		if _, ok := c.hardware.adapters[number]; !ok {
			c.hardware.adapters[number] = c.metrics.adapterLabels(number)
		}
	}
	for wwn, drive := range report.drives {
		if _, ok := c.hardware.drives[wwn]; !ok {
			c.hardware.drives[wwn] = c.metrics.driveLabels(drive)
		}
	}
	for adapterNumber, bbu := range report.bbus {
		if _, ok := c.hardware.bbus[adapterNumber]; !ok {
			c.hardware.bbus[adapterNumber] = trackedBBU{
				labels:      c.metrics.bbuLabels(adapterNumber, bbu),
				hasCapacity: !math.IsNaN(bbu.capacityDegradation()),
			}
		}
	}
}

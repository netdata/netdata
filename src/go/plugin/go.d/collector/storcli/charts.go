// SPDX-License-Identifier: GPL-3.0-or-later

package storcli

import (
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// StorCLI charts keep the labels and sensor capabilities seen at discovery,
// including during Check. Never keep a measurement from a previous poll.
type controllerCharts struct {
	labels metrix.LabelSet
	driver string
	roc    bool
	bbus   []metrix.LabelSet
}

type driveCharts struct {
	controller  int
	labels      metrix.LabelSet
	temperature bool
}

func (c *Collector) updateCharts(s *sample) {
	meter := c.metrics.meter
	for id, info := range s.controllers {
		charts := c.controllers[id]
		if charts == nil {
			driver := info.Version.DriverName
			if driver != driverNameMegaraid && driver != driverNameSas {
				continue
			}
			charts = &controllerCharts{
				labels: meter.LabelSet(
					metrix.Label{
						Key:   "controller_number",
						Value: strconv.Itoa(id),
					},
					metrix.Label{
						Key:   "model",
						Value: strings.TrimSpace(info.Basics.Model),
					},
					metrix.Label{
						Key:   "driver_name",
						Value: driver,
					},
				),
				driver: driver,
				roc:    info.hasROCSensor(),
			}
			c.controllers[id] = charts
		}
		if s.driver == driverNameMegaraid {
			for i := len(charts.bbus); i < len(info.BBUInfo); i++ {
				charts.bbus = append(charts.bbus, meter.LabelSet(
					metrix.Label{
						Key:   "controller_number",
						Value: strconv.Itoa(id),
					},
					metrix.Label{
						Key:   "bbu_number",
						Value: strconv.Itoa(i),
					},
					metrix.Label{
						Key:   "model",
						Value: info.BBUInfo[i].Model,
					},
				))
			}
		}
	}

	for wwn, drive := range s.drives {
		if c.drives[wwn] != nil {
			continue
		}
		var enclosure, slot string
		if parts := strings.Split(drive.info.EIDSlt, ":"); len(parts) == 2 {
			enclosure, slot = parts[0], parts[1]
		}
		_, hasTemperature := parseInt(getTemperature(drive.state.DriveTemperature))
		c.drives[wwn] = &driveCharts{
			controller: drive.controller,
			labels: meter.LabelSet(
				metrix.Label{
					Key:   "controller_number",
					Value: strconv.Itoa(drive.controller),
				},
				metrix.Label{
					Key:   "wwn",
					Value: wwn,
				},
				metrix.Label{
					Key:   "enclosure_number",
					Value: enclosure,
				},
				metrix.Label{
					Key:   "slot_number",
					Value: slot,
				},
				metrix.Label{
					Key:   "media_type",
					Value: drive.info.Med,
				},
			),
			temperature: hasTemperature,
		}
	}
}

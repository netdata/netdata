// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collect() error {
	units, err := c.listUPSUnits()
	if err != nil {
		return err
	}
	// An empty list is authoritative and retires every UPS. A list whose UPSs report nothing usable aborts the
	// cycle instead, so the charts keep their last collection time and the stale-data alert can fire.
	if len(units) > 0 && !anyReading(units) {
		return errors.New("no metrics collected")
	}
	c.updateCharts(units)
	c.writeMetrics(units)
	return nil
}

// listUPSUnits returns every UPS the daemon lists, with its variables. It keeps the connection after a NUT command
// error and drops it after a transport error, so the next call reconnects.
func (c *Collector) listUPSUnits() ([]upsUnit, error) {
	if c.conn == nil {
		conn, err := c.connect()
		if err != nil {
			return nil, err
		}
		c.conn = conn
	}

	units, err := c.conn.upsUnits()
	if err != nil {
		if !errors.Is(err, errUpsdCommand) {
			_ = c.conn.disconnect()
			c.conn = nil
		}
		return nil, err
	}
	c.Debugf("found %d UPS units", len(units))
	return units, nil
}

func (c *Collector) connect() (upsdConn, error) {
	conn := c.newUpsdConn(c.Config)
	if err := conn.connect(); err != nil {
		return nil, err
	}
	if c.Username != "" && c.Password != "" {
		if err := conn.authenticate(c.Username, c.Password); err != nil {
			_ = conn.disconnect()
			return nil, err
		}
	}
	return conn, nil
}

// upsCharts records which charts a listed UPS has. A reading's chart appears when the UPS first reports it and
// stays, with gaps while the reading is missing, until the UPS leaves the list.
type upsCharts struct {
	// labels holds one label set. Writes pass it as labels... so they do not allocate a variadic slice.
	labels      []metrix.LabelSet
	readings    [len(readingVariables)]bool
	outputPower bool
}

func (c *Collector) updateCharts(units []upsUnit) {
	next := make(map[string]*upsCharts, len(units))
	for _, ups := range units {
		charts := c.charts[ups.name]
		if charts == nil {
			charts = c.newUPSCharts(ups)
		}
		for i, variable := range readingVariables {
			charts.readings[i] = charts.readings[i] || variable.always || ups.has(variable.name)
		}
		charts.outputPower = charts.outputPower || ups.hasOutputPower()
		next[ups.name] = charts
	}
	c.charts = next
}

// newUPSCharts starts the record of a newly listed UPS. Its labels keep the values of this first listing.
func (c *Collector) newUPSCharts(ups upsUnit) *upsCharts {
	labels := c.metrics.meter.LabelSet(
		metrix.Label{
			Key:   "ups_name",
			Value: ups.name,
		},
		metrix.Label{
			Key:   "battery_type",
			Value: ups.vars[varBatteryType],
		},
		metrix.Label{
			Key:   "device_model",
			Value: ups.vars[varDeviceModel],
		},
		metrix.Label{
			Key:   "device_serial",
			Value: ups.vars[varDeviceSerial],
		},
		metrix.Label{
			Key:   "device_manufacturer",
			Value: ups.vars[varDeviceMfr],
		},
		metrix.Label{
			Key:   "device_type",
			Value: ups.vars[varDeviceType],
		},
	)
	return &upsCharts{
		labels: []metrix.LabelSet{labels},
	}
}

// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"time"
)

// collect rescans and polls devices when due and replaces the template set
// when the attached devices changed. Between polls, the readings of the last
// poll stay in place for Collect to write.
func (c *Collector) collect() error {
	now := c.now()

	if c.forceScan || c.isTimeToScan(now) {
		if err := c.rescanDevices(now); err != nil {
			return err
		}
	}

	if c.forceDevicePoll || c.isTimeToPollDevices(now) {
		c.pollDevices()
		c.forceDevicePoll = false
		c.lastDevicePollTime = now
	}

	if c.templatesChanged || c.templates == nil {
		return c.refreshTemplates()
	}
	return nil
}

func (c *Collector) isTimeToScan(now time.Time) bool {
	return c.ScanEvery.Duration() != 0 && now.After(c.lastScanTime.Add(c.ScanEvery.Duration()))
}

func (c *Collector) isTimeToPollDevices(now time.Time) bool {
	return now.After(c.lastDevicePollTime.Add(c.PollDevicesEvery.Duration()))
}

func (c *Collector) hasAvailableDevice() bool {
	for _, dev := range c.attachedDevices {
		if dev.available {
			return true
		}
	}
	return false
}

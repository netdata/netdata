// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"fmt"
	"maps"
	"time"
)

type scanDevice struct {
	name           string
	infoName       string
	typ            string
	extra          bool // added via config "extra_devices"
	typeUnresolved bool
}

func (s *scanDevice) key() string {
	return fmt.Sprintf("%s|%s", s.name, s.typ)
}

// rescanDevices replaces the scanned inventory and detaches the devices it no
// longer lists. A changed inventory forces a device poll.
func (c *Collector) rescanDevices(now time.Time) error {
	devices, err := c.scanDevices()
	if err != nil {
		return err
	}

	for key := range c.attachedDevices {
		if _, ok := devices[key]; !ok {
			delete(c.attachedDevices, key)
			c.templatesChanged = true
		}
	}
	for key := range c.reports {
		if _, ok := devices[key]; !ok {
			delete(c.reports, key)
		}
	}

	c.forceDevicePoll = !maps.EqualFunc(c.scannedDevices, devices, func(left, right *scanDevice) bool {
		return *left == *right
	})
	c.scannedDevices = devices
	c.lastScanTime = now
	c.forceScan = false
	return nil
}

func (c *Collector) scanDevices() (map[string]*scanDevice, error) {
	// Issue on Discord: https://discord.com/channels/847502280503590932/1261747175361347644/1261747175361347644
	// "sat" devices being identified as "scsi" with --scan, and then later
	// code attempts to validate the type by calling `smartctl` with the "scsi" type.
	// This validation can trigger unintended "Enabling discard_zeroes_data" messages in system logs (dmesg).
	// To address this specific issue we use `smartctl --scan-open` as a workaround.
	// This method reliably identifies device types.
	scanOpen := c.NoCheckPowerMode == "never"

	resp, err := c.exec.scan(scanOpen)
	if err != nil {
		return nil, fmt.Errorf("failed to scan devices: %v", err)
	}

	devices := make(map[string]*scanDevice)

	for _, d := range resp.Get("devices").Array() {
		dev := &scanDevice{
			name:     d.Get("name").String(),
			infoName: d.Get("info_name").String(),
			typ:      d.Get("type").String(),
		}

		if dev.name == "" || dev.typ == "" {
			c.Warningf("device info missing required fields (name: '%s', type: '%s'), skipping", dev.name, dev.typ)
			continue
		}

		if !c.deviceSr.MatchString(dev.infoName) {
			c.Debugf("device %s does not match selector, skipping it", dev.infoName)
			continue
		}

		if !scanOpen && dev.typ == "scsi" {
			// `smartctl --scan` attempts to guess the device type based on the path, but this can be unreliable.
			// Accurate device type information is crucial because we use the `--device` option to gather data.
			// Using the wrong type can lead to issues.
			// For example, using 'scsi' for 'sat' devices prevents `smartctl` from issuing the necessary ATA commands.

			c.resolveGuessedScsiType(dev)
		}

		c.Debugf("smartctl scan found device '%s' type '%s' info_name '%s'", dev.name, dev.typ, dev.infoName)

		devices[dev.key()] = dev
	}

	c.Debugf("smartctl scan found %d devices", len(devices))

	for _, v := range c.ExtraDevices {
		dev := &scanDevice{name: v.Name, typ: v.Type, extra: true}

		if _, ok := devices[dev.key()]; !ok {
			devices[dev.key()] = dev
		}
	}

	return devices, nil
}

// resolveGuessedScsiType switches a device that `smartctl --scan` reported as
// "scsi" to "sat" when a SAT probe returns ATA SMART attributes. The previous
// scan's decision is reused unless that probe could not decide.
func (c *Collector) resolveGuessedScsiType(dev *scanDevice) {
	if dev.typ != "scsi" {
		return
	}

	d := &scanDevice{name: dev.name, typ: "sat"}
	if c.hasScannedDevice(d) {
		dev.typ = d.typ
		return
	}
	if previous, ok := c.scannedDevices[dev.key()]; ok && !previous.typeUnresolved {
		return
	}

	// A failed optional SSD log read also sets bit 2. Keep it out of the SAT probe.
	resp, _ := c.exec.probeSAT(dev.name, c.NoCheckPowerMode)
	if resp == nil || isDeviceInLowPowerMode(resp) || exitStatusHasAnyBit(resp, 0, 1, 2) {
		dev.typeUnresolved = true
		return
	}

	attrs, ok := newSmartDevice(resp).ataSmartAttributeTable()
	if !ok || len(attrs) == 0 {
		return
	}

	c.Debugf("changing device '%s' type 'scsi' -> 'sat'", dev.name)
	dev.typ = "sat"
}

func (c *Collector) hasScannedDevice(d *scanDevice) bool {
	_, ok := c.scannedDevices[d.key()]
	return ok
}

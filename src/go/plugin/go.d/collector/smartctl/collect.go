// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/sourcegraph/conc/pool"
	"github.com/tidwall/gjson"
)

func (c *Collector) collect() error {
	now := c.now()

	if c.forceScan || c.isTimeToScan(now) {
		devices, err := c.scanDevices()
		if err != nil {
			return err
		}
		devicesChanged := !maps.EqualFunc(c.scannedDevices, devices, func(left, right *scanDevice) bool {
			return *left == *right
		})

		for key := range c.attachedDevices {
			if _, ok := devices[key]; !ok {
				delete(c.attachedDevices, key)
				c.templatesChanged = true
			}
		}

		c.forceDevicePoll = devicesChanged
		c.scannedDevices = devices
		c.lastScanTime = now
		c.forceScan = false
	}

	if c.forceDevicePoll || c.isTimeToPollDevices(now) {
		for _, dev := range c.attachedDevices {
			dev.available = false
			dev.metrics.reset()
		}
		c.collectDevices()
		c.forceDevicePoll = false
		c.lastDevicePollTime = now
	}

	if c.templatesChanged || c.templates == nil {
		return c.refreshTemplates()
	}
	return nil
}

func (c *Collector) collectDevices() {
	if c.ConcurrentScans > 0 && len(c.scannedDevices) > 1 {
		c.collectDevicesConcurrently()
		return
	}

	for _, d := range c.scannedDevices {
		resp, err := c.exec.deviceInfo(d.name, d.typ, c.NoCheckPowerMode)
		c.processDeviceResult(deviceInfoResult{scanDevice: d, response: resp, err: err})
	}
}

type deviceInfoResult struct {
	scanDevice *scanDevice
	response   *gjson.Result
	err        error
}

func (c *Collector) collectDevicesConcurrently() {
	p := pool.New().WithMaxGoroutines(c.ConcurrentScans)
	resultsChan := make(chan deviceInfoResult, len(c.scannedDevices))

	for _, dev := range c.scannedDevices {
		p.Go(func() {
			resp, err := c.exec.deviceInfo(dev.name, dev.typ, c.NoCheckPowerMode)
			resultsChan <- deviceInfoResult{
				scanDevice: dev,
				response:   resp,
				err:        err,
			}
		})
	}

	p.Wait()
	close(resultsChan)

	for r := range resultsChan {
		c.processDeviceResult(r)
	}
}

func (c *Collector) processDeviceResult(result deviceInfoResult) {
	if err := c.updateDevice(result); err != nil {
		c.Limit("smartctl:device-info", 1, time.Hour).Warning(err)
	}
}

func (c *Collector) updateDevice(result deviceInfoResult) error {
	scanDev := result.scanDevice
	resp := result.response
	err := result.err

	if err != nil {
		if resp != nil {
			if isDeviceOpenFailedNoSuchDevice(resp) && !scanDev.extra {
				c.Infof("smartctl reported that device '%s' type '%s' no longer exists", scanDev.name, scanDev.typ)
				c.forceScan = true
				return nil
			}
			// https://manpages.debian.org/bullseye/smartmontools/smartctl.8.en.html#EXIT_STATUS
			// Bits 0-1 indicate fatal conditions (command line error, device open failure).
			// Bits 2-7 indicate disk health conditions but the output data is still valid.
			if !isExitStatusHasAnyBit(resp, 0, 1) {
				c.Debugf("device '%s' type '%s': smartctl exit status has non-fatal bits set: %v", scanDev.name, scanDev.typ, err)
				err = nil
			}
		}
		if err != nil {
			return fmt.Errorf("failed to get device info for '%s' type '%s': %v", scanDev.name, scanDev.typ, err)
		}
	}

	if isDeviceInLowerPowerMode(resp) {
		c.Debugf("device '%s' type '%s' is in a low-power mode, skipping", scanDev.name, scanDev.typ)
		return nil
	}

	dev := newSmartDevice(resp)
	if !isSmartDeviceValid(dev) {
		return nil
	}

	key := scanDev.key()
	id := newDeviceIdentity(dev.deviceName(), dev.deviceType())
	attached, seen := c.attachedDevices[key]
	if !seen || attached.id != id {
		for otherKey, other := range c.attachedDevices {
			if otherKey != key && other.id.prefix == id.prefix {
				return fmt.Errorf("device identity collides with already attached device '%s'", otherKey)
			}
		}
		attached, err = c.newAttachedDevice(dev, id)
		if err != nil {
			return fmt.Errorf("attach device %q type %q: %w", scanDev.name, scanDev.typ, err)
		}
		c.attachedDevices[key] = attached
		c.templatesChanged = true
	}

	attached.available = attached.metrics.read(c.store, dev)
	return nil
}

func (c *Collector) isTimeToScan(now time.Time) bool {
	return c.ScanEvery.Duration().Seconds() != 0 && now.After(c.lastScanTime.Add(c.ScanEvery.Duration()))
}

func (c *Collector) isTimeToPollDevices(now time.Time) bool {
	return now.After(c.lastDevicePollTime.Add(c.PollDevicesEvery.Duration()))
}

func isSmartDeviceValid(d *smartDevice) bool {
	return d.deviceName() != "" && d.deviceType() != ""
}

func isSmartAttrValid(a *smartAttribute) bool {
	return a.id() != "" && a.name() != ""
}

func isDeviceInLowerPowerMode(r *gjson.Result) bool {
	if !isExitStatusHasAnyBit(r, 1) {
		return false
	}

	messages := r.Get("smartctl.messages").Array()

	return slices.ContainsFunc(messages, func(msg gjson.Result) bool {
		text := msg.Get("string").String()
		return strings.HasPrefix(text, "Device is in") && strings.Contains(text, "mode")
	})
}

func isDeviceOpenFailedNoSuchDevice(r *gjson.Result) bool {
	if !isExitStatusHasAnyBit(r, 1) {
		return false
	}

	messages := r.Get("smartctl.messages").Array()

	return slices.ContainsFunc(messages, func(msg gjson.Result) bool {
		text := msg.Get("string").String()
		return strings.HasSuffix(text, "No such device")
	})
}

func isExitStatusHasAnyBit(r *gjson.Result, bit int, bits ...int) bool {
	// https://manpages.debian.org/bullseye/smartmontools/smartctl.8.en.html#EXIT_STATUS
	status := int(r.Get("smartctl.exit_status").Int())

	for _, b := range append([]int{bit}, bits...) {
		mask := 1 << b
		if (status & mask) != 0 {
			return true
		}
	}

	return false
}

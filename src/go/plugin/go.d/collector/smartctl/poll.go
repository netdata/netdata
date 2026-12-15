// SPDX-License-Identifier: GPL-3.0-or-later

package smartctl

import (
	"fmt"
	"time"

	"github.com/sourcegraph/conc/pool"
	"github.com/tidwall/gjson"
)

type deviceInfoResult struct {
	scanDevice *scanDevice
	response   *gjson.Result
	err        error
}

// pollDevices replaces the readings of every attached device with a new poll.
// Sleeping and failed devices are left with gaps.
func (c *Collector) pollDevices() {
	for _, dev := range c.attachedDevices {
		dev.available = false
		dev.metrics.reset()
	}

	if c.ConcurrentScans > 0 && len(c.scannedDevices) > 1 {
		c.pollDevicesConcurrently()
		return
	}
	for _, dev := range c.scannedDevices {
		c.processDeviceResult(c.readDeviceInfo(dev))
	}
}

// pollDevicesConcurrently runs smartctl in parallel and processes the results
// on the calling goroutine, which alone updates the attached devices.
func (c *Collector) pollDevicesConcurrently() {
	p := pool.New().WithMaxGoroutines(c.ConcurrentScans)
	results := make(chan deviceInfoResult, len(c.scannedDevices))

	for _, dev := range c.scannedDevices {
		p.Go(func() { results <- c.readDeviceInfo(dev) })
	}

	p.Wait()
	close(results)

	for result := range results {
		c.processDeviceResult(result)
	}
}

func (c *Collector) readDeviceInfo(dev *scanDevice) deviceInfoResult {
	resp, err := c.exec.deviceInfo(dev.name, dev.typ, c.NoCheckPowerMode)
	return deviceInfoResult{scanDevice: dev, response: resp, err: err}
}

func (c *Collector) processDeviceResult(result deviceInfoResult) {
	if err := c.updateDevice(result); err != nil {
		c.Limit("smartctl:device-info", 1, time.Hour).Warning(err)
	}
}

func (c *Collector) updateDevice(result deviceInfoResult) error {
	scanDev, resp, err := result.scanDevice, result.response, result.err

	if err != nil && resp != nil {
		if isDeviceOpenFailedNoSuchDevice(resp) && !scanDev.extra {
			c.Infof("smartctl reported that device '%s' type '%s' no longer exists", scanDev.name, scanDev.typ)
			c.forceScan = true
			return nil
		}
		// Only bits 0-1 are fatal. The other bits report disk problems in valid output.
		if !exitStatusHasAnyBit(resp, 0, 1) {
			c.Debugf("device '%s' type '%s': smartctl exit status has non-fatal bits set: %v", scanDev.name, scanDev.typ, err)
			err = nil
		}
	}
	if err != nil {
		return fmt.Errorf("failed to get device info for '%s' type '%s': %v", scanDev.name, scanDev.typ, err)
	}

	if isDeviceInLowPowerMode(resp) {
		c.Debugf("device '%s' type '%s' is in a low-power mode, skipping", scanDev.name, scanDev.typ)
		return nil
	}

	dev := newSmartDevice(resp)
	if !dev.hasIdentity() {
		return nil
	}

	attached, err := c.attachDevice(scanDev.key(), dev)
	if err != nil {
		return fmt.Errorf("attach device '%s' type '%s': %w", scanDev.name, scanDev.typ, err)
	}
	attached.available = attached.metrics.read(c.store, dev)
	return nil
}

// attachDevice returns the device attached under key. It attaches the device
// first when the key is new or the response reports a different identity.
func (c *Collector) attachDevice(key string, dev *smartDevice) (*attachedDevice, error) {
	id := newDeviceIdentity(dev.deviceName(), dev.deviceType())
	if attached, ok := c.attachedDevices[key]; ok && attached.id == id {
		return attached, nil
	}

	for otherKey, other := range c.attachedDevices {
		if otherKey != key && other.id.chartIDPrefix == id.chartIDPrefix {
			return nil, fmt.Errorf("device identity collides with already attached device '%s'", otherKey)
		}
	}

	attached, err := c.newAttachedDevice(dev, id)
	if err != nil {
		return nil, err
	}
	c.attachedDevices[key] = attached
	c.templatesChanged = true
	return attached, nil
}

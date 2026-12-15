// SPDX-License-Identifier: GPL-3.0-or-later

package nvme

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const listDevicesEvery = 10 * time.Minute

func (c *Collector) poll(ctx context.Context, checkOnly bool) error {
	if c.exec == nil {
		return errors.New("nvme-cli is not initialized")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var removed bool
	if now := time.Now(); c.devices == nil || !now.Before(c.nextList) {
		// If listing fails, the next poll can still read the cached controllers.
		c.nextList = now.Add(listDevicesEvery)
		var err error
		removed, err = c.listNVMeDevices()
		if err != nil {
			return err
		}
	}
	if checkOnly && len(c.devices) == 0 {
		return errors.New("no NVMe devices found")
	}

	var firstErr error
	failed := 0
	for path, labels := range c.devices {
		if err := ctx.Err(); err != nil {
			return err
		}
		log, err := c.exec.smartLog(path)
		if err != nil {
			c.nextList = time.Time{}
			log = nil
			failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("exec nvme smart-log for %q: %w", path, err)
			}
		}
		if !checkOnly {
			c.metrics.observe(labels, log)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if firstErr != nil {
		// A confirmed removal must reach the planner even if every remaining device failed.
		if failed == len(c.devices) && (checkOnly || !removed) {
			return firstErr
		}
		c.Limit("nvme:smart-log", 1, time.Hour).Warningf(
			"failed to read %d of %d controllers: %v", failed, len(c.devices), firstErr)
	}
	return nil
}

func (c *Collector) listNVMeDevices() (removed bool, err error) {
	list, err := c.exec.list()
	if err != nil {
		return false, fmt.Errorf("exec nvme list: %w", err)
	}

	next := make(map[string]metrix.LabelSet)
	for _, dev := range list.Devices {
		path := extractControllerPathFromDevicePath(dev.DevicePath)
		if path == "" {
			continue
		}
		if _, ok := next[path]; ok {
			continue
		}
		// Keep the first model reported for a controller until it leaves the inventory.
		labels, ok := c.devices[path]
		if !ok {
			labels = c.metrics.meter.LabelSet(
				metrix.Label{
					Key:   "device",
					Value: filepath.Base(path),
				},
				metrix.Label{
					Key:   "model_number",
					Value: dev.ModelNumber,
				},
			)
		}
		next[path] = labels
	}
	for path := range c.devices {
		if _, ok := next[path]; !ok {
			removed = true
			break
		}
	}
	c.devices = next
	c.Debugf("found %d NVMe controllers", len(next))
	return removed, nil
}

func extractControllerPathFromDevicePath(devicePath string) string {
	if !strings.Contains(devicePath, "nvme") {
		return ""
	}

	// "/dev/nvme0n1" -> "/dev/nvme0"
	//	"/dev/nvme10n1" -> "/dev/nvme10"

	// Find where "nX" (namespace part) starts
	idx := strings.LastIndex(devicePath, "n")
	if idx <= 0 || idx+1 >= len(devicePath) {
		return devicePath
	}

	// Check if character before and after 'n' is a digit (indicating namespace)
	before, after := devicePath[idx-1], devicePath[idx+1]
	if !unicode.IsDigit(rune(before)) || !unicode.IsDigit(rune(after)) {
		return devicePath
	}

	return devicePath[:idx]
}

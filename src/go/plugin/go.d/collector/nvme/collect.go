// SPDX-License-Identifier: GPL-3.0-or-later

package nvme

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const listControllersEvery = 10 * time.Minute

// poll reads the SMART log of every known controller, listing the controllers
// first when the list is due. A check only reads; a collection also writes.
func (c *Collector) poll(ctx context.Context, checkOnly bool) error {
	if c.cli == nil {
		return errors.New("nvme-cli is not initialized")
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var removed bool
	if now := time.Now(); c.controllers == nil || !now.Before(c.nextList) {
		// Scheduled before listing: if listing fails, the next poll still reads the known controllers.
		c.nextList = now.Add(listControllersEvery)
		var err error
		if removed, err = c.listControllers(); err != nil {
			return err
		}
	}
	if checkOnly && len(c.controllers) == 0 {
		return errors.New("no NVMe devices found")
	}

	var firstErr error
	failed := 0
	for path, labels := range c.controllers {
		if err := ctx.Err(); err != nil {
			return err
		}
		log, err := c.cli.smartLog(path)
		if err != nil {
			// The controller may be gone: list again on the next poll.
			c.nextList = time.Time{}
			log = nil
			failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("exec nvme smart-log for %q: %w", path, err)
			}
		}
		if !checkOnly {
			c.metrics.writeLog(labels, log)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if firstErr == nil {
		return nil
	}
	// A confirmed removal must reach the chart planner even if every remaining controller failed.
	if failed == len(c.controllers) && (checkOnly || !removed) {
		return firstErr
	}
	c.Limit("nvme:smart-log", 1, time.Hour).Warningf(
		"failed to read %d of %d controllers: %v", failed, len(c.controllers), firstErr)
	return nil
}

// listControllers replaces the known controllers with those nvme-cli lists now
// and reports whether a known controller is gone.
func (c *Collector) listControllers() (removed bool, err error) {
	list, err := c.cli.list()
	if err != nil {
		return false, fmt.Errorf("exec nvme list: %w", err)
	}

	controllers := make(map[string]metrix.LabelSet)
	for _, dev := range list.Devices {
		path := controllerPath(dev.DevicePath)
		if path == "" {
			continue
		}
		if _, ok := controllers[path]; ok {
			continue
		}
		// Keep the first model reported for a controller until it leaves the list.
		labels, ok := c.controllers[path]
		if !ok {
			labels = c.metrics.controllerLabels(path, dev.ModelNumber)
		}
		controllers[path] = labels
	}
	for path := range c.controllers {
		if _, ok := controllers[path]; !ok {
			removed = true
			break
		}
	}
	c.controllers = controllers
	c.Debugf("found %d NVMe controllers", len(controllers))
	return removed, nil
}

// controllerPath returns the controller device of an NVMe namespace device,
// such as /dev/nvme0 for /dev/nvme0n1 or /dev/nvme10 for /dev/nvme10n1.
// A path without a namespace is returned as is, a non-NVMe path as "".
func controllerPath(devicePath string) string {
	if !strings.Contains(devicePath, "nvme") {
		return ""
	}
	// The namespace part is the last "n" with a digit on both sides.
	idx := strings.LastIndex(devicePath, "n")
	if idx <= 0 || idx+1 >= len(devicePath) {
		return devicePath
	}
	before, after := devicePath[idx-1], devicePath[idx+1]
	if !unicode.IsDigit(rune(before)) || !unicode.IsDigit(rune(after)) {
		return devicePath
	}
	return devicePath[:idx]
}

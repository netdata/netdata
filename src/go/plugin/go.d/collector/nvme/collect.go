// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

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
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/nvme/nvmefunc"
)

const listControllersEvery = 10 * time.Minute

// controller is a listed NVMe controller: the labels of its charts and its row
// in the NVMe Devices Function.
type controller struct {
	labels metrix.LabelSet
	row    nvmefunc.Controller
}

// poll reads the SMART log of every known controller, listing the controllers
// first when the list is due. A check only reads; a collection also writes.
func (c *Collector) poll(ctx context.Context, checkOnly bool) error {
	if c.cli == nil {
		return errors.New("nvme-cli is not initialized")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !checkOnly {
		for _, ctrl := range c.controllers {
			ctrl.setHealth(nvmefunc.HealthLogNotRead, nil)
		}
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
	for path, ctrl := range c.controllers {
		if err := ctx.Err(); err != nil {
			return err
		}
		var values *smartValues
		if log, err := c.cli.smartLog(path); err != nil {
			// The controller may be gone: list again on the next poll.
			c.nextList = time.Time{}
			failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("exec nvme smart-log for %q: %w", path, err)
			}
		} else {
			v := newSmartValues(log)
			values = &v
		}
		if !checkOnly {
			c.metrics.writeLog(ctrl.labels, values)
			if values == nil {
				ctrl.setHealth(nvmefunc.HealthLogUnreadable, nil)
			} else {
				ctrl.setHealth(nvmefunc.HealthLogRead, values)
			}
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

	controllers := make(map[string]*controller)
	for _, dev := range list.Devices {
		path := controllerPath(dev.DevicePath)
		if path == "" {
			continue
		}
		ctrl, ok := controllers[path]
		if !ok {
			ctrl = c.newController(path, dev)
			controllers[path] = ctrl
		}
		ctrl.row.Namespaces++
		ctrl.row.NamespaceCapacity += dev.PhysicalSize.integer()
	}
	for path := range c.controllers {
		if _, ok := controllers[path]; !ok {
			removed = true
			break
		}
	}
	c.controllers = controllers
	c.listedAt = time.Now()
	c.Debugf("found %d NVMe controllers", len(controllers))
	return removed, nil
}

// newController returns a controller with the identity of its first listed
// namespace device. The model stays the first one reported until the controller
// leaves the list, as the model_number chart label does.
func (c *Collector) newController(path string, dev nvmeListDevice) *controller {
	ctrl := &controller{
		row: nvmefunc.Controller{
			Device:    filepath.Base(path),
			Model:     dev.ModelNumber,
			Serial:    dev.SerialNumber,
			Firmware:  dev.Firmware,
			Transport: dev.Transport,
			Address:   dev.Address,
			HealthLog: nvmefunc.HealthLogNotRead,
		},
	}
	if known, ok := c.controllers[path]; ok {
		ctrl.labels = known.labels
		ctrl.row.Model = known.row.Model
	} else {
		ctrl.labels = c.metrics.controllerLabels(path, dev.ModelNumber)
	}
	return ctrl
}

// setHealth records the outcome of reading the controller's SMART log; values
// is nil unless the log was read.
func (ctrl *controller) setHealth(status nvmefunc.HealthLog, values *smartValues) {
	ctrl.row.HealthLog = status
	ctrl.row.Health = nvmefunc.Health{}
	if values != nil {
		ctrl.row.Health = values.health()
	}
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

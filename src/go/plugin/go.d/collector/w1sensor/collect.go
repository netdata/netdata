// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func (c *Collector) check(ctx context.Context) error {
	readings, err := c.readSensors(ctx)
	if err != nil {
		return err
	}

	c.trackSensors(readings)

	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	readings, err := c.readSensors(ctx)
	if err != nil {
		return err
	}

	c.trackSensors(readings)
	c.writeTemperatures(readings)

	return nil
}

// readSensors returns the temperatures by sensor ID, in tenths of a degree Celsius. It skips a sensor that it cannot
// read, and fails only if it can read none.
func (c *Collector) readSensors(ctx context.Context) (map[string]int64, error) {
	entries, err := os.ReadDir(c.SensorsPath)
	if err != nil {
		return nil, fmt.Errorf("find sensors: %w", err)
	}

	readings := make(map[string]int64)
	var failures []string
	for _, entry := range entries {
		id := entry.Name()
		if !isTemperatureSensor(id) {
			continue
		}
		// A reading takes most of a second.
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		// The entry type is no help here: the kernel lists sensors as symlinks. A file in place of a sensor directory
		// fails with ENOTDIR.
		temperature, err := readTemperature(filepath.Join(c.SensorsPath, id, "w1_slave"))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			c.Debugf("skipping sensor '%s': it has no w1_slave file", id)
			continue
		}
		if err != nil {
			failures = append(failures, fmt.Sprintf("read sensor '%s': %v", id, err))
			continue
		}
		readings[id] = temperature
	}

	if len(readings) == 0 {
		if len(failures) > 0 {
			return nil, errors.New(strings.Join(failures, "; "))
		}
		return nil, fmt.Errorf("no temperature sensors found in '%s'", c.SensorsPath)
	}
	if len(failures) > 0 {
		c.Limit("w1sensor:read-sensors", 1, time.Hour).
			Warningf("skipping sensors that cannot be read: %s", strings.Join(failures, "; "))
	}

	return readings, nil
}

// trackSensors adds the sensors that are read for the first time. A sensor stays tracked until the job stops, so that
// it keeps its chart while it is missing.
func (c *Collector) trackSensors(readings map[string]int64) {
	for id := range readings {
		if _, ok := c.sensors[id]; !ok {
			c.sensors[id] = c.mx.sensorLabels(id)
		}
	}
}

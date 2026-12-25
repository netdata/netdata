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
	"syscall"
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
	// Also on an error: a new sensor that was read before the failure gets its chart with the next successful poll.
	c.trackSensors(readings)
	if err != nil {
		return err
	}

	c.writeTemperatures(readings)

	return nil
}

// readSensors returns the temperatures by sensor ID, in tenths of a degree Celsius. One sensor it cannot read fails the
// whole scan. In that case it returns the sensors it read before that one along with the error.
func (c *Collector) readSensors(ctx context.Context) (map[string]int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	entries, err := os.ReadDir(c.SensorsPath)
	if err != nil {
		return nil, fmt.Errorf("find sensors: %w", err)
	}

	readings := make(map[string]int64)
	for _, entry := range entries {
		id := entry.Name()
		if !isTemperatureSensor(id) {
			continue
		}

		// The entry type is no help here: the kernel lists sensors as symlinks. A file in place of a sensor directory
		// fails with ENOTDIR.
		temperature, err := readTemperature(filepath.Join(c.SensorsPath, id, "w1_slave"))
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			c.Debugf("skipping sensor '%s': it has no w1_slave file", id)
			continue
		}
		if err != nil {
			return readings, fmt.Errorf("read sensor '%s': %w", id, err)
		}
		readings[id] = temperature

		if err := ctx.Err(); err != nil {
			return readings, err
		}
	}

	if len(readings) == 0 {
		return nil, fmt.Errorf("no temperature sensors found in '%s'", c.SensorsPath)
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

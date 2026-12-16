// SPDX-License-Identifier: GPL-3.0-or-later

package megacli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Check discovers the same devices and battery capabilities as a scheduled poll.
// Only Collect publishes the readings, after a fresh poll.
func (c *Collector) poll(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	adapters, err := c.collectPhysDrives()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("collect physical drives: %w", err)
	}

	var bbus map[string]*megaBBU
	if c.doBBU {
		bbus, err = c.collectBBU()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			c.doBBU = false
			c.Warningf("BBU collection failed, disabling it: %v", err)
		}
	}

	c.metrics.reset()
	var drives int
	for _, ad := range adapters {
		if len(ad.physDrives) == 0 {
			continue
		}
		c.metrics.readAdapter(ad)
		for _, pd := range ad.physDrives {
			c.metrics.readDrive(pd)
			drives++
		}
	}
	c.Debugf("found %d adapters, %d physical drives, %d BBUs", len(adapters), drives, len(bbus))
	hasMetrics := drives > 0
	for _, bbu := range bbus {
		if c.metrics.readBBU(bbu) {
			hasMetrics = true
		}
	}
	if !hasMetrics {
		return errors.New("no metrics collected")
	}
	return nil
}

func reading(value string) float64 {
	v, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return math.NaN()
	}
	return float64(v)
}

func getColonSepValue(line []byte) string {
	_, after, _ := bytes.Cut(line, []byte(":"))
	return string(bytes.TrimSpace(after))
}

func getColonSepNumValue(line []byte) string {
	before, _, _ := strings.Cut(getColonSepValue(line), " ")
	return before
}

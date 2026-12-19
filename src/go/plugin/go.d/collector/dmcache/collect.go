// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dmcache

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

type dmCacheDevice struct {
	name                  string
	metaBlockSizeSectors  int64
	metaUsedBlocks        int64
	metaTotalBlocks       int64
	cacheBlockSizeSectors int64
	cacheUsedBlocks       int64
	cacheTotalBlocks      int64
	readHits              int64
	readMisses            int64
	writeHits             int64
	writeMisses           int64
	demotionsBlocks       int64
	promotionsBlocks      int64
	dirtyBlocks           int64
}

func (c *Collector) readDevices(ctx context.Context) (map[string]*dmCacheDevice, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := c.exec.cacheStatus()
	if err != nil {
		return nil, fmt.Errorf("dmsetup cache status: %w", err)
	}

	devices := make(map[string]*dmCacheDevice)
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		dev, err := parseDmsetupStatusLine(line)
		if err != nil {
			return nil, fmt.Errorf("malformed dmsetup status line: %w", err)
		}

		// Names such as vg.cache and vg_cache share a chart ID. Keep the existing
		// device, or the first one seen, so the planner never sums their readings.
		suffix := deviceChartSuffix.Replace(dev.name)
		if other := devices[suffix]; other != nil && other.name != dev.name {
			c.Limit("dmcache:device-name-collision", 1, time.Hour).Warningf(
				"dm-cache devices %q and %q share a chart ID, reporting only one", other.name, dev.name)
			if current := c.metrics[suffix]; current == nil || current.name != dev.name {
				continue
			}
		}
		devices[suffix] = dev
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read dmsetup status: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Bound instruments live only as long as their device is present.
	next := make(map[string]*deviceMetrics, len(devices))
	for suffix, dev := range devices {
		m := c.metrics[suffix]
		if m == nil || m.name != dev.name {
			m = newDeviceMetrics(c.store, dev.name)
		}
		next[suffix] = m
	}
	c.metrics = next
	return devices, nil
}

func parseDmsetupStatusLine(line string) (*dmCacheDevice, error) {
	// https://www.kernel.org/doc/html/next/admin-guide/device-mapper/cache.html#status

	parts := strings.Fields(line)
	if len(parts) < 15 {
		return nil, fmt.Errorf("want at least 15 fields, got %d", len(parts))
	}

	var dev dmCacheDevice
	var err error

	for i, s := range parts {
		switch i {
		case 0:
			dev.name = strings.TrimSuffix(parts[0], ":")
		case 4:
			dev.metaBlockSizeSectors, err = parseInt(s)
		case 5:
			dev.metaUsedBlocks, dev.metaTotalBlocks, err = parseUsedTotalBlocks(s)
		case 6:
			dev.cacheBlockSizeSectors, err = parseInt(s)
		case 7:
			dev.cacheUsedBlocks, dev.cacheTotalBlocks, err = parseUsedTotalBlocks(s)
		case 8:
			dev.readHits, err = parseInt(s)
		case 9:
			dev.readMisses, err = parseInt(s)
		case 10:
			dev.writeHits, err = parseInt(s)
		case 11:
			dev.writeMisses, err = parseInt(s)
		case 12:
			dev.demotionsBlocks, err = parseInt(s)
		case 13:
			dev.promotionsBlocks, err = parseInt(s)
		case 14:
			dev.dirtyBlocks, err = parseInt(s)
		}

		if err != nil {
			return nil, fmt.Errorf("failed to parse %d field '%s': %v", i, s, err)
		}
	}

	return &dev, nil
}

func parseUsedTotalBlocks(info string) (int64, int64, error) {
	parts := strings.Split(info, "/")
	if len(parts) != 2 {
		return 0, 0, errors.New("expected used/total")
	}
	used, err := parseInt(parts[0])
	if err != nil {
		return 0, 0, err
	}
	total, err := parseInt(parts[1])
	if err != nil {
		return 0, 0, err
	}
	return used, total, nil
}

func parseInt(s string) (int64, error) {
	return strconv.ParseInt(s, 10, 64)
}

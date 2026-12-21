// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"time"
)

func (c *Collector) collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	now := c.now()
	if now.After(c.lastDiscovery.Add(c.DiscoveryEvery.Duration())) {
		if err := c.setMonitoredPaths(c.discoverPaths()); err != nil {
			return err
		}
		c.lastDiscovery = now
	}

	for _, file := range c.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.collectFile(file, now)
	}
	for _, dir := range c.dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.collectDir(ctx, dir, now)
	}
	return ctx.Err()
}

// statPath records whether the path exists and returns its file info, or nil when stat fails. Only a not-found error
// means not_exist: after another error, such as a directory above the path that the Agent cannot search, the path is
// reported as existing, without readings.
func (c *Collector) statPath(m pathMetrics) fs.FileInfo {
	fi, err := os.Stat(m.path)
	switch {
	case err == nil:
		m.existence.ObserveStateSet(pathExists)
		return fi
	case errors.Is(err, fs.ErrNotExist):
		m.existence.ObserveStateSet(pathMissing)
	default:
		m.existence.ObserveStateSet(pathExists)
		c.Limit("filecheck:stat:"+m.path, 1, time.Hour).Warningf("check path: %v", err)
	}
	return nil
}

// modificationAge returns the whole seconds since the last modification.
func modificationAge(now time.Time, fi fs.FileInfo) float64 {
	return float64(now.Sub(fi.ModTime()) / time.Second)
}

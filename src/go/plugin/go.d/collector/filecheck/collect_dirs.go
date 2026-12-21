// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collectDir(ctx context.Context, dir pathMetrics, now time.Time) {
	fi := dir.stat()
	if fi == nil {
		return
	}

	age, count, size := math.NaN(), math.NaN(), math.NaN()
	if fi.IsDir() {
		age = modificationAge(now, fi)
		if n, err := calcFilesInDir(dir.path); err == nil {
			count = float64(n)
		} else {
			c.Limit("filecheck:count", 1, time.Hour).Warningf("count directory entries: %v", err)
		}
		if c.Dirs.CollectDirSize {
			if n, err := calcDirSize(ctx, dir.path); err == nil {
				size = float64(n)
			} else if ctx.Err() == nil {
				c.Limit("filecheck:size", 1, time.Hour).Warningf("calculate directory size: %v", err)
			}
		}
	}

	values := []float64{age, count, size}
	if !c.Dirs.CollectDirSize {
		values = values[:2]
	}
	dir.readings.ObservePoint(metrix.MeasureSetPoint{Values: values})
}

func calcFilesInDir(dirPath string) (int64, error) {
	f, err := os.Open(dirPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(-1)
	return int64(len(names)), err
}

func calcDirSize(ctx context.Context, dirPath string) (int64, error) {
	var size int64
	err := filepath.Walk(dirPath, func(_ string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !fi.IsDir() {
			size += fi.Size()
		}
		return nil
	})
	return size, err
}

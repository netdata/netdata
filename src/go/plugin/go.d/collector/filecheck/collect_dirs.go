// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collectDir(ctx context.Context, dir pathMetrics, now time.Time) {
	fi := c.statPath(dir)
	if fi == nil {
		return
	}

	// A path listed without wildcards can be another kind of object: keep its charts, with gaps.
	mtimeAgo, entries, size := math.NaN(), math.NaN(), math.NaN()
	if fi.IsDir() {
		mtimeAgo = modificationAge(now, fi)
		if n, err := countDirEntries(dir.path); err == nil {
			entries = float64(n)
		} else {
			c.Limit("filecheck:count:"+dir.path, 1, time.Hour).Warningf("count directory entries: %v", err)
		}
		if c.Dirs.CollectDirSize {
			if n, err := dirTreeSize(ctx, dir.path); err == nil {
				size = float64(n)
			} else if ctx.Err() == nil {
				c.Limit("filecheck:size:"+dir.path, 1, time.Hour).Warningf("calculate directory size: %v", err)
			}
		}
	}

	values := []float64{mtimeAgo, entries, size}
	if !c.Dirs.CollectDirSize {
		values = values[:2]
	}
	dir.readings.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	})
}

// countDirEntries returns the number of entries directly inside a directory, subdirectories included.
func countDirEntries(path string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	names, err := f.Readdirnames(-1)
	return len(names), err
}

// dirTreeSize returns the total size of everything under a directory except subdirectories themselves. Any directory
// it cannot read fails the whole sum. An entry removed during the walk is left out of the sum.
func dirTreeSize(ctx context.Context, root string) (int64, error) {
	var size int64
	err := filepath.Walk(root, func(path string, fi os.FileInfo, err error) error {
		if err != nil {
			if path != root && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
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

// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"context"
	"os"
	"time"
)

func (c *Collector) collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	now := c.now()
	if now.After(c.lastDiscovery.Add(c.DiscoveryEvery.Duration())) {
		files := discoverFilesOrDirs(c.Files.Include, func(path string, fi os.FileInfo) bool {
			return fi.Mode().IsRegular() && !c.filesFilter.MatchString(path)
		})
		dirs := discoverFilesOrDirs(c.Dirs.Include, func(path string, fi os.FileInfo) bool {
			return fi.IsDir() && !c.dirsFilter.MatchString(path)
		})
		if err := c.setPaths(files, dirs); err != nil {
			return err
		}
		c.lastDiscovery = now
	}

	for _, file := range c.files {
		if err := ctx.Err(); err != nil {
			return err
		}
		collectFile(file, now)
	}
	for _, dir := range c.dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.collectDir(ctx, dir, now)
	}
	return ctx.Err()
}

func modificationAge(now time.Time, fi os.FileInfo) float64 {
	return float64(now.Sub(fi.ModTime()) / time.Second)
}

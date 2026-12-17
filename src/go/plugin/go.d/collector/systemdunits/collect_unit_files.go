// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"fmt"
	"time"
)

// https://github.com/systemd/systemd/blob/3d320785c4bbba74459096b07e85a79c4f0cdffb/src/shared/install.c#L3785
// see "is-enabled" in https://www.man7.org/linux/man-pages/man1/systemctl.1.html
var unitFileStates = [...]string{
	"enabled",
	"enabled-runtime",
	"linked",
	"linked-runtime",
	"alias",
	"masked",
	"masked-runtime",
	"static",
	"disabled",
	"indirect",
	"generated",
	"transient",
	"bad",
}

func (c *Collector) refreshUnitFiles(ctx context.Context, conn systemdConnection) error {
	now := time.Now()
	if !now.After(c.lastListUnitFilesTime.Add(c.CollectUnitFilesEvery.Duration())) {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, c.Timeout.Duration())
	defer cancel()
	files, err := conn.ListUnitFilesByPatternsContext(ctx, nil, c.IncludeUnitFiles)
	if err != nil {
		return fmt.Errorf("error on ListUnitFilesByPatterns: %w", err)
	}
	for i := range files {
		files[i].Path = cleanUnitName(files[i].Path)
	}
	c.Debugf("got %d unit files", len(files))
	c.cachedUnitFiles = files
	c.lastListUnitFilesTime = now
	return nil
}

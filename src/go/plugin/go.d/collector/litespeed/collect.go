// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) collect(ctx context.Context) error {
	totals, err := c.sumReports(ctx)
	if err != nil {
		return err
	}

	c.totals.ObservePoint(metrix.MeasureSetPoint{
		Values: totals[:],
	})

	return nil
}

// sumReports adds up the reports of all workers. One report it cannot use fails the whole sum: totals without that
// worker would look like a drop in traffic.
func (c *Collector) sumReports(ctx context.Context) (reportTotals, error) {
	if err := ctx.Err(); err != nil {
		return reportTotals{}, err
	}

	paths, err := c.findReports()
	if err != nil {
		return reportTotals{}, err
	}
	c.Debugf("found %d reports: %v", len(paths), paths)

	totals := newReportTotals()
	for _, path := range paths {
		if err := c.addReport(&totals, path); err != nil {
			return reportTotals{}, err
		}
		if err := ctx.Err(); err != nil {
			return reportTotals{}, err
		}
	}

	return totals, nil
}

func (c *Collector) findReports() ([]string, error) {
	if c.checkDir {
		if _, err := os.Stat(c.ReportsDir); err != nil {
			return nil, err
		}
		c.checkDir = false
	}

	paths, err := filepath.Glob(filepath.Join(c.ReportsDir, ".rtreport*"))
	if err != nil {
		return nil, fmt.Errorf("find reports: %w", err)
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("no reports found in '%s'", c.ReportsDir)
	}

	return paths, nil
}

func (c *Collector) addReport(totals *reportTotals, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read report: %w", err)
	}

	added, malformed := totals.add(data)
	if malformed > 0 {
		c.Debugf("skipped %d malformed readings in report '%s'", malformed, path)
	}
	if added == 0 {
		return fmt.Errorf("no server statistics in report '%s'", path)
	}

	return nil
}

// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func (c *Collector) collect(ctx context.Context) (reportTotals, error) {
	if err := ctx.Err(); err != nil {
		return reportTotals{}, err
	}
	if c.checkDir {
		if _, err := os.Stat(c.ReportsDir); err != nil {
			return reportTotals{}, err
		}
		c.checkDir = false
	}

	reports, err := filepath.Glob(filepath.Join(c.ReportsDir, ".rtreport*"))
	if err != nil {
		return reportTotals{}, fmt.Errorf("find LiteSpeed reports: %w", err)
	}
	if len(reports) == 0 {
		return reportTotals{}, fmt.Errorf("no reports found in %q", c.ReportsDir)
	}
	c.Debugf("found %d reports: %v", len(reports), reports)

	totals := newReportTotals()
	for _, report := range reports {
		if err := c.collectReport(&totals, report); err != nil {
			return reportTotals{}, fmt.Errorf("collect report %q: %w", report, err)
		}
		if err := ctx.Err(); err != nil {
			return reportTotals{}, err
		}
	}
	return totals, nil
}

func (c *Collector) collectReport(totals *reportTotals, filename string) error {
	bs, err := os.ReadFile(filename)
	if err != nil {
		return err
	}

	var valid bool
	for line := range bytes.Lines(bs) {
		switch {
		case bytes.HasPrefix(line, []byte("BPS_IN:")),
			bytes.HasPrefix(line, []byte("PLAINCONN:")),
			bytes.HasPrefix(line, []byte("MAXCONN:")):
		case bytes.HasPrefix(line, []byte("REQ_RATE []:")):
			line = bytes.TrimPrefix(line, []byte("REQ_RATE []:"))
		default:
			continue
		}

		for part := range strings.SplitSeq(string(line), ",") {
			before, after, ok := strings.Cut(part, ":")
			if !ok {
				c.Debug("Skipping metric: missing colon separator")
				continue
			}

			val, err := strconv.ParseFloat(strings.TrimSpace(after), 64)
			if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
				c.Debug("Skipping metric: invalid value")
				continue
			}
			if totals.add(strings.TrimSpace(before), val) {
				valid = true
			}
		}
	}
	if !valid {
		return errors.New("unexpected file: not a litespeed report")
	}
	return nil
}

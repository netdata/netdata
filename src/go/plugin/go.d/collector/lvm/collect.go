// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

type lvsReport struct {
	Report []struct {
		Lv []struct {
			VGName          string `json:"vg_name"`
			LVName          string `json:"lv_name"`
			DataPercent     string `json:"data_percent"`
			MetadataPercent string `json:"metadata_percent"`
			LVAttr          string `json:"lv_attr"`
		} `json:"lv"`
	} `json:"report"`
}

type poolID struct {
	vg, lv string
}

type poolUsage struct {
	data, metadata float64
}

func unavailableUsage() poolUsage {
	return poolUsage{
		data:     math.NaN(),
		metadata: math.NaN(),
	}
}

func (c *Collector) discoverThinPools(ctx context.Context) (map[poolID]poolUsage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	bs, err := c.exec.lvsReportJson()
	if err != nil {
		return nil, fmt.Errorf("get lvs report: %w", err)
	}
	var report lvsReport
	if err := json.Unmarshal(bs, &report); err != nil {
		return nil, fmt.Errorf("decode lvs report: %w", err)
	}

	pools := make(map[poolID]poolUsage)
	hasReading := false
	for _, r := range report.Report {
		for _, lv := range r.Lv {
			// Only a lower-case t in the first position identifies a thin pool.
			if lv.VGName == "" || lv.LVName == "" || !strings.HasPrefix(lv.LVAttr, "t") {
				continue
			}

			id := poolID{
				vg: lv.VGName,
				lv: lv.LVName,
			}
			// A repeated row can supply just one of the two percentages.
			usage, ok := pools[id]
			if !ok {
				usage = unavailableUsage()
			}
			if v, ok := percentHundredths(lv.DataPercent); ok {
				usage.data = v
				hasReading = true
			}
			if v, ok := percentHundredths(lv.MetadataPercent); ok {
				usage.metadata = v
				hasReading = true
			}
			pools[id] = usage
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// A complete report identifies pools even if none has a reading. Keep
	// those identities across a failed poll without publishing any values.
	if err := c.addPools(pools); err != nil {
		return nil, err
	}
	if !hasReading {
		return nil, errors.New("no metrics collected")
	}
	return pools, nil
}

// Preserve the integer hundredths used by the charts. Missing readings leave gaps.
func percentHundredths(s string) (float64, bool) {
	if s == "" || s == "-" {
		return 0, false
	}
	v, err := strconv.ParseFloat(s, 64)
	scaled := v * 100
	if err != nil || math.IsNaN(scaled) || math.IsInf(scaled, 0) {
		return 0, false
	}
	return math.Trunc(scaled), true
}

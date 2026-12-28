// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package lvm

import (
	"encoding/json"
	"strconv"
	"strings"
)

// lvsColumns are the columns of the lvs report that logicalVolume decodes.
const lvsColumns = "vg_name,lv_name,lv_attr,data_percent,metadata_percent,pool_lv"

type lvsReport struct {
	Report []struct {
		LV []logicalVolume `json:"lv"`
	} `json:"report"`
}

type logicalVolume struct {
	VGName          string `json:"vg_name"`
	LVName          string `json:"lv_name"`
	Attr            string `json:"lv_attr"`
	DataPercent     string `json:"data_percent"`
	MetadataPercent string `json:"metadata_percent"`
	PoolLV          string `json:"pool_lv"` // the pool of a thin volume
}

// isThinPool checks the volume type, the first attribute: t is a thin pool, T is its data volume, V is a thin volume.
func (lv logicalVolume) isThinPool() bool { return strings.HasPrefix(lv.Attr, "t") }

// poolID identifies a thin pool. A volume name is unique only in its volume group.
type poolID struct {
	vg, lv string
}

// poolStatus holds the state of a thin pool and its used space, in percent. A nil field has no reading: an inactive or
// failed pool has none.
type poolStatus struct {
	state          poolState
	data, metadata *float64
}

func (s poolStatus) hasUsage() bool { return s.data != nil || s.metadata != nil }

// parseLVSReport returns the status of every thin pool in the report.
func parseLVSReport(data []byte) (map[poolID]poolStatus, error) {
	var report lvsReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, err
	}

	// The volume of a pool can be inactive while thin volumes use the pool.
	used := make(map[poolID]bool)
	for _, r := range report.Report {
		for _, lv := range r.LV {
			if lv.PoolLV != "" && lv.isActive() {
				used[poolID{
					vg: lv.VGName,
					lv: lv.PoolLV,
				}] = true
			}
		}
	}

	pools := make(map[poolID]poolStatus)
	for _, r := range report.Report {
		for _, lv := range r.LV {
			if !lv.isThinPool() {
				continue
			}
			id := poolID{
				vg: lv.VGName,
				lv: lv.LVName,
			}
			// A disk from another host can bring a volume group with the same name and the same pools. lvs then lists a
			// pool twice, in either order, but only one of the two can be running.
			if _, ok := pools[id]; ok && !lv.isRunning() {
				continue
			}
			pools[id] = poolStatus{
				state:    lv.poolState(lv.isRunning() || used[id]),
				data:     parsePercent(lv.DataPercent),
				metadata: parsePercent(lv.MetadataPercent),
			}
		}
	}
	return pools, nil
}

// parsePercent returns nil for a value that is empty or not a number.
func parsePercent(s string) *float64 {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}

// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || netbsd

package lvm

import (
	"encoding/json"
	"strconv"
	"strings"
)

// lvsColumns are the columns of the lvs report that logicalVolume decodes.
const lvsColumns = "vg_name,lv_name,lv_attr,data_percent,metadata_percent"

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
}

// isThinPool checks the volume type, the first attribute: t is a thin pool, T is its data volume, V is a thin volume.
func (lv logicalVolume) isThinPool() bool { return strings.HasPrefix(lv.Attr, "t") }

// poolID identifies a thin pool. A volume name is unique only in its volume group.
type poolID struct {
	vg, lv string
}

// poolUsage holds the used space of a thin pool, in percent. A nil field has no reading.
type poolUsage struct {
	data, metadata *float64
}

func (u poolUsage) hasReadings() bool { return u.data != nil || u.metadata != nil }

// parseLVSReport returns the usage of every thin pool in the report. An inactive or failed pool has no readings.
func parseLVSReport(data []byte) (map[poolID]poolUsage, error) {
	var report lvsReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, err
	}

	pools := make(map[poolID]poolUsage)
	for _, r := range report.Report {
		for _, lv := range r.LV {
			if !lv.isThinPool() {
				continue
			}
			id := poolID{
				vg: lv.VGName,
				lv: lv.LVName,
			}
			usage := poolUsage{
				data:     parsePercent(lv.DataPercent),
				metadata: parsePercent(lv.MetadataPercent),
			}
			// A disk from another host can bring a volume group with the same name and the same pools. lvs then lists a
			// pool twice, in either order, but only one of the two can be active and have readings.
			if _, ok := pools[id]; !ok || usage.hasReadings() {
				pools[id] = usage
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

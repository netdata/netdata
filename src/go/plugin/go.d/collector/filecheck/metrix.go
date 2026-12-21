// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"errors"
	"io/fs"
	"os"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

var (
	existenceStates = []string{"exist", "not_exist"}
	pathExists      = metrix.StateSetPoint{States: map[string]bool{"exist": true}}
	pathMissing     = metrix.StateSetPoint{States: map[string]bool{"not_exist": true}}
)

type pathMetrics struct {
	path     string
	status   metrix.StateSetInstrument
	readings metrix.SnapshotMeasureSetGauge
}

func (c *Collector) newPathMetrics(kind, path, prefix string) pathMetrics {
	meter := c.store.Write().SnapshotMeter(prefix).WithLabels(metrix.Label{
		Key:   kind + "_path",
		Value: path,
	})
	fields := []metrix.MeasureFieldSpec{{Name: "mtime_ago"}}
	if kind == "dir" {
		fields = append(fields, metrix.MeasureFieldSpec{Name: "files_count"})
	}
	if kind == "file" || c.Dirs.CollectDirSize {
		fields = append(fields, metrix.MeasureFieldSpec{Name: "size_bytes"})
	}
	return pathMetrics{
		path: path,
		status: meter.StateSet(kind+"_existence_status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(existenceStates...),
		),
		readings: meter.MeasureSetGauge(kind, metrix.WithMeasureSetFields(fields...)),
	}
}

// Only a not-found error establishes absence. Other stat errors still
// report existence, but leave the path without reading charts.
func (m pathMetrics) stat() fs.FileInfo {
	fi, err := os.Stat(m.path)
	if errors.Is(err, fs.ErrNotExist) {
		m.status.ObserveStateSet(pathMissing)
	} else {
		m.status.ObserveStateSet(pathExists)
	}
	return fi
}

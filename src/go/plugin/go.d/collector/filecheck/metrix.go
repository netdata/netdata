// SPDX-License-Identifier: GPL-3.0-or-later

package filecheck

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// The kind of a monitored path prefixes its metric names and its path label key.
const (
	fileKind = "file"
	dirKind  = "dir"
)

var (
	existenceStates = []string{"exist", "not_exist"}
	pathExists      = metrix.StateSetPoint{
		States: map[string]bool{"exist": true},
	}
	pathMissing = metrix.StateSetPoint{
		States: map[string]bool{"not_exist": true},
	}
)

// pathMetrics holds the instruments of one monitored file or directory.
type pathMetrics struct {
	path      string
	existence metrix.StateSetInstrument
	// readings declares mtime_ago and size_bytes for a file; mtime_ago, files_count and, with collect_dir_size,
	// size_bytes for a directory. A write lists its values in the same order, with NaN for a value it cannot read.
	readings metrix.SnapshotMeasureSetGauge
}

func (c *Collector) newPathMetrics(kind, path, metricPrefix string) pathMetrics {
	meter := c.store.Write().SnapshotMeter(metricPrefix).WithLabels(metrix.Label{
		Key:   kind + "_path",
		Value: path,
	})
	fields := []metrix.MeasureFieldSpec{{Name: "mtime_ago"}}
	if kind == dirKind {
		fields = append(fields, metrix.MeasureFieldSpec{
			Name: "files_count",
		})
	}
	if kind == fileKind || c.Dirs.CollectDirSize {
		fields = append(fields, metrix.MeasureFieldSpec{
			Name: "size_bytes",
		})
	}
	return pathMetrics{
		path: path,
		existence: meter.StateSet(kind+"_existence_status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(existenceStates...),
		),
		readings: meter.MeasureSetGauge(kind, metrix.WithMeasureSetFields(fields...)),
	}
}

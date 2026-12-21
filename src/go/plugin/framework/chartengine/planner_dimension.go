// SPDX-License-Identifier: GPL-3.0-or-later

package chartengine

import (
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine/internal/program"
)

func resolveDimensionName(dim program.Dimension, metricName string, labels metrix.LabelView, meta metrix.SeriesMeta) (string, string, bool, error) {
	if dim.InferNameFromSeriesMeta {
		labelKey, ok, err := inferDimensionLabelKey(metricName, meta)
		if err != nil {
			return "", "", false, err
		}
		if !ok {
			return "", "", false, nil
		}
		value, ok := labels.Get(labelKey)
		if !ok || strings.TrimSpace(value) == "" {
			return "", "", false, nil
		}
		return value, labelKey, true, nil
	}

	if dim.NameFromLabel != "" {
		value, ok := labels.Get(dim.NameFromLabel)
		if !ok || strings.TrimSpace(value) == "" {
			return "", "", false, nil
		}
		return value, dim.NameFromLabel, true, nil
	}

	if dim.NameTemplate.Raw != "" {
		return dim.NameTemplate.Raw, "", true, nil
	}

	return "", "", false, nil
}

// inferDimensionLabelKey returns the label that names the dimensions of an
// inferred flattened series: its family member label.
func inferDimensionLabelKey(metricName string, meta metrix.SeriesMeta) (string, bool, error) {
	switch meta.FlattenRole {
	case metrix.FlattenRoleHistogramBucket, metrix.FlattenRoleSummaryQuantile:
		return flattenMemberLabel(metricName, meta), true, nil
	case metrix.FlattenRoleStateSetState:
		if strings.TrimSpace(metricName) == "" {
			return "", false, fmt.Errorf("chartengine: stateset inference requires metric family name")
		}
		return flattenMemberLabel(metricName, meta), true, nil
	case metrix.FlattenRoleHistogramCount,
		metrix.FlattenRoleHistogramSum,
		metrix.FlattenRoleSummaryCount,
		metrix.FlattenRoleSummarySum:
		return "", false, nil
	case metrix.FlattenRoleNone:
		return "", false, fmt.Errorf("chartengine: cannot infer dimension label key from non-flattened series metadata")
	default:
		return "", false, fmt.Errorf("chartengine: unsupported flatten role %d for runtime dimension inference", meta.FlattenRole)
	}
}

// flattenMemberLabel returns the label key that metrix flattening adds to tell
// the members of one source family apart, or "" when flattening added none.
// It names a member, never the chart, so label promotion excludes it.
func flattenMemberLabel(metricName string, meta metrix.SeriesMeta) string {
	switch meta.FlattenRole {
	case metrix.FlattenRoleHistogramBucket:
		return metrix.HistogramBucketLabel
	case metrix.FlattenRoleSummaryQuantile:
		return metrix.SummaryQuantileLabel
	case metrix.FlattenRoleStateSetState:
		return metricName
	case metrix.FlattenRoleMeasureSetField:
		return metrix.MeasureSetFieldLabel
	default:
		return ""
	}
}

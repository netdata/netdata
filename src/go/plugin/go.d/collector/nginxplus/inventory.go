// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"maps"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type entityGroup = metrix.Rows[entityKey]

// A peer keeps its original display name until it leaves the upstream.
type entityKey struct{ name, zone, address string }

func newEntityGroup(m metrix.SnapshotMeter, name string, fields map[string]float64) *entityGroup {
	return metrix.NewRows[entityKey](m, name, slices.Sorted(maps.Keys(fields))...)
}

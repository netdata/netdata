// SPDX-License-Identifier: GPL-3.0-or-later

package vcsa

import (
	"context"
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/vcsa/client"
)

type healthCheck struct {
	name   string
	read   func(*client.Client, context.Context) (string, error)
	states []string
	gauge  metrix.SnapshotMeasureSetGauge
}

func newHealthChecks(store metrix.CollectorStore) []healthCheck {
	meter := store.Write().SnapshotMeter("")
	check := func(name string, read func(*client.Client, context.Context) (string, error), states []string) healthCheck {
		fields := make([]metrix.MeasureFieldSpec, len(states))
		for i, state := range states {
			fields[i].Name = state
		}
		return healthCheck{
			name:   name,
			read:   read,
			states: states,
			gauge:  meter.MeasureSetGauge(name+"_status", metrix.WithMeasureSetFields(fields...)),
		}
	}

	component := []string{"green", "red", "yellow", "orange", "gray", "unknown"}
	software := []string{"green", "red", "orange", "gray", "unknown"}
	return []healthCheck{
		check("system", (*client.Client).System, component),
		check("applmgmt", (*client.Client).ApplMgmt, component),
		check("load", (*client.Client).Load, component),
		check("mem", (*client.Client).Mem, component),
		check("swap", (*client.Client).Swap, component),
		check("database_storage", (*client.Client).DatabaseStorage, component),
		check("storage", (*client.Client).Storage, component),
		check("software_packages", (*client.Client).SoftwarePackages, software),
	}
}

// A failed read must leave every state empty, even on the first poll. A StateSet
// cannot represent that gap. Only a successful but unrecognized reply is unknown.
func (check healthCheck) observe(result healthResult) {
	values := make([]metrix.SampleValue, len(check.states))
	if result.err != nil {
		for i := range values {
			values[i] = math.NaN()
		}
	} else {
		active := slices.Index(check.states, result.status)
		if active < 0 {
			active = slices.Index(check.states, "unknown")
		}
		values[active] = 1
	}
	check.gauge.ObservePoint(metrix.MeasureSetPoint{
		Values: values,
	})
}

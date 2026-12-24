// SPDX-License-Identifier: GPL-3.0-or-later

package vcsa

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/vcsa/client"
)

// stateUnknown stands for a state that is not in the list of the health check.
const stateUnknown = "unknown"

// healthCheck is the health of one component. Its gauge has a field for each state.
type healthCheck struct {
	component client.Component
	states    []string
	status    metrix.SnapshotMeasureSetGauge
}

func newHealthChecks(store metrix.CollectorStore) []healthCheck {
	meter := store.Write().SnapshotMeter("")
	newCheck := func(component client.Component, metric string, states []string) healthCheck {
		fields := make([]metrix.MeasureFieldSpec, 0, len(states))
		for _, state := range states {
			fields = append(fields, metrix.MeasureFieldSpec{
				Name: state,
			})
		}
		return healthCheck{
			component: component,
			states:    states,
			status:    meter.MeasureSetGauge(metric, metrix.WithMeasureSetFields(fields...)),
		}
	}

	healthStates := []string{"green", "red", "yellow", "orange", "gray", stateUnknown}
	updateStates := []string{"green", "red", "orange", "gray", stateUnknown}
	return []healthCheck{
		newCheck(client.System, "system_status", healthStates),
		newCheck(client.ApplianceManagement, "applmgmt_status", healthStates),
		newCheck(client.Load, "load_status", healthStates),
		newCheck(client.Memory, "mem_status", healthStates),
		newCheck(client.Swap, "swap_status", healthStates),
		newCheck(client.DatabaseStorage, "database_storage_status", healthStates),
		newCheck(client.Storage, "storage_status", healthStates),
		newCheck(client.SoftwarePackages, "software_packages_status", updateStates),
	}
}

// SPDX-License-Identifier: GPL-3.0-or-later

package snmp

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp/ddsnmp"
)

// A job that goes to standby, such as a former owner of a shared device,
// reconciles without a runtime and withdraws its device from the store: trap
// enrichment stops attributing traps to the device and topology stops polling
// it, while the job's lifecycle entry stays.
func TestSNMPJobConfigLifecycleStandbyWithdrawsDevice(t *testing.T) {
	store := ddsnmp.NewDeviceStore()
	hook := Creator(store, nil).JobConfigLifecycle
	identity := collectorapi.JobConfigIdentity{1}
	config := map[string]any{"hostname": "192.0.2.10"}
	info := ddsnmp.DeviceLifecycleInfo{Hostname: "192.0.2.10", Port: 161, SNMPVersion: "2"}

	// The running job published its device.
	store.ReplaceJob("", identity.String(), info, ddsnmp.DeviceLifecycleStatus{}, &ddsnmp.DeviceConnectionInfo{
		Hostname:    "192.0.2.10",
		Port:        161,
		SNMPVersion: "2",
	})
	require.Len(t, store.DevicesByHostname("192.0.2.10"), 1)

	hook.Reconcile(identity, hook.Project(identity, config), nil)

	require.Empty(t, store.DevicesByHostname("192.0.2.10"))
	cut := store.LifecycleCut()
	require.Len(t, cut.Entries, 1)
	require.False(t, cut.Entries[0].TopologyReady)
}

// SPDX-License-Identifier: GPL-3.0-or-later

package snmp_traps

import (
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func newHostIdentityService() *eventjournal.HostIdentity {
	return eventjournal.NewHostIdentity(eventjournal.DefaultHostConfig)
}

func netdataEngineStateRoot() string {
	return filepath.Join(pluginconfig.StateDir(), "snmp-trap")
}

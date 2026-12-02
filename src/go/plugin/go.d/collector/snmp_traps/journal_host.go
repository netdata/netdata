// SPDX-License-Identifier: GPL-3.0-or-later

package snmp_traps

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const netdataLibDirEnv = "NETDATA_LIB_DIR"

func newHostIdentityService() *eventjournal.HostIdentity {
	return eventjournal.NewHostIdentity(eventjournal.DefaultHostConfig)
}

func netdataLibDir() string {
	if dir := strings.TrimSpace(pluginconfig.VarLibDir()); dir != "" {
		return filepath.Clean(dir)
	}
	if dir := strings.TrimSpace(os.Getenv(netdataLibDirEnv)); dir != "" {
		return filepath.Clean(dir)
	}
	if dir := strings.TrimSpace(buildinfo.VarLibDir); dir != "" {
		return filepath.Clean(dir)
	}
	return filepath.Clean(buildinfo.DefaultVarLibDir)
}

func netdataEngineStateRoot() string {
	return filepath.Join(netdataLibDir(), "snmp-trap")
}

// SPDX-License-Identifier: GPL-3.0-or-later

package snmp_traps

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
)

type staticJournalHostProvider struct {
	machineID sdkjournal.UUID
	bootID    sdkjournal.UUID
	nextMono  atomic.Uint64
}

func newTestJournalHostProvider() *staticJournalHostProvider {
	machineID, err := sdkjournal.ParseUUID("00112233445566778899aabbccddeeff")
	if err != nil {
		panic(err)
	}
	bootID, err := sdkjournal.ParseUUID("ffeeddccbbaa99887766554433221100")
	if err != nil {
		panic(err)
	}
	provider := &staticJournalHostProvider{
		machineID: machineID,
		bootID:    bootID,
	}
	provider.nextMono.Store(999)
	return provider
}

func (p *staticJournalHostProvider) MachineID() sdkjournal.UUID {
	return p.machineID
}

func (p *staticJournalHostProvider) BootID() sdkjournal.UUID {
	return p.bootID
}

func (p *staticJournalHostProvider) MonotonicUsec() uint64 {
	return p.nextMono.Add(1)
}

func withTestBuildinfoVarLibDir(t *testing.T, dir string) {
	t.Helper()
	old := buildinfo.VarLibDir
	buildinfo.VarLibDir = dir
	t.Cleanup(func() {
		buildinfo.VarLibDir = old
	})
}

func TestNetdataEngineStateRootUsesNetdataLibDir(t *testing.T) {
	if pluginconfig.VarLibDir() != "" {
		t.Skip("pluginconfig VarLibDir is already initialized")
	}

	t.Setenv(netdataLibDirEnv, "")
	libDir := filepath.Join(t.TempDir(), "opt", "netdata", "var", "lib", "netdata")
	withTestBuildinfoVarLibDir(t, libDir)

	want := filepath.Join(libDir, "snmp-trap")
	if got := netdataEngineStateRoot(); got != want {
		t.Fatalf("netdataEngineStateRoot() = %q, want %q", got, want)
	}
}

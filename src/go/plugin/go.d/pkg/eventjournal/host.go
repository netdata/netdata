// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/netdata/systemd-journal-sdk/go/journalhost"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
)

const (
	varLibDirEnv     = "NETDATA_LIB_DIR"
	hostStateDirName = "systemd-journal-sdk"
)

// Host is the journal host identity: the machine and boot IDs written into journal headers and the monotonic clock
// of the boot.
type Host interface {
	MachineID() sdkjournal.UUID
	BootID() sdkjournal.UUID
	MonotonicUsec() uint64
}

// HostConfig locates the identity files and the fallback identity state.
type HostConfig struct {
	StateDir             string
	HostFilesystemPrefix string
}

// DefaultHostConfig keeps fallback identity state under <var lib dir>/systemd-journal-sdk and reads identity files
// under the Netdata host prefix, if one is set. Every consumer in the process shares this state directory, so all
// their journals carry the same machine ID.
func DefaultHostConfig() HostConfig {
	return HostConfig{
		StateDir:             filepath.Join(varLibDir(), hostStateDirName),
		HostFilesystemPrefix: hostFilesystemPrefix(),
	}
}

func varLibDir() string {
	if dir := strings.TrimSpace(pluginconfig.VarLibDir()); dir != "" {
		return filepath.Clean(dir)
	}
	if dir := strings.TrimSpace(os.Getenv(varLibDirEnv)); dir != "" {
		return filepath.Clean(dir)
	}
	if dir := strings.TrimSpace(buildinfo.VarLibDir); dir != "" {
		return filepath.Clean(dir)
	}
	return filepath.Clean(buildinfo.DefaultVarLibDir)
}

func hostFilesystemPrefix() string {
	if dir := strings.TrimSpace(pluginconfig.HostPrefix()); dir != "" {
		return filepath.Clean(dir)
	}
	return ""
}

type hostLoader func(HostConfig) (Host, error)

// HostIdentity loads the journal host identity lazily.
type HostIdentity struct {
	config func() HostConfig
	load   hostLoader

	cached struct {
		once sync.Once
		host Host
		err  error
	}
}

// NewHostIdentity returns a lazy identity loader. config is read on every load.
func NewHostIdentity(config func() HostConfig) *HostIdentity {
	return newHostIdentity(config, loadHost)
}

func newHostIdentity(config func() HostConfig, load hostLoader) *HostIdentity {
	if config == nil {
		panic("eventjournal: nil host config source")
	}
	if load == nil {
		panic("eventjournal: nil host loader")
	}
	return &HostIdentity{
		config: config,
		load:   load,
	}
}

// Fresh loads the identity on every call. Use it when opening a journal stream, so a stream started after a reboot
// or an identity change records the current boot.
func (h *HostIdentity) Fresh() (Host, error) {
	if h == nil {
		return nil, errors.New("eventjournal: nil host identity")
	}
	cfg := h.config()
	host, err := h.load(cfg)
	if err != nil {
		return nil, fmt.Errorf("load local journal host identity using state directory %s: %w", cfg.StateDir, err)
	}
	return host, nil
}

// CachedFallback loads the identity once and returns the same result, error included, on every later call. Use it
// to stamp monotonic time when no fresh identity is bound. A cached failure does not affect Fresh.
func (h *HostIdentity) CachedFallback() (Host, error) {
	if h == nil {
		return nil, errors.New("eventjournal: nil host identity")
	}
	h.cached.once.Do(func() {
		h.cached.host, h.cached.err = h.load(h.config())
	})
	return h.cached.host, h.cached.err
}

func loadHost(cfg HostConfig) (Host, error) {
	return journalhost.Load(journalhost.LoadOptions{
		StateDir:             cfg.StateDir,
		HostFilesystemPrefix: cfg.HostFilesystemPrefix,
	})
}

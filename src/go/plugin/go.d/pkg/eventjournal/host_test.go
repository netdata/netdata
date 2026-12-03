// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
)

// testHost is a fixed journal identity.
type testHost struct {
	machineID sdkjournal.UUID
	bootID    sdkjournal.UUID
	nextMono  atomic.Uint64
}

func newTestHost() *testHost {
	machineID, err := sdkjournal.ParseUUID("00112233445566778899aabbccddeeff")
	if err != nil {
		panic(err)
	}
	bootID, err := sdkjournal.ParseUUID("ffeeddccbbaa99887766554433221100")
	if err != nil {
		panic(err)
	}
	h := &testHost{
		machineID: machineID,
		bootID:    bootID,
	}
	h.nextMono.Store(999)
	return h
}

func (h *testHost) MachineID() sdkjournal.UUID { return h.machineID }
func (h *testHost) BootID() sdkjournal.UUID    { return h.bootID }
func (h *testHost) MonotonicUsec() uint64      { return h.nextMono.Add(1) }

type zeroHost struct{}

func (zeroHost) MachineID() sdkjournal.UUID { return sdkjournal.UUID{} }
func (zeroHost) BootID() sdkjournal.UUID    { return sdkjournal.UUID{} }
func (zeroHost) MonotonicUsec() uint64      { return 1 }

func withBuildinfoVarLibDir(t *testing.T, dir string) {
	t.Helper()
	old := buildinfo.VarLibDir
	buildinfo.VarLibDir = dir
	t.Cleanup(func() { buildinfo.VarLibDir = old })
}

func TestDefaultHostConfigStateDir(t *testing.T) {
	if pluginconfig.VarLibDir() != "" {
		t.Skip("pluginconfig VarLibDir is already initialized")
	}

	envLibDir := filepath.Join(t.TempDir(), "varlib")
	buildLibDir := filepath.Join(t.TempDir(), "opt", "netdata", "var", "lib", "netdata")

	tests := map[string]struct {
		env       string
		buildinfo string
		want      string
	}{
		"NETDATA_LIB_DIR wins over the build-time directory": {
			env:       envLibDir,
			buildinfo: "/opt/netdata/var/lib/netdata",
			want:      filepath.Join(envLibDir, hostStateDirName),
		},
		"build-time directory when NETDATA_LIB_DIR is empty": {
			env:       "",
			buildinfo: buildLibDir,
			want:      filepath.Join(buildLibDir, hostStateDirName),
		},
		"default when both are empty": {
			env:       "",
			buildinfo: " ",
			want:      filepath.Join(buildinfo.DefaultVarLibDir, hostStateDirName),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv(varLibDirEnv, tc.env)
			withBuildinfoVarLibDir(t, tc.buildinfo)

			assert.Equal(t, tc.want, DefaultHostConfig().StateDir)
		})
	}
}

func TestDefaultHostConfigHostFilesystemPrefix(t *testing.T) {
	prefix := filepath.Join(t.TempDir(), "host")

	tests := map[string]struct {
		env  string
		want string
	}{
		"cleaned prefix": {
			env:  filepath.Join(prefix, "..", "host"),
			want: prefix,
		},
		"blank prefix": {
			env:  "  ",
			want: "",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NETDATA_HOST_PREFIX", tc.env)

			assert.Equal(t, tc.want, DefaultHostConfig().HostFilesystemPrefix)
		})
	}
}

func TestHostIdentityIsLazy(t *testing.T) {
	var configCalls, loadCalls atomic.Int64
	_ = newHostIdentity(
		func() HostConfig {
			configCalls.Add(1)
			return HostConfig{}
		},
		func(HostConfig) (Host, error) {
			loadCalls.Add(1)
			return zeroHost{}, nil
		},
	)

	assert.Zero(t, configCalls.Load(), "construction read the config")
	assert.Zero(t, loadCalls.Load(), "construction loaded the identity")
}

func TestHostIdentityFreshLoadsEveryAttempt(t *testing.T) {
	var calls atomic.Int64
	identity := newHostIdentity(
		func() HostConfig {
			return HostConfig{
				StateDir: "/state",
			}
		},
		func(HostConfig) (Host, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("unavailable")
			}
			return zeroHost{}, nil
		},
	)

	_, err := identity.Fresh()
	assert.EqualError(t, err, "load local journal host identity using state directory /state: unavailable")
	_, err = identity.Fresh()
	assert.NoError(t, err)
	assert.Equal(t, int64(2), calls.Load())
}

func TestHostIdentityCachedFallbackCachesSuccessUnderConcurrency(t *testing.T) {
	var calls atomic.Int64
	host := zeroHost{}
	identity := newHostIdentity(
		func() HostConfig { return HostConfig{} },
		func(HostConfig) (Host, error) {
			calls.Add(1)
			return host, nil
		},
	)

	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			got, err := identity.CachedFallback()
			assert.NoError(t, err)
			assert.Equal(t, Host(host), got)
		})
	}
	wg.Wait()
	assert.Equal(t, int64(1), calls.Load())
}

func TestHostIdentityCachedFallbackCachesErrorButDoesNotPoisonFresh(t *testing.T) {
	wantErr := errors.New("cached failure")
	var calls atomic.Int64
	identity := newHostIdentity(
		func() HostConfig { return HostConfig{} },
		func(HostConfig) (Host, error) {
			if calls.Add(1) == 1 {
				return nil, wantErr
			}
			return zeroHost{}, nil
		},
	)

	for range 2 {
		_, err := identity.CachedFallback()
		require.ErrorIs(t, err, wantErr)
	}
	_, err := identity.Fresh()
	assert.NoError(t, err)
	assert.Equal(t, int64(2), calls.Load())
}

func TestHostIdentityFreshFailureDoesNotPoisonCachedFallback(t *testing.T) {
	wantErr := errors.New("fresh failure")
	var calls atomic.Int64
	identity := newHostIdentity(
		func() HostConfig { return HostConfig{} },
		func(HostConfig) (Host, error) {
			if calls.Add(1) == 1 {
				return nil, wantErr
			}
			return zeroHost{}, nil
		},
	)

	_, err := identity.Fresh()
	require.ErrorIs(t, err, wantErr)
	_, err = identity.CachedFallback()
	assert.NoError(t, err)
}

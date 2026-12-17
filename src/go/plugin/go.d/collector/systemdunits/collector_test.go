// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/coreos/go-systemd/v22/dbus"
	godbus "github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(), dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config   Config
		wantFail bool
	}{
		"success on default config": {
			config: New().Config,
		},
		"success when 'include' option set": {
			config: Config{
				Include: []string{"*"},
			},
		},
		"fails when 'include' option not set": {
			wantFail: true,
			config:   Config{Include: []string{}},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.Config = test.config

			if test.wantFail {
				assert.Error(t, collr.Init(t.Context()))
			} else {
				assert.NoError(t, collr.Init(t.Context()))
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		version  int
		pattern  string
		files    bool
		wantFail bool
	}{
		"default selection":            {version: 230, pattern: "*.service"},
		"local filtering":              {version: 229, pattern: "*.service"},
		"nothing matches":              {version: 230, pattern: "*.unknown", wantFail: true},
		"only files match":             {version: 230, pattern: "*.unknown", files: true},
		"files unavailable before 230": {version: 229, pattern: "*.unknown", files: true, wantFail: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c, conn := newTestCollector(t, tt.version)
			c.Include = []string{tt.pattern}
			c.CollectUnitFiles = tt.files
			require.NoError(t, c.Init(t.Context()))
			err := c.Check(t.Context())
			if tt.wantFail {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			assert.Equal(t, tt.files && tt.version >= 230, conn.fileCalls > 0)
		})
	}
}

func TestCollector_Errors(t *testing.T) {
	tests := map[string]struct {
		fail      func(*mockConn)
		operation string
	}{
		"connection":       {func(m *mockConn) { m.errOnConnect = true }, "connection"},
		"manager property": {func(m *mockConn) { m.errOnGetManagerProperty = true }, "Version"},
		"invalid version":  {func(m *mockConn) { m.version = 0 }, "parse systemd version"},
		"unit list":        {func(m *mockConn) { m.errOnListUnits = true }, "ListUnitsByPatterns"},
		"legacy unit list": {
			fail: func(m *mockConn) {
				m.version = 229
				m.errOnListUnits = true
			},
			operation: "ListUnits",
		},
		"transient property": {func(m *mockConn) { m.errOnProperty = true }, "GetUnitProperty"},
		"file list fails without units": {
			fail: func(m *mockConn) {
				m.units = nil
				m.errOnListUnitFiles = true
			},
			operation: "ListUnitFilesByPatterns",
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c, conn := newTestCollector(t, 230)
			c.CollectUnitFiles = true
			c.SkipTransient = true
			tt.fail(conn)
			require.NoError(t, c.Init(t.Context()))
			require.ErrorContains(t, c.Check(t.Context()), tt.operation)
			require.ErrorContains(t, collectCycle(t, c), tt.operation)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			assert.Equal(t, 2, conn.connectCalls)
			if !conn.errOnConnect {
				assert.Equal(t, 2, conn.closeCalls)
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c, conn := newTestCollector(t, 230)
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	for range 10 {
		require.NoError(t, collectCycle(t, c))
	}
	assert.Equal(t, 1, conn.connectCalls)
	assert.Equal(t, 1, conn.versionCalls)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, conn.closeCalls)
}

func TestCollector_TransientCache(t *testing.T) {
	c, conn := newTestCollector(t, 230)
	c.SkipTransient = true
	conn.units = []dbus.UnitStatus{{Name: "job.service", LoadState: "loaded", ActiveState: "active"}}
	conn.transient = map[string]bool{"job.service": true}
	require.NoError(t, c.Init(t.Context()))
	require.Error(t, c.Check(t.Context()))
	require.NoError(t, collectCycle(t, c))
	assert.Equal(t, 1, conn.propertyCalls)
	labels := metrix.Labels{"unit_name": "job", "unit_type": "service"}
	_, found := c.MetricStore().Read().StateSet("unit_state", labels)
	assert.False(t, found)
	units := conn.units
	conn.units = nil
	require.NoError(t, collectCycle(t, c))
	conn.units = units
	conn.transient = nil
	require.NoError(t, collectCycle(t, c))
	assert.Equal(t, 2, conn.propertyCalls)
	point, found := c.MetricStore().Read().StateSet("unit_state", labels)
	require.True(t, found)
	assert.True(t, point.States["active"])
}

func TestCollector_UnitFileCache(t *testing.T) {
	c, conn := newTestCollector(t, 230)
	c.CollectUnitFiles = true
	conn.units = nil
	conn.unitFiles = []dbus.UnitFile{{Path: "/lib/systemd/system/sample.service", Type: "enabled"}}
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	conn.unitFiles = nil
	labels := metrix.Labels{
		"unit_file_name": "sample.service",
		"unit_file_type": "service",
		"measure_field":  "enabled",
	}
	for range 2 {
		require.NoError(t, collectCycle(t, c))
		value, found := c.MetricStore().Read(metrix.ReadFlatten()).Value("unit_file_state_enabled", labels)
		require.True(t, found)
		assert.Equal(t, float64(1), value)
	}
	assert.Equal(t, 1, conn.fileCalls)
}

func newTestCollector(t *testing.T, version int) (*Collector, *mockConn) {
	t.Helper()
	c := New()
	conn := &mockConn{
		version:   version,
		units:     mockSystemdUnits,
		unitFiles: mockSystemdUnitFiles,
	}
	c.client = conn
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, conn
}

func collectCycle(t *testing.T, c *Collector) error {
	t.Helper()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cc := managed.CycleController()
	cc.BeginCycle()
	if err := c.Collect(t.Context()); err != nil {
		cc.AbortCycle()
		return err
	}
	return cc.CommitCycleSuccess()
}

type mockConn struct {
	version   int
	units     []dbus.UnitStatus
	unitFiles []dbus.UnitFile
	transient map[string]bool

	connectCalls  int
	closeCalls    int
	versionCalls  int
	propertyCalls int
	fileCalls     int

	errOnConnect            bool
	errOnGetManagerProperty bool
	errOnListUnits          bool
	errOnProperty           bool
	errOnListUnitFiles      bool
}

func (m *mockConn) connect() (systemdConnection, error) {
	m.connectCalls++
	if m.errOnConnect {
		return nil, errors.New("mock connect error")
	}
	return m, nil
}

func (m *mockConn) Close() { m.closeCalls++ }

func (m *mockConn) GetManagerPropertyContext(_ context.Context, prop string) (string, error) {
	m.versionCalls++
	if m.errOnGetManagerProperty || prop != "Version" {
		return "", errors.New("manager property error")
	}
	return fmt.Sprintf("%d.6-1-manjaro", m.version), nil
}

func (m *mockConn) GetUnitPropertyContext(_ context.Context, unit, prop string) (*dbus.Property, error) {
	m.propertyCalls++
	if m.errOnProperty || prop != "Transient" {
		return nil, errors.New("unit property error")
	}
	return &dbus.Property{Name: prop, Value: godbus.MakeVariant(m.transient[unit])}, nil
}

func (m *mockConn) ListUnitsContext(context.Context) ([]dbus.UnitStatus, error) {
	if m.errOnListUnits || m.version >= 230 {
		return nil, errors.New("unit list error")
	}
	return slices.Clone(m.units), nil
}

func (m *mockConn) ListUnitsByPatternsContext(_ context.Context, states, patterns []string) ([]dbus.UnitStatus, error) {
	if m.errOnListUnits || m.version < 230 {
		return nil, errors.New("unit pattern error")
	}
	units := slices.Clone(m.units)
	return slices.DeleteFunc(units, func(u dbus.UnitStatus) bool {
		return !matches(patterns, u.Name) || (len(states) > 0 && !slices.Contains(states, u.ActiveState))
	}), nil
}

func (m *mockConn) ListUnitFilesByPatternsContext(_ context.Context, _ []string, patterns []string) ([]dbus.UnitFile, error) {
	m.fileCalls++
	if m.errOnListUnitFiles || m.version < 230 {
		return nil, errors.New("unit file pattern error")
	}
	files := slices.Clone(m.unitFiles)
	return slices.DeleteFunc(files, func(f dbus.UnitFile) bool { return !matches(patterns, filepath.Base(f.Path)) }), nil
}

func matches(patterns []string, name string) bool {
	for _, p := range patterns {
		if ok, _ := filepath.Match(p, name); ok {
			return true
		}
	}
	return false
}

var mockSystemdUnits = []dbus.UnitStatus{
	{Name: `proc-sys-fs-binfmt_misc.automount`, LoadState: "loaded", ActiveState: "active"},
	{Name: `dev-nvme0n1.device`, LoadState: "loaded", ActiveState: "active"},
	{Name: `sys-devices-virtual-net-loopback1.device`, LoadState: "loaded", ActiveState: "active"},
	{Name: `sys-module-fuse.device`, LoadState: "loaded", ActiveState: "active"},
	{Name: `dev-disk-by\x2duuid-DE44\x2dCEE0.device`, LoadState: "loaded", ActiveState: "active"},

	{Name: `var-lib-nfs-rpc_pipefs.mount`, LoadState: "loaded", ActiveState: "inactive"},
	{Name: `var.mount`, LoadState: "not-found", ActiveState: "inactive"},
	{Name: `run-user-1000.mount`, LoadState: "loaded", ActiveState: "active"},
	{Name: `tmp.mount`, LoadState: "loaded", ActiveState: "active"},
	{Name: `run-user-1000-gvfs.mount`, LoadState: "loaded", ActiveState: "active"},

	{Name: `org.cups.cupsd.path`, LoadState: "loaded", ActiveState: "active"},
	{Name: `systemd-ask-password-wall.path`, LoadState: "loaded", ActiveState: "active"},
	{Name: `systemd-ask-password-console.path`, LoadState: "loaded", ActiveState: "active"},

	{Name: `init.scope`, LoadState: "loaded", ActiveState: "active"},
	{Name: `session-3.scope`, LoadState: "loaded", ActiveState: "active"},
	{Name: `session-6.scope`, LoadState: "loaded", ActiveState: "active"},
	{Name: `session-1.scope`, LoadState: "loaded", ActiveState: "active"},
	{Name: `session-2.scope`, LoadState: "loaded", ActiveState: "active"},

	{Name: `systemd-fsck-root.service`, LoadState: "loaded", ActiveState: "inactive"},
	{Name: `httpd.service`, LoadState: "not-found", ActiveState: "inactive"},
	{Name: `user-runtime-dir@1000.service`, LoadState: "loaded", ActiveState: "active"},
	{Name: `systemd-ask-password-wall.service`, LoadState: "loaded", ActiveState: "inactive"},
	{Name: `user@1000.service`, LoadState: "loaded", ActiveState: "active"},

	{Name: `user.slice`, LoadState: "loaded", ActiveState: "active"},
	{Name: `system-getty.slice`, LoadState: "loaded", ActiveState: "active"},
	{Name: `system-netctl.slice`, LoadState: "loaded", ActiveState: "active"},
	{Name: `system.slice`, LoadState: "loaded", ActiveState: "active"},
	{Name: `system-systemd\x2dfsck.slice`, LoadState: "loaded", ActiveState: "active"},

	{Name: `lvm2-lvmpolld.socket`, LoadState: "loaded", ActiveState: "active"},
	{Name: `docker.socket`, LoadState: "loaded", ActiveState: "active"},
	{Name: `systemd-udevd-kernel.socket`, LoadState: "loaded", ActiveState: "active"},
	{Name: `dbus.socket`, LoadState: "loaded", ActiveState: "active"},
	{Name: `lvm2-lvmetad.socket`, LoadState: "loaded", ActiveState: "active"},

	{Name: `getty-pre.target`, LoadState: "loaded", ActiveState: "inactive"},
	{Name: `rpc_pipefs.target`, LoadState: "loaded", ActiveState: "inactive"},
	{Name: `remote-fs-pre.target`, LoadState: "loaded", ActiveState: "inactive"},
	{Name: `sysinit.target`, LoadState: "loaded", ActiveState: "active"},
	{Name: `sound.target`, LoadState: "loaded", ActiveState: "active"},

	{Name: `man-db.timer`, LoadState: "loaded", ActiveState: "active"},
	{Name: `pamac-mirrorlist.timer`, LoadState: "loaded", ActiveState: "active"},
	{Name: `pamac-cleancache.timer`, LoadState: "loaded", ActiveState: "active"},
	{Name: `shadow.timer`, LoadState: "loaded", ActiveState: "active"},
	{Name: `logrotate.timer`, LoadState: "loaded", ActiveState: "active"},
}

var mockSystemdUnitFiles = []dbus.UnitFile{
	{Path: "/lib/systemd/system/systemd-tmpfiles-clean.timer", Type: "static"},
	{Path: "/lib/systemd/system/sysstat-summary.timer", Type: "disabled"},
	{Path: "/lib/systemd/system/sysstat-collect.timer", Type: "disabled"},
	{Path: "/lib/systemd/system/pg_dump@.timer", Type: "disabled"},

	{Path: "/lib/systemd/system/veritysetup.target", Type: "static"},
	{Path: "/lib/systemd/system/veritysetup-pre.target", Type: "static"},
	{Path: "/lib/systemd/system/usb-gadget.target", Type: "static"},
	{Path: "/lib/systemd/system/umount.target", Type: "static"},

	{Path: "/lib/systemd/system/syslog.socket", Type: "static"},
	{Path: "/lib/systemd/system/ssh.socket", Type: "disabled"},
	{Path: "/lib/systemd/system/docker.socket", Type: "enabled"},
	{Path: "/lib/systemd/system/dbus.socket", Type: "static"},

	{Path: "/lib/systemd/system/user.slice", Type: "static"},
	{Path: "/lib/systemd/system/system-systemd\x2dcryptsetup.slice", Type: "static"},
	{Path: "/lib/systemd/system/machine.slice", Type: "static"},

	{Path: "/run/systemd/generator.late/sendmail.service", Type: "generated"},
	{Path: "/run/systemd/generator.late/monit.service", Type: "generated"},
	{Path: "/lib/systemd/system/x11-common.service", Type: "masked"},
	{Path: "/lib/systemd/system/uuidd.service", Type: "indirect"},

	{Path: "/run/systemd/transient/session-144.scope", Type: "transient"},
	{Path: "/run/systemd/transient/session-139.scope", Type: "transient"},
	{Path: "/run/systemd/transient/session-132.scope", Type: "transient"},

	{Path: "/lib/systemd/system/systemd-ask-password-wall.path", Type: "static"},
	{Path: "/lib/systemd/system/systemd-ask-password-console.path", Type: "static"},
	{Path: "/lib/systemd/system/postfix-resolvconf.path", Type: "disabled"},
	{Path: "/lib/systemd/system/ntpsec-systemd-netif.path", Type: "enabled"},

	{Path: "/run/systemd/generator/media-cdrom0.mount", Type: "generated"},
	{Path: "/run/systemd/generator/boot.mount", Type: "generated"},
	{Path: "/run/systemd/generator/-.mount", Type: "generated"},
	{Path: "/lib/systemd/system/sys-kernel-tracing.mount", Type: "static"},
}

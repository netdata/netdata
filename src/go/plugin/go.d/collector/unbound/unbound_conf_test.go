// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
)

func TestCollector_UseUnboundConf(t *testing.T) {
	jobConfig := defaultConfig()
	// The settings of testdata/unbound.conf.
	fileConfig := jobConfig
	fileConfig.Address = "10.0.0.1:8954"
	fileConfig.Cumulative = true
	fileConfig.UseTLS = false
	fileConfig.TLSCert = "/etc/unbound/unbound_control_other.pem"
	fileConfig.TLSKey = "/etc/unbound/unbound_control_other.key"

	for name, tc := range map[string]struct {
		confPath string
		want     Config
		wantErr  string
	}{
		"settings":     {confPath: "testdata/unbound.conf", want: fileConfig},
		"no settings":  {confPath: "testdata/unbound_empty.conf", want: jobConfig},
		"missing file": {confPath: "testdata/unbound_non_existent.conf", want: jobConfig},
		"no file":      {confPath: "", want: jobConfig},
		"remote control disabled": {
			confPath: "testdata/unbound_disabled.conf",
			want:     jobConfig,
			wantErr:  "remote control is disabled in 'testdata/unbound_disabled.conf'",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.ConfPath = tc.confPath
			err := c.useUnboundConf()
			if tc.wantErr != "" {
				assert.EqualError(t, err, tc.wantErr)
			} else {
				assert.NoError(t, err)
			}
			tc.want.ConfPath = tc.confPath
			assert.Equal(t, tc.want, c.Config)
		})
	}
}

func TestCollector_UseUnboundConfAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		conf    string
		address string
		want    string
	}{
		"interface":            {conf: "control-interface: 192.0.2.10", want: "192.0.2.10:8953"},
		"all interfaces":       {conf: "control-interface: 0.0.0.0", want: "127.0.0.1:8953"},
		"interface and port":   {conf: "control-interface: 192.0.2.10\ncontrol-port: 8954", want: "192.0.2.10:8954"},
		"port":                 {conf: "control-port: 8954", want: "127.0.0.1:8954"},
		"Unix socket":          {conf: "control-interface: /run/unbound.ctl", want: "/run/unbound.ctl"},
		"Unix socket and port": {conf: "control-interface: /run/unbound.ctl\ncontrol-port: 8954", want: "/run/unbound.ctl"},
		"IPv6 interface":       {conf: "control-interface: 2001:db8::10", want: "[2001:db8::10]:8953"},
		"all IPv6 interfaces":  {conf: "control-interface: ::0", want: "[::1]:8953"},
		"port of the interface": {
			conf: "control-interface: 192.0.2.10@8955\ncontrol-port: 8954",
			want: "192.0.2.10:8955",
		},
		"port of an IPv6 interface": {conf: "control-interface: 2001:db8::10@8955", want: "[2001:db8::10]:8955"},
		"port of all interfaces":    {conf: "control-interface: 0.0.0.0@8955", want: "127.0.0.1:8955"},
		"Unix socket with an at sign": {
			conf: "control-interface: /run/unbound@1.ctl",
			want: "/run/unbound@1.ctl",
		},
		"port with a Unix socket in the job": {
			conf:    "control-port: 8954",
			address: "/run/unbound.ctl",
			want:    "/run/unbound.ctl",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.ConfPath = writeUnboundConf(t, tc.conf)
			if tc.address != "" {
				c.Address = tc.address
			}
			require.NoError(t, c.useUnboundConf())
			assert.Equal(t, tc.want, c.Address)
		})
	}
}

func TestCollector_UseUnboundConfInterfaceName(t *testing.T) {
	interfaces, err := net.Interfaces()
	require.NoError(t, err)
	i := slices.IndexFunc(interfaces, func(iface net.Interface) bool {
		return iface.Flags&(net.FlagLoopback|net.FlagUp) == net.FlagLoopback|net.FlagUp
	})
	if i < 0 {
		t.Skip("no loopback interface")
	}

	c := New()
	c.ConfPath = writeUnboundConf(t, fmt.Sprintf("control-interface: '%s@8955'", interfaces[i].Name))
	require.NoError(t, c.useUnboundConf())
	address, err := netip.ParseAddrPort(c.Address)
	require.NoError(t, err)
	assert.True(t, address.Addr().IsLoopback(), c.Address)
	assert.EqualValues(t, 8955, address.Port())
}

func TestCollector_UseUnboundConfUnknownInterface(t *testing.T) {
	c := New()
	c.Address = "127.0.0.1:8956"
	c.ConfPath = writeUnboundConf(t, "control-interface: no-such-interface\ncontrol-port: 8954\ncontrol-use-cert: no")
	require.NoError(t, c.useUnboundConf())
	assert.Equal(t, "127.0.0.1:8956", c.Address)
	assert.False(t, c.UseTLS)
}

// Only a job with an address on this host reads unbound.conf.
func TestCollector_UseUnboundConfLocalAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		address       string
		interfacesErr error
		want          bool
	}{
		"loopback IPv4":                    {address: "127.0.0.1:8953", want: true},
		"loopback IPv4 other":              {address: "127.0.0.2:8953", want: true},
		"loopback IPv4 with tcp scheme":    {address: "tcp://127.0.0.1:8953", want: true},
		"loopback IPv4 without port":       {address: "127.0.0.1", want: true},
		"loopback IPv6":                    {address: "[::1]:8953", want: true},
		"loopback IPv6 without port":       {address: "::1", want: true},
		"loopback IPv6 bracketed no port":  {address: "[::1]", want: true},
		"unspecified IPv4":                 {address: "0.0.0.0:8953", want: true},
		"unspecified IPv6":                 {address: "[::]:8953", want: true},
		"empty host":                       {address: ":8953", want: true},
		"localhost":                        {address: "localhost:8953", want: true},
		"localhost uppercase":              {address: "LOCALHOST:8953", want: true},
		"localhost without port":           {address: "localhost", want: true},
		"unix socket":                      {address: "/run/unbound.ctl", want: true},
		"unix socket with scheme":          {address: "unix:///run/unbound.ctl", want: true},
		"host interface IPv4":              {address: "192.0.2.10:8953", want: true},
		"host interface IPv4 without port": {address: "192.0.2.10", want: true},
		"host interface IPv6":              {address: "[2001:db8::10]:8953", want: true},
		"host interface IPv6 with zone":    {address: "[fe80::10%eth0]:8953", want: true},
		"remote IPv4":                      {address: "203.0.113.11:8953"},
		"remote IPv6":                      {address: "[2001:db8::1]:8953"},
		"remote hostname":                  {address: "unbound.example.com:8953"},
		"remote hostname without port":     {address: "unbound.example.com"},
		"remote with tcp scheme":           {address: "tcp://198.51.100.7:8953"},
		"same subnet, not an interface IP": {address: "192.0.2.11:8953"},
		"interface list unavailable": {
			address:       "192.0.2.10:8953",
			interfacesErr: errors.New("mock interface addresses error"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Address = tc.address
			c.ConfPath = "testdata/unbound_disabled.conf"
			c.interfaceAddrs = func() ([]net.Addr, error) {
				return []net.Addr{
					&net.IPNet{
						IP:   net.ParseIP("127.0.0.1"),
						Mask: net.CIDRMask(8, 32),
					},
					&net.IPNet{
						IP:   net.ParseIP("192.0.2.10"),
						Mask: net.CIDRMask(24, 32),
					},
					&net.IPNet{
						IP:   net.ParseIP("2001:db8::10"),
						Mask: net.CIDRMask(64, 128),
					},
					&net.IPNet{
						IP:   net.ParseIP("fe80::10"),
						Mask: net.CIDRMask(64, 128),
					},
				}, tc.interfacesErr
			}
			err := c.useUnboundConf()
			if tc.want {
				assert.ErrorContains(t, err, "remote control is disabled")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_UseUnboundConfDiagnostics(t *testing.T) {
	const marker = "private_config_marker"
	for name, conf := range map[string]string{
		"malformed line":       "# header\n" + marker,
		"raw boolean value":    "statistics-cumulative: " + marker,
		"raw remote control":   "control-enable: " + marker,
		"unknown interface":    "control-interface: " + marker,
		"unused configuration": "server:\n  directory: " + marker,
	} {
		t.Run(name, func(t *testing.T) {
			var output bytes.Buffer
			c := New()
			c.Logger = logger.NewWithWriter(&output)
			c.ConfPath = writeUnboundConf(t, conf)
			if err := c.useUnboundConf(); err != nil {
				assert.NotContains(t, err.Error(), marker)
			}
			assert.NotContains(t, output.String(), marker)
		})
	}
}

func writeUnboundConf(t *testing.T, conf string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "unbound.conf")
	require.NoError(t, os.WriteFile(path, []byte(conf+"\n"), 0600))
	return path
}

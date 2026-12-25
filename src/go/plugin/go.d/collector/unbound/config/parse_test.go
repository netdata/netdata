// SPDX-License-Identifier: GPL-3.0-or-later

package config

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	tests := map[string]struct {
		path    string
		wantCfg UnboundConfig
		wantErr bool
	}{
		"valid include": {
			path: "testdata/valid_include.conf",
			wantCfg: UnboundConfig{
				cumulative: "yes",
				enable:     "yes",
				iface:      "10.0.0.3",
				port:       "8955",
				useCert:    "yes",
				keyFile:    "/etc/unbound/unbound_control_2.key",
				certFile:   "/etc/unbound/unbound_control_2.pem",
			},
		},
		"valid include-toplevel": {
			path: "testdata/valid_include_toplevel.conf",
			wantCfg: UnboundConfig{
				cumulative: "yes",
				enable:     "yes",
				iface:      "10.0.0.3",
				port:       "8955",
				useCert:    "yes",
				keyFile:    "/etc/unbound/unbound_control_2.key",
				certFile:   "/etc/unbound/unbound_control_2.pem",
			},
		},
		"valid glob include": {
			path: "testdata/valid_glob.conf",
			wantCfg: UnboundConfig{
				cumulative: "yes",
				enable:     "yes",
				iface:      "10.0.0.3",
				port:       "8955",
				useCert:    "yes",
				keyFile:    "/etc/unbound/unbound_control_2.key",
				certFile:   "/etc/unbound/unbound_control_2.pem",
			},
		},
		"non existent glob include": {
			path: "testdata/non_existent_glob_include.conf",
			wantCfg: UnboundConfig{
				cumulative: "yes",
				enable:     "yes",
				iface:      "10.0.0.1",
				port:       "8953",
				useCert:    "yes",
				keyFile:    "/etc/unbound/unbound_control.key",
				certFile:   "/etc/unbound/unbound_control.pem",
			},
		},
		"infinite recursion include": {
			path:    "testdata/infinite_rec.conf",
			wantErr: true,
		},
		"non existent include": {
			path:    "testdata/non_existent_include.conf",
			wantErr: true,
		},
		"non existent path": {
			path:    "testdata/non_existent_path.conf",
			wantErr: true,
		},
	}

	for name, test := range tests {
		name = fmt.Sprintf("%s (%s)", name, test.path)
		t.Run(name, func(t *testing.T) {
			cfg, err := Parse(test.path)

			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, test.wantCfg, *cfg)
			}
		})
	}
}

// The expectations follow util/configlexer.lex of Unbound.
func TestParse_Values(t *testing.T) {
	for name, tc := range map[string]struct {
		conf string
		want UnboundConfig
	}{
		"IPv6 address": {
			conf: "control-interface: ::1",
			want: UnboundConfig{iface: "::1"},
		},
		"quoted IPv6 address with a comment": {
			conf: `control-interface: "2001:db8::1" # comment`,
			want: UnboundConfig{iface: "2001:db8::1"},
		},
		"address and port": {
			conf: "control-interface: 192.0.2.10@8954",
			want: UnboundConfig{iface: "192.0.2.10@8954"},
		},
		"no space after the colon": {
			conf: "control-interface:::1",
			want: UnboundConfig{iface: "::1"},
		},
		"comment after spaces": {
			conf: "control-enable: yes  # comment",
			want: UnboundConfig{enable: "yes"},
		},
		"comment after a tab": {
			conf: "control-enable:\tyes\t#comment: with a colon",
			want: UnboundConfig{enable: "yes"},
		},
		"comment right after a quoted value": {
			conf: `control-enable: "yes"#comment`,
			want: UnboundConfig{enable: "yes"},
		},
		"comment instead of a value": {
			conf: "control-port: # comment",
			want: UnboundConfig{},
		},
		"number sign in a value": {
			conf: "control-key-file: /etc/unbound/key#1.pem",
			want: UnboundConfig{keyFile: "/etc/unbound/key#1.pem"},
		},
		"number sign and space in a quoted value": {
			conf: `control-key-file: "/etc/unbound/key #1.pem"`,
			want: UnboundConfig{keyFile: "/etc/unbound/key #1.pem"},
		},
		"single quotes": {
			conf: "control-cert-file: '/etc/unbound/my cert.pem' # comment",
			want: UnboundConfig{certFile: "/etc/unbound/my cert.pem"},
		},
		"other options": {
			conf: `local-data: "a.example.com. TXT 'control-enable: no'"`,
			want: UnboundConfig{},
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "unbound.conf")
			require.NoError(t, os.WriteFile(path, []byte(tc.conf+"\n"), 0600))
			got, err := Parse(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, *got)
		})
	}
}

func TestParse_ControlInterfaces(t *testing.T) {
	for name, tc := range map[string]struct {
		ifaces []string
		want   string
	}{
		"both loopback addresses":     {ifaces: []string{"127.0.0.1", "::1"}, want: "127.0.0.1"},
		"IPv6 loopback address first": {ifaces: []string{"::1", "127.0.0.1"}, want: "::1"},
		"socket before an address":    {ifaces: []string{"/run/unbound.ctl", "192.0.2.10"}, want: "192.0.2.10"},
		"socket after an address":     {ifaces: []string{"192.0.2.10", "/run/unbound.ctl"}, want: "192.0.2.10"},
		"sockets":                     {ifaces: []string{"/run/unbound1.ctl", "/run/unbound2.ctl"}, want: "/run/unbound1.ctl"},
	} {
		t.Run(name, func(t *testing.T) {
			var conf string
			for _, iface := range tc.ifaces {
				conf += "control-interface: " + iface + "\n"
			}
			path := filepath.Join(t.TempDir(), "unbound.conf")
			require.NoError(t, os.WriteFile(path, []byte(conf), 0600))
			got, err := Parse(path)
			require.NoError(t, err)
			assert.Equal(t, UnboundConfig{iface: tc.want}, *got)
		})
	}
}

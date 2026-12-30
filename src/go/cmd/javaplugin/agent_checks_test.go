// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"

	"github.com/stretchr/testify/require"
)

func TestStartedByCompatibleAgent(t *testing.T) {
	original := buildinfo.UserConfigDir
	t.Cleanup(func() { buildinfo.UserConfigDir = original })
	buildinfo.UserConfigDir = "/etc/netdata"

	for name, tc := range map[string]struct {
		args       []string
		restore    string
		hostPrefix string
		configDir  string
		want       bool
	}{
		"compatible Agent":              {args: []string{"java.plugin", "1"}, restore: "1", configDir: "/etc/netdata", want: true},
		"longer interval":               {args: []string{"java.plugin", "10"}, restore: "1", configDir: "/etc/netdata", want: true},
		"trailing slash in config path": {args: []string{"java.plugin", "1"}, restore: "1", configDir: "/etc/netdata/", want: true},
		"no interval":                   {args: []string{"java.plugin"}, restore: "1", configDir: "/etc/netdata"},
		"zero interval":                 {args: []string{"java.plugin", "0"}, restore: "1", configDir: "/etc/netdata"},
		"unknown option":                {args: []string{"java.plugin", "-d"}, restore: "1", configDir: "/etc/netdata"},
		"extra argument":                {args: []string{"java.plugin", "1", "-d"}, restore: "1", configDir: "/etc/netdata"},
		"no restore support":            {args: []string{"java.plugin", "1"}, configDir: "/etc/netdata"},
		"unknown restore version":       {args: []string{"java.plugin", "1"}, restore: "2", configDir: "/etc/netdata"},
		"mounted host":                  {args: []string{"java.plugin", "1"}, restore: "1", hostPrefix: "/host", configDir: "/etc/netdata"},
		"no config path":                {args: []string{"java.plugin", "1"}, restore: "1"},
		"other config path":             {args: []string{"java.plugin", "1"}, restore: "1", configDir: "/opt/other/etc/netdata"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("NETDATA_DYNCFG_RESTORE", tc.restore)
			t.Setenv("NETDATA_HOST_PREFIX", tc.hostPrefix)
			t.Setenv("NETDATA_USER_CONFIG_DIR", tc.configDir)

			require.Equal(t, tc.want, startedByCompatibleAgent(tc.args))
		})
	}
}

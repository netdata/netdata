// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
)

func TestParseDHCPRange(t *testing.T) {
	for name, tc := range map[string]struct {
		value string
		want  string
	}{
		"ipv4":                    {value: "192.168.0.50,192.168.0.150,12h", want: "192.168.0.50-192.168.0.150"},
		"ipv4 with netmask":       {value: "192.168.0.50,192.168.0.150,255.255.255.0,12h", want: "192.168.0.50-192.168.0.150"},
		"ipv4 with tag":           {value: "set:red,1.1.1.50,1.1.2.150, 255.255.252.0", want: "1.1.1.50-1.1.2.150"},
		"ipv4 with interface":     {value: "enp3s0, 172.16.1.2, 172.16.1.254, 1h", want: "172.16.1.2-172.16.1.254"},
		"ipv4 with vlan":          {value: "enp2s0.100, 192.168.100.2, 192.168.100.254, 1h", want: "192.168.100.2-192.168.100.254"},
		"ipv4 static":             {value: "192.168.0.0,static"},
		"ipv4 reversed":           {value: "192.168.0.150,192.168.0.50"},
		"ipv6":                    {value: "1234::2,1234::500", want: "1234::2-1234::500"},
		"ipv6 slaac":              {value: "1234::2,1234::500, slaac", want: "1234::2-1234::500"},
		"ipv6 with prefix length": {value: "1234::2,1234::500, 64, 12h", want: "1234::2-1234::500"},
		"ipv6 constructor":        {value: "::100,::1ff,constructor:eth0,64,12h", want: "::100-::1ff"},
		"ipv6 ra-only":            {value: "1234::,ra-only"},
		"ipv6 ra-names":           {value: "1234::,ra-names"},
		"ipv6 ra-stateless":       {value: "1234::,ra-stateless"},
		"mixed families":          {value: "192.168.0.50,1234::500"},
		"single address":          {value: "192.168.0.0"},
	} {
		t.Run(name, func(t *testing.T) {
			r := parseDHCPRange(tc.value)
			if tc.want == "" {
				assert.Nil(t, r)
				return
			}
			require.NotNil(t, r)
			assert.Equal(t, tc.want, r.String())
		})
	}
}

func TestParseDHCPHostAddress(t *testing.T) {
	for name, tc := range map[string]struct {
		value string
		want  string
	}{
		"mac":                 {value: "11:22:33:44:55:66,192.168.0.60", want: "192.168.0.60"},
		"mac and name":        {value: "11:22:33:44:55:66,fred,192.168.0.60,45m", want: "192.168.0.60"},
		"two macs":            {value: "11:22:33:44:55:66,12:34:56:78:90:12,192.168.0.60", want: "192.168.0.60"},
		"name":                {value: "bert,192.168.0.70,infinite", want: "192.168.0.70"},
		"client id":           {value: "id:01:02:02:04,192.168.0.60", want: "192.168.0.60"},
		"client id name":      {value: "id:marjorie,192.168.0.60", want: "192.168.0.60"},
		"ipv6":                {value: "id:00:01:00:01:16:d2:83:fc:92:d4:19:e2:d8:b2, fred, [1234::5]", want: "1234::5"},
		"no address":          {value: "11:22:33:44:55:66,ignore"},
		"name and lease time": {value: "fred,12h"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, parseDHCPHostAddress(tc.value))
		})
	}
}

func TestConfigDir_files(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	for _, name := range []string{"a.conf", "b.any", "c.bak", "~lead.conf", "trail.conf~", ".hidden.conf", "#edit.conf#"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), nil, 0600))
	}
	require.NoError(t, os.Mkdir(filepath.Join(dir, "sub.conf"), 0700))
	target := filepath.Join(outside, "target.conf")
	require.NoError(t, os.WriteFile(target, nil, 0600))
	require.NoError(t, os.Symlink(target, filepath.Join(dir, "link.conf")))
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "linkdir.conf")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "missing.conf"), filepath.Join(dir, "dangling.conf")))

	// Dnsmasq reads regular files and links to them, and skips names that start with '.', end with '~' or start and
	// end with '#', whatever the extensions.
	for name, tc := range map[string]struct {
		value string
		want  []string
	}{
		"all files":           {value: dir, want: []string{"a.conf", "b.any", "c.bak", "link.conf", "~lead.conf"}},
		"excluded suffix":     {value: dir + ",.bak", want: []string{"a.conf", "b.any", "link.conf", "~lead.conf"}},
		"trailing comma":      {value: dir + ",.bak,", want: []string{"a.conf", "b.any", "link.conf", "~lead.conf"}},
		"included suffix":     {value: dir + ",*.conf", want: []string{"a.conf", "link.conf", "~lead.conf"}},
		"include and exclude": {value: dir + ",*.conf,lead.conf", want: []string{"a.conf", "link.conf"}},
	} {
		t.Run(name, func(t *testing.T) {
			files, err := parseConfDir(tc.value).files()
			require.NoError(t, err)
			var want []string
			for _, name := range tc.want {
				want = append(want, filepath.Join(dir, name))
			}
			assert.Equal(t, want, files)
		})
	}
}

func TestReadConfigFile(t *testing.T) {
	// Dnsmasq has no line length limit; the last line may lack a newline.
	path := filepath.Join(t.TempDir(), "dnsmasq.conf")
	content := "#" + strings.Repeat("x", 70000) + "\n" +
		"dhcp-range = 192.0.2.10, 192.0.2.20, 12h\n" +
		"dhcp-option=option:ntp-server=192.0.2.1\n" +
		"dhcp-host=" + strings.Repeat("x", 70000) + ",192.0.2.30"
	require.NoError(t, os.WriteFile(path, []byte(content), 0600))

	cf, err := readConfigFile(path)
	require.NoError(t, err)
	assert.Equal(t, []configOption{
		{
			key:   "dhcp-range",
			value: "192.0.2.10,192.0.2.20,12h",
		},
		{
			key:   "dhcp-host",
			value: strings.Repeat("x", 70000) + ",192.0.2.30",
		},
	}, cf.options)
}

func TestCollector_readDHCPConfig(t *testing.T) {
	// The fixture files include each other through conf-file and conf-dir, and are read depth first. Each included
	// directory also holds a file that Dnsmasq skips: a backup name, an excluded or a not included suffix.
	allRanges := []string{
		"192.168.0.1-192.168.0.100",
		"192.168.200.1-192.168.200.100",
		"192.168.2.1-192.168.2.100",
		"192.168.3.1-192.168.3.100",
		"192.168.4.1-192.168.4.100",
		"192.168.1.1-192.168.1.100",
		"1230::1-1230::64",
		"1234::1-1234::64",
		"1233::1-1233::64",
		"1232::1-1232::64",
		"1231::1-1231::64",
	}
	allHosts := []string{
		"192.168.0.99",
		"1230::63",
		"192.168.200.99",
		"192.168.2.99",
		"192.168.3.99",
		"192.168.4.99",
		"1234::63",
		"1233::63",
		"1232::63",
		"192.168.1.99",
		"1231::63",
	}
	without := func(values []string, skip ...string) []string {
		return slices.DeleteFunc(slices.Clone(values), func(v string) bool { return slices.Contains(skip, v) })
	}

	for name, tc := range map[string]struct {
		confPath   string
		confDir    string
		wantRanges []string
		wantHosts  []string
	}{
		"conf_path and conf_dir": {
			confPath:   testConfPath,
			confDir:    testConfDir,
			wantRanges: allRanges,
			wantHosts:  allHosts,
		},
		"conf_path only": {
			confPath:   testConfPath,
			wantRanges: without(allRanges, "192.168.1.1-192.168.1.100", "1231::1-1231::64"),
			wantHosts:  without(allHosts, "192.168.1.99", "1231::63"),
		},
		"no dhcp configuration": {
			confPath: "testdata/dnsmasq3.conf",
		},
		"missing files": {
			confPath: "testdata/missing.conf",
			confDir:  "testdata/missing.d",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.ConfPath = tc.confPath
			c.ConfDir = tc.confDir
			ranges, hosts := c.readDHCPConfig()
			var gotRanges, gotHosts []string
			for _, r := range ranges {
				gotRanges = append(gotRanges, r.String())
			}
			for _, addr := range hosts {
				gotHosts = append(gotHosts, addr.String())
			}
			assert.Equal(t, tc.wantRanges, gotRanges)
			assert.Equal(t, tc.wantHosts, gotHosts)
		})
	}
}

func TestCollector_readDHCPConfigDiagnostics(t *testing.T) {
	const marker = "private_directive_marker"
	filename := filepath.Join(t.TempDir(), "dnsmasq.conf")
	content := "dhcp-range=set:" + marker + ",192.0.2.10,192.0.2.20,12h\ndhcp-host=" + marker + ",192.0.2.30\n"
	require.NoError(t, os.WriteFile(filename, []byte(content), 0600))
	var output bytes.Buffer
	c := New()
	c.Logger = logger.NewWithWriter(&output)
	c.ConfPath = filename
	c.ConfDir = ""
	logger.Level.Set(slog.LevelDebug)
	t.Cleanup(func() { logger.Level.Set(slog.LevelInfo) })

	// Debug messages name the parsed addresses, never the raw directives.
	ranges, hosts := c.readDHCPConfig()
	require.Len(t, ranges, 1)
	require.Len(t, hosts, 1)
	assert.Equal(t, "192.0.2.30", hosts[0].String())
	assert.Contains(t, output.String(), "192.0.2.10-192.0.2.20")
	assert.Contains(t, output.String(), "192.0.2.30")
	assert.NotContains(t, output.String(), marker)
}

func BenchmarkCollector_readDHCPConfig(b *testing.B) {
	c := New()
	c.ConfPath = testConfPath
	c.ConfDir = testConfDir
	c.Logger.Mute()
	b.ReportAllocs()
	for b.Loop() {
		c.readDHCPConfig()
	}
}

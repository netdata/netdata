// SPDX-License-Identifier: GPL-3.0-or-later

package snmpsd

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/gosnmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/agent/discovery/sd/model"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/snmputils"
)

func TestStatusFilePerPipeline(t *testing.T) {
	dir := t.TempDir()
	addresses := map[string]string{
		"pipeline-a": "192.0.2.1",
		"pipeline-b": "192.0.2.2",
	}
	order := []string{"pipeline-a", "pipeline-b"}

	// Both pipelines run at once: each loads its status at start, then each
	// probes its network and saves its status.
	running := make(map[string]*testPipeline)
	for _, name := range order {
		running[name] = newTestPipeline(t, dir, name, addresses[name])
		running[name].load()
	}
	for _, name := range order {
		assert.Equal(t, []string{addresses[name]}, running[name].discover(), name)
		assert.Equal(t, 1, running[name].probes(), "%s: the first start probes", name)
	}

	// The next start of each pipeline finds its own status and uses the cache.
	for _, name := range order {
		p := newTestPipeline(t, dir, name, addresses[name])
		p.load()
		assert.Equal(t, []string{addresses[name]}, p.discover(), name)
		assert.Zero(t, p.probes(), "%s: the next start uses its cache", name)
	}
}

func TestStatusFileName(t *testing.T) {
	dir := filepath.Join("var", "lib", "netdata")
	tests := map[string]struct {
		dir  string
		name string
	}{
		"plain name":          {dir: dir, name: "snmp"},
		"empty name":          {dir: dir, name: ""},
		"path separators":     {dir: dir, name: "../../etc/" + string(filepath.Separator) + "x"},
		"long name":           {dir: dir, name: strings.Repeat("n", 4096)},
		"no state directory":  {dir: "", name: "snmp"},
		"spaces and controls": {dir: dir, name: "a b\t\n"},
	}
	want := filepath.Base(statusFileName(dir, "snmp"))
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := statusFileName(tc.dir, tc.name)
			if tc.dir == "" {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, tc.dir, filepath.Dir(got))
			assert.Len(t, filepath.Base(got), len(want))
			assert.True(t, strings.HasPrefix(filepath.Base(got), "god-sd-snmp-status-"), got)
			assert.Equal(t, ".json", filepath.Ext(got))
		})
	}
	assert.NotEqual(t, statusFileName(dir, "a"), statusFileName(dir, "b"))
	assert.Equal(t, statusFileName(dir, "a"), statusFileName(dir, "a"))
}

// testPipeline is the SNMP discoverer of one pipeline, driven step by step
// as its start does: load the status, then discover once and save.
type testPipeline struct {
	d       *Discoverer
	probed  *atomic.Int32
	results chan []model.TargetGroup
}

func newTestPipeline(t *testing.T, dir, name, address string) *testPipeline {
	t.Helper()
	d, err := NewDiscoverer(Config{
		PipelineName:   name,
		RescanInterval: confopt.LongDuration(time.Hour),
		Credentials:    []CredentialConfig{{Name: "cred", Version: "2c", Community: "public"}},
		Networks:       []NetworkConfig{{Subnet: address, Credential: "cred"}},
	})
	require.NoError(t, err)
	d.statusDir = dir

	probed := &atomic.Int32{}
	d.newSnmpClient = func(cfg gosnmp.Config) (snmputils.Session, func(), error) {
		probed.Add(1)
		h, cleanup := prepareMockSnmpHandler(t, cfg)
		h.setExpectInit()
		h.setExpectSysInfo()
		return h, cleanup, nil
	}
	return &testPipeline{d: d, probed: probed, results: make(chan []model.TargetGroup, 1)}
}

func (p *testPipeline) load() { p.d.loadFileStatus() }

func (p *testPipeline) probes() int { return int(p.probed.Load()) }

// discover runs one discovery, which saves the status, and returns the
// discovered addresses.
func (p *testPipeline) discover() []string {
	p.d.discoverNetworks(context.Background(), p.results)
	var addresses []string
	for _, tgg := range <-p.results {
		for _, tg := range tgg.Targets() {
			addresses = append(addresses, tg.(*target).IPAddress)
		}
	}
	return addresses
}

// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/pdata/pprofile"
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/process"
	"go.opentelemetry.io/ebpf-profiler/reporter/samples"
)

func TestCgroupPath(t *testing.T) {
	tests := map[string]struct {
		file string
		want string
	}{
		"cgroup v2":          {"0::/system.slice/example.service\n", "/system.slice/example.service"},
		"cgroup v2 root":     {"0::/\n", "/"},
		"cgroup v1":          {"12:cpu,cpuacct:/a\n1:name=systemd:/system.slice/example.service\n", "/system.slice/example.service"},
		"hybrid prefers v2":  {"1:name=systemd:/v1\n0::/v2\n", "/v2"},
		"v1 without systemd": {"12:cpu,cpuacct:/a\n", ""},
		"empty":              {"", ""},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, cgroupPath(strings.NewReader(tc.file)))
		})
	}
}

func TestSystemdUnit(t *testing.T) {
	tests := map[string]struct {
		cgroup string
		want   string
	}{
		"system service":            {"/system.slice/example.service", "example.service"},
		"service with sub-cgroup":   {"/system.slice/example.service/workers", "example.service"},
		"template instance":         {"/system.slice/system-example.slice/example@7.service", "example@.service"},
		"user service":              {"/user.slice/user-1000.slice/user@1000.service/app.slice/tool.service", "tool.service"},
		"user scope":                {"/user.slice/user-1000.slice/user@1000.service/app.slice/app-tool-42.scope", "user@.service"},
		"login session":             {"/user.slice/user-1000.slice/session-3.scope", ""},
		"transient service":         {"/system.slice/run-u42.service", ""},
		"container scope":           {"/system.slice/docker-0123456789abcdef.scope", ""},
		"root":                      {"/", ""},
		"empty":                     {"", ""},
		"service name with escapes": {`/system.slice/dev-disk\x2dexample.service`, `dev-disk\x2dexample.service`},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, systemdUnit(tc.cgroup))
		})
	}
}

func TestWorkloadLabels(t *testing.T) {
	const containerID = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	type call struct {
		cgroup, containerID string
		want                workload
	}
	tests := map[string]struct {
		daemonUp        bool
		calls           []call
		wantDaemonCalls int
	}{
		"service outside containers": {
			daemonUp: true,
			calls: []call{
				{"/system.slice/example.service", "", workload{unit: "example.service"}},
				{"/system.slice/example.service", "", workload{unit: "example.service"}},
			},
		},
		"container: the name is asked once per cgroup": {
			daemonUp: true,
			calls: []call{
				{"/system.slice/docker-" + containerID + ".scope", containerID, workload{container: "name-of-" + containerID[:4]}},
				{"/system.slice/docker-" + containerID + ".scope", containerID, workload{container: "name-of-" + containerID[:4]}},
			},
			wantDaemonCalls: 1,
		},
		"container inside a service has no unit": {
			daemonUp: true,
			calls: []call{
				{"/system.slice/runtime.service/" + containerID, containerID, workload{container: "name-of-" + containerID[:4]}},
			},
			wantDaemonCalls: 1,
		},
		"container without a reachable daemon: asked again": {
			calls: []call{
				{"/system.slice/docker-" + containerID + ".scope", containerID, workload{}},
				{"/system.slice/docker-" + containerID + ".scope", containerID, workload{}},
			},
			wantDaemonCalls: 2,
		},
		"no service and no container": {
			daemonUp: true,
			calls:    []call{{"/user.slice/user-1000.slice/session-3.scope", "", workload{}}},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			labels := newWorkloadLabels()
			daemonCalls := 0
			labels.containerName = func(id string) (string, bool) {
				daemonCalls++
				if !tc.daemonUp {
					return "", false
				}
				return "name-of-" + id[:4], true
			}
			for i, c := range tc.calls {
				assert.Equal(t, c.want, labels.labels(c.cgroup, c.containerID), "call %d", i)
			}
			assert.Equal(t, tc.wantDaemonCalls, daemonCalls)
		})
	}
}

func TestWorkloadLabelsAreBounded(t *testing.T) {
	labels := newWorkloadLabels()
	for i := 0; i < maxWorkloadNames+10; i++ {
		labels.labels(fmt.Sprintf("/system.slice/unit%d.service", i), "")
	}

	assert.Len(t, labels.names, maxWorkloadNames)
	assert.LessOrEqual(t, len(labels.byCgroup), maxCgroupCache)
	assert.Equal(t, workload{}, labels.labels("/system.slice/one-more.service", ""))
	// A name given out before the bound stays.
	assert.Equal(t, workload{unit: "unit0.service"}, labels.labels("/system.slice/unit0.service/sub", ""))
}

// TestWorkloadLabelsReachSamples follows the labels through the two engine
// hooks: process metadata in, sample attributes out.
func TestWorkloadLabelsReachSamples(t *testing.T) {
	tests := map[string]struct {
		extra map[libpf.String]string
		want  map[string]string
	}{
		"service": {
			map[libpf.String]string{metaSystemdUnit: "example.service"},
			map[string]string{attrSystemdUnit: "example.service"},
		},
		"container": {
			map[libpf.String]string{metaContainerName: "example"},
			map[string]string{attrContainerName: "example"},
		},
		"none":                   {nil, map[string]string{}},
		"other enricher's entry": {map[libpf.String]string{libpf.Intern("other"): "x"}, map[string]string{}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			labels := newWorkloadLabels()
			meta := labels.CollectExtraSampleMeta(nil, &samples.TraceEventMeta{ExtraMeta: tc.extra})

			// The engine keys samples by this value: equal labels must be equal keys.
			assert.Equal(t, meta, labels.CollectExtraSampleMeta(nil, &samples.TraceEventMeta{ExtraMeta: tc.extra}))

			dict := pprofile.NewProfiles().Dictionary()
			strs := map[string]int32{} // the engine's string set: string -> index
			manager := samples.NewAttrTableManager(strs, dict.AttributeTable())
			indices := labels.ExtraSampleAttrs(manager, meta)

			keys := make([]string, len(strs))
			for key, index := range strs {
				keys[index] = key
			}
			got := map[string]string{}
			for _, index := range indices {
				attr := dict.AttributeTable().At(int(index))
				got[keys[attr.KeyStrindex()]] = attr.Value().Str()
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestEnrichMetaOfThisProcess(t *testing.T) {
	labels := newWorkloadLabels()
	labels.containerName = func(string) (string, bool) { return "example", true }
	var meta process.Meta

	// Whatever cgroup the test runs in, the call must not fail, and it must
	// only add the two label keys.
	labels.EnrichMeta("/proc/self/", &meta)
	for key := range meta.ExtraMeta {
		assert.Contains(t, []libpf.String{metaSystemdUnit, metaContainerName}, key)
	}

	labels.EnrichMeta(filepath.Join(t.TempDir(), "missing")+"/", &meta)
}

func TestDockerNames(t *testing.T) {
	const known = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const other = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	const broken = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	socket := filepath.Join(t.TempDir(), "daemon.sock")
	listener, err := net.Listen("unix", socket)
	require.NoError(t, err)
	requests := 0
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		switch r.URL.Path {
		case "/containers/" + known + "/json":
			_, _ = w.Write([]byte(`{"Id":"` + known + `","Name":"/example","Config":{"Labels":{}}}`))
		case "/containers/" + broken + "/json":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()

	type result struct {
		name  string
		known bool
	}
	tests := map[string]struct {
		socket       string
		id           string
		want         result
		wantRequests int // over two lookups of the same ID
	}{
		"a container of the daemon":      {socket, known, result{"example", true}, 1},
		"a container of another runtime": {socket, other, result{"", true}, 1},
		"a daemon error":                 {socket, broken, result{"", false}, 2},
		"not a container ID":             {socket, "example", result{"", true}, 0},
		"no daemon":                      {socket + ".missing", known, result{"", false}, 0},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			requests = 0
			names := newDockerNames(tc.socket)

			got, ok := names.lookup(tc.id)
			again, okAgain := names.lookup(tc.id)

			assert.Equal(t, tc.want, result{got, ok})
			assert.Equal(t, tc.want, result{again, okAgain})
			assert.Equal(t, tc.wantRequests, requests)
		})
	}
}

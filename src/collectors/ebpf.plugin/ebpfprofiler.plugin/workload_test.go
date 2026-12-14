// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"os"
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

func TestPathUnit(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tests := map[string]struct {
		cgroup string
		want   string
	}{
		"service":                       {"/system.slice/example.service", "example.service"},
		"container scope":               {"/system.slice/docker-" + id + ".scope", ""},
		"container below a runtime":     {"/system.slice/runtime.service/" + id, ""},
		"pod container":                 {"/kubepods.slice/kubepods-besteffort.slice/kubepods-besteffort-pod0a1b.slice/cri-containerd-" + id + ".scope", ""},
		"service with a short hex name": {"/system.slice/0123456789abcdef.service", "0123456789abcdef.service"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, pathUnit(tc.cgroup))
		})
	}
}

func TestCgroupParent(t *testing.T) {
	tests := map[string]struct {
		path string
		want []string // the ancestors that are asked for, nearest first
	}{
		"top level":            {"/example.slice", nil},
		"nested":               {"/a.slice/b.scope/c.service", []string{"/a.slice/b.scope", "/a.slice"}},
		"relative to the root": {"/../../a.slice/b.scope", []string{"/../../a.slice"}},
		"the namespace root":   {"/../..", nil},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var got []string
			for at := cgroupParent(tc.path); at != ""; at = cgroupParent(at) {
				got = append(got, at)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestWorkloadEach(t *testing.T) {
	tests := map[string]struct {
		labels workload
		want   map[string]string
	}{
		"none":    {workload{}, map[string]string{}},
		"service": {workload{unit: "example.service"}, map[string]string{"systemd.unit": "example.service"}},
		"pod": {
			workload{
				container: "web", namespace: "shop", pod: "web-7d4b9c-x2x4z", k8sContainer: "web",
				ownerAttr: "k8s.replicaset.name", owner: "web-7d4b9c",
			},
			map[string]string{
				"container.name":      "web",
				"k8s.namespace.name":  "shop",
				"k8s.pod.name":        "web-7d4b9c-x2x4z",
				"k8s.container.name":  "web",
				"k8s.replicaset.name": "web-7d4b9c",
			},
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := map[string]string{}
			tc.labels.each(func(key, value string) { got[key] = value })
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestCgroupReachesSamples follows the cgroup of a process through the two
// engine hooks: process metadata in, one sample attribute out.
func TestCgroupReachesSamples(t *testing.T) {
	const cgroup = "/system.slice/example.service"
	tests := map[string]struct {
		extra map[libpf.String]string
		want  map[string]string
	}{
		"a cgroup":               {map[libpf.String]string{metaCgroup: cgroup}, map[string]string{attrCgroup: cgroup}},
		"none":                   {nil, map[string]string{}},
		"other enricher's entry": {map[libpf.String]string{libpf.Intern("other"): "x"}, map[string]string{}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			labels := newWorkloadLabels(newCgroupNames(nil))
			meta := labels.CollectExtraSampleMeta(nil, &samples.TraceEventMeta{ExtraMeta: tc.extra})

			// The engine keys samples by this value: the same cgroup must be an equal key.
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

// TestSampleAttrsPerReport checks the attribute of a cgroup in consecutive
// reports: every report has its own attribute table.
func TestSampleAttrsPerReport(t *testing.T) {
	const first, second = "/system.slice/a.service", "/system.slice/b.service"
	labels := newWorkloadLabels(newCgroupNames(nil))
	report := func() (*samples.AttrTableManager, pprofile.ProfilesDictionary) {
		dict := pprofile.NewProfiles().Dictionary()
		return samples.NewAttrTableManager(map[string]int32{}, dict.AttributeTable()), dict
	}
	value := func(dict pprofile.ProfilesDictionary, indices []int32) string {
		require.Len(t, indices, 1)
		return dict.AttributeTable().At(int(indices[0])).Value().Str()
	}

	manager, dict := report()
	assert.Equal(t, first, value(dict, labels.ExtraSampleAttrs(manager, first)))
	assert.Equal(t, second, value(dict, labels.ExtraSampleAttrs(manager, second)))
	assert.Equal(t, first, value(dict, labels.ExtraSampleAttrs(manager, first)))
	assert.Equal(t, 2, dict.AttributeTable().Len(), "one attribute per cgroup")

	// The next report starts with the other cgroup: its index there differs.
	labels.endReport()
	manager, dict = report()
	assert.Equal(t, second, value(dict, labels.ExtraSampleAttrs(manager, second)))
	assert.Equal(t, first, value(dict, labels.ExtraSampleAttrs(manager, first)))

	// Also when the exporter did not see the report before.
	manager, dict = report()
	assert.Equal(t, first, value(dict, labels.ExtraSampleAttrs(manager, first)))
	assert.Equal(t, second, value(dict, labels.ExtraSampleAttrs(manager, second)))
	assert.Equal(t, 2, dict.AttributeTable().Len())
}

func TestEnrichMeta(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	tests := map[string]struct {
		file string // /proc/<pid>/cgroup; "-" means the file is missing
		want map[libpf.String]string
	}{
		"service":          {"0::/system.slice/example.service\n", map[libpf.String]string{metaCgroup: "/system.slice/example.service"}},
		"container":        {"0::/system.slice/docker-" + id + ".scope\n", map[libpf.String]string{metaCgroup: "/system.slice/docker-" + id + ".scope"}},
		"root cgroup":      {"0::/\n", nil},
		"init":             {"0::/init.scope\n", nil},
		"process has gone": {"-", nil},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.file != "-" {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "cgroup"), []byte(tc.file), 0o600))
			}
			var meta process.Meta
			newWorkloadLabels(newCgroupNames(nil)).EnrichMeta(dir+"/", &meta)
			assert.Equal(t, tc.want, meta.ExtraMeta)
		})
	}
}

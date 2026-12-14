// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"strings"
	"sync"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/process"
	"go.opentelemetry.io/ebpf-profiler/reporter/samples"
)

// Workload labels say which service, container or pod a process belongs to.
// The engine already reports container.id; these add the names a person
// recognizes. They are resource attributes of the exported profiles.
const (
	// attrSystemdUnit is the systemd service of a process outside containers.
	// Instances of a template share the template's name (name@.service).
	attrSystemdUnit = "systemd.unit"
	// attrContainerName is the name of the container: the runtime's name
	// (Docker, podman, LXC, systemd-nspawn, a virtual machine of libvirt) or,
	// in a pod, the name of the container in the pod.
	attrContainerName = "container.name"

	attrK8sNamespace = "k8s.namespace.name"
	attrK8sPod       = "k8s.pod.name"
	attrK8sContainer = "k8s.container.name"

	// attrCgroup carries the cgroup path of a process from the engine's
	// reporter to the rewriter, which replaces it with the labels above. It
	// is not exported.
	attrCgroup = "netdata.cgroup"
)

// k8sOwnerAttrs maps the kind of the object that controls a pod to the
// attribute that takes the object's name.
var k8sOwnerAttrs = map[string]string{
	"ReplicaSet":  "k8s.replicaset.name",
	"DaemonSet":   "k8s.daemonset.name",
	"StatefulSet": "k8s.statefulset.name",
	"Job":         "k8s.job.name",
}

var metaCgroup = libpf.Intern(attrCgroup)

// workload is the label set of the processes of one cgroup.
type workload struct {
	unit      string // systemd.unit
	container string // container.name

	namespace    string // k8s.namespace.name
	pod          string // k8s.pod.name
	k8sContainer string // k8s.container.name
	ownerAttr    string // one of k8sOwnerAttrs
	owner        string // its value
}

// each calls fn for every label that is set.
func (w workload) each(fn func(key, value string)) {
	for _, label := range [...]struct{ key, value string }{
		{attrSystemdUnit, w.unit},
		{attrContainerName, w.container},
		{attrK8sNamespace, w.namespace},
		{attrK8sPod, w.pod},
		{attrK8sContainer, w.k8sContainer},
		{w.ownerAttr, w.owner},
	} {
		if label.key != "" && label.value != "" {
			fn(label.key, label.value)
		}
	}
}

// workloadLabels gives every sample the cgroup of its process: the engine
// asks for it once per process (process.MetaEnricher) and puts it on the
// samples (samples.SampleAttrProducer). The rewriter turns the cgroup of a
// resource into labels with names, so a name that the Agent learns later
// reaches the processes that already run.
type workloadLabels struct {
	names *cgroupNames

	mu sync.Mutex
	// report is the attribute table of the report that the engine builds,
	// and indices the attribute of each cgroup in it. Holding report keeps
	// its address from being given to the table of another report.
	report  *samples.AttrTableManager
	indices map[string][]int32
}

func newWorkloadLabels(names *cgroupNames) *workloadLabels {
	return &workloadLabels{names: names, indices: map[string][]int32{}}
}

// labels returns the labels of the processes in a cgroup.
func (w *workloadLabels) labels(cgroup string) workload { return w.names.labels(cgroup) }

// EnrichMeta implements process.MetaEnricher. procBase is "/proc/<pid>/".
func (*workloadLabels) EnrichMeta(procBase string, meta *process.Meta) {
	file, err := os.Open(procBase + "cgroup")
	if err != nil {
		return
	}
	path := cgroupPath(file)
	_ = file.Close()

	if isRootCgroup(path) {
		return
	}
	if meta.ExtraMeta == nil {
		meta.ExtraMeta = make(map[libpf.String]string, 1)
	}
	meta.ExtraMeta[metaCgroup] = path
}

// CollectExtraSampleMeta implements samples.SampleAttrProducer. The engine
// calls it for every sample.
func (*workloadLabels) CollectExtraSampleMeta(_ *libpf.Trace, meta *samples.TraceEventMeta) any {
	if len(meta.ExtraMeta) == 0 {
		return nil
	}
	if cgroup := meta.ExtraMeta[metaCgroup]; cgroup != "" {
		return cgroup
	}
	return nil
}

// ExtraSampleAttrs implements samples.SampleAttrProducer. The engine calls
// it for every sample of a report and copies the result, so the samples of
// one cgroup share it.
func (w *workloadLabels) ExtraSampleAttrs(attrs *samples.AttrTableManager, meta any) []int32 {
	cgroup, ok := meta.(string)
	if !ok {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.report != attrs {
		w.report = attrs
		clear(w.indices)
	}
	if indices, ok := w.indices[cgroup]; ok {
		return indices
	}
	added := pcommon.NewInt32Slice()
	attrs.AppendOptionalString(added, attrCgroup, cgroup)
	indices := added.AsRaw()
	w.indices[cgroup] = indices
	return indices
}

// endReport releases the report in work. The exporter calls it when the
// engine has handed a report over.
func (w *workloadLabels) endReport() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.report = nil
	clear(w.indices)
}

// cgroupPath returns the cgroup of a process from its /proc/<pid>/cgroup:
// the cgroup v2 path, or on cgroup v1 the path in systemd's own hierarchy.
func cgroupPath(r io.Reader) string {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 512), 8192)
	var v1 string
	for scanner.Scan() {
		line := scanner.Bytes()
		if path, ok := bytes.CutPrefix(line, []byte("0::")); ok {
			return string(path)
		}
		if _, rest, ok := bytes.Cut(line, []byte(":name=systemd:")); ok {
			v1 = string(rest)
		}
	}
	return v1
}

// isRootCgroup reports whether no workload can be named from the path.
func isRootCgroup(path string) bool {
	return path == "" || path == "/" || path == "/init.scope"
}

// cgroupParent returns the parent of a cgroup path, or "" when the parent
// is the root or the root of the cgroup namespace ("/../..").
func cgroupParent(path string) string {
	cut := strings.LastIndexByte(path, '/')
	if cut <= 0 {
		return ""
	}
	parent := path[:cut]
	if strings.HasSuffix(parent, "/..") {
		return ""
	}
	return parent
}

// pathUnit returns the systemd.unit label of a cgroup that is not known as
// a container. A path with a container ID has none: the unit of the
// runtime is not the workload.
func pathUnit(cgroup string) string {
	if hasContainerID(cgroup) {
		return ""
	}
	return systemdUnit(cgroup)
}

// systemdUnit returns the innermost systemd service of a cgroup path, or "".
// Instances of a template unit are reported as the template (name@.service)
// and transient units (run-*.service) are not reported: both have names
// without a bound. Scopes (sessions, containers) are not services.
func systemdUnit(cgroup string) string {
	for cgroup != "" {
		cut := strings.LastIndexByte(cgroup, '/')
		name := cgroup[cut+1:]
		cgroup = cgroup[:max(cut, 0)]
		if !strings.HasSuffix(name, ".service") {
			continue
		}
		if strings.HasPrefix(name, "run-") {
			return ""
		}
		if at := strings.IndexByte(name, '@'); at > 0 {
			return name[:at+1] + ".service"
		}
		return name
	}
	return ""
}

// hasContainerID reports whether s contains the 64 hexadecimal digits of a
// container ID.
func hasContainerID(s string) bool {
	run := 0
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			if run++; run == 64 {
				return true
			}
		} else {
			run = 0
		}
	}
	return false
}

// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/ebpf-profiler/libpf"
	"go.opentelemetry.io/ebpf-profiler/process"
	"go.opentelemetry.io/ebpf-profiler/reporter/samples"
)

// Workload labels say which service or container a process belongs to. The
// engine already reports container.id; these add a name a person recognizes.
const (
	// attrSystemdUnit is the systemd service of a process outside containers.
	// Instances of a template share the template's name (name@.service).
	attrSystemdUnit = "systemd.unit"
	// attrContainerName is the name of the process's Docker container.
	attrContainerName = "container.name"

	// maxWorkloadNames bounds the distinct label values of one run.
	maxWorkloadNames = 4096
	// maxCgroupCache bounds the remembered cgroup paths.
	maxCgroupCache = 4096

	dockerSocket      = "/var/run/docker.sock"
	dockerTimeout     = 300 * time.Millisecond
	dockerRetryPeriod = time.Minute
)

var (
	metaSystemdUnit   = libpf.Intern(attrSystemdUnit)
	metaContainerName = libpf.Intern(attrContainerName)
)

// workload is the label set of a process. It is comparable: the engine uses
// it as part of the key that separates samples.
type workload struct {
	unit, container string
}

// workloadLabels computes the labels of each process once, when the engine
// first sees the process (process.MetaEnricher), and puts them on its
// samples (samples.SampleAttrProducer). The rewriter then moves them to the
// resource.
type workloadLabels struct {
	mu       sync.Mutex
	byCgroup map[string]workload // cgroup path -> labels
	names    map[string]struct{} // distinct label values given out
	capped   bool                // maxWorkloadNames was reached, logged once

	containerName func(id string) (name string, known bool)
}

func newWorkloadLabels() *workloadLabels {
	return &workloadLabels{
		byCgroup:      map[string]workload{},
		names:         map[string]struct{}{},
		containerName: newDockerNames(dockerSocket).lookup,
	}
}

// EnrichMeta implements process.MetaEnricher. procBase is "/proc/<pid>/".
func (w *workloadLabels) EnrichMeta(procBase string, meta *process.Meta) {
	file, err := os.Open(procBase + "cgroup")
	if err != nil {
		return
	}
	path := cgroupPath(file)
	_ = file.Close()

	labels := w.labels(path, meta.ContainerID.String())
	if labels == (workload{}) {
		return
	}
	if meta.ExtraMeta == nil {
		meta.ExtraMeta = make(map[libpf.String]string, 2)
	}
	if labels.unit != "" {
		meta.ExtraMeta[metaSystemdUnit] = labels.unit
	}
	if labels.container != "" {
		meta.ExtraMeta[metaContainerName] = labels.container
	}
}

// labels returns the labels of a process in the given cgroup.
func (w *workloadLabels) labels(cgroup, containerID string) workload {
	w.mu.Lock()
	defer w.mu.Unlock()
	if labels, ok := w.byCgroup[cgroup]; ok {
		return labels
	}
	var labels workload
	remember := true
	if containerID != "" {
		labels.container, remember = w.containerName(containerID)
	} else {
		labels.unit = systemdUnit(cgroup)
	}
	labels.unit = w.admit(labels.unit)
	labels.container = w.admit(labels.container)
	if remember {
		if len(w.byCgroup) >= maxCgroupCache {
			clear(w.byCgroup)
		}
		w.byCgroup[cgroup] = labels
	}
	return labels
}

// admit returns name, or "" once the run has given out too many names.
func (w *workloadLabels) admit(name string) string {
	if name == "" {
		return ""
	}
	if _, ok := w.names[name]; ok {
		return name
	}
	if len(w.names) >= maxWorkloadNames {
		if !w.capped {
			w.capped = true
			logf("more than %d service and container names; processes of new ones get no workload label", maxWorkloadNames)
		}
		return ""
	}
	w.names[name] = struct{}{}
	return name
}

// CollectExtraSampleMeta implements samples.SampleAttrProducer.
func (*workloadLabels) CollectExtraSampleMeta(_ *libpf.Trace, meta *samples.TraceEventMeta) any {
	if len(meta.ExtraMeta) == 0 {
		return nil
	}
	labels := workload{unit: meta.ExtraMeta[metaSystemdUnit], container: meta.ExtraMeta[metaContainerName]}
	if labels == (workload{}) {
		return nil
	}
	return labels
}

// ExtraSampleAttrs implements samples.SampleAttrProducer.
func (*workloadLabels) ExtraSampleAttrs(attrs *samples.AttrTableManager, meta any) []int32 {
	labels, ok := meta.(workload)
	if !ok {
		return nil
	}
	indices := pcommon.NewInt32Slice()
	attrs.AppendOptionalString(indices, attrSystemdUnit, labels.unit)
	attrs.AppendOptionalString(indices, attrContainerName, labels.container)
	return indices.AsRaw()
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

// dockerNames asks the local Docker daemon for container names, once per
// container. Without a daemon it asks again only after dockerRetryPeriod.
type dockerNames struct {
	client    *http.Client
	names     map[string]string // container ID -> name
	retryFrom time.Time         // no request before this time
}

func newDockerNames(socket string) *dockerNames {
	return &dockerNames{
		names: map[string]string{},
		client: &http.Client{
			Timeout: dockerTimeout,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socket)
				},
				MaxIdleConns:    1,
				IdleConnTimeout: 10 * time.Second,
			},
		},
	}
}

// lookup returns the name of a container. known is false when the daemon
// could not be asked, so the answer must not be remembered.
func (d *dockerNames) lookup(id string) (name string, known bool) {
	if name, ok := d.names[id]; ok {
		return name, true
	}
	if !isContainerID(id) {
		return "", true
	}
	if time.Now().Before(d.retryFrom) {
		return "", false
	}
	resp, err := d.client.Get("http://docker/containers/" + id + "/json")
	if err != nil {
		d.retryFrom = time.Now().Add(dockerRetryPeriod)
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		var container struct{ Name string }
		if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&container); err != nil {
			return "", false
		}
		name = strings.TrimPrefix(container.Name, "/")
	} else if resp.StatusCode != http.StatusNotFound {
		return "", false
	}
	// Not found: the container belongs to another runtime.
	if len(d.names) >= maxCgroupCache {
		clear(d.names)
	}
	d.names[id] = name
	return name, true
}

// isContainerID accepts the 64 hexadecimal digits of a container ID.
func isContainerID(id string) bool {
	if len(id) != 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		if c := id[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

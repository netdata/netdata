// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/netdata/plugin-ipc/src/go/pkg/netipc/protocol"
	"github.com/netdata/plugin-ipc/src/go/pkg/netipc/service/cgroups_lookup"

	"github.com/netdata/netdata/go/plugins/pkg/netipcenv"
)

// The names of containers and pods come from cgroups.plugin, which resolves
// them for every consumer in the Agent (charts, apps.plugin, the network
// viewer). It answers lookups by cgroup path on the NetIPC service
// "cgroups-lookup" in the Agent's run directory.
const (
	cgroupsLookupService = "cgroups-lookup"

	// maxCgroupCache bounds the remembered cgroups.
	maxCgroupCache = 4096
	// resolvePeriod is one tick of the resolver: the unit of the periods below.
	resolvePeriod = 10 * time.Second
	// newCgroupDelay is how long the resolver collects new cgroups before it
	// asks for them, so the processes of one start are one request.
	newCgroupDelay = time.Second
	// connectRetryPeriod is the pause after a failed connection or call.
	connectRetryPeriod = 30 * time.Second
	// idleTicks is how long a cgroup without samples is remembered (10 minutes).
	idleTicks = 60
	// refreshTicks is how often a cgroup with a final answer is asked again
	// (5 minutes), and the longest pause between questions without one.
	refreshTicks = 30
	// retryTicks is the longest wait for a cgroup that the service does not
	// know yet (1 minute): it names a new container some seconds after its
	// start, and all of them slowly after its own start on a busy host.
	retryTicks = 6
	// lookupBatch is the most paths of one request.
	lookupBatch     = 256
	lookupTimeoutMs = 2000
	// maxLabelValue bounds a name taken from the service.
	maxLabelValue = 256
	// namesLogPeriod is the shortest time between two messages that say the
	// service is not available.
	namesLogPeriod = 10 * time.Minute
)

// errPeerRefused is a connection failure that another attempt cannot fix.
var errPeerRefused = errors.New("refused")

// peerAnswer is what the service knows about one cgroup path.
type peerAnswer struct {
	// final is false when the service may know more later.
	final bool
	// labels are set when the path is a named container or pod.
	labels workload
}

// cgroupPeer is the service that names cgroups.
type cgroupPeer interface {
	// connect makes the peer ready for lookup. An error that wraps
	// errPeerRefused ends the attempts.
	connect() error
	// lookup returns one answer per path, in the order of paths.
	lookup(paths []string) ([]peerAnswer, error)
	close()
}

// cgroupEntry is a cgroup that has, or had until recently, profiled
// processes.
type cgroupEntry struct {
	labels workload
	named  bool   // labels come from the service
	used   uint32 // tick of the last sample
	due    uint32 // tick of the next lookup
	wait   uint32 // ticks until the lookup after that, while no answer is final
}

// cgroupNames maps cgroup paths to workload labels. Reads never wait for
// the service: a resolver goroutine asks it in the background and a cgroup
// has only its systemd.unit label until the answer is in.
type cgroupNames struct {
	mu       sync.Mutex
	entries  map[string]*cgroupEntry
	tick     uint32
	fullSaid bool // maxCgroupCache was reached, logged once

	lookups, lookupErrors uint64

	// The fields below belong to the resolver goroutine.
	peer        cgroupPeer // nil: there is no service to ask
	connected   bool
	wasUp       bool
	gaveUp      bool
	nextConnect time.Time
	downLogged  time.Time
	downSaid    bool // a "not available" message waits for its "connected"

	now  func() time.Time
	logf func(format string, args ...any)
	kick chan struct{}
	stop chan struct{}
	done chan struct{}
}

func newCgroupNames(peer cgroupPeer) *cgroupNames {
	return &cgroupNames{
		entries: map[string]*cgroupEntry{},
		peer:    peer,
		now:     time.Now,
		logf:    logf,
		kick:    make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
	}
}

// newAgentCgroupNames returns the names as the Agent that started the plugin
// knows them. Outside an Agent only the systemd.unit label exists.
func newAgentCgroupNames() *cgroupNames {
	// The run directory and the token are those of every NetIPC endpoint of
	// this Agent run (the C helpers os_run_dir and netipc_auth_token).
	var peer cgroupPeer
	if token, err := netipcenv.AuthToken(); err == nil {
		peer = newNetipcPeer(netipcenv.RunDir(), token)
	} else {
		logf("not started by a Netdata Agent (no invocation ID): no container or pod names")
	}
	names := newCgroupNames(peer)
	go names.run()
	return names
}

// labels returns the labels of the processes in a cgroup. It is called for
// every resource of every batch.
func (c *cgroupNames) labels(cgroup string) workload {
	if isRootCgroup(cgroup) {
		return workload{}
	}
	c.mu.Lock()
	if entry, ok := c.entries[cgroup]; ok {
		entry.used = c.tick
		labels := entry.labels
		c.mu.Unlock()
		return labels
	}
	labels := workload{unit: pathUnit(cgroup)}
	full := len(c.entries) >= maxCgroupCache
	logFull := full && !c.fullSaid
	if full {
		c.fullSaid = true
	} else {
		c.entries[strings.Clone(cgroup)] = &cgroupEntry{labels: labels, used: c.tick, wait: 1}
	}
	c.mu.Unlock()

	if logFull {
		c.logf("more than %d cgroups with profiled processes; the processes of other cgroups get no container or pod name until some end", maxCgroupCache)
	}
	if !full {
		select {
		case c.kick <- struct{}{}:
		default:
		}
	}
	return labels
}

// run is the resolver goroutine.
func (c *cgroupNames) run() {
	defer close(c.done)
	tick := time.NewTicker(resolvePeriod)
	defer tick.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-tick.C:
			c.round(true)
		case <-c.kick:
			select {
			case <-c.stop:
				return
			case <-time.After(newCgroupDelay):
			}
			c.round(false)
		}
	}
}

// close stops the resolver.
func (c *cgroupNames) close() {
	close(c.stop)
	<-c.done
	if c.peer != nil {
		c.peer.close()
	}
}

// round asks the service for the cgroups whose lookup is due. With advance
// it also starts a new tick and forgets the cgroups without recent samples.
func (c *cgroupNames) round(advance bool) {
	due := c.dueCgroups(advance)
	if len(due) == 0 || c.peer == nil || !c.connect() {
		return
	}
	paths, index := lookupPaths(due)
	answers := make([]peerAnswer, 0, len(paths))
	for start := 0; start < len(paths); start += lookupBatch {
		batch := paths[start:min(start+lookupBatch, len(paths))]
		got, err := c.peer.lookup(batch)
		if err == nil && len(got) != len(batch) {
			err = fmt.Errorf("%d answers to %d paths", len(got), len(batch))
		}
		if err != nil {
			c.disconnected(err)
			return
		}
		answers = append(answers, got...)
	}
	c.apply(due, answers, index)
}

// dueCgroups returns the paths to ask for.
func (c *cgroupNames) dueCgroups(advance bool) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if advance {
		c.tick++
	}
	var due []string
	for path, entry := range c.entries {
		if c.tick-entry.used > idleTicks {
			delete(c.entries, path)
		} else if entry.due <= c.tick {
			due = append(due, path)
		}
	}
	return due
}

// lookupPaths returns the paths to send for the due cgroups: each of them
// and its ancestors, once. index maps a path to its place in the result.
// The ancestors are needed because the processes of a container can be in
// cgroups below the one that the Agent names (a system container with its
// own services, a runtime inside a container).
func lookupPaths(due []string) (paths []string, index map[string]int) {
	index = make(map[string]int, len(due))
	for _, path := range due {
		for ; path != ""; path = cgroupParent(path) {
			if _, ok := index[path]; ok {
				break // its ancestors are there too
			}
			index[path] = len(paths)
			paths = append(paths, path)
		}
	}
	return paths, index
}

// apply stores the answers. The labels of a cgroup are those of the
// nearest path, itself or an ancestor, that the service names.
func (c *cgroupNames) apply(due []string, answers []peerAnswer, index map[string]int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lookups++
	for _, path := range due {
		entry := c.entries[path]
		if entry == nil {
			continue
		}
		var labels workload
		final := true
		for at := path; at != ""; at = cgroupParent(at) {
			answer := answers[index[at]]
			final = final && answer.final
			if answer.labels != (workload{}) {
				labels = answer.labels
				break
			}
		}
		switch {
		case labels != (workload{}):
			entry.labels, entry.named = labels, true
		case final:
			entry.labels, entry.named = workload{unit: pathUnit(path)}, false
		default:
			// The service does not know yet: what it said before stays.
		}
		if final {
			entry.due, entry.wait = c.tick+refreshTicks, 1
		} else {
			entry.due = c.tick + entry.wait
			entry.wait = min(entry.wait*2, retryTicks)
		}
	}
}

// connect reports whether the service can be asked now.
func (c *cgroupNames) connect() bool {
	if c.connected {
		return true
	}
	now := c.now()
	if c.gaveUp || now.Before(c.nextConnect) {
		return false
	}
	err := c.peer.connect()
	if errors.Is(err, errPeerRefused) {
		c.gaveUp = true
		c.logf("the %s service of the Agent does not accept the plugin (%v): no container or pod names", cgroupsLookupService, err)
		return false
	}
	if err != nil {
		c.down(now, "the %s service of the Agent is not available (%v): container and pod names appear when it is", cgroupsLookupService, err)
		return false
	}
	c.connected = true
	if !c.wasUp || c.downSaid {
		c.logf("connected to the %s service of the Agent", cgroupsLookupService)
	}
	if c.wasUp {
		// The service may be a new one that knows other names.
		c.mu.Lock()
		for _, entry := range c.entries {
			entry.due = 0
		}
		c.mu.Unlock()
	}
	c.wasUp, c.downSaid = true, false
	return true
}

// disconnected handles a failed call: the names known so far stay.
func (c *cgroupNames) disconnected(err error) {
	c.mu.Lock()
	c.lookupErrors++
	c.mu.Unlock()
	c.connected = false
	c.down(c.now(), "lost the %s service of the Agent (%v): the names known so far stay", cgroupsLookupService, err)
}

// down schedules the next connection attempt and logs why, at most once
// per namesLogPeriod.
func (c *cgroupNames) down(now time.Time, format string, args ...any) {
	c.nextConnect = now.Add(connectRetryPeriod)
	if c.downLogged.IsZero() || now.Sub(c.downLogged) >= namesLogPeriod {
		c.downLogged, c.downSaid = now, true
		c.logf(format, args...)
	}
}

// stats is the state of the cache for the debug listener.
func (c *cgroupNames) stats() any {
	c.mu.Lock()
	defer c.mu.Unlock()
	named := 0
	for _, entry := range c.entries {
		if entry.named {
			named++
		}
	}
	return map[string]uint64{
		"cgroups":       uint64(len(c.entries)),
		"named":         uint64(named),
		"lookups":       c.lookups,
		"lookup_errors": c.lookupErrors,
	}
}

// cgroupLabels are the labels of cgroups.plugin that name a pod.
type cgroupLabels struct {
	namespace, pod, container      string
	controllerKind, controllerName string
}

// containerLabels turns what cgroups.plugin knows about a cgroup into
// workload labels. The result is empty when the cgroup is not a container
// or a pod, or when cgroups.plugin has no name for it.
func containerLabels(orchestrator uint16, name string, k8s cgroupLabels) workload {
	switch orchestrator {
	case protocol.OrchestratorK8s:
		if k8s.pod == "" {
			return workload{}
		}
		labels := workload{
			container:    k8s.container,
			namespace:    k8s.namespace,
			pod:          k8s.pod,
			k8sContainer: k8s.container,
		}
		if attr := k8sOwnerAttrs[k8s.controllerKind]; attr != "" && k8s.controllerName != "" {
			labels.ownerAttr, labels.owner = attr, k8s.controllerName
		}
		return labels
	case protocol.OrchestratorDocker, protocol.OrchestratorPodman, protocol.OrchestratorLxc,
		protocol.OrchestratorNspawn, protocol.OrchestratorKvm:
		// Without a name from the runtime, cgroups.plugin calls the cgroup
		// by its path, which has the container ID.
		if name == "" || hasContainerID(name) {
			return workload{}
		}
		return workload{container: name}
	}
	return workload{}
}

// netipcPeer asks the cgroups-lookup service of the Agent.
type netipcPeer struct {
	client *cgroups_lookup.Client
	paths  [][]byte
}

func newNetipcPeer(runDir string, token uint64) *netipcPeer {
	// The same settings as apps.plugin, without the shared-memory
	// transports: a few requests per minute do not need them.
	return &netipcPeer{client: cgroups_lookup.NewClient(runDir, cgroupsLookupService, cgroups_lookup.ClientConfig{
		SupportedProfiles: protocol.ProfileBaseline,
		PreferredProfiles: protocol.ProfileBaseline,
		CallTimeoutMs:     lookupTimeoutMs,
		AuthToken:         token,
	})}
}

func (p *netipcPeer) connect() error {
	p.client.Refresh()
	if p.client.Ready() {
		return nil
	}
	switch state := p.client.Status().State; state {
	case cgroups_lookup.StateAuthFailed:
		return fmt.Errorf("%w: authentication failed", errPeerRefused)
	case cgroups_lookup.StateIncompatible:
		return fmt.Errorf("%w: incompatible protocol", errPeerRefused)
	case cgroups_lookup.StateNotFound:
		return errors.New("not running")
	default:
		return fmt.Errorf("client state %d", state)
	}
}

func (p *netipcPeer) lookup(paths []string) ([]peerAnswer, error) {
	p.paths = p.paths[:0]
	for _, path := range paths {
		p.paths = append(p.paths, []byte(path))
	}
	view, err := p.client.CallWithTimeout(p.paths, lookupTimeoutMs)
	if err != nil {
		return nil, err
	}
	if int(view.ItemCount) != len(paths) {
		return nil, fmt.Errorf("%d answers to %d paths", view.ItemCount, len(paths))
	}
	answers := make([]peerAnswer, len(paths))
	for i := range paths {
		item, err := view.Item(uint32(i))
		if err != nil {
			return nil, err
		}
		if string(item.Path.Bytes()) != paths[i] {
			return nil, fmt.Errorf("answer %d is for another path", i)
		}
		answers[i].final = item.Status != protocol.CgroupLookupUnknownRetryLater
		if item.Status != protocol.CgroupLookupKnown {
			continue
		}
		var k8s cgroupLabels
		for l := uint32(0); l < uint32(item.LabelCount); l++ {
			label, err := item.Label(l)
			if err != nil {
				return nil, err
			}
			var field *string
			switch string(label.Key.Bytes()) {
			case "k8s_namespace":
				field = &k8s.namespace
			case "k8s_pod_name":
				field = &k8s.pod
			case "k8s_container_name":
				field = &k8s.container
			case "k8s_controller_kind":
				field = &k8s.controllerKind
			case "k8s_controller_name":
				field = &k8s.controllerName
			default:
				continue
			}
			*field = labelValue(label.Value.Bytes())
		}
		answers[i].labels = containerLabels(item.Orchestrator, labelValue(item.Name.Bytes()), k8s)
	}
	return answers, nil
}

func (p *netipcPeer) close() { p.client.Close() }

// labelValue copies a name out of the response buffer.
func labelValue(value []byte) string {
	// A cut can split a character, and the export needs valid UTF-8.
	return strings.ToValidUTF8(string(value[:min(len(value), maxLabelValue)]), "")
}

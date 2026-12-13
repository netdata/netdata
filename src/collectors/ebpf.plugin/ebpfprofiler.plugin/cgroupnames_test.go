// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/plugin-ipc/src/go/pkg/netipc/protocol"
	"github.com/netdata/plugin-ipc/src/go/pkg/netipc/service/cgroups_lookup"
)

// The cgroups of an invented host, as cgroups.plugin would describe them.
const (
	idDocker  = "1f2e3d4c5b6a79881f2e3d4c5b6a79881f2e3d4c5b6a79881f2e3d4c5b6a7988"
	idPodman  = "2a3b4c5d6e7f80912a3b4c5d6e7f80912a3b4c5d6e7f80912a3b4c5d6e7f8091"
	idPodWeb  = "3c4d5e6f708192a33c4d5e6f708192a33c4d5e6f708192a33c4d5e6f708192a3"
	idPodJob  = "4d5e6f708192a3b44d5e6f708192a3b44d5e6f708192a3b44d5e6f708192a3b4"
	idNode    = "5e6f708192a3b4c55e6f708192a3b4c55e6f708192a3b4c55e6f708192a3b4c5"
	idNested  = "6f708192a3b4c5d66f708192a3b4c5d66f708192a3b4c5d66f708192a3b4c5d6"
	idUnnamed = "708192a3b4c5d6e7708192a3b4c5d6e7708192a3b4c5d6e7708192a3b4c5d6e7"

	cgService = "/system.slice/example.service"
	cgSession = "/user.slice/user-1000.slice/session-3.scope"
	cgDocker  = "/system.slice/docker-" + idDocker + ".scope"
	cgPodman  = "/machine.slice/libpod-" + idPodman + ".scope/container"
	cgPodWeb  = "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod0a1b2c3d_4e5f_6071_8293_a4b5c6d7e8f9.slice/cri-containerd-" + idPodWeb + ".scope"
	cgPodJob  = "/kubepods/besteffort/pod1b2c3d4e-5f60-7182-93a4-b5c6d7e8f9a0/" + idPodJob
	cgLXC     = "/lxc.payload.build"
	cgLXCUnit = cgLXC + "/system.slice/cron.service"
	cgNode    = "/system.slice/docker-" + idNode + ".scope"
	cgNested  = cgNode + "/kubelet.slice/kubelet-kubepods.slice/kubelet-kubepods-pod2c3d.slice/cri-containerd-" + idNested + ".scope"
	cgUnnamed = "/system.slice/docker-" + idUnnamed + ".scope"
	cgVM      = "/machine.slice/machine-qemu\\x2d3\\x2dbuilder.scope/libvirt/emulator"
)

var (
	podWeb = workload{
		container: "web", namespace: "shop", pod: "web-7d4b9c-x2x4z", k8sContainer: "web",
		ownerAttr: "k8s.replicaset.name", owner: "web-7d4b9c",
	}
	podJob = workload{
		container: "report", namespace: "batch", pod: "report-28391-abcde", k8sContainer: "report",
		ownerAttr: "k8s.job.name", owner: "report-28391",
	}
)

// hostItem is one cgroup of the invented host in the terms of the service.
type hostItem struct {
	status       uint16
	orchestrator uint16
	name         string
	labels       [][2]string
}

// testHost is what the cgroups-lookup service of the invented host answers.
// A path that is not listed is unknown for good.
func testHost() map[string]hostItem {
	return map[string]hostItem{
		cgService:          {protocol.CgroupLookupKnown, protocol.OrchestratorSystemd, "example", [][2]string{{"service_name", "example"}}},
		cgDocker:           {protocol.CgroupLookupKnown, protocol.OrchestratorDocker, "shop-db", [][2]string{{"cgroup_name", "shop-db"}, {"image", "example/db:1"}}},
		parentOf(cgPodman): {protocol.CgroupLookupKnown, protocol.OrchestratorPodman, "cache", [][2]string{{"cgroup_name", "cache"}}},
		cgPodWeb: {protocol.CgroupLookupKnown, protocol.OrchestratorK8s, "cntr_shop_web-7d4b9c-x2x4z_web", [][2]string{
			{"k8s_namespace", "shop"}, {"k8s_pod_name", "web-7d4b9c-x2x4z"}, {"k8s_container_name", "web"},
			{"k8s_kind", "container"}, {"k8s_qos_class", "burstable"}, {"k8s_node_name", "node-1"},
			{"k8s_controller_kind", "ReplicaSet"}, {"k8s_controller_name", "web-7d4b9c"},
		}},
		cgPodJob: {protocol.CgroupLookupKnown, protocol.OrchestratorK8s, "cntr_batch_report-28391-abcde_report", [][2]string{
			{"k8s_namespace", "batch"}, {"k8s_pod_name", "report-28391-abcde"}, {"k8s_container_name", "report"},
			{"k8s_controller_kind", "Job"}, {"k8s_controller_name", "report-28391"},
		}},
		cgLXC:  {protocol.CgroupLookupKnown, protocol.OrchestratorLxc, "build", [][2]string{{"cgroup_name", "build"}}},
		cgNode: {protocol.CgroupLookupKnown, protocol.OrchestratorDocker, "cluster-worker", nil},
		// A pod of a cluster whose metadata the Agent cannot read.
		cgNested: {protocol.CgroupLookupKnown, protocol.OrchestratorK8s, "k8s_" + idNested, nil},
		// A container whose runtime the Agent cannot ask.
		cgUnnamed:                {protocol.CgroupLookupKnown, protocol.OrchestratorDocker, "system.slice_docker-" + idUnnamed + ".scope", nil},
		parentOf(parentOf(cgVM)): {protocol.CgroupLookupKnown, protocol.OrchestratorKvm, "qemu_builder", nil},
	}
}

func parentOf(path string) string { return path[:strings.LastIndexByte(path, '/')] }

// answerOf is the answer of the service for an item, as netipcPeer decodes it.
func answerOf(item hostItem, known bool) peerAnswer {
	if !known {
		return peerAnswer{final: true}
	}
	answer := peerAnswer{final: item.status != protocol.CgroupLookupUnknownRetryLater}
	if item.status != protocol.CgroupLookupKnown {
		return answer
	}
	var k8s cgroupLabels
	for _, label := range item.labels {
		switch label[0] {
		case "k8s_namespace":
			k8s.namespace = label[1]
		case "k8s_pod_name":
			k8s.pod = label[1]
		case "k8s_container_name":
			k8s.container = label[1]
		case "k8s_controller_kind":
			k8s.controllerKind = label[1]
		case "k8s_controller_name":
			k8s.controllerName = label[1]
		}
	}
	answer.labels = containerLabels(item.orchestrator, item.name, k8s)
	return answer
}

// fakePeer answers from a host map without a socket.
type fakePeer struct {
	mu       sync.Mutex
	host     map[string]hostItem
	down     error // connect fails with it
	fail     error // the next lookup fails with it
	connects int
	lookups  int
	asked    map[string]int // path -> times asked
}

func newFakePeer(host map[string]hostItem) *fakePeer {
	return &fakePeer{host: host, asked: map[string]int{}}
}

func (p *fakePeer) connect() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.connects++
	return p.down
}

func (p *fakePeer) lookup(paths []string) ([]peerAnswer, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lookups++
	if err := p.fail; err != nil {
		p.fail = nil
		return nil, err
	}
	answers := make([]peerAnswer, len(paths))
	for i, path := range paths {
		p.asked[path]++
		item, known := p.host[path]
		answers[i] = answerOf(item, known)
	}
	return answers, nil
}

func (p *fakePeer) close() {}

func (p *fakePeer) set(path string, item hostItem) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.host[path] = item
}

func (p *fakePeer) timesAsked(path string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.asked[path]
}

// testNames is a cache with a clock and a log that the test controls.
type testNames struct {
	*cgroupNames
	clock time.Time
	logs  []string
}

func newTestNames(peer cgroupPeer) *testNames {
	names := &testNames{cgroupNames: newCgroupNames(peer), clock: time.Unix(1_700_000_000, 0)}
	names.now = func() time.Time { return names.clock }
	names.logf = func(format string, args ...any) { names.logs = append(names.logs, fmt.Sprintf(format, args...)) }
	return names
}

// ticks runs n resolver periods; before each one the cgroups in use have a sample.
func (n *testNames) ticks(count int, inUse ...string) {
	for i := 0; i < count; i++ {
		for _, cgroup := range inUse {
			n.labels(cgroup)
		}
		n.clock = n.clock.Add(resolvePeriod)
		n.round(true)
	}
}

func (n *testNames) size() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.entries)
}

func TestContainerLabels(t *testing.T) {
	pod := cgroupLabels{namespace: "shop", pod: "web-7d4b9c-x2x4z", container: "web", controllerKind: "ReplicaSet", controllerName: "web-7d4b9c"}
	tests := map[string]struct {
		orchestrator uint16
		name         string
		k8s          cgroupLabels
		want         workload
	}{
		"docker":        {protocol.OrchestratorDocker, "shop-db", cgroupLabels{}, workload{container: "shop-db"}},
		"podman":        {protocol.OrchestratorPodman, "cache", cgroupLabels{}, workload{container: "cache"}},
		"lxc":           {protocol.OrchestratorLxc, "build", cgroupLabels{}, workload{container: "build"}},
		"nspawn":        {protocol.OrchestratorNspawn, "sandbox", cgroupLabels{}, workload{container: "sandbox"}},
		"machine":       {protocol.OrchestratorKvm, "qemu_builder", cgroupLabels{}, workload{container: "qemu_builder"}},
		"pod container": {protocol.OrchestratorK8s, "cntr_shop_web-7d4b9c-x2x4z_web", pod, podWeb},
		"pod of a daemon set": {
			protocol.OrchestratorK8s, "cntr_kube-system_proxy-abcde_proxy",
			cgroupLabels{namespace: "kube-system", pod: "proxy-abcde", container: "proxy", controllerKind: "DaemonSet", controllerName: "proxy"},
			workload{container: "proxy", namespace: "kube-system", pod: "proxy-abcde", k8sContainer: "proxy", ownerAttr: "k8s.daemonset.name", owner: "proxy"},
		},
		"pod of a stateful set": {
			protocol.OrchestratorK8s, "cntr_shop_db-0_db",
			cgroupLabels{namespace: "shop", pod: "db-0", container: "db", controllerKind: "StatefulSet", controllerName: "db"},
			workload{container: "db", namespace: "shop", pod: "db-0", k8sContainer: "db", ownerAttr: "k8s.statefulset.name", owner: "db"},
		},
		"static pod: the controller is the node": {
			protocol.OrchestratorK8s, "cntr_kube-system_etcd-node-1_etcd",
			cgroupLabels{namespace: "kube-system", pod: "etcd-node-1", container: "etcd", controllerKind: "Node", controllerName: "node-1"},
			workload{container: "etcd", namespace: "kube-system", pod: "etcd-node-1", k8sContainer: "etcd"},
		},
		"pod cgroup, above its containers": {
			protocol.OrchestratorK8s, "pod_shop_web-7d4b9c-x2x4z",
			cgroupLabels{namespace: "shop", pod: "web-7d4b9c-x2x4z"},
			workload{namespace: "shop", pod: "web-7d4b9c-x2x4z"},
		},
		"pod without metadata":               {protocol.OrchestratorK8s, "k8s_" + idNested, cgroupLabels{}, workload{}},
		"container the runtime did not name": {protocol.OrchestratorDocker, "system.slice_docker-" + idUnnamed + ".scope", cgroupLabels{}, workload{}},
		"container without a name":           {protocol.OrchestratorDocker, "", cgroupLabels{}, workload{}},
		"systemd service":                    {protocol.OrchestratorSystemd, "example", cgroupLabels{}, workload{}},
		"other cgroup":                       {protocol.OrchestratorUnknown, "user.slice", cgroupLabels{}, workload{}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, containerLabels(tc.orchestrator, tc.name, tc.k8s))
		})
	}
}

func TestCgroupNamesResolve(t *testing.T) {
	tests := map[string]struct {
		cgroup string
		before workload // until the service answered
		want   workload
	}{
		"systemd service":                               {cgService, workload{unit: "example.service"}, workload{unit: "example.service"}},
		"login session":                                 {cgSession, workload{}, workload{}},
		"docker container":                              {cgDocker, workload{}, workload{container: "shop-db"}},
		"podman container, below its scope":             {cgPodman, workload{}, workload{container: "cache"}},
		"pod, systemd cgroup driver":                    {cgPodWeb, workload{}, podWeb},
		"pod, cgroupfs cgroup driver":                   {cgPodJob, workload{}, podJob},
		"service inside a system container":             {cgLXCUnit, workload{unit: "cron.service"}, workload{container: "build"}},
		"virtual machine":                               {cgVM, workload{}, workload{container: "qemu_builder"}},
		"pod without metadata inside a named container": {cgNested, workload{}, workload{container: "cluster-worker"}},
		"container the Agent cannot name":               {cgUnnamed, workload{}, workload{}},
		"root":                                          {"/", workload{}, workload{}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			names := newTestNames(newFakePeer(testHost()))

			assert.Equal(t, tc.before, names.labels(tc.cgroup), "before the answer")
			names.round(false)
			assert.Equal(t, tc.want, names.labels(tc.cgroup))
		})
	}
}

func TestCgroupNamesAskOncePerRound(t *testing.T) {
	peer := newFakePeer(testHost())
	names := newTestNames(peer)

	// Two cgroups of one container share their ancestors.
	names.labels(cgLXCUnit)
	names.labels(cgLXC + "/system.slice/ssh.service")
	names.labels(cgDocker)
	names.round(false)

	assert.Equal(t, 1, peer.lookups)
	assert.Equal(t, map[string]int{
		cgLXCUnit:                           1,
		cgLXC + "/system.slice/ssh.service": 1,
		cgLXC + "/system.slice":             1,
		cgLXC:                               1,
		cgDocker:                            1,
		"/system.slice":                     1,
	}, peer.asked)

	// Nothing is due in the next periods.
	names.ticks(refreshTicks-1, cgLXCUnit, cgDocker)
	assert.Equal(t, 1, peer.lookups)
}

func TestCgroupNamesAppearWhenTheServiceLearnsThem(t *testing.T) {
	host := testHost()
	docker := host[cgDocker]
	host[cgDocker] = hostItem{status: protocol.CgroupLookupUnknownRetryLater}
	peer := newFakePeer(host)
	names := newTestNames(peer)

	names.labels(cgDocker)
	names.round(false)
	assert.Equal(t, workload{}, names.labels(cgDocker))

	// The questions get rarer: after 1, 2 and 4 periods, then every 6.
	names.ticks(100, cgDocker)
	assert.Equal(t, 1+3+15, peer.timesAsked(cgDocker))
	assert.Equal(t, workload{}, names.labels(cgDocker))

	peer.set(cgDocker, docker)
	names.ticks(refreshTicks, cgDocker)
	assert.Equal(t, workload{container: "shop-db"}, names.labels(cgDocker))

	// A service that starts again does not know its cgroups for a moment:
	// the name stays.
	peer.set(cgDocker, hostItem{status: protocol.CgroupLookupUnknownRetryLater})
	names.ticks(refreshTicks, cgDocker)
	assert.Equal(t, workload{container: "shop-db"}, names.labels(cgDocker))

	// A final answer without a name removes it.
	peer.set(cgDocker, hostItem{status: protocol.CgroupLookupUnknownPermanent})
	names.ticks(refreshTicks, cgDocker)
	assert.Equal(t, workload{}, names.labels(cgDocker))
}

func TestCgroupNamesRefresh(t *testing.T) {
	peer := newFakePeer(testHost())
	names := newTestNames(peer)

	names.labels(cgDocker)
	names.round(false)
	require.Equal(t, workload{container: "shop-db"}, names.labels(cgDocker))

	renamed := testHost()[cgDocker]
	renamed.name = "shop-db-old"
	peer.set(cgDocker, renamed)

	names.ticks(refreshTicks-1, cgDocker)
	assert.Equal(t, 1, peer.timesAsked(cgDocker))
	assert.Equal(t, workload{container: "shop-db"}, names.labels(cgDocker))

	names.ticks(1, cgDocker)
	assert.Equal(t, 2, peer.timesAsked(cgDocker))
	assert.Equal(t, workload{container: "shop-db-old"}, names.labels(cgDocker))
}

func TestCgroupNamesForgetCgroupsWithoutSamples(t *testing.T) {
	peer := newFakePeer(testHost())
	names := newTestNames(peer)

	names.labels(cgDocker)
	names.labels(cgPodWeb)
	names.round(false)
	require.Equal(t, 2, names.size())

	// Only the pod has samples from now on.
	names.ticks(idleTicks, cgPodWeb)
	assert.Equal(t, 2, names.size(), "remembered for %d periods", idleTicks)
	names.ticks(1, cgPodWeb)
	assert.Equal(t, 1, names.size())
	assert.Equal(t, podWeb, names.labels(cgPodWeb))

	// A container that comes back is asked for again.
	asked := peer.timesAsked(cgDocker)
	assert.Equal(t, workload{}, names.labels(cgDocker))
	names.round(false)
	assert.Equal(t, asked+1, peer.timesAsked(cgDocker))
	assert.Equal(t, workload{container: "shop-db"}, names.labels(cgDocker))
}

func TestCgroupNamesAreBounded(t *testing.T) {
	names := newTestNames(newFakePeer(testHost()))
	for i := 0; i < maxCgroupCache+10; i++ {
		names.labels(fmt.Sprintf("/system.slice/unit%d.service", i))
	}
	assert.Equal(t, maxCgroupCache, names.size())
	assert.Len(t, names.logs, 1, "the bound is logged once")

	// A cgroup over the bound has its unit, and no name from the service.
	assert.Equal(t, workload{unit: "one-more.service"}, names.labels("/system.slice/one-more.service"))
	assert.Equal(t, workload{}, names.labels(cgDocker))
	names.round(false)
	assert.Equal(t, workload{}, names.labels(cgDocker))

	// When the cgroups without samples are forgotten there is room again.
	names.ticks(idleTicks + 1)
	assert.Equal(t, 0, names.size())
	names.labels(cgDocker)
	names.round(false)
	assert.Equal(t, workload{container: "shop-db"}, names.labels(cgDocker))
	assert.Len(t, names.logs, 2, "no second line about the bound: %v", names.logs)
}

func TestCgroupNamesWithoutTheService(t *testing.T) {
	t.Run("not started by an Agent", func(t *testing.T) {
		names := newTestNames(nil)
		assert.Equal(t, workload{unit: "example.service"}, names.labels(cgService))
		names.ticks(100, cgService, cgDocker)
		assert.Equal(t, workload{unit: "example.service"}, names.labels(cgService))
		assert.Equal(t, workload{}, names.labels(cgDocker))
		assert.Empty(t, names.logs)
	})

	t.Run("the service starts later", func(t *testing.T) {
		peer := newFakePeer(testHost())
		peer.down = errors.New("not running")
		names := newTestNames(peer)

		// 1,000 seconds without the service.
		names.ticks(100, cgService, cgDocker)
		assert.Equal(t, workload{unit: "example.service"}, names.labels(cgService))
		assert.Equal(t, workload{}, names.labels(cgDocker))
		assert.Equal(t, 34, peer.connects, "one attempt per %v", connectRetryPeriod)
		assert.Equal(t, 0, peer.lookups)
		assert.Equal(t, 2, names.size())
		assert.Equal(t, []string{
			"the cgroups-lookup service of the Agent is not available (not running): container and pod names appear when it is",
			"the cgroups-lookup service of the Agent is not available (not running): container and pod names appear when it is",
		}, names.logs, "one line per %v", namesLogPeriod)

		// The service starts: the processes that already run get their names.
		peer.down = nil
		names.ticks(3, cgService, cgDocker)
		assert.Equal(t, workload{unit: "example.service"}, names.labels(cgService))
		assert.Equal(t, workload{container: "shop-db"}, names.labels(cgDocker))
		assert.Equal(t, "connected to the cgroups-lookup service of the Agent", names.logs[len(names.logs)-1])
		assert.Len(t, names.logs, 3)
	})

	t.Run("the service does not accept the plugin", func(t *testing.T) {
		peer := newFakePeer(testHost())
		peer.down = fmt.Errorf("%w: authentication failed", errPeerRefused)
		names := newTestNames(peer)

		names.ticks(100, cgDocker)
		assert.Equal(t, workload{}, names.labels(cgDocker))
		assert.Equal(t, 1, peer.connects)
		assert.Len(t, names.logs, 1)
	})

	t.Run("a call fails", func(t *testing.T) {
		peer := newFakePeer(testHost())
		names := newTestNames(peer)
		names.labels(cgDocker)
		names.labels(cgPodWeb)
		names.round(false)
		require.Equal(t, workload{container: "shop-db"}, names.labels(cgDocker))

		// The next call fails. The names stay, and nothing is asked for 30 s.
		renamed := testHost()[cgDocker]
		renamed.name = "shop-db-2"
		peer.set(cgDocker, renamed)
		peer.fail = errors.New("timeout")
		names.labels(cgService)
		names.round(false)
		assert.Equal(t, workload{container: "shop-db"}, names.labels(cgDocker))
		names.ticks(2, cgDocker, cgPodWeb, cgService)
		assert.Equal(t, 2, peer.lookups)
		assert.Equal(t, 1, peer.connects)

		// After the new connection every cgroup is asked for again.
		names.ticks(2, cgDocker, cgPodWeb, cgService)
		assert.Equal(t, 2, peer.connects)
		assert.Equal(t, workload{container: "shop-db-2"}, names.labels(cgDocker))
		assert.Equal(t, 2, peer.timesAsked(cgPodWeb))
		assert.Equal(t, []string{
			"connected to the cgroups-lookup service of the Agent",
			"lost the cgroups-lookup service of the Agent (timeout): the names known so far stay",
			"connected to the cgroups-lookup service of the Agent",
		}, names.logs)
	})
}

func TestCgroupNamesResolver(t *testing.T) {
	peer := newFakePeer(testHost())
	names := newTestNames(peer)
	names.now = time.Now
	names.logf = func(string, ...any) {}
	go names.run()

	// A new cgroup wakes the resolver; it does not wait for its period.
	names.labels(cgDocker)
	require.Eventually(t, func() bool { return names.labels(cgDocker) == workload{container: "shop-db"} },
		newCgroupDelay+5*time.Second, 50*time.Millisecond)
	assert.Equal(t, 1, peer.timesAsked(cgDocker))

	names.close()
}

// startLookupServer runs a cgroups-lookup service that answers from host,
// as cgroups.plugin does, and returns its run directory.
func startLookupServer(t *testing.T, token uint64, host map[string]hostItem) string {
	t.Helper()
	// Not t.TempDir(): the path of a Unix socket is short.
	runDir, err := os.MkdirTemp("/tmp", "nd_prof_")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })

	handler := cgroups_lookup.Handler{Handle: func(req *protocol.CgroupsLookupRequestView, builder *protocol.CgroupsLookupBuilder) bool {
		builder.SetGeneration(7)
		for i := uint32(0); i < req.ItemCount; i++ {
			path, err := req.Item(i)
			if err != nil {
				return false
			}
			item, known := host[path.String()]
			if !known {
				item = hostItem{status: protocol.CgroupLookupUnknownPermanent}
			}
			var labels []struct{ Key, Value []byte }
			for _, label := range item.labels {
				labels = append(labels, struct{ Key, Value []byte }{[]byte(label[0]), []byte(label[1])})
			}
			if item.status != protocol.CgroupLookupKnown {
				item.orchestrator, item.name, labels = 0, "", nil
			}
			if err := builder.Add(item.status, item.orchestrator, path.Bytes(), []byte(item.name), labels); err != nil {
				return false
			}
		}
		return true
	}}
	// The settings of cgroups.plugin, without the shared-memory transports.
	server := cgroups_lookup.NewServer(runDir, cgroupsLookupService, cgroups_lookup.ServerConfig{
		SupportedProfiles: protocol.ProfileBaseline,
		AuthToken:         token,
	}, handler)
	done := make(chan error, 1)
	go func() { done <- server.Run() }()
	t.Cleanup(func() {
		server.Stop()
		<-done
	})
	select {
	case <-server.Listening():
	case <-time.After(10 * time.Second):
		t.Fatal("the lookup server does not listen")
	}
	return runDir
}

// TestNetipcPeer asks a real NetIPC service: the protocol, the transport
// and the decoding of names and labels are the ones of the Agent.
func TestNetipcPeer(t *testing.T) {
	// Any two different tokens: an Agent derives its own from its invocation ID.
	const token, otherToken uint64 = 0x0a1b2c3d4e5f6071, 0x8293a4b5c6d7e8f9
	host := testHost()
	host["/retry"] = hostItem{status: protocol.CgroupLookupUnknownRetryLater}
	long := strings.Repeat("n", maxLabelValue-1) + "é" // the cut would split the last character
	host["/long"] = hostItem{protocol.CgroupLookupKnown, protocol.OrchestratorLxc, long, nil}
	runDir := startLookupServer(t, token, host)

	t.Run("answers", func(t *testing.T) {
		peer := newNetipcPeer(runDir, token)
		defer peer.close()
		require.NoError(t, peer.connect())

		paths := []string{cgService, cgDocker, cgPodWeb, cgPodJob, cgLXC, cgNested, cgUnnamed, "/retry", "/unknown", "/long"}
		got, err := peer.lookup(paths)
		require.NoError(t, err)
		assert.Equal(t, []peerAnswer{
			{final: true},
			{final: true, labels: workload{container: "shop-db"}},
			{final: true, labels: podWeb},
			{final: true, labels: podJob},
			{final: true, labels: workload{container: "build"}},
			{final: true},
			{final: true},
			{final: false},
			{final: true},
			{final: true, labels: workload{container: strings.Repeat("n", maxLabelValue-1)}},
		}, got)
	})

	t.Run("more paths than one request holds", func(t *testing.T) {
		peer := newNetipcPeer(runDir, token)
		defer peer.close()
		require.NoError(t, peer.connect())

		paths := make([]string, lookupBatch)
		want := make([]peerAnswer, lookupBatch)
		for i := range paths {
			paths[i] = fmt.Sprintf("/system.slice/a-service-with-a-long-name-%04d.service/and-a-sub-cgroup", i)
			want[i] = peerAnswer{final: true}
		}
		paths[lookupBatch-1], want[lookupBatch-1] = cgPodWeb, peerAnswer{final: true, labels: podWeb}
		got, err := peer.lookup(paths)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	})

	t.Run("through the cache", func(t *testing.T) {
		names := newTestNames(newNetipcPeer(runDir, token))
		defer names.peer.close()
		for _, cgroup := range []string{cgPodWeb, cgLXCUnit, cgNested, cgService} {
			names.labels(cgroup)
		}
		names.round(false)
		assert.Equal(t, podWeb, names.labels(cgPodWeb))
		assert.Equal(t, workload{container: "build"}, names.labels(cgLXCUnit))
		assert.Equal(t, workload{container: "cluster-worker"}, names.labels(cgNested))
		assert.Equal(t, workload{unit: "example.service"}, names.labels(cgService))
	})

	t.Run("another Agent's token", func(t *testing.T) {
		peer := newNetipcPeer(runDir, otherToken)
		defer peer.close()
		assert.ErrorIs(t, peer.connect(), errPeerRefused)
	})

	t.Run("no service", func(t *testing.T) {
		peer := newNetipcPeer(t.TempDir(), token)
		defer peer.close()
		err := peer.connect()
		require.Error(t, err)
		assert.NotErrorIs(t, err, errPeerRefused)
		_, err = peer.lookup([]string{cgDocker})
		assert.Error(t, err)
	})
}

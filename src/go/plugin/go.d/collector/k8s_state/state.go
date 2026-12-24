// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func newKubeState() *kubeState {
	return &kubeState{
		Mutex:       &sync.Mutex{},
		nodes:       make(map[string]*nodeState),
		pods:        make(map[string]*podState),
		deployments: make(map[string]*deploymentState),
		cronJobs:    make(map[string]*cronJobState),
		jobs:        make(map[string]*jobState),
		pvcs:        make(map[string]*pvcState),
	}
}

type kubeState struct {
	*sync.Mutex
	nodes       map[string]*nodeState
	pods        map[string]*podState
	deployments map[string]*deploymentState
	cronJobs    map[string]*cronJobState
	jobs        map[string]*jobState
	pvcs        map[string]*pvcState
}

type (
	nodeState struct {
		name          string
		unSchedulable bool

		creationTime    time.Time
		allocatableCPU  int64
		allocatableMem  int64
		allocatablePods int64
		conditions      []corev1.NodeCondition

		stats nodeStateStats
	}
	nodeStateStats struct {
		reqCPU   int64
		limitCPU int64
		reqMem   int64
		limitMem int64
		pods     int64

		podsReady               int64
		podsCondPodScheduled    int64
		podsCondPodInitialized  int64
		podsCondContainersReady int64

		podsPhaseRunning   int64
		podsPhaseFailed    int64
		podsPhaseSucceeded int64
		podsPhasePending   int64

		containers, initContainers containerCounts
	}
	containerCounts struct {
		total, running, waiting, terminated int64
	}
)

type podState struct {
	chartLabels metrix.LabelSet
	name        string
	nodeName    string
	namespace   string

	controllerKind string
	controllerName string
	qosClass       string
	creationTime   time.Time
	reqCPU         int64
	reqMem         int64
	limitCPU       int64
	limitMem       int64
	// https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-conditions
	condPodScheduled    corev1.ConditionStatus
	condContainersReady corev1.ConditionStatus
	condPodInitialized  corev1.ConditionStatus
	condPodReady        corev1.ConditionStatus
	// https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-phase
	phase        corev1.PodPhase
	statusReason string

	initContainers map[string]*containerState
	containers     map[string]*containerState
}

type containerState struct {
	chartLabels     metrix.LabelSet
	ready           bool
	restarts        int64
	stateRunning    bool
	stateWaiting    bool
	stateTerminated bool

	waitingReason    string
	terminatedReason string
}

type deploymentState struct {
	name      string
	namespace string

	conditions []appsv1.DeploymentCondition

	creationTime      time.Time
	replicas          int64 // desired
	availableReplicas int64 // current
	readyReplicas     int64
}

type cronJobState struct {
	uid          string
	name         string
	namespace    string
	creationTime time.Time

	suspend            bool
	lastScheduleTime   *time.Time
	lastSuccessfulTime *time.Time
}

type jobState struct {
	uid        string
	cronJobUID string
	conditions []batchv1.JobCondition

	startTime      *time.Time
	completionTime *time.Time
	active         int32
}

type pvcState struct {
	name      string
	namespace string

	// A quantity that is not set is not reported, a Pending PVC has no capacity yet.
	hasRequested bool
	requested    int64 // bytes
	hasCapacity  bool
	capacity     int64 // bytes
}

// capacityShortfall returns unmet requested storage, and false if either quantity is not set.
func (ps pvcState) capacityShortfall() (int64, bool) {
	return max(ps.requested-ps.capacity, 0), ps.hasRequested && ps.hasCapacity
}

// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
)

// clusterState holds the reported part of every watched object. The watches replace the entries while Collect reads
// them, so mu guards all fields.
type clusterState struct {
	mu sync.Mutex

	complete bool // every watch has delivered its initial list

	nodes       map[cache.ObjectName]*nodeState
	pods        map[cache.ObjectName]*podState
	deployments map[cache.ObjectName]*deploymentState
	cronJobs    map[cache.ObjectName]*cronJobState
	jobs        map[cache.ObjectName]*jobState
	pvcs        map[cache.ObjectName]*pvcState
}

func newClusterState() *clusterState {
	return &clusterState{
		nodes:       make(map[cache.ObjectName]*nodeState),
		pods:        make(map[cache.ObjectName]*podState),
		deployments: make(map[cache.ObjectName]*deploymentState),
		cronJobs:    make(map[cache.ObjectName]*cronJobState),
		jobs:        make(map[cache.ObjectName]*jobState),
		pvcs:        make(map[cache.ObjectName]*pvcState),
	}
}

func (s *clusterState) setComplete() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.complete = true
}

// timeOf returns the zero time for a timestamp that is not set.
func timeOf(t *metav1.Time) time.Time {
	if t == nil {
		return time.Time{}
	}
	return t.Time
}

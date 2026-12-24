// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/kubernetes/scheme"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		objects func() []runtime.Object
		want    map[string]float64
	}{
		"node": {
			objects: func() []runtime.Object {
				node := newNode("worker")
				node.CreationTimestamp = *ago(time.Hour)
				node.Spec.Unschedulable = true
				return []runtime.Object{node}
			},
			want: map[string]float64{
				"node_age":            3600,
				"node_pods_available": 10,
				"node_ready":          1,
				"node_schedulability_state:unschedulable": 1,
			},
		},
		"pod": {
			objects: func() []runtime.Object {
				pod := newPod("web", "worker", corev1.PodRunning, corev1.PodScheduled, corev1.PodInitialized)
				pod.CreationTimestamp = *ago(time.Hour)
				pod.Spec.Containers = []corev1.Container{
					newContainer("100m", "1", "100", "1000"),
					newContainer("200m", "2", "200", "2000"),
				}
				pod.Spec.InitContainers = []corev1.Container{newContainer("50m", "250m", "10", "50")}
				pod.Status.Reason = "Evicted"
				pod.Status.InitContainerStatuses = inStates(running(), waiting(""), waiting(""), terminated(""))
				return []runtime.Object{pod}
			},
			want: map[string]float64{
				"pod_age":                         3600,
				"pod_cpu_requests_used":           300,
				"pod_cpu_limits_used":             3000,
				"pod_mem_requests_used":           300,
				"pod_mem_limits_used":             3000,
				"pod_scheduled":                   1,
				"pod_initialized":                 1,
				"pod_containers":                  1,
				"pod_containers_running":          1,
				"pod_init_containers":             4,
				"pod_init_containers_running":     1,
				"pod_init_containers_waiting":     2,
				"pod_init_containers_terminated":  1,
				"pod_phase_state:running":         1,
				"pod_status_reason_state:Evicted": 1,
				"container_ready":                 1,
				"container_state:running":         1,
			},
		},
		"pod with large init containers": {
			objects: func() []runtime.Object {
				pod := newPod("web", "worker", corev1.PodPending)
				pod.Spec.Containers = []corev1.Container{newContainer("100m", "1", "100", "1000")}
				// They run one after the other, so only the larger one counts.
				pod.Spec.InitContainers = []corev1.Container{
					newContainer("500m", "2", "500", "2000"),
					newContainer("400m", "1500m", "400", "1500"),
				}
				pod.Status.ContainerStatuses = nil
				return []runtime.Object{pod}
			},
			want: map[string]float64{
				"pod_cpu_requests_used":   500,
				"pod_cpu_limits_used":     2000,
				"pod_mem_requests_used":   500,
				"pod_mem_limits_used":     2000,
				"pod_phase_state:pending": 1,
			},
		},
		"pod with sidecars": {
			objects: func() []runtime.Object {
				pod := newPod("web", "worker", corev1.PodPending)
				pod.Spec.Containers = []corev1.Container{newContainer("100m", "1", "100", "1000")}
				// The sidecars run together with the container.
				pod.Spec.InitContainers = []corev1.Container{
					newSidecar("10m", "20m", "10", "20"),
					newContainer("50m", "500m", "50", "500"),
					newSidecar("30m", "40m", "30", "40"),
				}
				pod.Status.ContainerStatuses = nil
				return []runtime.Object{pod}
			},
			want: map[string]float64{
				"pod_cpu_requests_used":   140,
				"pod_cpu_limits_used":     1060,
				"pod_mem_requests_used":   140,
				"pod_mem_limits_used":     1060,
				"pod_phase_state:pending": 1,
			},
		},
		"pod with a large init container between sidecars": {
			objects: func() []runtime.Object {
				pod := newPod("web", "worker", corev1.PodPending)
				pod.Spec.Containers = []corev1.Container{newContainer("100m", "1", "100", "1000")}
				// Only the first sidecar runs together with the init container.
				pod.Spec.InitContainers = []corev1.Container{
					newSidecar("10m", "20m", "10", "20"),
					newContainer("500m", "2", "500", "2000"),
					newSidecar("30m", "40m", "30", "40"),
				}
				pod.Status.ContainerStatuses = nil
				return []runtime.Object{pod}
			},
			want: map[string]float64{
				"pod_cpu_requests_used":   510,
				"pod_cpu_limits_used":     2020,
				"pod_mem_requests_used":   510,
				"pod_mem_limits_used":     2020,
				"pod_phase_state:pending": 1,
			},
		},
		"pod with an unknown phase and an unlisted reason": {
			objects: func() []runtime.Object {
				pod := newPod("web", "worker", corev1.PodUnknown, corev1.ContainersReady, corev1.PodReady)
				pod.Status.Reason = "SomethingNew"
				return []runtime.Object{pod}
			},
			want: map[string]float64{
				"pod_ready":                     1,
				"pod_containers_ready":          1,
				"pod_containers":                1,
				"pod_containers_running":        1,
				"container_ready":               1,
				"container_state:running":       1,
				"pod_status_reason_state:Other": 1,
			},
		},
		"pod of a Job": {
			objects: func() []runtime.Object {
				pod := newPod("backup-1", "worker", corev1.PodRunning)
				pod.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: "backup", Controller: new(true)}}
				return []runtime.Object{pod}
			},
			want: map[string]float64{},
		},
		"ignored pod": {
			objects: func() []runtime.Object {
				pod := newPod("web", "worker", corev1.PodRunning)
				pod.Annotations = map[string]string{"netdata.cloud/ignore": "Yes"}
				return []runtime.Object{pod}
			},
			want: map[string]float64{},
		},
		"deployment": {
			objects: func() []runtime.Object {
				deploy := newDeployment("web")
				deploy.CreationTimestamp = *ago(time.Hour)
				deploy.Spec.Replicas = new(int32(5))
				deploy.Status = appsv1.DeploymentStatus{
					Replicas:          4, // a quota does not allow the fifth pod
					AvailableReplicas: 2,
					ReadyReplicas:     3,
					Conditions: []appsv1.DeploymentCondition{
						{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse},
						{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue},
					},
				}
				return []runtime.Object{deploy}
			},
			want: map[string]float64{
				"deployment_age":              3600,
				"deployment_progressing":      1,
				"deployment_replicas_desired": 5,
				"deployment_replicas_current": 2,
				"deployment_replicas_ready":   3,
			},
		},
		"available deployment with a replica failure": {
			objects: func() []runtime.Object {
				deploy := newDeployment("web")
				deploy.Status.Conditions = []appsv1.DeploymentCondition{
					{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionTrue},
					{Type: appsv1.DeploymentReplicaFailure, Status: corev1.ConditionTrue},
				}
				return []runtime.Object{deploy}
			},
			want: map[string]float64{
				"deployment_available":        1,
				"deployment_replica_failure":  1,
				"deployment_replicas_desired": 1,
			},
		},
		"cronjob": {
			objects: func() []runtime.Object {
				cj := newCronJob("backup")
				cj.CreationTimestamp = *ago(24 * time.Hour)
				cj.Status.LastScheduleTime = ago(10 * time.Minute)
				cj.Status.LastSuccessfulTime = ago(20 * time.Minute)
				replaced := newCronJob("backup")
				replaced.UID = "replaced"
				return []runtime.Object{
					cj,
					newJob("completed", cj, completedJob(25*time.Minute, 20*time.Minute)),
					newJob("completed-before", cj, completedJob(90*time.Minute, 80*time.Minute)),
					newJob("completed-first", cj, completedJob(3*time.Hour, 2*time.Hour)),
					newJob("failed", cj, failedJob(batchv1.JobReasonBackoffLimitExceeded, 30*time.Minute)),
					newJob("failed-before", cj, failedJob(batchv1.JobReasonBackoffLimitExceeded, 40*time.Minute)),
					newJob("failed-pod-policy", cj, failedJob(batchv1.JobReasonPodFailurePolicy, 50*time.Minute)),
					newJob("failed-other", cj, failedJob("SomethingNew", 55*time.Minute)),
					newJob("running", cj, runningJob(time.Minute)),
					newJob("suspended", cj, suspendedJob(ago(time.Minute))),
					newJob("suspended-2", cj, suspendedJob(ago(time.Minute))),
					newJob("not-started", cj, suspendedJob(nil)),
					newJob("of-replaced", replaced, runningJob(time.Minute)),
				}
			},
			want: map[string]float64{
				"cronjob_age":                                24 * 3600,
				"cronjob_jobs_completed":                     3,
				"cronjob_jobs_failed":                        4,
				"cronjob_jobs_running":                       1,
				"cronjob_jobs_suspended":                     2,
				"cronjob_jobs_failed_backoff_limit_exceeded": 2,
				"cronjob_jobs_failed_pod_failure_policy":     1,
				"cronjob_last_execution_status:completed":    1,
				"cronjob_last_completion_duration":           300,
				"cronjob_last_completed_time_ago":            1200,
				"cronjob_last_schedule_time_ago":             600,
				"cronjob_suspend_status:enabled":             1,
			},
		},
		"cronjob with a failed last run": {
			objects: func() []runtime.Object {
				cj := newCronJob("backup")
				cj.Spec.Suspend = new(true)
				return []runtime.Object{
					cj,
					newJob("completed", cj, completedJob(25*time.Minute, 20*time.Minute)),
					newJob("failed", cj, failedJob(batchv1.JobReasonDeadlineExceeded, 10*time.Minute)),
				}
			},
			want: map[string]float64{
				"cronjob_jobs_completed":                1,
				"cronjob_jobs_failed":                   1,
				"cronjob_jobs_failed_deadline_exceeded": 1,
				"cronjob_last_execution_status:failed":  1,
				"cronjob_last_completion_duration":      300,
				"cronjob_last_completed_time_ago":       gap,
				"cronjob_last_schedule_time_ago":        gap,
				"cronjob_suspend_status:suspended":      1,
			},
		},
		"cronjob without runs": {
			objects: func() []runtime.Object { return []runtime.Object{newCronJob("backup")} },
			want: map[string]float64{
				"cronjob_last_completion_duration": gap,
				"cronjob_last_completed_time_ago":  gap,
				"cronjob_last_schedule_time_ago":   gap,
				"cronjob_suspend_status:enabled":   1,
			},
		},
		"pvc smaller than requested": {
			objects: func() []runtime.Object { return []runtime.Object{newPVC("default", "data", "10Gi", "8Gi")} },
			want: map[string]float64{
				"pvc_requested":          10 << 30,
				"pvc_capacity":           8 << 30,
				"pvc_capacity_shortfall": 2 << 30,
			},
		},
		"pvc larger than requested": {
			objects: func() []runtime.Object { return []runtime.Object{newPVC("default", "data", "1Gi", "2Gi")} },
			want: map[string]float64{
				"pvc_requested": 1 << 30,
				"pvc_capacity":  2 << 30,
			},
		},
		"pvc short by less than a float64 can tell apart": {
			objects: func() []runtime.Object {
				return []runtime.Object{newPVC("default", "data", "9007199254740993", "9007199254740992")}
			},
			want: map[string]float64{
				"pvc_requested":          1 << 53,
				"pvc_capacity":           1 << 53,
				"pvc_capacity_shortfall": 1,
			},
		},
		"pending pvc": {
			objects: func() []runtime.Object { return []runtime.Object{newPVC("default", "data", "5Gi", "")} },
			want: map[string]float64{
				"pvc_requested":          5 << 30,
				"pvc_capacity":           gap,
				"pvc_capacity_shortfall": gap,
			},
		},
		"pvc without a request": {
			objects: func() []runtime.Object { return []runtime.Object{newPVC("default", "data", "", "5Gi")} },
			want: map[string]float64{
				"pvc_requested":          gap,
				"pvc_capacity":           5 << 30,
				"pvc_capacity_shortfall": gap,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := fake.NewClientset(test.objects()...)
				allowPVCs(client, "list", "watch")
				c := runCollector(t, client)

				assert.Equal(t, test.want, collectSeries(t, c))
			})
		})
	}
}

func TestCollector_Collect_NodeConditions(t *testing.T) {
	tests := map[corev1.NodeConditionType]string{
		corev1.NodeReady:              "node_ready",
		corev1.NodeDiskPressure:       "node_disk_pressure",
		corev1.NodeMemoryPressure:     "node_memory_pressure",
		corev1.NodeNetworkUnavailable: "node_network_unavailable",
		corev1.NodePIDPressure:        "node_pid_pressure",
	}
	for condition, metric := range tests {
		t.Run(string(condition), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				node := newNode("worker")
				node.Status.Conditions = nil
				for other := range tests {
					status := corev1.ConditionUnknown
					if other == condition {
						status = corev1.ConditionTrue
					}
					node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{
						Type:   other,
						Status: status,
					})
				}
				c := runCollector(t, fake.NewClientset(node))

				assert.Equal(t, map[string]float64{
					metric:                                  1,
					"node_pods_available":                   10,
					"node_schedulability_state:schedulable": 1,
				}, collectSeries(t, c))
			})
		})
	}
}

func TestCollector_Collect_NodePods(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		web := newPod("web", "worker", corev1.PodRunning,
			corev1.PodScheduled, corev1.PodInitialized, corev1.ContainersReady, corev1.PodReady)
		web.Spec.Containers = []corev1.Container{newContainer("200m", "500m", "600", "1500")}
		web.Status.ContainerStatuses = inStates(
			running(),
			running(),
			running(),
			waiting(""),
			waiting(""),
			terminated(""),
		)
		web.Status.InitContainerStatuses = inStates(running(), terminated(""), terminated(""))
		notReady := newPod("not-ready", "worker", corev1.PodRunning,
			corev1.PodScheduled, corev1.PodInitialized, corev1.ContainersReady)
		notReady.Spec.Containers = []corev1.Container{newContainer("100m", "400m", "400", "500")}
		ofJob := newPod("backup-1", "worker", corev1.PodRunning, corev1.PodReady)
		ofJob.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Name: "backup", Controller: new(true)}}

		c := runCollector(t, fake.NewClientset(
			newNode("worker"),
			web,
			notReady,
			newPod("starting", "worker", corev1.PodRunning, corev1.PodScheduled, corev1.PodInitialized),
			newPod("pulling", "worker", corev1.PodPending, corev1.PodScheduled),
			newPod("evicted", "worker", corev1.PodFailed),
			newPod("elsewhere", "other", corev1.PodSucceeded),
			newPod("unscheduled", "", corev1.PodPending),
			ofJob,
		))

		assert.Equal(t, map[string]float64{
			"node_ready":                            1,
			"node_schedulability_state:schedulable": 1,
			"node_cpu_requests_utilization":         15 * precision,
			"node_cpu_requests_used":                300,
			"node_cpu_limits_utilization":           45 * precision,
			"node_cpu_limits_used":                  900,
			"node_mem_requests_utilization":         12.5 * precision,
			"node_mem_requests_used":                1000,
			"node_mem_limits_utilization":           25 * precision,
			"node_mem_limits_used":                  2000,
			"node_pods_utilization":                 40 * precision,
			"node_pods_available":                   6,
			"node_pods_allocated":                   4,
			"node_pods_readiness":                   20 * precision,
			"node_pods_ready":                       1,
			"node_pods_unready":                     4,
			"node_pods_scheduled":                   4,
			"node_pods_initialized":                 3,
			"node_pods_containers_ready":            2,
			"node_pods_running":                     3,
			"node_pods_failed":                      1,
			"node_pods_pending":                     1,
			"node_containers":                       10,
			"node_containers_running":               7,
			"node_containers_waiting":               2,
			"node_containers_terminated":            1,
			"node_init_containers":                  3,
			"node_init_containers_running":          1,
			"node_init_containers_terminated":       2,
		}, collectSeries(t, c, "k8s_pod_name", ""))
	})
}

func TestCollector_Collect_NodeAllocationByPodPhase(t *testing.T) {
	allocated := map[string]float64{
		"node_cpu_requests_used": 200,
		"node_cpu_limits_used":   500,
		"node_mem_requests_used": 600,
		"node_mem_limits_used":   1500,
		"node_pods_allocated":    1,
		"node_pods_available":    9,
	}
	free := map[string]float64{
		"node_cpu_requests_used": 0,
		"node_cpu_limits_used":   0,
		"node_mem_requests_used": 0,
		"node_mem_limits_used":   0,
		"node_pods_allocated":    0,
		"node_pods_available":    10,
	}
	// A finished pod stays in the API until it is deleted, but the node no longer reserves anything for it.
	tests := map[corev1.PodPhase]map[string]float64{
		corev1.PodPending:   allocated,
		corev1.PodRunning:   allocated,
		corev1.PodUnknown:   allocated,
		corev1.PodSucceeded: free,
		corev1.PodFailed:    free,
	}
	for phase, want := range tests {
		t.Run(string(phase), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pod := newPod("web", "worker", phase)
				pod.Spec.Containers = []corev1.Container{newContainer("200m", "500m", "600", "1500")}
				c := runCollector(t, fake.NewClientset(newNode("worker"), pod))

				series := collectSeries(t, c, "k8s_pod_name", "")
				got := make(map[string]float64, len(want))
				for name := range want {
					got[name] = series[name]
				}
				assert.Equal(t, want, got)
			})
		})
	}
}

func TestCollector_Collect_Containers(t *testing.T) {
	tests := map[string]struct {
		status corev1.ContainerStatus
		want   map[string]float64
	}{
		"running": {
			status: corev1.ContainerStatus{
				State: running(),
				Ready: true,
			},
			want: map[string]float64{
				"container_ready":         1,
				"container_state:running": 1,
			},
		},
		"waiting": {
			status: corev1.ContainerStatus{
				State:        waiting("CrashLoopBackOff"),
				RestartCount: 3,
			},
			want: map[string]float64{
				"container_restarts":                 3,
				"container_state:waiting":            1,
				"container_waiting_CrashLoopBackOff": 1,
			},
		},
		"waiting for an unlisted reason": {
			status: corev1.ContainerStatus{
				State: waiting("SomethingNew"),
			},
			want: map[string]float64{
				"container_state:waiting": 1,
				"container_waiting_Other": 1,
			},
		},
		"terminated": {
			status: corev1.ContainerStatus{
				State: terminated("OOMKilled"),
			},
			want: map[string]float64{
				"container_state:terminated":     1,
				"container_terminated_OOMKilled": 1,
			},
		},
		"terminated for an unlisted reason": {
			status: corev1.ContainerStatus{
				State: terminated("SomethingNew"),
			},
			want: map[string]float64{
				"container_state:terminated": 1,
				"container_terminated_Other": 1,
			},
		},
		"without a state": {
			want: map[string]float64{},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pod := newPod("web", "worker", corev1.PodRunning)
				test.status.Name = "app"
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{test.status}
				c := runCollector(t, fake.NewClientset(pod))

				assert.Equal(t, test.want, collectSeries(t, c, "k8s_container_name", "app"))
			})
		})
	}
}

func TestCollector_Collect_ObjectUpdates(t *testing.T) {
	tests := map[string]struct {
		cronJob bool // the versions are of a Job of the CronJob "backup"
		// versions are the states of one object over time. Another UID is another object with the same name.
		versions func() []runtime.Object
		want     map[string]float64
	}{
		"node with more capacity": {
			versions: func() []runtime.Object {
				node := newNode("worker")
				node.Status.Allocatable[corev1.ResourcePods] = resource.MustParse("20")
				return []runtime.Object{newNode("worker"), node}
			},
			want: map[string]float64{
				"node_ready":                            1,
				"node_pods_available":                   20,
				"node_schedulability_state:schedulable": 1,
			},
		},
		"pod ignored later": {
			versions: func() []runtime.Object {
				pod := newPod("web", "worker", corev1.PodRunning)
				pod.Annotations = map[string]string{"netdata.cloud/ignore": "true"}
				return []runtime.Object{newPod("web", "worker", corev1.PodRunning), pod}
			},
			want: map[string]float64{},
		},
		"container keeps its last reasons": {
			versions: func() []runtime.Object {
				return []runtime.Object{
					newPodInState("uid", terminated("OOMKilled")),
					newPodInState("uid", waiting("CrashLoopBackOff")),
					newPodInState("uid", running()),
				}
			},
			want: map[string]float64{
				"pod_containers":                     1,
				"pod_containers_running":             1,
				"pod_phase_state:running":            1,
				"container_state:running":            1,
				"container_waiting_CrashLoopBackOff": 1,
				"container_terminated_OOMKilled":     1,
			},
		},
		"container of a replaced pod has no reasons": {
			versions: func() []runtime.Object {
				return []runtime.Object{
					newPodInState("old", waiting("CrashLoopBackOff")),
					newPodInState("new", running()),
				}
			},
			want: map[string]float64{
				"pod_containers":          1,
				"pod_containers_running":  1,
				"pod_phase_state:running": 1,
				"container_state:running": 1,
			},
		},
		"suspended job keeps its start time": {
			cronJob: true,
			versions: func() []runtime.Object {
				return []runtime.Object{
					newJob("backup-1", newCronJob("backup"), runningJob(time.Minute)),
					newJob("backup-1", newCronJob("backup"), suspendedJob(nil)),
				}
			},
			want: map[string]float64{
				"cronjob_jobs_suspended":           1,
				"cronjob_last_completion_duration": gap,
				"cronjob_last_completed_time_ago":  gap,
				"cronjob_last_schedule_time_ago":   gap,
				"cronjob_suspend_status:enabled":   1,
			},
		},
		"replaced job has not started": {
			cronJob: true,
			versions: func() []runtime.Object {
				replaced := newJob("backup-1", newCronJob("backup"), suspendedJob(nil))
				replaced.UID = "new"
				return []runtime.Object{newJob("backup-1", newCronJob("backup"), runningJob(time.Minute)), replaced}
			},
			want: map[string]float64{
				"cronjob_last_completion_duration": gap,
				"cronjob_last_completed_time_ago":  gap,
				"cronjob_last_schedule_time_ago":   gap,
				"cronjob_suspend_status:enabled":   1,
			},
		},
		"bound pvc": {
			versions: func() []runtime.Object {
				return []runtime.Object{newPVC("default", "data", "1Gi", ""), newPVC("default", "data", "1Gi", "1Gi")}
			},
			want: map[string]float64{
				"pvc_requested": 1 << 30,
				"pvc_capacity":  1 << 30,
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				versions := test.versions()
				client := fake.NewClientset(versions[0])
				if test.cronJob {
					require.NoError(t, client.Tracker().Add(newCronJob("backup")))
				}
				allowPVCs(client, "list", "watch")
				c := runCollector(t, client)

				for _, obj := range versions[1:] {
					updateObject(t, client, obj)
				}

				assert.Equal(t, test.want, collectSeries(t, c))
			})
		})
	}
}

func TestCollector_Collect_DeletedObjects(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cronJob := newCronJob("backup")
		objects := []runtime.Object{
			newNode("worker"),
			newPod("web", "worker", corev1.PodRunning),
			newDeployment("web"),
			cronJob,
			newJob("backup-1", cronJob, runningJob(time.Minute)),
			newPVC("default", "data", "1Gi", "1Gi"),
		}
		client := fake.NewClientset(objects...)
		allowPVCs(client, "list", "watch")
		c := runCollector(t, client)
		require.NotEmpty(t, collectSeries(t, c))

		for _, obj := range objects {
			gvr, meta := resourceOf(t, obj)
			require.NoError(t, client.Tracker().Delete(gvr, meta.GetNamespace(), meta.GetName()))
		}
		synctest.Wait()

		assert.Empty(t, collectSeries(t, c))
	})
}

// gap marks a value that is not available. No metric is negative.
const gap = -1

// collectSeries runs a collection and returns the values other than zero by metric name, with the state appended for
// state sets. Pairs of label names and values select the series: an empty value selects series without the label.
func collectSeries(t *testing.T, c *Collector, labelPairs ...string) map[string]float64 {
	t.Helper()
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	reader := c.MetricStore().Read(metrix.ReadFlatten())
	series := make(map[string]float64)
	reader.ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		for i := 0; i < len(labelPairs); i += 2 {
			if got, _ := labels.Get(labelPairs[i]); got != labelPairs[i+1] {
				return
			}
		}
		if state, ok := labels.Get(name); ok {
			name += ":" + state
		}
		if math.IsNaN(value) {
			value = gap
		}
		if value != 0 {
			assert.NotContains(t, series, name, "more than one series is selected")
			series[name] = value
		}
	})
	return series
}

func newPodInState(uid types.UID, state corev1.ContainerState) *corev1.Pod {
	pod := newPod("web", "worker", corev1.PodRunning)
	pod.UID = uid
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "app", State: state}}
	return pod
}

func updateObject(t *testing.T, client *fake.Clientset, obj runtime.Object) {
	t.Helper()
	gvr, meta := resourceOf(t, obj)
	require.NoError(t, client.Tracker().Update(gvr, obj, meta.GetNamespace()))
	synctest.Wait()
}

func resourceOf(t *testing.T, obj runtime.Object) (schema.GroupVersionResource, metav1.Object) {
	t.Helper()
	gvks, _, err := scheme.Scheme.ObjectKinds(obj)
	require.NoError(t, err)
	gvr, _ := meta.UnsafeGuessKindToResource(gvks[0])
	accessor, err := meta.Accessor(obj)
	require.NoError(t, err)
	return gvr, accessor
}

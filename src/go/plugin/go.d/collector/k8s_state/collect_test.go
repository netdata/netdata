// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"context"
	"math"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func startCollector(t *testing.T, client kubernetes.Interface) (*Collector, *chartengine.Engine) {
	t.Helper()
	creator, ok := collectorapi.DefaultRegistry.Lookup("k8s_state")
	require.True(t, ok)
	require.NotNil(t, creator.CreateV2)
	c := creator.CreateV2().(*Collector)
	c.newKubeClient = func() (kubernetes.Interface, error) { return client, nil }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)
	require.Empty(t, collecttest.CollectPlan(t, c, engine).Actions)
	time.Sleep(c.initDelay)
	return c, engine
}

// sample reads a single series, failing if the labels select more than one resource.
func sample(t *testing.T, c *Collector, name string, match metrix.Labels) float64 {
	t.Helper()
	var values []float64
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachByName(name, func(labels metrix.LabelView, v float64) {
		for key, want := range match {
			if got, ok := labels.Get(key); !ok || got != want {
				return
			}
		}
		values = append(values, v)
	})
	require.Len(t, values, 1, "%s %v", name, match)
	return values[0]
}

func TestCollector_Collect(t *testing.T) {
	stubClusterMetadata(t)
	synctest.Test(t, func(t *testing.T) {
		node := newNode("worker")
		node.Spec.Unschedulable = true
		node.Status.Conditions = append(
			node.Status.Conditions,
			corev1.NodeCondition{
				Type:   "Custom",
				Status: corev1.ConditionTrue,
			},
		)
		pod := newPod(node.Name, "web")
		pod.Status.QOSClass = corev1.PodQOSBurstable
		pod.OwnerReferences = []metav1.OwnerReference{{Kind: "ReplicaSet", Name: "web-1", Controller: new(true)}}
		pod.Status.ContainerStatuses[0].State = corev1.ContainerState{
			Waiting: &corev1.ContainerStateWaiting{
				Reason: "ImagePullBackOff",
			},
		}
		pod.Status.ContainerStatuses[0].RestartCount = 3
		pod.Status.ContainerStatuses[1].State = corev1.ContainerState{
			Terminated: &corev1.ContainerStateTerminated{
				Reason: "OOMKilled",
			},
		}
		pod.Status.Reason = "UnknownReason"
		skipped := newPod(node.Name, "job-pod")
		skipped.OwnerReferences = []metav1.OwnerReference{{Kind: "Job", Controller: new(true)}}
		ignored := newPod(node.Name, "ignored")
		ignored.Annotations = map[string]string{"netdata.cloud/ignore": "yes"}
		client := fake.NewClientset(
			node,
			pod,
			skipped,
			ignored,
			newDeployment("web"),
			prepareCronJob("nightly"),
			newPVC("vol", "1Gi", "1Gi"),
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "kube-system",
					UID:  "cluster",
				},
			},
		)
		allowPVCAccess(client, "list", "watch")
		c, engine := startCollector(t, client)
		plan := collecttest.CollectPlan(t, c, engine)
		require.NotEmpty(t, plan.Actions)
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		for _, act := range plan.Actions {
			create, ok := act.(chartengine.CreateChartAction)
			if !ok {
				continue
			}
			labels := create.Labels
			assert.Equal(t, "cluster", labels["k8s_cluster_id"])
			if _, ok := labels["k8s_pod_name"]; ok {
				want := map[string]string{
					"k8s_cluster_id":      "cluster",
					"k8s_cluster_name":    "",
					"k8s_namespace":       pod.Namespace,
					"k8s_pod_name":        pod.Name,
					"k8s_node_name":       node.Name,
					"k8s_qos_class":       "burstable",
					"k8s_controller_kind": "ReplicaSet",
					"k8s_controller_name": "web-1",
				}
				if name, ok := labels["k8s_container_name"]; ok {
					assert.Contains(t, []string{"container1", "container2"}, name)
					want["k8s_container_name"] = name
				}
				assert.Equal(t, want, labels)
			}
		}
		for name, want := range map[string]float64{
			"node_age":                        10,
			"node_pods_allocated":             1,
			"node_pods_available":             109,
			"node_pods_readiness":             100000,
			"node_cpu_requests_used":          200,
			"node_cpu_limits_used":            400,
			"node_mem_requests_used":          200 << 20,
			"node_mem_limits_used":            400 << 20,
			"node_cpu_requests_utilization":   5714,
			"node_mem_limits_utilization":     11428,
			"node_pods_utilization":           909,
			"node_ready":                      1,
			"node_network_unavailable":        0,
			"node_pods_ready":                 1,
			"node_pods_scheduled":             1,
			"node_pods_running":               1,
			"node_containers":                 2,
			"node_containers_waiting":         1,
			"node_containers_terminated":      1,
			"node_init_containers_terminated": 1,
			"pod_age":                         10,
			"pod_cpu_requests_used":           200,
			"pod_mem_limits_used":             400 << 20,
			"pod_ready":                       1,
			"pod_containers_ready":            1,
			"pod_containers":                  2,
			"pod_init_containers":             1,
			"pod_containers_waiting":          1,
			"pod_containers_terminated":       1,
			"deployment_available":            1,
			"deployment_progressing":          1,
			"deployment_replica_failure":      1,
			"deployment_current":              1,
			"deployment_desired":              2,
			"deployment_ready":                3,
		} {
			assert.Equal(t, want, sample(t, c, name, nil), name)
		}
		assert.Equal(
			t,
			1.0,
			sample(t, c, "node_schedulability_state", metrix.Labels{
				"node_schedulability_state": "unschedulable",
			}),
		)
		assert.Equal(t, 1.0, sample(t, c, "pod_phase_state", metrix.Labels{
			"pod_phase_state": "running",
		}))
		assert.Equal(t, 1.0, sample(t, c, "pod_reason_state", metrix.Labels{
			"pod_reason_state": "Other",
		}))
		for name, want := range map[string]float64{
			"container_restarts": 3,
			"container_ready":    1, "container_waiting_ImagePullBackOff": 1, "container_waiting_Other": 0, "container_terminated_OOMKilled": 0} {
			assert.Equal(t, want, sample(t, c, name, metrix.Labels{
				"k8s_container_name": "container1",
			}), name)
		}
		assert.Equal(
			t,
			1.0,
			sample(t, c, "container_terminated_OOMKilled", metrix.Labels{
				"k8s_container_name": "container2",
			}),
		)
	})
}

func TestCollector_Collect_InitialDelay(t *testing.T) {
	stubClusterMetadata(t)
	synctest.Test(t, func(t *testing.T) {
		c := New()
		c.newKubeClient = func() (kubernetes.Interface, error) { return fake.NewClientset(newNode("worker")), nil }
		require.NoError(t, c.Init(t.Context()))
		defer c.Cleanup(context.Background())
		engine := collecttest.NewChartEngine(t, c)
		require.Empty(t, collecttest.CollectPlan(t, c, engine).Actions)
		time.Sleep(10*time.Second - time.Nanosecond)
		require.True(t, c.discoverer.ready())
		require.Empty(t, collecttest.CollectPlan(t, c, engine).Actions)
		time.Sleep(time.Nanosecond)
		require.NotEmpty(t, collecttest.CollectPlan(t, c, engine).Actions)
	})
}

func TestCollector_Collect_Failure(t *testing.T) {
	c := New()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.ErrorContains(t, c.Collect(t.Context()), "not initialized")
	cycle.AbortCycle()
	assert.Equal(t, metrix.CollectStatusFailed, c.MetricStore().Read().CollectMeta().LastAttemptStatus)
}

func TestCollector_Collect_CronJobs(t *testing.T) {
	stubClusterMetadata(t)
	synctest.Test(t, func(t *testing.T) {
		cj := prepareCronJob("nightly")
		unused := prepareCronJob("never")
		unused.Spec.Suspend = new(true)
		unused.Status = batchv1.CronJobStatus{}
		failed := prepareCronJobFailedJob("failed", cj)
		complete := prepareCronJobCompleteJob("complete", cj)
		old := prepareCronJob("nightly")
		old.UID = "old"
		client := fake.NewClientset(
			cj,
			unused,
			complete,
			failed,
			prepareCronJobRunningJob("active", cj),
			prepareCronJobRunningJob(
				"orphan",
				old,
			),
			prepareCronJobNotStartedJob("new", cj),
			prepareCronJobSuspendedJob("paused", cj),
		)
		c, engine := startCollector(t, client)
		collecttest.CollectPlan(t, c, engine)
		labels := metrix.Labels{
			"k8s_cronjob_name": cj.Name,
		}
		for name, want := range map[string]float64{
			"cronjob_age":                      10,
			"cronjob_completed":                1,
			"cronjob_failed":                   1,
			"cronjob_running":                  1,
			"cronjob_suspended":                1,
			"cronjob_deadline_exceeded":        1,
			"cronjob_last_completion_duration": 60,
			"cronjob_last_completed_time_ago":  70,
			"cronjob_last_schedule_time_ago":   130,
		} {
			assert.Equal(t, want, sample(t, c, name, labels), name)
		}
		failure := metrix.Labels{
			"k8s_cronjob_name":              cj.Name,
			"cronjob_last_execution_status": "failed",
		}
		assert.Zero(t, sample(t, c, "cronjob_last_execution_status", failure))
		assert.Equal(t, 1.0, sample(t, c, "cronjob_suspend_status", metrix.Labels{
			"k8s_cronjob_name":       unused.Name,
			"cronjob_suspend_status": "suspended",
		}))
		for _, name := range []string{"cronjob_last_completion_duration", "cronjob_last_completed_time_ago", "cronjob_last_schedule_time_ago"} {
			assert.True(t, math.IsNaN(sample(t, c, name, metrix.Labels{
				"k8s_cronjob_name": unused.Name,
			})), name)
		}
		failed.Status.Conditions[0].LastTransitionTime = metav1.Now()
		_, err := client.BatchV1().Jobs(cj.Namespace).Update(t.Context(), failed, metav1.UpdateOptions{})
		require.NoError(t, err)
		synctest.Wait()
		collecttest.CollectPlan(t, c, engine)
		assert.Equal(t, 1.0, sample(t, c, "cronjob_last_execution_status", failure))
		assert.Equal(t, 60.0, sample(t, c, "cronjob_last_completion_duration", labels))
		require.NoError(
			t,
			client.BatchV1().Jobs(cj.Namespace).Delete(t.Context(), complete.Name, metav1.DeleteOptions{}),
		)
		synctest.Wait()
		collecttest.CollectPlan(t, c, engine)
		assert.True(t, math.IsNaN(sample(t, c, "cronjob_last_completion_duration", labels)))
	})
}

func TestCollector_Collect_JobSuspension(t *testing.T) {
	stubClusterMetadata(t)
	synctest.Test(t, func(t *testing.T) {
		cj := prepareCronJob("nightly")
		running := prepareCronJobRunningJob("active", cj)
		unstarted := prepareCronJobSuspendedJob("new", cj)
		unstarted.Status.StartTime = nil
		client := fake.NewClientset(cj, running, unstarted)
		c, engine := startCollector(t, client)
		collecttest.CollectPlan(t, c, engine)
		assert.Equal(t, 1.0, sample(t, c, "cronjob_running", nil))
		assert.Zero(t, sample(t, c, "cronjob_suspended", nil))

		jobs := client.BatchV1().Jobs(cj.Namespace)
		paused := prepareCronJobSuspendedJob(running.Name, cj)
		paused.Status.StartTime = nil
		_, err := jobs.Update(t.Context(), paused, metav1.UpdateOptions{})
		require.NoError(t, err)
		synctest.Wait()
		collecttest.CollectPlan(t, c, engine)
		assert.Zero(t, sample(t, c, "cronjob_running", nil))
		assert.Equal(t, 1.0, sample(t, c, "cronjob_suspended", nil))

		// The informer can coalesce a delete and recreation into one update for the same key.
		replacement := paused.DeepCopy()
		replacement.UID = "replacement"
		_, err = jobs.Update(t.Context(), replacement, metav1.UpdateOptions{})
		require.NoError(t, err)
		synctest.Wait()
		collecttest.CollectPlan(t, c, engine)
		assert.Zero(t, sample(t, c, "cronjob_suspended", nil))
	})
}

// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"math"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_Collect_PVCStorage(t *testing.T) {
	stubClusterMetadata(t)
	tests := map[string]struct {
		requested, capacity                        string
		wantRequested, wantCapacity, wantShortfall float64
	}{
		"equal":                 {"21474836481", "21474836481", 21474836481, 21474836481, 0},
		"short by one byte":     {"21474836481", "20Gi", 21474836481, 20 << 30, 1},
		"above float precision": {"9007199254740993", "9007199254740992", 1 << 53, 1 << 53, 1},
		"larger capacity":       {"1Gi", "2Gi", 1 << 30, 2 << 30, 0},
		"pending":               {"5Gi", "", 5 << 30, math.NaN(), math.NaN()},
		"no request":            {"", "1Gi", math.NaN(), 1 << 30, math.NaN()},
		"max requested":         {"9223372036854775807", "1", math.MaxInt64, 1, math.MaxInt64 - 1},
		"max capacity":          {"1", "9223372036854775807", 1, math.MaxInt64, 0},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := fake.NewClientset(newPVC("data", tc.requested, tc.capacity))
				allowPVCAccess(client, "list", "watch")
				c, engine := startCollector(t, client)
				collecttest.CollectPlan(t, c, engine)
				for key, want := range map[string]float64{
					"pvc_requested":          tc.wantRequested,
					"pvc_capacity":           tc.wantCapacity,
					"pvc_capacity_shortfall": tc.wantShortfall,
				} {
					got := sample(t, c, key, nil)
					if math.IsNaN(want) {
						assert.True(t, math.IsNaN(got), key)
					} else {
						assert.Equal(t, want, got, key)
					}
				}
			})
		})
	}
}

func TestCollector_Collect_PVCLifecycle(t *testing.T) {
	stubClusterMetadata(t)
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		client := fake.NewClientset(newPVC("data", "8Gi", "8Gi"))
		allowPVCAccess(client, "list", "watch")
		pvcs := client.CoreV1().PersistentVolumeClaims(corev1.NamespaceDefault)
		c, engine := startCollector(t, client)
		first := collecttest.CollectPlan(t, c, engine)
		ids := map[string]bool{}
		for _, act := range first.Actions {
			if a, ok := act.(chartengine.CreateChartAction); ok {
				ids[a.ChartID] = true
			}
		}
		require.NotEmpty(t, ids)
		update := func(requested, capacity string) {
			t.Helper()
			_, err := pvcs.Update(ctx, newPVC("data", requested, capacity), metav1.UpdateOptions{})
			require.NoError(t, err)
			synctest.Wait()
		}
		check := func(wantShortfall float64, wantGaps int) {
			t.Helper()
			plan := collecttest.CollectPlan(t, c, engine)
			updated := map[string]bool{}
			gaps := 0
			for _, act := range plan.Actions {
				a, ok := act.(chartengine.UpdateChartAction)
				require.True(t, ok, "unexpected action %T", act)
				updated[a.ChartID] = true
				for _, v := range a.Values {
					if v.IsEmpty {
						gaps++
					}
				}
			}
			assert.Equal(t, ids, updated)
			assert.Equal(t, wantGaps, gaps)
			if wantGaps == 0 {
				assert.Equal(t, wantShortfall, sample(t, c, "pvc_capacity_shortfall", nil))
			}
		}
		update("10Gi", "8Gi")
		check(2<<30, 0)
		check(2<<30, 0)
		update("10Gi", "10Gi")
		check(0, 0)
		update("10Gi", "")
		for range 12 {
			check(math.NaN(), 2)
		}
		update("10Gi", "10Gi")
		check(0, 0)
		// Re-creation between polls keeps the same identities with the new values.
		require.NoError(t, pvcs.Delete(ctx, "data", metav1.DeleteOptions{}))
		synctest.Wait()
		_, err := pvcs.Create(ctx, newPVC("data", "20Gi", "4Gi"), metav1.CreateOptions{})
		require.NoError(t, err)
		synctest.Wait()
		check(16<<30, 0)

		require.NoError(t, pvcs.Delete(ctx, "data", metav1.DeleteOptions{}))
		synctest.Wait()
		removed := map[string]bool{}
		for _, act := range collecttest.CollectPlan(t, c, engine).Actions {
			if a, ok := act.(chartengine.RemoveChartAction); ok {
				removed[a.ChartID] = true
			}
		}
		assert.Equal(t, ids, removed)
		for range 12 {
			require.Empty(t, collecttest.CollectPlan(t, c, engine).Actions)
		}
		_, err = pvcs.Create(ctx, newPVC("data", "20Gi", "20Gi"), metav1.CreateOptions{})
		require.NoError(t, err)
		synctest.Wait()
		recreated := map[string]bool{}
		for _, act := range collecttest.CollectPlan(t, c, engine).Actions {
			if a, ok := act.(chartengine.CreateChartAction); ok {
				recreated[a.ChartID] = true
			}
		}
		assert.Equal(t, ids, recreated)
		assert.Equal(t, float64(20<<30), sample(t, c, "pvc_capacity", nil))
	})
}

func TestCollector_Collect_PVCAccessDenied(t *testing.T) {
	stubClusterMetadata(t)
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewClientset(newDeployment("app"), newPVC("vol", "1Gi", "1Gi"))
		allowPVCAccess(client)
		forbidPVCs(client)
		c, engine := startCollector(t, client)
		collecttest.CollectPlan(t, c, engine)
		assert.Equal(t, 1.0, sample(t, c, "deployment_available", nil))
		for _, a := range client.Actions() {
			assert.NotEqual(t, "persistentvolumeclaims", a.GetResource().Resource)
		}
	})
}

func TestCollector_Collect_PodScheduling(t *testing.T) {
	stubClusterMetadata(t)
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewClientset(newNode("worker"), newNode("other"), newPod("other", "x-10"))
		c, engine := startCollector(t, client)
		collecttest.CollectPlan(t, c, engine)
		pods := client.CoreV1().Pods(corev1.NamespaceDefault)
		_, err := pods.Create(t.Context(), newPod("", "x-1"), metav1.CreateOptions{})
		require.NoError(t, err)
		synctest.Wait()
		want := map[string]bool{}
		for _, act := range collecttest.CollectPlan(t, c, engine).Actions {
			if a, ok := act.(chartengine.CreateChartAction); ok {
				assert.Equal(t, "x-1", a.Labels["k8s_pod_name"])
				assert.Contains(t, a.Labels, "k8s_node_name")
				assert.Empty(t, a.Labels["k8s_node_name"])
				want[a.ChartID] = true
			}
		}
		require.NotEmpty(t, want)
		_, err = pods.Update(t.Context(), newPod("worker", "x-1"), metav1.UpdateOptions{})
		require.NoError(t, err)
		synctest.Wait()
		got := map[string]bool{}
		for _, act := range collecttest.CollectPlan(t, c, engine).Actions {
			switch a := act.(type) {
			case chartengine.UpdateChartLabelsAction:
				assert.Equal(t, "worker", a.Labels["k8s_node_name"])
				assert.Equal(t, "x-1", a.Labels["k8s_pod_name"])
				got[a.ChartID] = true
			case chartengine.UpdateChartAction:
			default:
				t.Fatalf("unexpected action %T on scheduling", act)
			}
		}
		assert.Equal(t, want, got)
		assert.Equal(t, 1.0, sample(t, c, "node_pods_allocated", metrix.Labels{
			"k8s_node_name": "worker",
		}))
		require.NoError(t, pods.Delete(t.Context(), "x-1", metav1.DeleteOptions{}))
		synctest.Wait()
		collecttest.CollectPlan(t, c, engine)
		assert.Zero(t, sample(t, c, "node_pods_allocated", metrix.Labels{
			"k8s_node_name": "worker",
		}))
	})
}

// Compare each object's contexts against a sibling with a distinct ID. Chart coverage alone
// cannot detect routes lost when one chart's ID collides with another's.
func TestCollector_Collect_ResourceIdentity(t *testing.T) {
	stubClusterMetadata(t)
	synctest.Test(t, func(t *testing.T) {
		objects := func(name string) []runtime.Object {
			return []runtime.Object{
				newNode(name),
				newPod("worker", name),
				newDeployment(name),
				prepareCronJob(name),
				newPVC(name, "10Gi", "8Gi"),
			}
		}
		var all []runtime.Object
		for _, name := range []string{"x-1", "x-10", "state.x-1", "state-x-1"} {
			all = append(all, objects(name)...)
		}
		// With prefix-overlapping IDs, this pod would lose a chart to the state chart of default/x-1.
		otherPod := newPod("worker", "default.x-1")
		otherPod.Namespace = "state"
		all = append(all, otherPod)
		// "default"/"x-1" and "shortfall"/"default.x-1" also exercise the PVC capacity/shortfall base IDs.
		all = append(
			all,
			newPVCInNamespace("shortfall", "default.x-1", "4Gi", "10Gi"),
			newPVCInNamespace("team", "x-1", "1Gi", "1Gi"),
		)
		client := fake.NewClientset(all...)
		allowPVCAccess(client, "list", "watch")
		c, engine := startCollector(t, client)
		plan := collecttest.CollectPlan(t, c, engine)
		type identity struct{ namespace, name, container, kind string }
		charts := map[identity]map[string]bool{}
		remove := map[string]bool{}
		keep := map[string]bool{}
		for _, act := range plan.Actions {
			a, ok := act.(chartengine.CreateChartAction)
			if !ok {
				continue
			}
			l := a.Labels
			id := identity{
				namespace: l["k8s_namespace"],
				container: l["k8s_container_name"],
			}
			for _, key := range []string{"k8s_pod_name", "k8s_pvc_name", "k8s_cronjob_name", "k8s_deployment_name", "k8s_node_name"} {
				if name, ok := l[key]; ok {
					id.kind, id.name = key, name
					break
				}
			}
			require.NotEmpty(t, id.name)
			if charts[id] == nil {
				charts[id] = map[string]bool{}
			}
			charts[id][a.Meta.Context] = true
			if id.name == "x-1" && id.namespace != "team" {
				remove[a.ChartID] = true
			} else {
				keep[a.ChartID] = true
			}
		}
		require.NotEmpty(t, remove)
		for _, key := range []string{"k8s_node_name", "k8s_pod_name", "k8s_deployment_name", "k8s_cronjob_name", "k8s_pvc_name"} {
			id := identity{
				kind:      key,
				namespace: corev1.NamespaceDefault,
				name:      "x-10",
			}
			if key == "k8s_node_name" {
				id.namespace = ""
			}
			want := charts[id]
			require.NotEmpty(t, want)
			for _, name := range []string{"x-1", "state.x-1", "state-x-1"} {
				id.name = name
				assert.Equal(t, want, charts[id], "%v", id)
			}
			if key == "k8s_pod_name" {
				id.namespace, id.name = "state", "default.x-1"
				assert.Equal(t, want, charts[id])
			}
			if key == "k8s_pvc_name" {
				for ns, name := range map[string]string{
					"team":      "x-1",
					"shortfall": "default.x-1",
				} {
					id.namespace, id.name = ns, name
					assert.Equal(t, want, charts[id], "%v", id)
				}
			}
		}
		var total float64
		c.MetricStore().
			Read(metrix.ReadFlatten()).
			ForEachByName("pvc_capacity_shortfall", func(_ metrix.LabelView, v float64) { total += v })
		assert.Equal(t, float64(8<<30), total)
		ns := corev1.NamespaceDefault
		ctx := t.Context()
		opts := metav1.DeleteOptions{}
		require.NoError(t, client.CoreV1().Nodes().Delete(ctx, "x-1", opts))
		require.NoError(t, client.CoreV1().Pods(ns).Delete(ctx, "x-1", opts))
		require.NoError(t, client.AppsV1().Deployments(ns).Delete(ctx, "x-1", opts))
		require.NoError(t, client.BatchV1().CronJobs(ns).Delete(ctx, "x-1", opts))
		require.NoError(t, client.CoreV1().PersistentVolumeClaims(ns).Delete(ctx, "x-1", opts))
		synctest.Wait()
		removed := map[string]bool{}
		updated := map[string]bool{}
		for _, act := range collecttest.CollectPlan(t, c, engine).Actions {
			switch a := act.(type) {
			case chartengine.RemoveChartAction:
				removed[a.ChartID] = true
			case chartengine.UpdateChartAction:
				updated[a.ChartID] = true
			}
		}
		assert.Equal(t, remove, removed)
		assert.Equal(t, keep, updated)
	})
}

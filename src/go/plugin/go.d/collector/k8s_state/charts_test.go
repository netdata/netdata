// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"maps"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCharts_Labels(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pod := newPod("web-1", "worker", corev1.PodRunning)
		pod.OwnerReferences = []metav1.OwnerReference{
			{Kind: "Other", Name: "other"},
			{Kind: "ReplicaSet", Name: "web", Controller: new(true)},
		}
		client := fake.NewClientset(
			&corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{
					Name: "kube-system",
					UID:  "cluster-uid",
				},
			},
			newNode("worker"),
			pod,
			newDeployment("web"),
			newCronJob("backup"),
			newPVC("default", "data", "1Gi", "1Gi"),
		)
		allowPVCs(client, "list", "watch")
		c := runCollector(t, client)

		charts := createdCharts(collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)))
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

		podLabels := map[string]string{
			"k8s_namespace":       "default",
			"k8s_pod_name":        "web-1",
			"k8s_node_name":       "worker",
			"k8s_qos_class":       "burstable",
			"k8s_controller_kind": "ReplicaSet",
			"k8s_controller_name": "web",
		}
		containerLabels := maps.Clone(podLabels)
		containerLabels["k8s_container_name"] = "app"
		want := map[string]map[string]string{
			"node":       {"k8s_node_name": "worker"},
			"pod":        podLabels,
			"container":  containerLabels,
			"deployment": {"k8s_namespace": "default", "k8s_deployment_name": "web"},
			"cronjob":    {"k8s_namespace": "default", "k8s_cronjob_name": "backup"},
			"pvc":        {"k8s_namespace": "default", "k8s_pvc_name": "data"},
		}
		kinds := make(map[string]bool)
		for _, chart := range charts {
			kind := objectKind(chart)
			kinds[kind] = true
			wantLabels := maps.Clone(want[kind])
			wantLabels["k8s_cluster_id"] = "cluster-uid"
			wantLabels["k8s_cluster_name"] = ""
			assert.Equal(t, wantLabels, chart.Labels, chart.Meta.Context)
		}
		assert.Len(t, kinds, len(want))
	})
}

// Object names may contain the separators of a chart ID, so two objects must not end up with one ID.
func TestCharts_SimilarNames(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var objects []runtime.Object
		for _, name := range []string{"x-1", "x-10", "state.x-1", "state-x-1"} {
			objects = append(objects,
				newNode(name),
				newPod(name, "worker", corev1.PodRunning),
				newDeployment(name),
				newCronJob(name),
				newPVC("default", name, "10Gi", "8Gi"),
			)
		}
		otherNamespace := newPod("default.x-1", "worker", corev1.PodRunning)
		otherNamespace.Namespace = "state"
		objects = append(objects,
			otherNamespace,
			newPVC("shortfall", "default.x-1", "4Gi", "10Gi"),
			newPVC("team", "x-1", "1Gi", "1Gi"),
		)
		client := fake.NewClientset(objects...)
		allowPVCs(client, "list", "watch")
		c := runCollector(t, client)

		chartsPerContext := make(map[string]map[string]int)
		for _, chart := range createdCharts(collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))) {
			kind := objectKind(chart)
			if chartsPerContext[kind] == nil {
				chartsPerContext[kind] = make(map[string]int)
			}
			chartsPerContext[kind][chart.Meta.Context]++
		}

		objectsPerKind := map[string]int{"node": 4, "pod": 5, "container": 5, "deployment": 4, "cronjob": 4, "pvc": 6}
		require.Len(t, chartsPerContext, len(objectsPerKind))
		for kind, contexts := range chartsPerContext {
			for context, n := range contexts {
				assert.Equal(t, objectsPerKind[kind], n, context)
			}
		}
	})
}

func TestCharts_ScheduledPodKeepsCharts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := fake.NewClientset(newPod("web", "", corev1.PodPending))
		c := runCollector(t, client)
		engine := collecttest.NewChartEngine(t, c)
		created := createdCharts(collecttest.CollectPlan(t, c, engine))
		require.NotEmpty(t, created)

		updateObject(t, client, newPod("web", "worker", corev1.PodPending))

		relabeled := 0
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			switch action := action.(type) {
			case chartengine.UpdateChartLabelsAction:
				assert.Equal(t, "worker", action.Labels["k8s_node_name"])
				relabeled++
			case chartengine.UpdateChartAction:
			default:
				assert.Fail(t, "the charts are replaced", "%T", action)
			}
		}
		assert.Equal(t, len(created), relabeled)
	})
}

func createdCharts(plan chartengine.Plan) []chartengine.CreateChartAction {
	var charts []chartengine.CreateChartAction
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			charts = append(charts, create)
		}
	}
	return charts
}

// objectKind tells the kind of the object a chart belongs to from its most specific label.
func objectKind(chart chartengine.CreateChartAction) string {
	for _, kind := range []string{"container", "pod", "deployment", "cronjob", "pvc", "node"} {
		if _, ok := chart.Labels["k8s_"+kind+"_name"]; ok {
			return kind
		}
	}
	return ""
}

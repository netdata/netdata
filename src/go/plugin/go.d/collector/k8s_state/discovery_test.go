// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"errors"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestCollector_PVCAccess(t *testing.T) {
	tests := map[string]struct {
		prepare  func(client *fake.Clientset)
		wantPVCs bool
	}{
		"list and watch granted": {
			prepare:  func(client *fake.Clientset) { allowPVCs(client, "list", "watch") },
			wantPVCs: true,
		},
		"only list granted":  {prepare: func(client *fake.Clientset) { allowPVCs(client, "list") }},
		"only watch granted": {prepare: func(client *fake.Clientset) { allowPVCs(client, "watch") }},
		"nothing granted":    {prepare: func(client *fake.Clientset) { allowPVCs(client) }},
		"access review fails": {
			prepare: func(client *fake.Clientset) {
				client.PrependReactor("create", "selfsubjectaccessreviews",
					func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("no answer") })
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := fake.NewClientset(newNode("worker"), newPVC("default", "data", "1Gi", "1Gi"))
				test.prepare(client)
				c := runCollector(t, client)

				series := collectSeries(t, c)

				assert.Contains(t, series, "node_ready", "the other metrics do not depend on PVCs")
				if test.wantPVCs {
					assert.Contains(t, series, "pvc_capacity")
				} else {
					assert.NotContains(t, series, "pvc_capacity")
				}
			})
		})
	}
}

func TestCollector_NodeName(t *testing.T) {
	tests := map[string]struct {
		nodeName  string
		wantNodes string
		wantPods  string
	}{
		"whole cluster": {},
		"one node": {
			nodeName:  "worker",
			wantNodes: "metadata.name=worker",
			wantPods:  "spec.nodeName=worker",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Setenv("MY_NODE_NAME", test.nodeName)
			synctest.Test(t, func(t *testing.T) {
				client := fake.NewClientset()
				allowPVCs(client, "list", "watch")
				runCollector(t, client)

				// The fake API server ignores field selectors, so the requests are checked instead of the metrics.
				got := make(map[string]string)
				for _, action := range client.Actions() {
					key := action.GetVerb() + " " + action.GetResource().Resource
					switch action := action.(type) {
					case k8stesting.ListAction:
						got[key] = action.GetListRestrictions().Fields.String()
					case k8stesting.WatchAction:
						got[key] = action.GetWatchRestrictions().Fields.String()
					}
				}

				assert.Equal(t, map[string]string{
					"list nodes":                   test.wantNodes,
					"watch nodes":                  test.wantNodes,
					"list pods":                    test.wantPods,
					"watch pods":                   test.wantPods,
					"list deployments":             "",
					"watch deployments":            "",
					"list cronjobs":                "",
					"watch cronjobs":               "",
					"list jobs":                    "",
					"watch jobs":                   "",
					"list persistentvolumeclaims":  "",
					"watch persistentvolumeclaims": "",
				}, got)
			})
		})
	}
}

// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiresource "k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
	} {
		require.NotNil(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		wantFail bool
		prepare  func() *Collector
	}{
		"success when no error on initializing K8s client": {
			wantFail: false,
			prepare: func() *Collector {
				collr := New()
				collr.newKubeClient = func() (kubernetes.Interface, error) { return fake.NewClientset(), nil }
				return collr
			},
		},
		"fail when get an error on initializing K8s client": {
			wantFail: true,
			prepare: func() *Collector {
				collr := New()
				collr.newKubeClient = func() (kubernetes.Interface, error) { return nil, errors.New("newKubeClient() error") }
				return collr
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := test.prepare()

			if test.wantFail {
				assert.Error(t, collr.Init(context.Background()))
			} else {
				assert.NoError(t, collr.Init(context.Background()))
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		wantFail bool
		prepare  func() *Collector
	}{
		"success when connected to the K8s API": {
			wantFail: false,
			prepare: func() *Collector {
				collr := New()
				collr.newKubeClient = func() (kubernetes.Interface, error) { return fake.NewClientset(), nil }
				return collr
			},
		},
		"fail when not connected to the K8s API": {
			wantFail: true,
			prepare: func() *Collector {
				collr := New()
				client := fake.NewClientset()
				client.PrependReactor("get", "version", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("ServerVersion() error")
				})
				collr.newKubeClient = func() (kubernetes.Interface, error) { return client, nil }
				return collr
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := test.prepare()
			require.NoError(t, collr.Init(context.Background()))
			defer collr.Cleanup(context.Background())

			if test.wantFail {
				assert.Error(t, collr.Check(context.Background()))
			} else {
				assert.NoError(t, collr.Check(context.Background()))
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	stubClusterMetadata(t)
	tests := map[string]struct {
		prepare   func() *Collector
		doInit    bool
		doCollect bool
		wantPVC   bool
	}{
		"before init": {
			doInit:    false,
			doCollect: false,
			prepare: func() *Collector {
				collr := New()
				collr.newKubeClient = func() (kubernetes.Interface, error) { return fake.NewClientset(), nil }
				return collr
			},
		},
		"after init": {
			doInit:    true,
			doCollect: false,
			prepare: func() *Collector {
				collr := New()
				collr.newKubeClient = func() (kubernetes.Interface, error) { return fake.NewClientset(), nil }
				return collr
			},
		},
		"after collect": {
			doInit:    true,
			doCollect: true,
			prepare: func() *Collector {
				collr := New()
				collr.newKubeClient = func() (kubernetes.Interface, error) { return fake.NewClientset(), nil }
				return collr
			},
		},
		"after collect with the PVC discoverer": {
			doInit:    true,
			doCollect: true,
			wantPVC:   true,
			prepare: func() *Collector {
				client := fake.NewClientset()
				allowPVCAccess(client, "list", "watch")
				collr := New()
				collr.newKubeClient = func() (kubernetes.Interface, error) { return client, nil }
				return collr
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				collr := test.prepare()

				if test.doInit {
					_ = collr.Init(context.Background())
				}
				if test.doCollect {
					collecttest.CollectPlan(t, collr, collecttest.NewChartEngine(t, collr))
					time.Sleep(collr.initDelay)
				}

				// The PVC discoverer is optional: without it stopped() would pass without checking it.
				var pvcd *pvcDiscoverer
				if test.doCollect {
					kd, ok := collr.discoverer.(*kubeDiscovery)
					require.True(t, ok)
					require.True(t, kd.ready()) // also makes kd.discoverers safe to read
					for _, d := range kd.discoverers {
						if v, ok := d.(*pvcDiscoverer); ok {
							pvcd = v
						}
					}
					require.Equal(t, test.wantPVC, pvcd != nil)
				}

				assert.NotPanics(t, func() { collr.Cleanup(context.Background()); collr.Cleanup(context.Background()) })
				time.Sleep(time.Second)
				if test.doCollect {
					assert.True(t, collr.discoverer.stopped())
				}
				if pvcd != nil {
					assert.True(t, pvcd.stopped())
				}
			})
		})
	}
}

type metadataTransport func(*http.Request) (*http.Response, error)

func (f metadataTransport) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func stubClusterMetadata(t *testing.T) {
	t.Helper()
	// These fake-client tests exercise discovery, including its production delay,
	// using virtual time. Keep the optional GKE lookup off the real network too.
	previous := http.DefaultTransport
	http.DefaultTransport = metadataTransport(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("GKE metadata unavailable in fake-client tests")
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
}

func TestKubeDiscovery_canListWatchPVCs(t *testing.T) {
	reviewList := authorizationv1.ResourceAttributes{
		Verb:     "list",
		Resource: "persistentvolumeclaims",
	}
	reviewWatch := authorizationv1.ResourceAttributes{
		Verb:     "watch",
		Resource: "persistentvolumeclaims",
	}

	tests := map[string]struct {
		prepare      func(client *fake.Clientset)
		wantAllowed  bool
		wantReviewed []authorizationv1.ResourceAttributes
		wantWarning  string
	}{
		"list and watch allowed": {
			prepare:      func(client *fake.Clientset) { allowPVCAccess(client, "list", "watch") },
			wantAllowed:  true,
			wantReviewed: []authorizationv1.ResourceAttributes{reviewList, reviewWatch},
		},
		"list and watch denied": {
			prepare:      func(client *fake.Clientset) { allowPVCAccess(client) },
			wantReviewed: []authorizationv1.ResourceAttributes{reviewList, reviewWatch},
			wantWarning:  "the service account cannot list/watch persistentvolumeclaims",
		},
		"list denied": {
			prepare:      func(client *fake.Clientset) { allowPVCAccess(client, "watch") },
			wantReviewed: []authorizationv1.ResourceAttributes{reviewList, reviewWatch},
			wantWarning:  "the service account cannot list persistentvolumeclaims",
		},
		"watch denied": {
			prepare:      func(client *fake.Clientset) { allowPVCAccess(client, "list") },
			wantReviewed: []authorizationv1.ResourceAttributes{reviewList, reviewWatch},
			wantWarning:  "the service account cannot watch persistentvolumeclaims",
		},
		"access review fails": {
			prepare:      func(client *fake.Clientset) { failAccessReviews(client, errors.New("access review error")) },
			wantReviewed: []authorizationv1.ResourceAttributes{reviewList},
			wantWarning:  "cannot check if the service account can list persistentvolumeclaims: access review error",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := fake.NewClientset()
			test.prepare(client)
			var logs bytes.Buffer
			kd := newKubeDiscovery(client, logger.NewWithWriter(&logs))

			assert.Equal(t, test.wantAllowed, kd.canListWatchPVCs(context.Background()))
			assert.Equal(t, test.wantReviewed, reviewedAttributes(client))

			if test.wantWarning == "" {
				assert.Empty(t, logs.String())
				return
			}
			assert.Equal(t, 1, strings.Count(logs.String(), "PersistentVolumeClaim metrics disabled"))
			assert.Contains(t, logs.String(), test.wantWarning)
			assert.Contains(t, logs.String(), "restart the collector")
			assert.Contains(t, logs.String(), "the check runs only at startup")
		})
	}
}

func newNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			CreationTimestamp: metav1.Time{Time: time.Now()},
		},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:    mustQuantity("4000m"),
				corev1.ResourceMemory: mustQuantity("4000Mi"),
				"pods":                mustQuantity("110"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    mustQuantity("3500m"),
				corev1.ResourceMemory: mustQuantity("3500Mi"),
				"pods":                mustQuantity("110"),
			},
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
				{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse},
				{Type: corev1.NodePIDPressure, Status: corev1.ConditionFalse},
				{Type: corev1.NodeNetworkUnavailable, Status: corev1.ConditionFalse},
			},
		},
	}
}

func newPod(nodeName, name string) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         corev1.NamespaceDefault,
			CreationTimestamp: metav1.Time{Time: time.Now()},
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
			InitContainers: []corev1.Container{
				{
					Name: "init-container1",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    mustQuantity("50m"),
							corev1.ResourceMemory: mustQuantity("50Mi"),
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    mustQuantity("10m"),
							corev1.ResourceMemory: mustQuantity("10Mi"),
						},
					},
				},
			},
			Containers: []corev1.Container{
				{
					Name: "container1",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    mustQuantity("200m"),
							corev1.ResourceMemory: mustQuantity("200Mi"),
						},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    mustQuantity("100m"),
							corev1.ResourceMemory: mustQuantity("100Mi"),
						},
					},
				},
				{
					Name: "container2",
					Resources: corev1.ResourceRequirements{
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    mustQuantity("200m"),
							corev1.ResourceMemory: mustQuantity("200Mi")},
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    mustQuantity("100m"),
							corev1.ResourceMemory: mustQuantity("100Mi"),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				{Type: corev1.PodScheduled, Status: corev1.ConditionTrue},
				{Type: corev1.PodInitialized, Status: corev1.ConditionTrue},
				{Type: corev1.ContainersReady, Status: corev1.ConditionTrue},
			},
			InitContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "init-container1",
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
				},
			},
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:  "container1",
					Ready: true,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				},
				{
					Name:  "container2",
					Ready: true,
					State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				},
			},
		},
	}
}

func newDeployment(name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         corev1.NamespaceDefault,
			CreationTimestamp: metav1.Time{Time: time.Now()},
		},
		Status: appsv1.DeploymentStatus{
			Conditions: []appsv1.DeploymentCondition{
				{
					Type:   appsv1.DeploymentAvailable,
					Status: corev1.ConditionTrue,
				},
				{
					Type:   appsv1.DeploymentProgressing,
					Status: corev1.ConditionTrue,
				},
				{
					Type:   appsv1.DeploymentReplicaFailure,
					Status: corev1.ConditionTrue,
				},
			},
			AvailableReplicas: 1,
			Replicas:          2,
			ReadyReplicas:     3,
		},
	}
}

// newPVC creates a PVC in the default namespace. An empty requested has no storage request, an empty capacity
// leaves the PVC Pending (no status.capacity).
func newPVC(name, requested, capacity string) *corev1.PersistentVolumeClaim {
	return newPVCInNamespace(corev1.NamespaceDefault, name, requested, capacity)
}

func newPVCInNamespace(namespace, name, requested, capacity string) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         namespace,
			CreationTimestamp: metav1.Time{Time: time.Now()},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimPending,
		},
	}
	if requested != "" {
		pvc.Spec.Resources.Requests = corev1.ResourceList{corev1.ResourceStorage: mustQuantity(requested)}
	}
	if capacity != "" {
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: mustQuantity(capacity)}
	}
	return pvc
}

func prepareCronJob(name string) *batchv1.CronJob {
	return &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         corev1.NamespaceDefault,
			UID:               types.UID(name),
			CreationTimestamp: metav1.Time{Time: time.Now()},
		},
		Status: batchv1.CronJobStatus{
			LastScheduleTime:   &metav1.Time{Time: time.Now().Add(-2 * time.Minute)},
			LastSuccessfulTime: &metav1.Time{Time: time.Now().Add(-1 * time.Minute)},
		},
	}
}

func prepareCronJobNotStartedJob(name string, cj *batchv1.CronJob) *batchv1.Job {
	return prepareCronJobJob(name, cj)
}

func prepareCronJobRunningJob(name string, cj *batchv1.CronJob) *batchv1.Job {
	job := prepareCronJobJob(name, cj)
	job.Status.StartTime = &metav1.Time{Time: time.Now()}
	job.Status.Active = 1
	return job
}

func prepareCronJobCompleteJob(name string, cj *batchv1.CronJob) *batchv1.Job {
	job := prepareCronJobJob(name, cj)
	job.Status.StartTime = &metav1.Time{Time: time.Now().Add(-1 * time.Minute)}
	job.Status.CompletionTime = &metav1.Time{Time: time.Now()}
	job.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
	}
	return job
}

func prepareCronJobFailedJob(name string, cj *batchv1.CronJob) *batchv1.Job {
	job := prepareCronJobJob(name, cj)
	job.Status.StartTime = &metav1.Time{Time: time.Now()}
	job.Status.Conditions = []batchv1.JobCondition{
		{
			Type:               batchv1.JobFailed,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
			Reason:             batchv1.JobReasonDeadlineExceeded,
		},
	}
	return job
}

func prepareCronJobSuspendedJob(name string, cj *batchv1.CronJob) *batchv1.Job {
	job := prepareCronJobJob(name, cj)
	job.Status.StartTime = &metav1.Time{Time: time.Now()}
	job.Status.Conditions = []batchv1.JobCondition{
		{Type: batchv1.JobSuspended, Status: corev1.ConditionTrue},
	}
	return job
}

func prepareCronJobJob(name string, cj *batchv1.CronJob) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         corev1.NamespaceDefault,
			UID:               types.UID(name),
			CreationTimestamp: metav1.Time{Time: time.Now()},
			OwnerReferences: []metav1.OwnerReference{
				{
					Controller: new(true),
					Kind:       "CronJob",
					UID:        cj.UID,
					Name:       cj.Name,
				},
			},
		},
	}
}

func mustQuantity(s string) apiresource.Quantity {
	q, err := apiresource.ParseQuantity(s)
	if err != nil {
		panic(fmt.Sprintf("fail to create resource quantity: %v", err))
	}
	return q
}

// allowPVCAccess makes the fake API server grant the verbs on PersistentVolumeClaims (core group, all namespaces)
// in SelfSubjectAccessReviews, and deny everything else. Without it the fake denies every review.
func allowPVCAccess(client *fake.Clientset, verbs ...string) {
	reactor := func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		attrs := review.Spec.ResourceAttributes
		review.Status.Allowed = attrs != nil &&
			attrs.Group == "" && attrs.Namespace == "" && attrs.Resource == "persistentvolumeclaims" &&
			slices.Contains(verbs, attrs.Verb)
		return true, review, nil
	}
	client.PrependReactor("create", "selfsubjectaccessreviews", reactor)
}

// failAccessReviews makes the fake API server fail every SelfSubjectAccessReview with err.
func failAccessReviews(client *fake.Clientset, err error) {
	client.PrependReactor("create", "selfsubjectaccessreviews", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, err
	})
}

// forbidPVCs makes the fake API server refuse to list and watch PersistentVolumeClaims, as a real one does for a
// service account without the permission: the informer of such a resource never syncs.
func forbidPVCs(client *fake.Clientset) {
	err := errors.New("RBAC: access denied")
	forbidden := apierrors.NewForbidden(corev1.Resource("persistentvolumeclaims"), "", err)

	client.PrependReactor("list", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, forbidden
	})
	client.PrependWatchReactor("persistentvolumeclaims", func(k8stesting.Action) (bool, watch.Interface, error) {
		return true, nil, forbidden
	})
}

// reviewedAttributes returns the resource attributes of the SelfSubjectAccessReviews the client sent, in order.
func reviewedAttributes(client *fake.Clientset) []authorizationv1.ResourceAttributes {
	var attrs []authorizationv1.ResourceAttributes
	for _, action := range client.Actions() {
		create, ok := action.(k8stesting.CreateAction)
		if !ok || create.GetResource().Resource != "selfsubjectaccessreviews" {
			continue
		}
		review := create.GetObject().(*authorizationv1.SelfSubjectAccessReview)
		attrs = append(attrs, *review.Spec.ResourceAttributes)
	}
	return attrs
}

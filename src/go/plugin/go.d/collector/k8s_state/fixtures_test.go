// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"errors"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func newObjectMeta(namespace, name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{
		Namespace:         namespace,
		Name:              name,
		UID:               types.UID(namespace + "/" + name),
		CreationTimestamp: metav1.Now(),
	}
}

func newNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: newObjectMeta("", name),
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("2"),
				corev1.ResourceMemory: resource.MustParse("8000"),
				corev1.ResourcePods:   resource.MustParse("10"),
			},
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse},
			},
		},
	}
}

// newPod sets the given conditions to true and the others to false.
func newPod(name, nodeName string, phase corev1.PodPhase, conditions ...corev1.PodConditionType) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: newObjectMeta("default", name),
		Spec: corev1.PodSpec{
			NodeName: nodeName,
		},
		Status: corev1.PodStatus{
			Phase:    phase,
			QOSClass: corev1.PodQOSBurstable,
			ContainerStatuses: []corev1.ContainerStatus{
				{Name: "app", Ready: true, State: running()},
			},
		},
	}
	for _, cond := range []corev1.PodConditionType{
		corev1.PodScheduled, corev1.PodInitialized, corev1.ContainersReady, corev1.PodReady,
	} {
		status := corev1.ConditionFalse
		if slices.Contains(conditions, cond) {
			status = corev1.ConditionTrue
		}
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{
			Type:   cond,
			Status: status,
		})
	}
	return pod
}

func newContainer(cpuRequest, cpuLimit, memRequest, memLimit string) corev1.Container {
	return corev1.Container{
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpuRequest),
				corev1.ResourceMemory: resource.MustParse(memRequest),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse(cpuLimit),
				corev1.ResourceMemory: resource.MustParse(memLimit),
			},
		},
	}
}

// newSidecar is an init container that keeps running next to the containers.
func newSidecar(cpuRequest, cpuLimit, memRequest, memLimit string) corev1.Container {
	sidecar := newContainer(cpuRequest, cpuLimit, memRequest, memLimit)
	sidecar.RestartPolicy = new(corev1.ContainerRestartPolicyAlways)
	return sidecar
}

func running() corev1.ContainerState {
	return corev1.ContainerState{
		Running: &corev1.ContainerStateRunning{},
	}
}

func waiting(reason string) corev1.ContainerState {
	return corev1.ContainerState{
		Waiting: &corev1.ContainerStateWaiting{
			Reason: reason,
		},
	}
}

func terminated(reason string) corev1.ContainerState {
	return corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{
			Reason: reason,
		},
	}
}

// inStates returns the statuses of containers that are in the given states.
func inStates(states ...corev1.ContainerState) []corev1.ContainerStatus {
	var statuses []corev1.ContainerStatus
	for i, state := range states {
		statuses = append(statuses, corev1.ContainerStatus{
			Name:  string(rune('a' + i)),
			State: state,
		})
	}
	return statuses
}

func newDeployment(name string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: newObjectMeta("default", name),
		Spec: appsv1.DeploymentSpec{
			Replicas: new(int32(1)), // the API server sets it when it is left out
		},
	}
}

func newCronJob(name string) *batchv1.CronJob {
	return &batchv1.CronJob{
		ObjectMeta: newObjectMeta("default", name),
		Spec: batchv1.CronJobSpec{
			Suspend: new(false), // the API server sets it when it is left out
		},
	}
}

func newJob(name string, owner *batchv1.CronJob, status batchv1.JobStatus) *batchv1.Job {
	job := &batchv1.Job{
		ObjectMeta: newObjectMeta("default", name),
		Status:     status,
	}
	job.OwnerReferences = []metav1.OwnerReference{
		{Kind: "CronJob", Name: owner.Name, UID: owner.UID, Controller: new(true)},
	}
	return job
}

func runningJob(started time.Duration) batchv1.JobStatus {
	return batchv1.JobStatus{
		StartTime: ago(started),
		Active:    1,
	}
}

// completedJob was suspended and resumed before it completed.
func completedJob(started, ended time.Duration) batchv1.JobStatus {
	return batchv1.JobStatus{
		StartTime:      ago(started),
		CompletionTime: ago(ended),
		Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobSuspended, Status: corev1.ConditionFalse},
			{Type: batchv1.JobComplete, Status: corev1.ConditionTrue},
		},
	}
}

func failedJob(reason string, ended time.Duration) batchv1.JobStatus {
	return batchv1.JobStatus{
		StartTime: ago(ended + time.Minute),
		Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: reason, LastTransitionTime: *ago(ended)},
		},
	}
}

func suspendedJob(started *metav1.Time) batchv1.JobStatus {
	return batchv1.JobStatus{
		StartTime: started,
		Conditions: []batchv1.JobCondition{
			{Type: batchv1.JobSuspended, Status: corev1.ConditionTrue},
		},
	}
}

func ago(d time.Duration) *metav1.Time {
	return new(metav1.NewTime(time.Now().Add(-d)))
}

// newPVC leaves out the request or the capacity when it is empty.
func newPVC(namespace, name, requested, capacity string) *corev1.PersistentVolumeClaim {
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: newObjectMeta(namespace, name),
	}
	if requested != "" {
		pvc.Spec.Resources.Requests = corev1.ResourceList{
			corev1.ResourceStorage: resource.MustParse(requested),
		}
	}
	if capacity != "" {
		pvc.Status.Capacity = corev1.ResourceList{
			corev1.ResourceStorage: resource.MustParse(capacity),
		}
	}
	return pvc
}

// allowPVCs makes the API server grant the verbs on PersistentVolumeClaims of all namespaces in access reviews.
// Without it every review is denied.
func allowPVCs(client *fake.Clientset, verbs ...string) {
	reactor := func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SelfSubjectAccessReview)
		attrs := review.Spec.ResourceAttributes
		review.Status.Allowed = slices.Contains(verbs, attrs.Verb) &&
			*attrs == authorizationv1.ResourceAttributes{
				Verb:     attrs.Verb,
				Resource: "persistentvolumeclaims",
			}
		return true, review, nil
	}
	client.PrependReactor("create", "selfsubjectaccessreviews", reactor)
}

// forbid makes the API server refuse to list and watch a resource while forbidden returns true.
func forbid(client *fake.Clientset, resource string, forbidden func() bool) {
	err := apierrors.NewForbidden(schema.GroupResource{
		Resource: resource,
	}, "", errors.New("access denied"))

	client.PrependReactor("list", resource, func(k8stesting.Action) (bool, runtime.Object, error) {
		return forbidden(), nil, err
	})
	client.PrependWatchReactor(resource, func(k8stesting.Action) (bool, watch.Interface, error) {
		return forbidden(), nil, err
	})
}

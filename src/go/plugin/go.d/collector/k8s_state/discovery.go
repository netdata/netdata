// SPDX-License-Identifier: GPL-3.0-or-later

package k8s_state

import (
	"context"
	"strings"
	"sync"
	"time"

	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	appsinformers "k8s.io/client-go/informers/apps/v1"
	batchinformers "k8s.io/client-go/informers/batch/v1"
	coreinformers "k8s.io/client-go/informers/core/v1"
	"k8s.io/client-go/tools/cache"
)

const (
	allNamespaces = metav1.NamespaceAll
	noResync      = 0 // the state already holds every object that a resync repeats
)

// watchCluster keeps the state up to date until ctx ends. The state is complete once every watch has delivered its
// initial list, so a resource that the service account cannot list holds back all metrics.
func (c *Collector) watchCluster(ctx context.Context) error {
	nodes := coreinformers.NewTypedFilteredNodeInformer(c.client, noResync, nil, c.selectNode("metadata.name"))
	pods := coreinformers.NewTypedFilteredPodInformer(
		c.client,
		allNamespaces,
		noResync,
		nil,
		c.selectNode("spec.nodeName"),
	)
	deployments := appsinformers.NewTypedDeploymentInformer(c.client, allNamespaces, noResync, nil)
	cronJobs := batchinformers.NewTypedCronJobInformer(c.client, allNamespaces, noResync, nil)
	jobs := batchinformers.NewTypedJobInformer(c.client, allNamespaces, noResync, nil)

	watches := []resourceWatch{
		watchResource(c, "nodes", c.state.nodes, nodes, c.newNodeState),
		watchResource(c, "pods", c.state.pods, pods, c.newPodState),
		watchResource(c, "deployments", c.state.deployments, deployments, c.newDeploymentState),
		watchResource(c, "cronjobs", c.state.cronJobs, cronJobs, c.newCronJobState),
		watchResource(c, "jobs", c.state.jobs, jobs, newJobState),
	}
	if c.canWatchPVCs(ctx) {
		pvcs := coreinformers.NewTypedPersistentVolumeClaimInformer(c.client, allNamespaces, noResync, nil)
		watches = append(watches, watchResource(c, "persistentvolumeclaims", c.state.pvcs, pvcs, c.newPVCState))
	}

	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	var delivered []cache.DoneChecker
	for _, start := range watches {
		initialList, err := start(ctx, &wg)
		if err != nil {
			return err
		}
		delivered = append(delivered, initialList)
	}
	if cache.WaitFor(ctx, "", delivered...) {
		c.state.setComplete()
		c.Info("received the initial cluster state")
	}
	<-ctx.Done()
	return nil
}

// selectNode limits a list or watch to the objects of one node when the collector is limited to it.
func (c *Collector) selectNode(field string) func(*metav1.ListOptions) {
	return func(opts *metav1.ListOptions) {
		if c.nodeName != "" {
			opts.FieldSelector = field + "=" + c.nodeName
		}
	}
}

// resourceWatch starts watching one resource. The returned checker is done when the initial list is in the state.
type resourceWatch func(context.Context, *sync.WaitGroup) (cache.DoneChecker, error)

// watchResource keeps objects in step with an informer. newState builds the state of an object from its latest
// version and the state it replaces, nil for a new object. A nil result leaves the object out.
func watchResource[T cache.Object, S any](
	c *Collector,
	resource string,
	objects map[cache.ObjectName]*S,
	informer cache.TypedSharedIndexInformer[T],
	newState func(obj T, prev *S) *S,
) resourceWatch {
	set := func(obj T) {
		name := cache.NewObjectName(obj.GetNamespace(), obj.GetName())

		c.state.mu.Lock()
		defer c.state.mu.Unlock()

		if s := newState(obj, objects[name]); s != nil {
			objects[name] = s
		} else {
			delete(objects, name)
		}
	}
	remove := func(obj cache.DeletedObject[T]) {
		c.state.mu.Lock()
		defer c.state.mu.Unlock()

		delete(objects, obj.GetObjectName())
	}

	return func(ctx context.Context, wg *sync.WaitGroup) (cache.DoneChecker, error) {
		handler, err := informer.AddTypedEventHandler(cache.TypedResourceEventHandlerFuncs[T]{
			AddFunc:    set,
			UpdateFunc: func(_, obj T) { set(obj) },
			DeleteFunc: remove,
		})
		if err != nil {
			return nil, err
		}
		err = informer.SetWatchErrorHandlerWithContext(func(ctx context.Context, _ *cache.Reflector, err error) {
			c.logWatchError(ctx, resource, err)
		})
		if err != nil {
			return nil, err
		}
		wg.Go(func() { informer.RunWithContext(ctx) })
		return handler.HasSyncedChecker(), nil
	}
}

// logWatchError tells why a resource has no data or outdated data. The informer tries again by itself.
func (c *Collector) logWatchError(ctx context.Context, resource string, err error) {
	// An expired watch is normal: the informer lists the resource again.
	if ctx.Err() != nil || apierrors.IsResourceExpired(err) {
		return
	}
	c.Limit("k8s_state:watch_"+resource, 1, time.Hour).Warningf("cannot watch %s: %v", resource, err)
}

// canWatchPVCs reports whether the service account may list and watch PersistentVolumeClaims in all namespaces.
// The permission is newer than the others: without it only the PVC metrics are missing.
func (c *Collector) canWatchPVCs(ctx context.Context) bool {
	const resource = "persistentvolumeclaims"

	var denied []string
	for _, verb := range []string{"list", "watch"} {
		review := &authorizationv1.SelfSubjectAccessReview{
			Spec: authorizationv1.SelfSubjectAccessReviewSpec{
				// An empty group is the core API group, an empty namespace means all namespaces.
				ResourceAttributes: &authorizationv1.ResourceAttributes{
					Verb:     verb,
					Resource: resource,
				},
			},
		}
		resp, err := c.client.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
		if err != nil {
			c.Warningf("PersistentVolumeClaim metrics are disabled until the job restarts: "+
				"cannot check if the service account can %s %s: %v", verb, resource, err)
			return false
		}
		if !resp.Status.Allowed {
			denied = append(denied, verb)
		}
	}
	if len(denied) > 0 {
		c.Warningf("PersistentVolumeClaim metrics are disabled: the service account cannot %s %s. "+
			"Grant the access in its ClusterRole and restart the job", strings.Join(denied, " or "), resource)
		return false
	}
	return true
}

// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

type Controller struct {
	mu sync.Mutex // guards mutable fields

	epoch       uint64 // run generation this controller belongs to
	attempts    jobmgr.ProcessAttemptAuthority
	diagnostics jobmgr.DiagnosticObserver   // immutable operational log sink
	modules     collectorapi.Registry       // collector module registry
	catalog     *Catalog                    // the route catalog it mutates
	mutations   jobmgr.FunctionMutationPort // kernel Function-mutation port
	publication *Publication                // external FUNCTION/FUNCTION_DEL registration set

	processNames       map[string]functionOwner                // reserved public provider names
	processOwners      []functionOwner                         // immutable provider census
	availability       map[functionOwner]*ownerAvailability    // allocated for owners with polled capabilities
	plans              map[functionOwner]controllerModulePlan  // per-owner route plans
	jobs               map[string]*moduleJobs                  // immutable module index with mutable job sets
	groups             map[controllerGroupKey]*controllerGroup // method-generation groups by signature key
	routes             map[string]controllerRoute              // controller's view of published routes
	initialNames       map[string]struct{}                     // immutable initial-route public names
	initialGenerations []*HandlerGenerationDeclaration         // initial handler generations retained for cleanup
	version            uint64                                  // controller version
	nextID             uint64                                  // next controller-assigned id
	activated          bool                                    // Activate has published the external snapshot
	draining           bool                                    // shutdown draining has begun
	terminated         bool                                    // controller fully torn down
	dirty              error                                   // sticky poison error
}

// The controller lock serializes membership changes and catalog transitions.
// Writers take the controller lock first. Dispatch takes only the module
// read lock and releases it before calling the provider.
type moduleJobs struct {
	providers []functionOwner // immutable after construction
	mu        sync.RWMutex
	byName    map[string]controllerJob
}

func (jobs *moduleJobs) add(name string, job controllerJob) {
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	if jobs.byName == nil {
		jobs.byName = make(map[string]controllerJob)
	}
	jobs.byName[name] = job
}

func (jobs *moduleJobs) remove(name string) {
	jobs.mu.Lock()
	defer jobs.mu.Unlock()
	delete(jobs.byName, name)
	if len(jobs.byName) == 0 {
		jobs.byName = nil
	}
}

// A runtime can exit before its terminal transaction detaches the job.
func (jobs *moduleJobs) hasRunning() bool {
	jobs.mu.RLock()
	defer jobs.mu.RUnlock()
	for _, job := range jobs.byName {
		if job.bundle.job.IsRunning() {
			return true
		}
	}
	return false
}

type controllerJob struct {
	identity lifecycle.ResourceIdentity
	bundle   *functionBundle
	methods  []funcapi.FunctionConfig
}

type controllerModulePlan struct {
	runningJobModule string
	agent            []funcapi.FunctionConfig
	shared           []funcapi.FunctionConfig
	agentBundle      *functionBundle
	owner            *modulePlanOwner
}

type controllerGroup struct {
	key        controllerGroupKey         // owner and scope
	signature  string                     // content signature of the grouped methods
	generation *methodGeneration          // the method generation backing the group
	routes     map[string]controllerRoute // declared names, including reservations while unavailable
}

type controllerRoute struct {
	module      string
	declaration Declaration
	publication PublicationRecord
}

// InitialRoute installs an immutable private catalog route. External
// publication is reserved for controller-managed collector Functions.
type InitialRoute struct {
	Declaration Declaration
}

type JobHandle struct {
	mu sync.Mutex // guards all fields

	controller *Controller                // owning controller
	identity   lifecycle.ResourceIdentity // job identity (id + generation)
	bundle     *functionBundle            // stable job handler bundle
	methods    []funcapi.FunctionConfig   // staged instance Function declarations
	published  bool                       // job Functions are published
	detached   bool                       // job routes are withdrawn from the run catalog
	closed     bool                       // job publication closed and draining
}

// StagedJobHandle owns collector-created Function state without retaining a
// run controller or resource generation.
type StagedJobHandle struct {
	mu sync.Mutex

	job      collectorapi.RuntimeJob
	bundle   *functionBundle
	methods  []funcapi.FunctionConfig
	consumed bool
}

// JobStager is the run-detached capability used by process-owned collector
// candidates. It contains immutable creator and shared-method snapshots only.
type JobStager struct {
	modules     collectorapi.Registry
	shared      map[string][]funcapi.FunctionConfig
	attempts    jobmgr.ProcessAttemptAuthority
	diagnostics jobmgr.DiagnosticObserver
	epoch       uint64
}

func (c *Controller) JobStager() (*JobStager, error) {
	if c == nil {
		return nil, errors.New("jobmgr Function controller: nil job stager")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	modules := make(collectorapi.Registry, len(c.modules))
	shared := make(map[string][]funcapi.FunctionConfig, len(c.plans))
	for name, creator := range c.modules {
		modules[name] = creator
		shared[name] = slices.Clone(c.plans[functionOwner{name: name}].shared)
	}
	return &JobStager{
		modules:     modules,
		shared:      shared,
		attempts:    c.attempts,
		diagnostics: c.diagnostics,
		epoch:       c.epoch,
	}, nil
}

func (js *JobStager) StageJob(
	job collectorapi.RuntimeJob,
) (*StagedJobHandle, error) {
	if js == nil || job == nil || job.FullName() == "" ||
		job.ModuleName() == "" || job.Name() == "" ||
		js.attempts == nil || js.epoch == 0 {
		return nil, errors.New("jobmgr Function controller: invalid job preparation")
	}
	creator, ok := js.modules.Lookup(job.ModuleName())
	if !ok {
		return nil, errors.New("jobmgr Function controller: job module is not registered")
	}
	methods, err := callInstanceFunctions(creator, job)
	if err != nil {
		return nil, err
	}
	methods, err = validateConfiguredMethods(job.ModuleName(), methods)
	if err != nil {
		return nil, err
	}
	shared := slices.Clone(js.shared[job.ModuleName()])
	allMethods := append(shared, methods...)
	bundle, err := newJobFunctionBundle(job.ModuleName(), creator, job, allMethods)
	if err != nil {
		return nil, err
	}
	if err := bundle.bindContainment(
		js.attempts,
		js.diagnostics,
		js.epoch,
		jobFunctionAttemptKey(js.epoch, job.FullName()),
		candidateFunctionResource(job.FullName()),
	); err != nil {
		bundle.retire()
		return nil, joinRetainedBundleCleanup(
			err,
			bundle.wait(context.Background()),
		)
	}
	return &StagedJobHandle{
		job:     job,
		bundle:  bundle,
		methods: methods,
	}, nil
}

func (c *Controller) AttachJob(
	identity lifecycle.ResourceIdentity,
	staged *StagedJobHandle,
) (*JobHandle, error) {
	if c == nil || !identity.Valid() || staged == nil {
		return nil, errors.New("jobmgr Function controller: invalid job attachment")
	}
	staged.mu.Lock()
	defer staged.mu.Unlock()
	if staged.consumed ||
		staged.job == nil ||
		staged.bundle == nil ||
		identity.ID != staged.job.FullName() {
		return nil, errors.New("jobmgr Function controller: stale job attachment")
	}
	staged.consumed = true
	handle := &JobHandle{
		controller: c,
		identity:   identity,
		bundle:     staged.bundle,
		methods:    staged.methods,
	}
	staged.job = nil
	staged.bundle = nil
	staged.methods = nil
	return handle, nil
}

func (sjh *StagedJobHandle) CloseAndDrain(ctx context.Context) error {
	if sjh == nil || ctx == nil {
		return errors.New("jobmgr Function controller: invalid staged job close")
	}
	sjh.mu.Lock()
	if sjh.consumed {
		sjh.mu.Unlock()
		return nil
	}
	sjh.consumed = true
	bundle := sjh.bundle
	sjh.job = nil
	sjh.bundle = nil
	sjh.methods = nil
	sjh.mu.Unlock()
	bundle.retire()
	return bundle.wait(ctx)
}

func (jh *JobHandle) Publish() error {
	if jh == nil {
		return errors.New("jobmgr Function controller: nil job handle")
	}
	jh.mu.Lock()
	defer jh.mu.Unlock()
	if jh.published || jh.detached || jh.closed {
		return errors.New("jobmgr Function controller: invalid job-handle publication")
	}
	if err := jh.controller.publishJob(context.Background(), jh.identity, jh.bundle, jh.methods); err != nil {
		return err
	}
	jh.published = true
	return nil
}

// Detach closes new catalog admissions and withdraws the job's publication.
// Wire publication may block, but admitted calls and physical handler cleanup
// drain only in Finalize under the job's process owner.
func (jh *JobHandle) Detach(ctx context.Context) error {
	if jh == nil || ctx == nil {
		return errors.New("jobmgr Function controller: invalid job-handle detach")
	}
	jh.mu.Lock()
	defer jh.mu.Unlock()
	if jh.closed || jh.detached {
		return nil
	}
	if jh.published {
		if err := jh.controller.detachJob(ctx, jh.identity, jh.bundle); err != nil {
			return err
		}
		jh.published = false
	}
	jh.detached = true
	return nil
}

// Finalize retires the owner's bundle reference and waits for every catalog
// generation, physical callback and handler cleanup before releasing the job.
// A canceled wait preserves that ownership and may be retried.
func (jh *JobHandle) Finalize(ctx context.Context) error {
	if jh == nil || ctx == nil {
		return errors.New("jobmgr Function controller: invalid job-handle finalization")
	}
	jh.mu.Lock()
	defer jh.mu.Unlock()
	if jh.closed {
		return nil
	}
	if !jh.detached {
		if jh.published {
			if err := jh.controller.detachJob(ctx, jh.identity, jh.bundle); err != nil {
				return err
			}
			jh.published = false
		}
		jh.detached = true
	}
	jh.bundle.retire()
	if err := jh.bundle.wait(ctx); err != nil {
		return err
	}
	jh.closed = true
	return nil
}

func (jh *JobHandle) CloseAndDrain(ctx context.Context) error {
	if err := jh.Detach(ctx); err != nil {
		return err
	}
	return jh.Finalize(ctx)
}

func NewContainedController(
	ctx context.Context,
	epoch uint64,
	attempts jobmgr.ProcessAttemptAuthority,
	diagnostics jobmgr.DiagnosticObserver,
	modules collectorapi.Registry,
	initial ...InitialRoute,
) (*Controller, *Catalog, error) {
	return NewContainedControllerWithProviders(ctx, epoch, attempts, diagnostics, modules, nil, initial...)
}

// NewContainedControllerWithProviders adds process-owned Functions to the same
// catalog and generation lifecycle as collector Functions.
func NewContainedControllerWithProviders(
	ctx context.Context,
	epoch uint64,
	attempts jobmgr.ProcessAttemptAuthority,
	diagnostics jobmgr.DiagnosticObserver,
	modules collectorapi.Registry,
	providers []funcapi.ProcessFunctionProvider,
	initial ...InitialRoute,
) (*Controller, *Catalog, error) {
	plans, err := prepareContainedModulePlans(ctx, epoch, attempts, diagnostics, modules, providers)
	if err != nil {
		return nil, nil, err
	}
	controller, catalog, err := newControllerWithPlans(epoch, attempts, diagnostics, modules, plans, initial...)
	if err != nil {
		return nil, nil, err
	}
	return controller, catalog, nil
}

func newControllerWithPlans(
	epoch uint64,
	attempts jobmgr.ProcessAttemptAuthority,
	diagnostics jobmgr.DiagnosticObserver,
	modules collectorapi.Registry,
	plans map[functionOwner]controllerModulePlan,
	initial ...InitialRoute,
) (*Controller, *Catalog, error) {
	if epoch == 0 || attempts == nil || modules == nil {
		return nil, nil, errors.Join(
			errors.New("jobmgr Function controller: invalid staged construction"),
			cleanupControllerModulePlans(plans),
		)
	}
	controller := &Controller{
		epoch:        epoch,
		attempts:     attempts,
		diagnostics:  diagnostics,
		modules:      make(collectorapi.Registry, len(modules)),
		plans:        plans,
		availability: make(map[functionOwner]*ownerAvailability),
		jobs:         make(map[string]*moduleJobs, len(modules)),
		groups:       make(map[controllerGroupKey]*controllerGroup),
		routes:       make(map[string]controllerRoute),
		initialNames: make(map[string]struct{}, len(initial)),
		version:      1,
	}
	names := make([]string, 0, len(modules))
	for name, creator := range modules {
		if plans[functionOwner{name: name}].agentBundle == nil {
			return nil, nil, errors.Join(
				errors.New("jobmgr Function controller: missing staged module plan"),
				cleanupControllerModulePlans(plans),
			)
		}
		controller.modules[name] = creator
		controller.jobs[name] = &moduleJobs{}
		names = append(names, name)
	}
	cleanupConstruction := func(cause error) error {
		return errors.Join(
			cause,
			controller.cleanupUnpublishedGroups(context.Background(), controller.groups),
			controller.cleanupModuleBundles(context.Background()),
			controller.cleanupInitialRoutes(context.Background(), controller.initialGenerations),
		)
	}
	slices.Sort(names)
	for _, module := range names {
		group, err := controller.buildAgentGroup(functionOwner{name: module})
		if err != nil {
			return nil, nil, cleanupConstruction(err)
		}
		if group != nil {
			controller.groups[group.key] = group
		}
	}
	if err := controller.validateProcessNames(initial); err != nil {
		return nil, nil, cleanupConstruction(err)
	}
	controller.processOwners = sortedProcessOwners(plans)
	for _, owner := range controller.processOwners {
		if module := plans[owner].runningJobModule; module != "" {
			if jobs := controller.jobs[module]; jobs != nil {
				jobs.providers = append(jobs.providers, owner)
			}
			continue // no jobs have reached publication yet
		}
		group, err := controller.buildAgentGroup(owner)
		if err != nil {
			return nil, nil, cleanupConstruction(err)
		}
		if group != nil {
			controller.groups[group.key] = group
		}
	}
	routes, err := indexControllerRoutes(controller.groups, nil)
	if err != nil {
		return nil, nil, cleanupConstruction(err)
	}
	declarations := make([]Declaration, 0, len(routes)+len(initial))
	initialGenerations := make(map[*HandlerGenerationDeclaration]struct{}, len(initial))
	for _, route := range initial {
		if err := validateDeclaration(route.Declaration); err != nil {
			return nil, nil, cleanupConstruction(err)
		}
		if _, exists := routes[route.Declaration.PublicName]; exists {
			return nil, nil, cleanupConstruction(
				errors.New("jobmgr Function controller: initial route collides with collector Function"),
			)
		}
		controller.initialNames[route.Declaration.PublicName] = struct{}{}
		if _, exists := initialGenerations[route.Declaration.Generation]; !exists {
			initialGenerations[route.Declaration.Generation] = struct{}{}
			controller.initialGenerations = append(controller.initialGenerations, route.Declaration.Generation)
		}
		declarations = append(declarations, route.Declaration)
	}
	for _, name := range sortedControllerRouteNames(routes) {
		declarations = append(declarations, routes[name].declaration)
	}
	catalog, err := NewCatalog(declarations)
	if err != nil {
		return nil, nil, cleanupConstruction(err)
	}
	controller.routes = routes
	controller.catalog = catalog
	return controller, catalog, nil
}

func cleanupControllerModulePlans(plans map[functionOwner]controllerModulePlan) (result error) {
	for _, plan := range plans {
		if plan.owner != nil {
			plan.owner.Release()
			continue
		}
		if plan.agentBundle != nil {
			plan.agentBundle.retire()
			result = joinRetainedBundleCleanup(
				result,
				plan.agentBundle.wait(context.Background()),
			)
		}
	}
	return result
}

func (c *Controller) Bind(mutations jobmgr.FunctionMutationPort, publication *Publication) error {
	if c == nil || mutations == nil || publication == nil {
		return errors.New("jobmgr Function controller: invalid binding")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mutations != nil || c.publication != nil || c.activated || c.draining || c.terminated || c.dirty != nil {
		return errors.New("jobmgr Function controller: duplicate binding")
	}
	c.mutations = mutations
	c.publication = publication
	return nil
}

// AbortConstruction cleans handler generations that never became externally
// visible. A private kernel may already hold the catalog and mutation port, but
// its loop must not have started.
func (c *Controller) AbortConstruction(ctx context.Context) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("jobmgr Function controller: nil construction abort context")
	}
	c.mu.Lock()
	if c.activated || c.draining || c.terminated {
		c.mu.Unlock()
		return errors.New("jobmgr Function controller: construction abort after activation")
	}
	c.terminated = true
	groups := c.groups
	initial := c.initialGenerations
	c.groups = nil
	c.routes = nil
	c.initialGenerations = nil
	c.mu.Unlock()
	return errors.Join(
		c.cleanupUnpublishedGroups(ctx, groups),
		c.cleanupModuleBundles(ctx),
		c.cleanupInitialRoutes(ctx, initial),
	)
}

func (c *Controller) Activate() error {
	if c == nil {
		return errors.New("jobmgr Function controller: nil activation")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mutations == nil || c.publication == nil || c.activated || c.draining || c.terminated || c.dirty != nil {
		return errors.New("jobmgr Function controller: invalid activation")
	}
	records := c.publicationRecordsLocked(c.routes)
	changes := make([]PublicationChange, 0, len(records))
	for index := range records {
		record := records[index]
		changes = append(changes, PublicationChange{
			Name:   record.Name,
			Record: &record,
		})
	}
	if err := c.publication.ApplyInitialSnapshot(c.epoch, c.version, changes); err != nil {
		c.dirty = errors.Join(c.dirty, err)
		return err
	}
	c.activated = true
	return nil
}

func (c *Controller) publishJob(
	ctx context.Context,
	identity lifecycle.ResourceIdentity,
	bundle *functionBundle,
	methods []funcapi.FunctionConfig,
) error {
	if ctx == nil || !identity.Valid() || bundle == nil || bundle.job == nil ||
		identity.ID != bundle.job.FullName() ||
		bundle.job.ModuleName() == "" ||
		bundle.job.Name() == "" {
		return errors.New("jobmgr Function controller: invalid job publication")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.usableLocked(); err != nil {
		return err
	}
	job := bundle.job
	_, ok := c.modules.Lookup(job.ModuleName())
	if !ok {
		return errors.New("jobmgr Function controller: job module is not registered")
	}
	jobs := c.jobs[job.ModuleName()]
	if _, exists := jobs.byName[job.Name()]; exists {
		return errors.New("jobmgr Function controller: job is already published")
	}
	jobs.add(job.Name(), controllerJob{
		identity: identity,
		bundle:   bundle,
		methods:  slices.Clone(methods),
	})
	if err := c.reconcileOwnerLocked(ctx, functionOwner{name: job.ModuleName()}); err != nil {
		if c.dirty == nil {
			jobs.remove(job.Name())
		}
		return err
	}
	return nil
}

func (c *Controller) detachJob(
	ctx context.Context,
	identity lifecycle.ResourceIdentity,
	bundle *functionBundle,
) error {
	if ctx == nil || !identity.Valid() || bundle == nil || bundle.job == nil {
		return errors.New("jobmgr Function controller: invalid job close")
	}
	job := bundle.job
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.draining {
		if err := c.usableLocked(); err != nil {
			return err
		}
	}
	jobs := c.jobs[job.ModuleName()]
	if jobs == nil {
		return nil
	}
	current, exists := jobs.byName[job.Name()]
	if !exists {
		return nil
	}
	if current.identity != identity || current.bundle != bundle {
		return errors.New("jobmgr Function controller: stale job close")
	}
	jobs.remove(job.Name())
	if c.draining {
		return nil
	}
	if err := c.reconcileOwnerLocked(ctx, functionOwner{name: job.ModuleName()}); err != nil {
		if c.dirty == nil {
			jobs.add(job.Name(), current)
		}
		return err
	}
	return nil
}

func (c *Controller) ReconcileModule(ctx context.Context, module string) error {
	return c.reconcileOwner(ctx, functionOwner{name: module})
}

func (c *Controller) Stop(ctx context.Context, epoch uint64) error {
	if c == nil {
		return nil
	}
	if ctx == nil {
		return errors.New("jobmgr Function controller: nil stop context")
	}
	c.mu.Lock()
	if epoch != c.epoch || !c.draining || c.terminated {
		c.mu.Unlock()
		return errors.New("jobmgr Function controller: invalid stop")
	}
	c.terminated = true
	dirty := c.dirty
	c.mu.Unlock()
	return errors.Join(dirty, c.cleanupModuleBundles(ctx))
}

// BeginShutdown withdraws external routes before CommandKernel closes the
// catalog. Job handles may still close afterward; in that mode they wait for
// catalog-owned generation cleanup without submitting another mutation.
func (c *Controller) BeginShutdown(epoch uint64) error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if epoch != c.epoch {
		return errors.New("jobmgr Function controller: invalid shutdown generation")
	}
	if c.terminated {
		return errors.New("jobmgr Function controller: shutdown after stop")
	}
	if c.draining {
		return c.dirty
	}
	c.draining = true
	if c.publication == nil {
		c.dirty = errors.Join(c.dirty, errors.New("jobmgr Function controller: shutdown before binding"))
		return c.dirty
	}
	c.dirty = errors.Join(c.dirty, c.publication.Stop(epoch))
	return c.dirty
}

func (c *Controller) usableLocked() error {
	if c.dirty != nil {
		return c.dirty
	}
	if !c.activated || c.draining || c.terminated || c.mutations == nil || c.publication == nil {
		return errors.New("jobmgr Function controller: not active")
	}
	return nil
}

// TracksJobs reports whether a process provider needs this module's publication
// and detach events even when the jobs declare no Functions of their own.
func (c *Controller) TracksJobs(module string) bool {
	jobs := c.jobs[module]
	return jobs != nil && len(jobs.providers) != 0
}

// A membership change or a late availability poll uses one live observation
// for all providers of the module, even when an exited job awaits detach.
func (c *Controller) reconcileOwnerLocked(ctx context.Context, owner functionOwner) error {
	owners := []functionOwner{owner}
	module := owner.name
	if owner.process {
		module = c.plans[owner].runningJobModule
	}
	running := false
	if jobs := c.jobs[module]; jobs != nil && len(jobs.providers) != 0 {
		running = jobs.hasRunning()
		if owner.process {
			owners = jobs.providers
		} else {
			owners = append(owners, jobs.providers...)
		}
	}

	unpublished := make(map[controllerGroupKey]*controllerGroup)
	cleanupUnpublished := true
	defer func() {
		if cleanupUnpublished {
			_ = c.cleanupUnpublishedGroups(context.WithoutCancel(ctx), unpublished)
		}
	}()
	nextGroups := make(map[controllerGroupKey]*controllerGroup, len(c.groups))
	for key, group := range c.groups {
		if !slices.Contains(owners, key.owner) {
			nextGroups[key] = group
		}
	}
	for _, owner := range owners {
		if c.plans[owner].runningJobModule != "" && !running {
			continue
		}
		desired, err := c.buildOwnerGroups(owner, unpublished)
		if err != nil {
			cleanupUnpublished = false
			return errors.Join(err, c.cleanupUnpublishedGroups(context.WithoutCancel(ctx), unpublished))
		}
		maps.Copy(nextGroups, desired)
	}
	nextRoutes, err := indexControllerRoutes(nextGroups, c.initialNames)
	if err != nil {
		return err
	}
	routeChanges := controllerRouteChanges(c.routes, nextRoutes)
	if len(routeChanges) == 0 {
		c.groups = nextGroups
		cleanupUnpublished = false
		_ = c.cleanupUnpublishedGroups(context.WithoutCancel(ctx), unpublished)
		return nil
	}
	mutation, err := c.catalog.NewMutation(c.version, routeChanges)
	if err != nil {
		return err
	}
	defer func() {
		_ = mutation.Discard()
	}()
	publicationChanges := controllerPublicationChanges(c.routes, nextRoutes)
	expectedVersion := c.version + 1
	transitionCtx := context.WithoutCancel(ctx)
	err = c.publication.ApplyTransition(
		c.epoch,
		expectedVersion,
		publicationChanges,
		func() error {
			return c.mutations.QuiesceFunctions(ctx, mutation)
		},
		func() error {
			version, mutationErr := c.mutations.CommitFunctions(transitionCtx, mutation)
			if mutationErr != nil {
				return mutationErr
			}
			// The catalog commit transfers ownership of every new generation
			// and retires the predecessors. No later publication failure may
			// roll that transition back or clean catalog-owned handlers.
			c.version = version
			c.groups = nextGroups
			c.routes = nextRoutes
			cleanupUnpublished = false
			if version != expectedVersion {
				return errors.New("jobmgr Function controller: mutation version mismatch")
			}
			return nil
		},
		func() error {
			return c.mutations.AbortFunctions(transitionCtx, mutation)
		},
	)
	err = errors.Join(err, mutation.Discard())
	if err != nil {
		c.dirty = errors.Join(c.dirty, err)
		return err
	}
	return nil
}

func (c *Controller) buildOwnerGroups(
	owner functionOwner,
	unpublished map[controllerGroupKey]*controllerGroup,
) (map[controllerGroupKey]*controllerGroup, error) {
	desired := make(map[controllerGroupKey]*controllerGroup)
	add := func(group *controllerGroup, err error) error {
		if err != nil {
			return err
		}
		if group != nil {
			desired[group.key] = group
			if c.groups[group.key] != group {
				unpublished[group.key] = group
			}
		}
		return nil
	}
	if err := add(c.buildAgentGroup(owner)); err != nil {
		return nil, err
	}
	if owner.process {
		return desired, nil
	}
	module := owner.name
	creator := c.modules[module]
	jobs := c.jobs[module].byName
	if len(jobs) == 0 {
		return desired, nil
	}
	if shared := c.plans[owner].shared; len(shared) != 0 {
		bundles := make(map[string]*functionBundle, len(jobs))
		for name, job := range jobs {
			bundles[name] = job.bundle
		}
		key := controllerGroupKey{owner: owner, scope: "shared"}
		if err := c.buildJobGroups(key, methodGenerationShared, creator.InstancePolicy, shared, bundles, add); err != nil {
			return nil, err
		}
	}
	if creator.InstanceFunctions == nil {
		return desired, nil
	}
	for _, name := range slices.Sorted(maps.Keys(jobs)) {
		job := jobs[name]
		if len(job.methods) == 0 {
			continue
		}
		key := controllerGroupKey{owner: owner, scope: "instance/" + name}
		bundles := map[string]*functionBundle{name: job.bundle}
		if err := c.buildJobGroups(key, methodGenerationInstance, creator.InstancePolicy, job.methods, bundles, add); err != nil {
			return nil, err
		}
	}
	return desired, nil
}

func (c *Controller) buildAgentGroup(owner functionOwner) (*controllerGroup, error) {
	plan := c.plans[owner]
	if len(plan.agent) == 0 {
		return nil, nil
	}
	methods := c.availableAgentMethods(owner)
	return c.buildGroup(
		controllerGroupKey{owner: owner, scope: "agent"},
		methodGenerationAgent,
		collectorapi.InstancePolicyPerJob,
		methods,
		map[string]*functionBundle{"": plan.agentBundle},
		true,
	)
}

// Methods with independent readiness need independent catalog lifetimes. A
// change to one method must not retire a sibling that still serves requests.
func (c *Controller) buildJobGroups(
	key controllerGroupKey,
	kind methodGenerationKind,
	policy collectorapi.InstancePolicy,
	methods []funcapi.FunctionConfig,
	bundles map[string]*functionBundle,
	add func(*controllerGroup, error) error,
) error {
	gated := false
	for _, bundle := range bundles {
		if bundle.pollable {
			gated = true
			break
		}
	}
	if !gated {
		return add(c.buildGroup(key, kind, policy, methods, bundles, true))
	}
	for i, method := range methods {
		key.method = method.ID
		ready := false
		for _, bundle := range bundles {
			if bundle.available(method.ID) {
				ready = true
				break
			}
		}
		if err := add(c.buildGroup(key, kind, policy, methods[i:i+1], bundles, ready)); err != nil {
			return err
		}
	}
	return nil
}

func (c *Controller) buildGroup(
	key controllerGroupKey,
	kind methodGenerationKind,
	policy collectorapi.InstancePolicy,
	methods []funcapi.FunctionConfig,
	bundles map[string]*functionBundle,
	ready bool,
) (*controllerGroup, error) {
	owner := key.owner
	module := owner.name
	if len(methods) == 0 {
		return nil, nil
	}
	signature, err := controllerGroupSignature(kind, methods)
	if err != nil {
		return nil, err
	}
	if current := c.groups[key]; current != nil && current.signature == signature {
		if !ready && current.generation == nil {
			return current, nil
		}
		if ready && current.generation != nil && maps.Equal(current.generation.bundles, bundles) {
			return current, nil
		}
	}
	group := &controllerGroup{
		key:       key,
		signature: signature,
		routes:    make(map[string]controllerRoute),
	}
	for _, method := range methods {
		names := []string{funcapi.FunctionName(module, method)}
		if kind != methodGenerationInstance {
			names = funcapi.FunctionNames(module, method)
		}
		for _, name := range names {
			if reserved, ok := c.processNames[name]; ok && reserved != owner {
				return nil, errors.New("jobmgr Function controller: Function collides with process provider")
			}
			if !validFunctionName(name) {
				return nil, errors.New("jobmgr Function controller: invalid public name")
			}
			if _, exists := group.routes[name]; exists {
				return nil, errors.New("jobmgr Function controller: duplicate public name")
			}
			group.routes[name] = controllerRoute{
				module: module,
				declaration: Declaration{
					ID:                  method.ID,
					PublicName:          name,
					RawPayload:          method.RawRequest,
					CooperativeCancel:   true,
					CooperativeDeadline: true,
				},
				publication: methodPublicationRecord(name, module, method, 0),
			}
		}
	}
	if !ready {
		return group, nil // reserve declared names without acquiring a handler generation
	}
	c.nextID++
	if c.nextID == 0 {
		return nil, errors.New("jobmgr Function controller: generation wrapped")
	}
	id := module + "/" + strconv.FormatUint(c.nextID, 10)
	group.generation, err = newMethodGeneration(id, module, kind, policy, methods, bundles)
	if err != nil {
		return nil, err
	}
	if module := c.plans[owner].runningJobModule; module != "" {
		group.generation.requiredJobs = c.jobs[module]
	}
	if key.method != "" && len(bundles) > 1 {
		group.generation.selectorMu = &c.ownerAvailabilityLocked(owner).selectors
	}
	declaration := group.generation.declaration()
	for name, route := range group.routes {
		route.declaration.Generation = declaration
		route.publication.Generation = c.nextID
		group.routes[name] = route
	}
	return group, nil
}

func (c *Controller) availableAgentMethods(owner functionOwner) []funcapi.FunctionConfig {
	current := c.groups[controllerGroupKey{owner: owner, scope: "agent"}]
	methods := make([]funcapi.FunctionConfig, 0, len(c.plans[owner].agent))
	for _, method := range c.plans[owner].agent {
		published := false
		if current != nil && current.generation != nil {
			_, published = current.generation.methods[method.ID]
		}
		if published ||
			method.Available == nil ||
			c.plans[owner].agentBundle.available(method.ID) {
			methods = append(methods, method)
		}
	}
	return methods
}

func validateConfiguredMethods(module string, methods []funcapi.FunctionConfig) ([]funcapi.FunctionConfig, error) {
	valid := make([]funcapi.FunctionConfig, 0, len(methods))
	seen := make(map[string]struct{}, len(methods))
	for _, method := range methods {
		if method.ID == "" {
			return nil, errors.New("jobmgr Function controller: empty method ID")
		}
		if _, exists := seen[method.ID]; exists {
			return nil, errors.New("jobmgr Function controller: duplicate method ID")
		}
		seen[method.ID] = struct{}{}
		switch method.Version {
		case 0, 3:
		case 1:
			if !method.RawRequest || method.ManagedInfo {
				return nil, fmt.Errorf("jobmgr Function controller: method %q version 1 requires RawRequest without ManagedInfo", method.ID)
			}
		default:
			return nil, fmt.Errorf("jobmgr Function controller: method %q unsupported version %d", method.ID, method.Version)
		}
		if method.TimeoutSeconds < 0 {
			return nil, fmt.Errorf("jobmgr Function controller: method %q invalid timeout %d", method.ID, method.TimeoutSeconds)
		}
		if method.DynamicInfo && method.RawRequest {
			return nil, fmt.Errorf("jobmgr Function controller: method %q DynamicInfo requires structured request handling", method.ID)
		}
		if method.ManagedInfo && !method.RawRequest {
			return nil, fmt.Errorf("jobmgr Function controller: method %q ManagedInfo requires RawRequest", method.ID)
		}
		if len(method.AcceptedParams) != 0 && !method.RawRequest {
			return nil, fmt.Errorf("jobmgr Function controller: method %q AcceptedParams requires RawRequest", method.ID)
		}
		if !method.RawRequest {
			if err := rejectRawOnlySelectorFlags(method.RequiredParams); err != nil {
				return nil, fmt.Errorf("jobmgr Function controller: method %q: %w", method.ID, err)
			}
		}
		if err := funcapi.ValidateFocusParams(method.RequiredParams); err != nil {
			return nil, fmt.Errorf("jobmgr Function controller: method %q: %w", method.ID, err)
		}
		if err := funcapi.ValidateParamDependencies(method.RequiredParams); err != nil {
			return nil, fmt.Errorf("jobmgr Function controller: method %q: %w", method.ID, err)
		}
		if !validQuotedProtocolField(method.Help) {
			return nil, errors.New("jobmgr Function controller: invalid Function help")
		}
		if !validQuotedProtocolField(method.Tags) {
			return nil, errors.New("jobmgr Function controller: invalid Function tags")
		}
		publicNames := make(map[string]struct{}, len(method.Aliases)+1)
		primary := funcapi.FunctionName(module, method)
		publicNames[primary] = struct{}{}
		for _, alias := range method.Aliases {
			if alias == "" {
				return nil, errors.New("jobmgr Function controller: empty Function alias")
			}
			if _, exists := publicNames[alias]; exists {
				return nil, errors.New("jobmgr Function controller: duplicate Function alias")
			}
			publicNames[alias] = struct{}{}
		}
		valid = append(valid, method)
	}
	slices.SortFunc(valid, func(a, b funcapi.FunctionConfig) int {
		return cmp.Compare(a.ID, b.ID)
	})
	return valid, nil
}

func controllerGroupSignature(
	kind methodGenerationKind,
	methods []funcapi.FunctionConfig,
) (string, error) {
	digest := sha256.New()
	_ = binary.Write(digest, binary.BigEndian, uint8(kind))
	for _, method := range methods {
		writeDigestString(digest, method.ID)
		writeDigestString(digest, method.FunctionName)
		writeDigestString(digest, method.Name)
		writeDigestUint64(digest, uint64(method.UpdateEvery))
		writeDigestString(digest, method.Help)
		writeDigestBool(digest, method.RequireSameSpace)
		writeDigestBool(digest, method.RequireCloud)
		writeDigestBool(digest, method.RequireCommercial)
		writeDigestString(digest, method.Tags)
		writeDigestString(digest, method.ResponseType)
		writeDigestUint64(digest, uint64(method.Version))
		writeDigestUint64(digest, uint64(method.TimeoutSeconds))
		writeDigestBool(digest, method.RawRequest)
		writeDigestBool(digest, method.ManagedInfo)
		writeDigestBool(digest, method.DynamicInfo)
		writeDigestBool(digest, method.HasHistory)
		writeDigestUint64(digest, uint64(len(method.AcceptedParams)))
		for _, name := range method.AcceptedParams {
			writeDigestString(digest, name)
		}
		for _, alias := range method.Aliases {
			writeDigestString(digest, alias)
		}
		for _, parameter := range method.RequiredParams {
			writeDigestString(digest, parameter.ID)
			writeDigestString(digest, parameter.Name)
			writeDigestString(digest, parameter.Help)
			writeDigestUint64(digest, uint64(parameter.Selection))
			writeDigestBool(digest, parameter.UniqueView)
			writeDigestString(digest, parameter.ValueSeparator)
			focus, err := json.Marshal(parameter.Focus)
			if err != nil {
				return "", fmt.Errorf("jobmgr Function controller: method %q focus: %w", method.ID, err)
			}
			writeDigestString(digest, string(focus))
			writeDigestUint64(digest, uint64(len(parameter.DependsOn)))
			for _, id := range parameter.DependsOn {
				writeDigestString(digest, id)
			}
			writeDigestBool(digest, parameter.UnsetOnNotFound)
			writeDigestBool(digest, parameter.AcceptsUnlisted)
			for _, option := range parameter.Options {
				writeDigestString(digest, option.ID)
				writeDigestString(digest, option.Name)
				writeDigestBool(digest, option.Default)
				writeDigestBool(digest, option.Disabled)
				writeDigestString(digest, option.Column)
				writeDigestUint64(digest, uint64(len(option.Aliases)))
				for _, alias := range option.Aliases {
					writeDigestString(digest, alias)
				}
				if option.Sort != nil {
					writeDigestString(digest, option.Sort.String())
				} else {
					writeDigestString(digest, "")
				}
			}
		}
		presentation, err := json.Marshal(method.Presentation())
		if err != nil {
			return "", fmt.Errorf("jobmgr Function controller: method %q presentation: %w", method.ID, err)
		}
		writeDigestString(digest, string(presentation))
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}

func methodPublicationRecord(
	name string,
	module string,
	method funcapi.FunctionConfig,
	generation uint64,
) PublicationRecord {
	help := method.Help
	if help == "" {
		help = fmt.Sprintf("%s %s data function", module, method.ID)
	}
	access := methodAccess(method)
	tags := method.Tags
	if tags == "" {
		tags = "top"
	}
	return PublicationRecord{
		Name:       name,
		Generation: generation,
		Timeout:    cmp.Or(method.TimeoutSeconds, 60),
		Help:       help,
		Tags:       tags,
		Access:     access,
		Priority:   100,
		Version:    cmp.Or(method.Version, 3),
	}
}

// Check the strongest requirement first so combining flags cannot relax access.
func methodAccess(method funcapi.FunctionConfig) string {
	switch {
	case method.RequireCommercial:
		return "0x0017"
	case method.RequireCloud:
		return "0x0013"
	case method.RequireSameSpace:
		return "0x0003"
	default:
		return "0x0000"
	}
}

func indexControllerRoutes(groups map[controllerGroupKey]*controllerGroup, initialNames map[string]struct{}) (map[string]controllerRoute, error) {
	routes := make(map[string]controllerRoute)
	keys := slices.Collect(maps.Keys(groups))
	slices.SortFunc(keys, func(a, b controllerGroupKey) int {
		if a.owner.process != b.owner.process {
			if a.owner.process {
				return 1
			}
			return -1
		}
		if n := cmp.Compare(a.owner.name, b.owner.name); n != 0 {
			return n
		}
		if n := cmp.Compare(a.scope, b.scope); n != 0 {
			return n
		}
		return cmp.Compare(a.method, b.method)
	})
	for _, key := range keys {
		group := groups[key]
		for name, route := range group.routes {
			if _, exists := initialNames[name]; exists {
				return nil, errors.New("jobmgr Function controller: collector Function collides with initial route")
			}
			if current, exists := routes[name]; exists {
				return nil, fmt.Errorf(
					"jobmgr Function controller: public name %q collides between %s and %s",
					name,
					current.module,
					route.module,
				)
			}
			routes[name] = route
		}
	}
	// Check ownership across all declarations before keeping only publishable routes.
	maps.DeleteFunc(routes, func(_ string, route controllerRoute) bool { return route.declaration.Generation == nil })
	return routes, nil
}

// controllerChanges walks the changed route names between current and next,
// emitting removed(name) for a route that disappeared and present(name, route)
// otherwise. It backs the route and publication change builders below.
func controllerChanges[T any](
	current map[string]controllerRoute,
	next map[string]controllerRoute,
	removed func(name string) T,
	present func(name string, route controllerRoute) T,
) []T {
	names := controllerChangedRouteNames(current, next)
	changes := make([]T, 0, len(names))
	for _, name := range names {
		route, exists := next[name]
		if !exists {
			changes = append(changes, removed(name))
			continue
		}
		changes = append(changes, present(name, route))
	}
	return changes
}

func controllerRouteChanges(current map[string]controllerRoute, next map[string]controllerRoute) []RouteChange {
	return controllerChanges(current, next,
		func(name string) RouteChange {
			return RouteChange{
				PublicName: name,
			}
		},
		func(name string, route controllerRoute) RouteChange {
			declaration := route.declaration
			return RouteChange{
				PublicName:  name,
				Declaration: &declaration,
			}
		},
	)
}

func controllerPublicationChanges(
	current map[string]controllerRoute,
	next map[string]controllerRoute,
) []PublicationChange {
	return controllerChanges(current, next,
		func(name string) PublicationChange {
			return PublicationChange{
				Name: name,
			}
		},
		func(name string, route controllerRoute) PublicationChange {
			record := route.publication
			return PublicationChange{
				Name:   name,
				Record: &record,
			}
		},
	)
}

func controllerChangedRouteNames(current map[string]controllerRoute, next map[string]controllerRoute) []string {
	changed := make(map[string]struct{})
	for name, currentRoute := range current {
		nextRoute, exists := next[name]
		if !exists ||
			currentRoute.publication != nextRoute.publication ||
			currentRoute.declaration.Generation != nextRoute.declaration.Generation {
			changed[name] = struct{}{}
		}
	}
	for name := range next {
		if _, exists := current[name]; !exists {
			changed[name] = struct{}{}
		}
	}
	return slices.Sorted(maps.Keys(changed))
}

func sortedControllerRouteNames(routes map[string]controllerRoute) []string {
	return slices.Sorted(maps.Keys(routes))
}

func (c *Controller) publicationRecordsLocked(routes map[string]controllerRoute) []PublicationRecord {
	names := sortedControllerRouteNames(routes)
	records := make([]PublicationRecord, 0, len(names))
	for _, name := range names {
		records = append(records, routes[name].publication)
	}
	return records
}

func (c *Controller) cleanupInitialRoutes(
	ctx context.Context,
	generations []*HandlerGenerationDeclaration,
) (err error) {
	for _, generation := range generations {
		if generation == nil || generation.Cleanup == nil {
			continue
		}
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					err = errors.Join(
						err,
						fmt.Errorf("jobmgr Function controller: initial route cleanup panic: %v", recovered),
					)
				}
			}()
			err = errors.Join(err, generation.Cleanup(ctx))
		}()
	}
	return err
}

func (c *Controller) cleanupModuleBundles(ctx context.Context) (result error) {
	if c == nil {
		return nil
	}
	seen := make(map[*functionBundle]struct{})
	var bundles []*functionBundle
	c.mu.Lock()
	for _, plan := range c.plans {
		if plan.agentBundle != nil {
			if _, ok := seen[plan.agentBundle]; !ok {
				seen[plan.agentBundle] = struct{}{}
				bundles = append(bundles, plan.agentBundle)
			}
		}
	}
	for _, jobs := range c.jobs {
		for _, job := range jobs.byName {
			if job.bundle != nil {
				if _, ok := seen[job.bundle]; !ok {
					seen[job.bundle] = struct{}{}
					bundles = append(bundles, job.bundle)
				}
			}
		}
	}
	c.mu.Unlock()
	for _, bundle := range bundles {
		var owner *modulePlanOwner
		for _, plan := range c.plans {
			if plan.agentBundle == bundle {
				owner = plan.owner
				break
			}
		}
		if owner != nil {
			owner.Release()
			continue
		}
		bundle.retire()
		result = errors.Join(result, bundle.wait(ctx))
	}
	return result
}

func (c *Controller) cleanupUnpublishedGroups(ctx context.Context, groups map[controllerGroupKey]*controllerGroup) (err error) {
	seen := make(map[*methodGeneration]struct{})
	for _, group := range groups {
		if group == nil || group.generation == nil {
			continue
		}
		if _, exists := seen[group.generation]; exists {
			continue
		}
		seen[group.generation] = struct{}{}
		err = errors.Join(err, group.generation.cleanup(ctx))
	}
	return err
}

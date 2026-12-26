// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	secretresolver "github.com/netdata/netdata/go/plugins/plugin/agent/secrets/resolver"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/hostoutput"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/runtimecomp"
)

type ModuleCatalog interface {
	Lookup(string) (collectorapi.Creator, bool)
}

type RuntimeJob interface {
	ManagedJob
	collectorapi.RuntimeJob

	AutoDetectionManaged(context.Context) error
	AutoDetectionEvery() int
	RetryAutoDetection() bool
	CleanupRejected()
	TickAt(int, time.Time)
}

type ProcessHandlerLifecycle interface {
	Publish() error
	CloseAndDrain(context.Context) error
	Detach(context.Context) error
	Finalize(context.Context) error
}

type StagedHandlerLifecycle interface {
	CloseAndDrain(context.Context) error
}

type JobHandlerStager interface {
	// TracksJobs requests lifecycle events for a process provider without
	// making the module eligible for function_only collection.
	TracksJobs(module string) bool
	// Stage returns any partially constructed lifecycle even when err is
	// non-nil. A nil lifecycle means internal rollback completed; an
	// unprovable rollback must mark err as retained ownership.
	Stage(RuntimeJob) (StagedHandlerLifecycle, error)
}

type JobHandlerAttacher interface {
	// Attach returns the lifecycle that owns a completed or partial transfer.
	// An error with neither lifecycle nor retained ownership means staged
	// ownership was not consumed.
	Attach(lifecycle.ResourceIdentity, StagedHandlerLifecycle) (ProcessHandlerLifecycle, error)
}

type FactoryConfig struct {
	Epoch         uint64                                        // target run generation
	PluginName    string                                        // owning plugin name stamped into job config
	Attempts      jobmgr.ProcessAttemptAuthority                // process-owned candidate authority
	Modules       ModuleCatalog                                 // collector creator registry
	Frames        *lifecycle.FrameOwner                         // frame owner used as the collector output sink
	CleanupOutput *CleanupOutputGate                            // process-lifetime accepted-cleanup output
	ConfigModules *ConfigModuleFactory                          // resolved config application and short-lived probes
	Runtime       runtimecomp.Service                           // V2 runtime service dependency
	Publication   *hostoutput.Publisher                         // shared host metadata publisher for V1 and V2 jobs
	Vnode         func(string) (jobruntime.VnodeSnapshot, bool) // vnode snapshot lookup by name
	// NoVnodes says the plugin has no virtual nodes: a job that names one is
	// an invalid configuration instead of waiting for the vnode.
	NoVnodes bool

	CollectionOffset func(jobName string, updateEvery int) time.Duration // optional periodic start offset

	// VnodeOwnership reads a configured vnode's identity GUID and ha option.
	VnodeOwnership  func(string) (guid string, ha *ownershipunit.Option, ok bool)
	HandlerStager   JobHandlerStager          // run-detached Function-handler staging
	HandlerAttacher JobHandlerAttacher        // run-owned Function publication attachment
	Scheduler       *Scheduler                // tick/registration scheduler
	Observer        lifecycle.RuntimeObserver // runtime gauge sink
	Ownership       OwnershipGate             // high availability gate; nil: every job collects
}

// Factory owns collector construction, validation, and transfer. It does not
// own current-job indexing or lifecycle state.
type Factory struct {
	config           FactoryConfig
	startupTimeout   time.Duration
	notifyRunFailure func(lifecycle.ResourceIdentity, *jobruntime.RunFailure)
	notifyRunReady   func(lifecycle.ResourceIdentity)
	runtimeStaging   bool
	runWithoutClaims func(context.Context, func(context.Context) error) (error, error)
}

type factoryAttachment struct {
	runtime          runtimecomp.Service
	vnode            func(string) (jobruntime.VnodeSnapshot, bool)
	gated            bool // the run has an ownership gate
	handlerAttacher  JobHandlerAttacher
	scheduler        *Scheduler
	observer         lifecycle.RuntimeObserver
	notifyRunFailure func(lifecycle.ResourceIdentity, *jobruntime.RunFailure)
	notifyRunReady   func(lifecycle.ResourceIdentity)
}

func (f *Factory) attachment() factoryAttachment {
	if f == nil {
		return factoryAttachment{}
	}
	return factoryAttachment{
		runtime:          f.config.Runtime,
		vnode:            f.config.Vnode,
		gated:            f.config.Ownership != nil,
		handlerAttacher:  f.config.HandlerAttacher,
		scheduler:        f.config.Scheduler,
		observer:         f.config.Observer,
		notifyRunFailure: f.notifyRunFailure,
		notifyRunReady:   f.notifyRunReady,
	}
}

func (fa factoryAttachment) attach(
	candidate ConstructedJob,
	identity lifecycle.ResourceIdentity,
	owner *stagedJobOwner,
) (constructedJobAttachment, error) {
	if !identity.Valid() ||
		candidate.candidateJob == nil ||
		owner == nil ||
		fa.scheduler == nil {
		return constructedJobAttachment{}, errors.New("job output: invalid candidate attachment")
	}
	attached, err := newProcessManagedJob(
		candidate.Variant,
		candidate.candidateJob,
		identity,
		fa.scheduler,
		candidate.CollectorCleanup,
		owner,
	)
	if err != nil {
		return constructedJobAttachment{}, err
	}
	owner.notifyTerminal = func(failure *jobruntime.RunFailure) {
		if fa.notifyRunFailure != nil {
			fa.notifyRunFailure(identity, failure)
		}
	}
	owner.notifyStartup = func() {
		if fa.notifyRunReady != nil {
			fa.notifyRunReady(identity)
		}
	}
	attached.Observer = fa.observer
	attached.resolvedReferences = candidate.resolvedReferences
	attached.finalCleanup = candidate.finalCleanup
	attached.autoDetectionEvery = candidate.autoDetectionEvery
	attached.retryAutoDetection = candidate.retryAutoDetection
	attached.runtimeStage = candidate.runtimeStage
	attached.vnodeStage = candidate.vnodeStage
	attached.outputGate = candidate.outputGate
	attached.StagedHandlers = candidate.StagedHandlers
	attached.jobConfigIdentity = candidate.jobConfigIdentity
	attached.jobConfigLifecycle = candidate.jobConfigLifecycle
	attached.jobConfigSnapshot = candidate.jobConfigSnapshot
	attached.ownershipUnit = candidate.ownershipUnit
	attached.nodeHolding = candidate.nodeHolding
	if candidate.runtimeStage != nil || candidate.vnodeStage != nil {
		attached.attachProjections = func() error {
			var runtimeErr error
			if candidate.runtimeStage != nil {
				runtimeErr = candidate.runtimeStage.attach(fa.runtime)
			}
			if runtimeErr != nil {
				return runtimeErr
			}
			if candidate.vnodeStage != nil {
				live := pinVnodeLookup(fa.vnode, candidate.nodeHolding, fa.gated)
				if err := candidate.vnodeStage.attach(live); err != nil {
					return err
				}
			}
			return nil
		}
	}
	result := constructedJobAttachment{
		resources:   attached,
		transferred: true,
	}
	if candidate.StagedHandlers != nil {
		handlers, attachErr := callAttachHandlers(
			fa.handlerAttacher,
			identity,
			candidate.StagedHandlers,
		)
		if handlers != nil {
			attached.Handlers = handlers
			attached.StagedHandlers = nil
		}
		if attachErr != nil {
			result.resources = attached
			return result, attachErr
		}
		if handlers == nil {
			result.resources = attached
			return result, errors.New("job output: nil attached handler lifecycle")
		}
	}
	result.resources = attached
	return result, nil
}

func NewFactory(config FactoryConfig) (*Factory, error) {
	if config.Epoch == 0 ||
		config.PluginName == "" ||
		config.Attempts == nil ||
		config.Modules == nil ||
		config.Frames == nil ||
		config.CleanupOutput == nil ||
		config.ConfigModules == nil ||
		config.Publication == nil ||
		config.Scheduler == nil ||
		(config.HandlerStager == nil) != (config.HandlerAttacher == nil) {
		return nil, errors.New("job output: incomplete factory configuration")
	}
	return &Factory{
		config:           config,
		startupTimeout:   jobmgr.DefaultProcessAttemptFuse,
		runWithoutClaims: jobmgr.RunWithoutClaims,
	}, nil
}

func (f *Factory) ValidateConfig(ctx context.Context, config confgroup.Config) error {
	if f == nil || ctx == nil || config == nil {
		return errors.New("job output: invalid factory validation")
	}
	creator, ok := f.config.Modules.Lookup(config.Module())
	if !ok {
		return fmt.Errorf("job output: module %q is not registered", config.Module())
	}
	if err := validateFactoryConfigIdentity(config, creator); err != nil {
		return err
	}
	if config.FunctionOnly() && !creatorDeclaresFunctions(creator) {
		return invalidJobConfiguration(
			fmt.Errorf("job output: function_only is set but module %q declares no Functions", config.Module()),
		)
	}
	if err := checkOwnershipOption(config); err != nil {
		return err
	}
	if err := f.checkVnodeAvailable(config); err != nil {
		return err
	}
	return f.config.ConfigModules.Validate(ctx, config)
}

func (f *Factory) build(
	ctx context.Context,
	config confgroup.Config,
) (constructed ConstructedJob, resultErr error) {
	defer func() { resultErr = withJobConfigFailure(resultErr, "construction", "") }()
	if f == nil || ctx == nil || config == nil {
		return ConstructedJob{}, errors.New("job output: invalid factory build")
	}
	creator, ok := f.config.Modules.Lookup(config.Module())
	if !ok {
		return ConstructedJob{}, fmt.Errorf("job output: module %q is not registered", config.Module())
	}
	if err := validateFactoryConfigIdentity(config, creator); err != nil {
		return ConstructedJob{}, err
	}
	functionOnly := creator.FunctionOnly || config.FunctionOnly()
	hasFunctions := creatorDeclaresFunctions(creator)
	if functionOnly && !hasFunctions {
		return ConstructedJob{}, invalidJobConfiguration(
			fmt.Errorf(
				"job output: function_only is set but module %q declares no Functions",
				config.Module(),
			),
		)
	}
	if err := f.config.ConfigModules.checkNamedDependencies(config); err != nil {
		return ConstructedJob{}, err
	}
	vnode, err := f.lookupVNode(config)
	if err != nil {
		return ConstructedJob{}, err
	}
	ownershipUnit, err := f.resolveOwnershipUnit(ctx, config, vnode)
	if err != nil {
		return ConstructedJob{}, err
	}
	var job RuntimeJob
	var variant JobVariant
	var redactLifecycle bool
	var storeSnapshot secretresolver.AtomicScopeSnapshot
	var runtimeStage *stagedRuntimeService
	var vnodeStage *stagedVNodeLookup
	outputGate, err := newGenerationOutputGate(f.config.Frames)
	if err != nil {
		return ConstructedJob{}, err
	}
	if vnode.Vnode != nil {
		vnodeStage = newStagedVNodeLookup(config.Vnode(), vnode)
	}
	defer func() {
		if redactLifecycle && resultErr != nil {
			resultErr = redactResolvedLifecycleError(resultErr)
		}
	}()
	if creator.CreateV2 != nil {
		job, runtimeStage, storeSnapshot, redactLifecycle, err = f.buildV2(
			ctx,
			config,
			creator,
			functionOnly,
			vnode,
			vnodeStage,
			outputGate,
		)
		variant = JobVariantV2
	} else {
		job, storeSnapshot, redactLifecycle, err = f.buildV1(
			ctx,
			config,
			creator,
			functionOnly,
			vnode,
			vnodeStage,
			outputGate,
		)
		variant = JobVariantV1
	}
	if err != nil {
		return ConstructedJob{}, err
	}
	jobConfigIdentity := jobConfigIdentity(config)
	jobConfigLifecycle := creator.JobConfigLifecycle
	if nilInterfaceValue(jobConfigLifecycle) {
		jobConfigLifecycle = nil
	} else if !callJobConfigLifecycle(func() {
		jobConfigLifecycle.Bind(jobConfigIdentity, job)
	}) {
		jobConfigLifecycle = nil
	}
	cleanup := &factoryJobCleanup{
		job:          job,
		runtimeStage: runtimeStage,
		vnodeStage:   vnodeStage,
		redact:       redactLifecycle,
	}
	trackJobs := f.config.HandlerStager != nil && f.config.HandlerStager.TracksJobs(config.Module())
	constructed = ConstructedJob{
		Variant:            variant,
		CollectorCleanup:   cleanup.reject,
		autoDetection:      job.AutoDetectionManaged,
		autoDetectionEvery: job.AutoDetectionEvery,
		retryAutoDetection: job.RetryAutoDetection,
		finalCleanup:       cleanup.final,
		resolvedReferences: redactLifecycle,
		stageFunctions:     hasFunctions || trackJobs,
		candidateJob:       job,
		runtimeStage:       runtimeStage,
		vnodeStage:         vnodeStage,
		outputGate:         outputGate,
		storeSnapshot:      storeSnapshot,
		jobConfigIdentity:  jobConfigIdentity,
		jobConfigLifecycle: jobConfigLifecycle,
		ownershipUnit:      ownershipUnit,
		nodeHolding:        holdingOf(config, ownershipUnit, vnodeOwnershipOf(vnode)),
	}
	if hasFunctions && f.config.HandlerStager == nil {
		return constructed, errors.New("job output: function-bearing job has no handler lifecycle")
	}
	return constructed, nil
}

func (f *Factory) stageCandidateHandlers(candidate *ConstructedJob) error {
	if f == nil || candidate == nil || candidate.candidateJob == nil {
		return errors.New("job output: invalid candidate handler staging")
	}
	if !candidate.stageFunctions {
		return nil
	}
	if f.config.HandlerStager == nil || candidate.StagedHandlers != nil {
		return errors.New("job output: invalid candidate handler lifecycle")
	}
	handlers, err := callStageHandlers(f.config.HandlerStager, candidate.candidateJob)
	if handlers != nil {
		candidate.StagedHandlers = handlers
	}
	if err != nil {
		return err
	}
	if handlers == nil {
		return errors.New("job output: nil prepared handler lifecycle")
	}
	candidate.stageFunctions = false
	return nil
}

type factoryJobCleanup struct {
	once         sync.Once
	job          RuntimeJob
	runtimeStage *stagedRuntimeService
	vnodeStage   *stagedVNodeLookup
	redact       bool
	err          error
}

func (fjc *factoryJobCleanup) reject(context.Context) error {
	fjc.once.Do(func() {
		fjc.err = callJobLifecycle("rejected collector Cleanup", func() error {
			fjc.job.CleanupRejected()
			fjc.runtimeStage.close()
			fjc.vnodeStage.close()
			return nil
		})
		if fjc.redact {
			fjc.err = redactResolvedLifecycleError(fjc.err)
		}
	})
	return fjc.err
}

func (fjc *factoryJobCleanup) final(context.Context) error {
	fjc.once.Do(func() {
		fjc.err = callJobLifecycle("collector Cleanup", func() error {
			fjc.job.Cleanup()
			fjc.runtimeStage.close()
			fjc.vnodeStage.close()
			return nil
		})
		if fjc.redact {
			fjc.err = redactResolvedLifecycleError(fjc.err)
		}
	})
	return fjc.err
}

func callStageHandlers(
	stager JobHandlerStager,
	job RuntimeJob,
) (handlers StagedHandlerLifecycle, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			handlers = nil
			err = lifecycle.RetainOwnership(fmt.Errorf(
				"%w in handler preparation: %v",
				lifecycle.ErrTaskPanic,
				recovered,
			))
		}
	}()
	handlers, err = stager.Stage(job)
	if nilInterfaceValue(handlers) {
		handlers = nil
	}
	return handlers, err
}

func callAttachHandlers(
	attacher JobHandlerAttacher,
	identity lifecycle.ResourceIdentity,
	staged StagedHandlerLifecycle,
) (handlers ProcessHandlerLifecycle, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			handlers = nil
			err = lifecycle.RetainOwnership(fmt.Errorf(
				"%w in handler attachment: %v",
				lifecycle.ErrTaskPanic,
				recovered,
			))
		}
	}()
	handlers, err = attacher.Attach(identity, staged)
	if nilInterfaceValue(handlers) {
		handlers = nil
	}
	return handlers, err
}

func nilInterfaceValue(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func (f *Factory) buildV1(
	ctx context.Context,
	config confgroup.Config,
	creator collectorapi.Creator,
	functionOnly bool,
	vnode jobruntime.VnodeSnapshot,
	vnodeStage *stagedVNodeLookup,
	outputGate *generationOutputGate,
) (
	job RuntimeJob,
	storeSnapshot secretresolver.AtomicScopeSnapshot,
	redactLifecycle bool,
	err error,
) {
	if creator.Create == nil {
		return nil, nil, false, fmt.Errorf("job output: module %q has no V1 creator", config.Module())
	}
	var module collectorapi.CollectorV1
	defer func() {
		if recovered := recover(); recovered != nil {
			job = nil
			err = lifecycle.RetainOwnership(fmt.Errorf(
				"%w in V1 construction: %v",
				lifecycle.ErrTaskPanic,
				recovered,
			))
		}
		if err != nil && module != nil {
			cleanupErr := callFactoryModuleCleanup(ctx, module.Cleanup)
			if redactLifecycle {
				cleanupErr = redactResolvedLifecycleError(cleanupErr)
			}
			err = joinRetainedCleanup(err, cleanupErr)
		}
		if redactLifecycle && err != nil {
			err = redactResolvedLifecycleError(err)
		}
	}()
	module = creator.Create()
	if module == nil {
		return nil, nil, false, fmt.Errorf("job output: module %q returned a nil V1 collector", config.Module())
	}
	redactLifecycle, storeSnapshot, err =
		f.config.ConfigModules.applyResolvedWithSnapshot(ctx, config, module)
	if err != nil {
		return nil, nil, redactLifecycle, err
	}
	jobConfig := jobruntime.JobConfig{
		Publication:      f.config.Publication,
		PluginName:       f.config.PluginName,
		Name:             config.Name(),
		ModuleName:       config.Module(),
		FullName:         config.FullName(),
		Source:           factoryLogSource(config),
		Module:           module,
		Labels:           factoryLabels(config),
		Out:              outputGate,
		CleanupOut:       f.config.CleanupOutput,
		UpdateEvery:      config.UpdateEvery(),
		CollectionOffset: f.collectionOffset(config, functionOnly),
		AutoDetectEvery:  config.AutoDetectionRetry(),
		Priority:         config.Priority(),
		IsStock:          config.SourceType() == confgroup.TypeStock,
		FunctionOnly:     functionOnly,
	}
	if redactLifecycle {
		jobConfig.LifecycleErrorSanitizer = redactResolvedLifecycleError
	}
	if vnode.Vnode != nil {
		jobConfig.Vnode = *vnode.Vnode.Copy()
		jobConfig.VnodeName = config.Vnode()
		jobConfig.VnodeRevision = vnode.Revision
		jobConfig.VnodeMetadataRevision = vnode.MetadataRevision
		jobConfig.VnodeLookup = vnodeStage.Lookup
	}
	return jobruntime.NewJob(jobConfig), storeSnapshot, redactLifecycle, nil
}

func (f *Factory) collectionOffset(config confgroup.Config, functionOnly bool) time.Duration {
	if functionOnly || f.config.CollectionOffset == nil {
		return 0
	}
	return f.config.CollectionOffset(config.FullName(), config.UpdateEvery())
}

func (f *Factory) buildV2(
	ctx context.Context,
	config confgroup.Config,
	creator collectorapi.Creator,
	functionOnly bool,
	vnode jobruntime.VnodeSnapshot,
	vnodeStage *stagedVNodeLookup,
	outputGate *generationOutputGate,
) (
	job RuntimeJob,
	runtimeStage *stagedRuntimeService,
	storeSnapshot secretresolver.AtomicScopeSnapshot,
	redactLifecycle bool,
	err error,
) {
	var module collectorapi.CollectorV2
	defer func() {
		if recovered := recover(); recovered != nil {
			job = nil
			err = lifecycle.RetainOwnership(fmt.Errorf(
				"%w in V2 construction: %v",
				lifecycle.ErrTaskPanic,
				recovered,
			))
		}
		if err != nil && module != nil {
			cleanupErr := callFactoryModuleCleanup(ctx, module.Cleanup)
			if redactLifecycle {
				cleanupErr = redactResolvedLifecycleError(cleanupErr)
			}
			err = joinRetainedCleanup(err, cleanupErr)
		}
		if err != nil && runtimeStage != nil {
			runtimeStage.close()
			runtimeStage = nil
		}
		if redactLifecycle && err != nil {
			err = redactResolvedLifecycleError(err)
		}
	}()
	module = creator.CreateV2()
	if module == nil {
		return nil, nil, nil, false, fmt.Errorf("job output: module %q returned a nil V2 collector", config.Module())
	}
	redactLifecycle, storeSnapshot, err =
		f.config.ConfigModules.applyResolvedWithSnapshot(ctx, config, module)
	if err != nil {
		return nil, nil, nil, redactLifecycle, err
	}
	jobConfig := jobruntime.JobV2Config{
		PluginName:       f.config.PluginName,
		Name:             config.Name(),
		ModuleName:       config.Module(),
		FullName:         config.FullName(),
		Source:           factoryLogSource(config),
		Module:           module,
		Labels:           factoryLabels(config),
		Out:              outputGate,
		CleanupOut:       f.config.CleanupOutput,
		UpdateEvery:      config.UpdateEvery(),
		CollectionOffset: f.collectionOffset(config, functionOnly),
		AutoDetectEvery:  config.AutoDetectionRetry(),
		IsStock:          config.SourceType() == confgroup.TypeStock,
		FunctionOnly:     functionOnly,
		StoreFirst:       creator.StoreFirst,
		UseTickTime:      creator.UseTickTime,
		Publication:      f.config.Publication,
	}
	if f.runtimeStaging {
		// Assigned only when staged: a nil *stagedRuntimeService would be a
		// non-nil RuntimeService interface.
		runtimeStage = newStagedRuntimeService()
		jobConfig.RuntimeService = runtimeStage
	}
	if redactLifecycle {
		jobConfig.LifecycleErrorSanitizer = redactResolvedLifecycleError
	}
	if vnode.Vnode != nil {
		jobConfig.Vnode = *vnode.Vnode.Copy()
		jobConfig.VnodeName = config.Vnode()
		jobConfig.VnodeRevision = vnode.Revision
		jobConfig.VnodeMetadataRevision = vnode.MetadataRevision
		jobConfig.VnodeLookup = vnodeStage.Lookup
	}
	return jobruntime.NewJobV2(jobConfig), runtimeStage, storeSnapshot, redactLifecycle, nil
}

func callFactoryModuleCleanup(ctx context.Context, cleanup func(context.Context)) error {
	return callJobLifecycle("construction collector Cleanup", func() error {
		cleanup(context.WithoutCancel(ctx))
		return nil
	})
}

func joinRetainedCleanup(err, cleanupErr error) error {
	err = errors.Join(err, cleanupErr)
	if cleanupErr != nil {
		err = lifecycle.RetainOwnership(err)
	}
	return err
}

func (f *Factory) lookupVNode(config confgroup.Config) (jobruntime.VnodeSnapshot, error) {
	if config.Vnode() == "" {
		return jobruntime.VnodeSnapshot{}, nil
	}
	if err := f.checkVnodeAvailable(config); err != nil {
		return jobruntime.VnodeSnapshot{}, err
	}
	if f.config.Vnode == nil {
		return jobruntime.VnodeSnapshot{}, transientJobConstruction(
			withJobConfigFailure(
				fmt.Errorf("job output: vnode %q is unavailable", config.Vnode()),
				"vnode",
				"unavailable",
			),
		)
	}
	vnode, ok := f.config.Vnode(config.Vnode())
	if ok && vnode.Vnode == nil {
		return jobruntime.VnodeSnapshot{}, transientJobConstruction(withJobConfigFailure(fmt.Errorf("job output: vnode %q is awaiting identity acquisition", config.Vnode()), "vnode", "pending_vnode"))
	}
	if !ok {
		return jobruntime.VnodeSnapshot{}, transientJobConstruction(
			withJobConfigFailure(
				fmt.Errorf("job output: vnode %q is not registered", config.Vnode()),
				"vnode",
				"missing_vnode",
			),
		)
	}
	return vnode, nil
}

// checkVnodeAvailable rejects a job that names a vnode in a plugin that has
// no virtual nodes.
func (f *Factory) checkVnodeAvailable(config confgroup.Config) error {
	if !f.config.NoVnodes || config.Vnode() == "" {
		return nil
	}
	return invalidJobConfiguration(
		withJobConfigFailure(
			fmt.Errorf("job output: vnode %q: plugin %q has no virtual nodes", config.Vnode(), f.config.PluginName),
			"vnode",
			"no_vnodes",
		),
	)
}

func validateFactoryConfigIdentity(config confgroup.Config, creator collectorapi.Creator) error {
	if creator.InstancePolicy != collectorapi.InstancePolicySingle || config.Name() == config.Module() {
		return nil
	}
	return invalidJobConfiguration(
		fmt.Errorf(
			"job output: single-instance module %q requires config name %q, got %q",
			config.Module(),
			config.Module(),
			config.Name(),
		),
	)
}

func factoryLogSource(config confgroup.Config) string {
	if config.SourceType() != "" && config.SourceType() == config.Provider() {
		return config.SourceType()
	}
	return fmt.Sprintf("%s/%s", config.SourceType(), config.Provider())
}

func factoryLabels(config confgroup.Config) map[string]string {
	labels := make(map[string]string)
	for rawName, rawValue := range config.Labels() {
		name, nameOK := rawName.(string)
		value, valueOK := rawValue.(string)
		if nameOK && valueOK {
			labels[name] = value
		}
	}
	return labels
}

func creatorDeclaresFunctions(creator collectorapi.Creator) bool {
	return creator.SharedFunctions != nil || creator.AgentFunctions != nil || creator.InstanceFunctions != nil
}

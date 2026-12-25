// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"context"
	"errors"
	"os"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/containment"
	agentdiscovery "github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/discovery"
	functionadapter "github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/functions"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/joboutput"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/ownershipgate"
	secretadapter "github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/secrets"
	secretconfig "github.com/netdata/netdata/go/plugins/plugin/agent/secrets"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/hostoutput"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/framework/runtimecomp"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

type runJobServices struct {
	SNMPVnodeAcquirer vnodes.SNMPAcquirer
	PluginName        string                    // owning plugin name
	DynCfgSection     string                    // last DynCfg path part of the collector jobs (optional)
	Defaults          confgroup.Registry        // per-module config defaults
	Runtime           runtimecomp.Service       // runtime service dependency
	InitialVnodes     map[string]*vnodes.Config // file-configured vnodes
	DisableVnodes     bool                      // no vnode DynCfg route; vnode jobs are invalid
	Ownership         *ownershipgate.Gate       // high availability gate (optional)
	// wrapOwnership decorates the run's gate; tests use it to check the
	// gate against the job records.
	wrapOwnership func(joboutput.OwnershipGate) joboutput.OwnershipGate
}

type runGenerationConfig struct {
	DependencySources []DependencySource
	Generation        uint64                    // this run's generation number
	ShutdownTimeout   time.Duration             // per-run shutdown budget
	Diagnostics       jobmgr.DiagnosticObserver // process-wide operational log sink
	UIDs              *lifecycle.UIDLedger      // process-lifetime UID ledger
	Publication       *hostoutput.Publisher
	Frames            *lifecycle.FrameOwner        // the one frame writer
	CleanupOutput     *joboutput.CleanupOutputGate // process-lifetime accepted-cleanup output
	ProcessFunctions  []funcapi.ProcessFunctionProvider
	Modules           collectorapi.Registry  // collector module registry
	Jobs              runJobServices         // job services
	Secrets           *SecretsConfig         // secret services
	Discovery         runDiscoveryServices   // discovery services
	SecretEpoch       *processSecretEpoch    // process-owned Store epoch for this run
	Attempts          *containment.Authority // process-owned opaque-work authority
}

type runGeneration struct {
	dependencySources   []DependencySource
	subscriptions       *dependencySubscriptions
	publication         *hostoutput.Publisher
	vnodeConfig         *agentdiscovery.VNodeConfiguration
	diagnostics         jobmgr.DiagnosticObserver      // operational log sink
	run                 *lifecycle.RunSupervisor       // run supervisor for this generation
	tasks               *lifecycle.TaskSupervisor      // task supervisor
	functions           *FunctionAssembly              // Function assembly (catalog + controller + publication)
	scheduler           *joboutput.Scheduler           // tick + retry scheduler
	dyncfg              *joboutput.DynCfgJobController // dyncfg job controller
	secrets             *secretadapter.Controller      // secret store controller
	vnodes              *vnodeBinding                  // dyncfg vnode binding (nil when vnodes are disabled)
	discovery           runDiscoveryServices           // discovery services
	kernel              *jobmgr.CommandKernel          // the command kernel
	metrics             *runMetrics                    // jobmgr.runtime metrics projection (nil when runtime charts off)
	metricsRegistration *runMetricsRegistration        // synchronous runtime-writer lease
	secretEpoch         *processSecretEpoch            // process-owned Store epoch used by this run

	mu               sync.Mutex // guards started/startedAttempted
	started          bool       // start succeeded
	startedAttempted bool       // start was attempted (guards re-entry)
}

func newRunGeneration(
	ctx context.Context,
	config runGenerationConfig,
) (generation *runGeneration, resultErr error) {
	var secretController *secretadapter.Controller
	var functions *FunctionAssembly
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, abortRunConstruction(functions, secretController))
		}
	}()
	if config.Publication == nil {
		config.Publication = hostoutput.New()
	}
	if ctx == nil ||
		config.Generation == 0 ||
		config.ShutdownTimeout <= 0 ||
		config.UIDs == nil ||
		config.Frames == nil ||
		config.CleanupOutput == nil ||
		config.Modules == nil ||
		config.Jobs.PluginName == "" ||
		config.Jobs.Defaults == nil ||
		config.Attempts == nil ||
		!config.Discovery.valid() {
		return nil, errors.New("jobmgr composition: invalid run construction")
	}
	if err := config.Secrets.validate(); err != nil {
		return nil, err
	}
	if (config.Secrets == nil) != (config.SecretEpoch == nil) ||
		(config.SecretEpoch != nil && (config.SecretEpoch.generation != config.Generation || config.SecretEpoch.store == nil)) {
		return nil, errors.New("jobmgr composition: invalid run secret epoch")
	}
	run, err := lifecycle.NewRunSupervisor(config.Generation, lifecycle.RealClock{}, config.ShutdownTimeout)
	if err != nil {
		return nil, err
	}
	var metrics *runMetrics
	if config.Jobs.Runtime != nil {
		metrics, err = newRunMetrics(config.Attempts)
		if err != nil {
			return nil, err
		}
	}
	metricsRegistration := newRunMetricsRegistration(metrics, config.Jobs.Runtime)
	tasks, err := lifecycle.NewTaskSupervisor(config.Frames)
	if err != nil {
		return nil, err
	}
	graph, err := dyncfg.NewGraph(nil)
	if err != nil {
		return nil, err
	}
	configs := &secretconfig.ConfigResolver{}
	var dependencies *secretadapter.SecretDependencyIndex
	var dependencyIndex joboutput.JobDependencyIndex
	// Without vnodes the empty configuration still answers lookups: host
	// publication and process Functions find no vnode.
	vnodeConfig, err := agentdiscovery.NewVNodeConfigurationWithInitial(config.Jobs.InitialVnodes)
	if err != nil {
		return nil, err
	}
	var vnodeBinding *vnodeBinding
	var vnodeRoutes []functionadapter.InitialRoute
	if !config.Jobs.DisableVnodes {
		vnodeBinding, err = newVNodeBinding(
			config.Generation,
			config.Jobs.PluginName,
			config.Frames,
			vnodeConfig,
			graph,
			config.Diagnostics,
		)
		if err != nil {
			return nil, err
		}
		vnodeBinding.acquirer = config.Jobs.SNMPVnodeAcquirer
		vnodeRoute, err := newVNodeInitialRoute(config.Generation, vnodeBinding)
		if err != nil {
			return nil, err
		}
		vnodeRoutes = append(vnodeRoutes, vnodeRoute)
	}
	dynCfgBinding := &dynCfgJobBinding{restore: !config.Discovery.AutoEnable && os.Getenv("NETDATA_DYNCFG_RESTORE") == "1"}
	dynCfgRoute, err := newDynCfgJobInitialRoute(
		config.Generation,
		joboutput.DynCfgJobPrefix(config.Jobs.PluginName),
		dynCfgBinding,
	)
	if err != nil {
		return nil, err
	}
	initialRoutes := append([]functionadapter.InitialRoute{dynCfgRoute}, vnodeRoutes...)
	if config.Secrets != nil {
		configs, err = secretconfig.NewConfigResolver(
			config.Secrets.Providers.Resolver,
			config.SecretEpoch.acquireScope,
		)
		if err != nil {
			return nil, err
		}
		stores := config.SecretEpoch.store
		storeOperations, err := secretadapter.NewStoreOperations(secretadapter.StoreOperationsConfig{
			Epoch:       config.Generation,
			Attempts:    config.Attempts,
			Store:       stores,
			Creators:    config.Secrets.Providers.Creators,
			Diagnostics: config.Diagnostics,
		})
		if err != nil {
			return nil, err
		}
		dependencies = secretadapter.NewSecretDependencyIndex(configs)
		dependencyIndex = dependencies
		secretController, err = secretadapter.NewController(
			secretadapter.ControllerConfig{
				Epoch:        config.Generation,
				PluginName:   config.Jobs.PluginName,
				Frames:       config.Frames,
				Store:        stores,
				Operations:   storeOperations,
				Creators:     config.Secrets.Providers.Creators,
				Dependencies: dependencies,
				Initial:      config.Secrets.Initial,
				Diagnostics:  config.Diagnostics,
				DependencyChanged: func(key string) {
					if controller := dynCfgBinding.controller.Load(); controller != nil {
						controller.NotifyDependencyChanged("secretstore", key)
					}
				},
			},
		)
		if err != nil {
			return nil, err
		}
		secretRoute, err := newSecretInitialRoute(config.Generation, secretController)
		if err != nil {
			return nil, err
		}

		initialRoutes = append([]functionadapter.InitialRoute{dynCfgRoute, secretRoute}, vnodeRoutes...)
	}
	config.Discovery.BuildContext.Epoch = config.Generation
	config.Discovery.BuildContext.Attempts = config.Attempts
	var serviceDiscovery *serviceDiscoveryBinding
	if len(config.Discovery.BuildContext.Paths.ServiceDiscoveryConfigDir) != 0 {
		serviceDiscovery, err = newServiceDiscoveryBinding(
			config.Generation,
			config.Jobs.PluginName,
			config.Attempts,
			config.Frames,
			config.Diagnostics,
		)
		if err != nil {
			return nil, err
		}
		serviceDiscoveryRoute, routeErr := newServiceDiscoveryInitialRoute(config.Generation, serviceDiscovery)
		if routeErr != nil {
			return nil, routeErr
		}
		initialRoutes = append(initialRoutes, serviceDiscoveryRoute)
		config.Discovery.BuildContext.DyncfgOutput = serviceDiscovery
		config.Discovery.BuildContext.FnReg = serviceDiscovery
	}
	functions, err = newContainedFunctionAssembly(
		ctx,
		config.Generation,
		config.Attempts,
		config.Diagnostics,
		config.Modules,
		config.ProcessFunctions,
		funcapi.ProcessFunctionContext{
			LookupVnodeGUID: vnodeConfig.LookupGUID,
		},
		config.Frames,
		initialRoutes...,
	)
	if err != nil {
		return nil, err
	}
	scheduler, err := joboutput.NewScheduler(functions)
	if err != nil {
		return nil, err
	}
	configModules, err := joboutput.NewConfigModuleFactory(
		joboutput.ConfigModuleFactoryConfig{
			Modules: config.Modules,
			Configs: configs,
		},
	)
	if err != nil {
		return nil, err
	}
	functionJobs := functions.jobLifecycle()
	var ownership joboutput.OwnershipGate
	var ownershipRun *ownershipgate.Run
	if config.Jobs.Ownership != nil {
		ownershipRun = config.Jobs.Ownership.NewRun()
		ownership = ownershipRun
		if config.Jobs.wrapOwnership != nil {
			ownership = config.Jobs.wrapOwnership(ownership)
		}
	}
	jobs, err := joboutput.NewFactory(joboutput.FactoryConfig{
		Epoch:            config.Generation,
		PluginName:       config.Jobs.PluginName,
		CollectionOffset: jobruntime.CollectionOffset,
		Attempts:         config.Attempts,
		Modules:          config.Modules,
		Frames:           config.Frames,
		CleanupOutput:    config.CleanupOutput,
		ConfigModules:    configModules,
		Runtime:          config.Jobs.Runtime,
		Publication:      config.Publication,
		Vnode:            vnodeConfig.Lookup,
		NoVnodes:         config.Jobs.DisableVnodes,
		VnodeOwnership:   vnodeConfig.Ownership,
		HandlerStager:    functionJobs,
		HandlerAttacher:  functionJobs,
		Scheduler:        scheduler,
		Observer:         metrics,
		Ownership:        ownership,
	})
	if err != nil {
		return nil, err
	}
	dynCfgJobs, err := joboutput.NewDynCfgJobController(
		joboutput.DynCfgJobControllerConfig{
			Restore:       dynCfgBinding.restore,
			PluginName:    config.Jobs.PluginName,
			Section:       config.Jobs.DynCfgSection,
			Generation:    config.Generation,
			Modules:       config.Modules,
			Defaults:      config.Jobs.Defaults,
			Factory:       jobs,
			ConfigModules: configModules,
			Graph:         graph,
			Frames:        config.Frames,
			Dependencies:  dependencyIndex,
			Diagnostics:   config.Diagnostics,
		},
	)
	if err != nil {
		return nil, err
	}
	if err := dynCfgBinding.bind(dynCfgJobs); err != nil {
		return nil, err
	}
	if ownershipRun != nil {
		ownershipRun.Bind(dynCfgJobs)
	}
	if dependencies != nil {
		dependencies.SetActivationEnabled(dynCfgJobs.ActivationEnabled)
	}
	if vnodeBinding != nil {
		vnodeBinding.dependencyChanged = func(name string) {
			dynCfgJobs.NotifyDependencyChanged("vnode", name)
		}
		vnodeBinding.ownership = dynCfgJobs
	}
	subscriptions := &dependencySubscriptions{}
	kernel, err := jobmgr.NewCommandKernel(
		run,
		config.UIDs,
		tasks,
		config.Frames,
		lifecycle.RealClock{},
		functions,
		joinedRunFinalizer{
			subscriptions:       subscriptions,
			jobs:                dynCfgJobs,
			functions:           functions,
			secrets:             secretController,
			metricsRegistration: metricsRegistration,
		},
		functions.Catalog(),
	)
	if err != nil {
		return nil, err
	}
	if config.Diagnostics != nil {
		if err := kernel.BindDiagnosticObserver(config.Diagnostics); err != nil {
			return nil, err
		}
	}
	if err := functions.Bind(kernel); err != nil {
		return nil, err
	}
	if secretController != nil {
		if err := secretController.Bind(secretDependentJobBinding{
			controller: dynCfgJobs,
		}); err != nil {
			return nil, err
		}
	}
	if metrics != nil {
		if err := kernel.BindRuntimeObserver(metrics); err != nil {
			return nil, err
		}
		if err := metricsRegistration.register(); err != nil {
			return nil, err
		}
	}
	return &runGeneration{
		dependencySources:   config.DependencySources,
		subscriptions:       subscriptions,
		publication:         config.Publication,
		vnodeConfig:         vnodeConfig,
		diagnostics:         config.Diagnostics,
		run:                 run,
		tasks:               tasks,
		functions:           functions,
		dyncfg:              dynCfgJobs,
		scheduler:           scheduler,
		secrets:             secretController,
		vnodes:              vnodeBinding,
		discovery:           config.Discovery,
		kernel:              kernel,
		metrics:             metrics,
		metricsRegistration: metricsRegistration,
		secretEpoch:         config.SecretEpoch,
	}, nil
}

func abortRunConstruction(
	functions *FunctionAssembly,
	controller *secretadapter.Controller,
) error {
	functionErr := functions.abortConstruction()
	if controller != nil {
		return errors.Join(functionErr, controller.CloseProjection())
	}
	return functionErr
}

// Startup may be deadline-bounded by a restart without making that control
// context the lifetime of the accepted kernel.
func (rg *runGeneration) startWithRunContext(
	startupCtx context.Context,
	runCtx context.Context,
) error {
	if rg == nil || startupCtx == nil || runCtx == nil {
		return errors.New("jobmgr composition: invalid run start")
	}
	rg.mu.Lock()
	if rg.startedAttempted {
		rg.mu.Unlock()
		return errors.New("jobmgr composition: run already started")
	}
	rg.startedAttempted = true
	rg.mu.Unlock()
	if err := rg.kernel.Start(runCtx); err != nil {
		return errors.Join(err, rg.abortConstruction())
	}
	rg.mu.Lock()
	rg.started = true
	rg.mu.Unlock()
	if err := rg.dyncfg.BindBackgroundWorkers(
		rg.kernel,
		rg.run.Generation(),
		func(err error) {
			rg.run.Dirty(err)
			rg.kernel.NotifyControlReady()
		},
	); err != nil {
		rg.run.Dirty(err)
		rg.kernel.Stop()
		return err
	}
	rg.publication.Bind(rg.vnodeConfig.Definition)
	if err := rg.run.OpenAdmission(); err != nil {
		rg.run.Dirty(err)
		rg.Stop()
		return err
	}
	if err := rg.subscriptions.bind(rg.dependencySources, rg.dyncfg.NotifyDependencyChanged); err != nil {
		return rg.stopAfterStartFailure(startupCtx, err)
	}
	if err := rg.functions.Activate(); err != nil {
		rg.run.Dirty(err)
		rg.Stop()
		return err
	}
	if rg.vnodes != nil {
		if err := rg.vnodes.publishInitial(startupCtx, rg.kernel); err != nil {
			return rg.stopAfterStartFailure(startupCtx, err)
		}
		rg.vnodes.startAcquisition(runCtx, rg.kernel)
	}
	if rg.secrets != nil {
		if err := rg.secrets.PublishInitial(startupCtx, rg.kernel); err != nil {
			return rg.stopAfterStartFailure(startupCtx, err)
		}
	}
	if err := rg.dyncfg.PublishInitial(startupCtx, rg.kernel, rg.run.Generation()); err != nil {
		return rg.stopAfterStartFailure(startupCtx, err)
	}
	if err := rg.startDiscovery(startupCtx); err != nil {
		return rg.stopAfterStartFailure(startupCtx, err)
	}
	return nil
}

func (rg *runGeneration) stopAfterStartFailure(ctx context.Context, err error) error {
	if !errors.Is(context.Cause(ctx), errProcessTransitionInterrupted) {
		rg.run.Dirty(err)
	}
	rg.Stop()
	return err
}

func (rg *runGeneration) isStarted() bool {
	if rg == nil {
		return false
	}
	rg.mu.Lock()
	defer rg.mu.Unlock()
	return rg.started
}

func (rg *runGeneration) abortConstruction() error {
	if rg == nil {
		return nil
	}
	rg.mu.Lock()
	started := rg.started
	rg.mu.Unlock()
	if started {
		return errors.New("jobmgr composition: run construction abort after start")
	}
	return errors.Join(rg.metricsRegistration.release(), abortRunConstruction(rg.functions, rg.secrets))
}

func (rg *runGeneration) Stop() {
	if rg != nil && rg.kernel != nil {
		rg.stopVnodeAcquisition()
		rg.scheduler.StopBackgroundWorkers()
		rg.kernel.Stop()
	}
}

func (rg *runGeneration) Wait(ctx context.Context) error {
	if rg == nil || rg.kernel == nil {
		return errors.New("jobmgr composition: invalid run wait")
	}
	waitErr := rg.kernel.Wait(ctx)
	select {
	case <-rg.kernel.Done():
		rg.stopVnodeAcquisition()
		rg.scheduler.StopBackgroundWorkers()
	default:
	}
	var vnodeErr error
	if rg.vnodes != nil {
		vnodeErr = rg.vnodes.waitAcquisition(ctx)
	}
	return errors.Join(waitErr, rg.scheduler.WaitBackgroundWorkers(ctx), vnodeErr)
}

func (rg *runGeneration) stopVnodeAcquisition() {
	if rg.vnodes != nil {
		rg.vnodes.stopAcquisition()
	}
}

type runMetricsRegistration struct {
	mu         sync.Mutex
	metrics    *runMetrics
	service    runtimecomp.Service
	registered bool
}

func newRunMetricsRegistration(metrics *runMetrics, service runtimecomp.Service) *runMetricsRegistration {
	return &runMetricsRegistration{
		metrics: metrics,
		service: service,
	}
}

func (rmr *runMetricsRegistration) register() error {
	if rmr == nil || rmr.metrics == nil || rmr.service == nil {
		return nil
	}
	rmr.mu.Lock()
	defer rmr.mu.Unlock()
	if rmr.registered {
		return errors.New("jobmgr composition: runtime metrics registered twice")
	}
	if err := rmr.metrics.register(rmr.service); err != nil {
		return err
	}
	rmr.registered = true
	return nil
}

func (rmr *runMetricsRegistration) release() error {
	if rmr == nil {
		return nil
	}
	rmr.mu.Lock()
	if !rmr.registered {
		rmr.mu.Unlock()
		return nil
	}
	rmr.registered = false
	metrics := rmr.metrics
	service := rmr.service
	rmr.mu.Unlock()
	return metrics.unregister(service)
}

type joinedRunFinalizer struct {
	subscriptions       *dependencySubscriptions
	jobs                *joboutput.DynCfgJobController
	functions           *FunctionAssembly
	secrets             *secretadapter.Controller
	metricsRegistration *runMetricsRegistration
}

func (jrf joinedRunFinalizer) FinalizeRun(ctx context.Context, generation uint64) error {
	if jrf.functions == nil {
		return errors.New("jobmgr composition: incomplete run finalizer")
	}
	jrf.jobs.FinalizeJobConfigLifecycles()
	result := errors.Join(jrf.subscriptions.close(), jrf.metricsRegistration.release(), jrf.functions.FinalizeRun(ctx, generation))
	if jrf.secrets != nil {
		result = errors.Join(result, jrf.secrets.CloseProjection())
	}
	return result
}

// tick shares the process cadence with collector scheduling; providers need no job.
func (rg *runGeneration) tick(ctx context.Context, clock int) error {
	return errors.Join(rg.scheduler.Tick(ctx, clock), rg.functions.controller.ReconcileProcessProviders(ctx))
}

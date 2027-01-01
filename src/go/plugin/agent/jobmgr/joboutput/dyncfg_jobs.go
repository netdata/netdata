// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"cmp"
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"gopkg.in/yaml.v2"
)

const (
	DynCfgFunctionName = "config"

	// DefaultDynCfgJobsSection is the last part of the DynCfg path of the
	// collector templates and jobs unless the plugin names another.
	DefaultDynCfgJobsSection = "Jobs"

	dynCfgCollectorPrefixFormat = "%s:collector:"
	dynCfgCollectorPathFormat   = "/collectors/%s/%s"
)

type DynCfgJobRequest struct {
	Args         []string // dyncfg command arguments
	Payload      []byte   // request payload
	ContentType  string   // payload content type
	CallerSource string   // caller source string
	HasPayload   bool     // whether a payload is present
}

type DynCfgJobControllerConfig struct {
	Restore       bool                      // Agent negotiated startup decisions for passive collector jobs
	PluginName    string                    // owning plugin name
	Section       string                    // last DynCfg path part; empty means DefaultDynCfgJobsSection
	Generation    uint64                    // owning run generation
	Modules       collectorapi.Registry     // collector module registry
	Defaults      confgroup.Registry        // per-module config defaults
	Factory       *Factory                  // job construction factory
	ConfigModules *ConfigModuleFactory      // short-lived config-probe factory
	Graph         *dyncfg.Graph             // dyncfg graph authority
	Frames        *lifecycle.FrameOwner     // protocol frame sink
	Dependencies  JobDependencyIndex        // secret-dependency index (optional)
	Diagnostics   jobmgr.DiagnosticObserver // operational log sink
}

type JobDependencyIndex interface {
	PrepareJobChange(string, *dyncfg.GraphConfig) (func(), error)
}

// DynCfgJobController prepares collector configuration graph/resource
// transactions. CommandKernel remains the only current-job authority.
type DynCfgJobController struct {
	templates        map[string]string         // immutable per-run generations, nil for legacy jobs
	generation       uint64                    // owning run generation
	pluginName       string                    // owning plugin
	prefix           string                    // "<plugin>:collector:" ID prefix
	path             string                    // "/collectors/<plugin>/<section>" config path
	modules          collectorapi.Registry     // collector registry
	defaults         confgroup.Registry        // per-module config defaults
	factory          *Factory                  // job construction factory
	configModules    *ConfigModuleFactory      // short-lived config-probe factory
	graph            *dyncfg.Graph             // dyncfg graph authority
	frames           *lifecycle.FrameOwner     // protocol frame sink
	dependencies     JobDependencyIndex        // secret-dependency index (optional)
	diagnostics      jobmgr.DiagnosticObserver // operational log sink
	commands         jobmgr.PreparedCommandPort
	restartObservers restartObservers
	scheduler        *Scheduler           // tick + retry scheduler
	candidates       *candidateController // source selection and activation intent
	nodes            *nodeIndex           // node rule holdings of shared and vnode jobs
}

func NewDynCfgJobController(config DynCfgJobControllerConfig) (*DynCfgJobController, error) {
	if config.PluginName == "" ||
		config.Modules == nil ||
		config.Defaults == nil ||
		config.Factory == nil ||
		config.ConfigModules == nil ||
		config.Graph == nil ||
		config.Frames == nil {
		return nil, errors.New("job output: incomplete DynCfg job controller configuration")
	}
	return &DynCfgJobController{
		templates:     restoreTemplates(config),
		generation:    config.Generation,
		pluginName:    config.PluginName,
		prefix:        DynCfgJobPrefix(config.PluginName),
		path:          fmt.Sprintf(dynCfgCollectorPathFormat, config.PluginName, cmp.Or(config.Section, DefaultDynCfgJobsSection)),
		modules:       config.Modules,
		defaults:      config.Defaults,
		factory:       config.Factory,
		configModules: config.ConfigModules,
		graph:         config.Graph,
		frames:        config.Frames,
		dependencies:  config.Dependencies,
		diagnostics:   config.Diagnostics,
		scheduler:     config.Factory.config.Scheduler,
		candidates:    newCandidateController(config.Generation),
		nodes:         newNodeIndex(),
	}, nil
}

func (dcjc *DynCfgJobController) BindBackgroundWorkers(
	commands jobmgr.PreparedCommandPort,
	run uint64,
	failure func(error),
) error {
	if dcjc == nil || dcjc.scheduler == nil {
		return errors.New("job output: invalid background worker controller")
	}
	dcjc.scheduler.accepted.validWork = dcjc.candidates.valid
	dcjc.scheduler.accepted.resumeWork = dcjc.retainCandidateResume
	dcjc.scheduler.retireCandidates = func() {
		dcjc.candidates.retire()
		dcjc.restartObservers.retire()
	}
	if err := dcjc.scheduler.accepted.bind(
		dcjc.factory,
		commands,
		dcjc.planAcceptedActivation,
		run,
		failure,
	); err != nil {
		return err
	}
	if err := dcjc.scheduler.bindBackgroundWorkers(
		commands,
		dcjc.planAutoDetectionRetry,
		run,
		failure,
	); err != nil {
		dcjc.scheduler.accepted.stopWorker()
		return err
	}
	dcjc.commands = commands
	dcjc.bindRuntimeFailures(commands, run, failure)
	return nil
}

func DynCfgJobPrefix(pluginName string) string {
	if pluginName == "" {
		return ""
	}
	return fmt.Sprintf(dynCfgCollectorPrefixFormat, pluginName)
}

func (dcjc *DynCfgJobController) Prefix() string {
	if dcjc == nil {
		return ""
	}
	return dcjc.prefix
}

func (dcjc *DynCfgJobController) Handle(
	ctx context.Context,
	request DynCfgJobRequest,
) (lifecycle.SealedResult, error) {
	if dcjc == nil || ctx == nil {
		return lifecycle.SealedResult{}, errors.New("job output: invalid DynCfg request")
	}
	target, failure := dcjc.resolveRequest(request)
	if failure.valid {
		return rejectedResult(failure.failure), nil
	}
	switch target.command {
	case dyncfg.CommandRestart:
		return dcjc.restart(ctx, request, target)
	case dyncfg.CommandSchema:
		if target.creator.JobConfigSchema == "" {
			return rejectedResult(jobFailure{
				class:   failureInternal,
				message: fmt.Sprintf("Module %s configuration schema not found.", target.module),
			}), nil
		}
		return payloadResult("application/json", []byte(target.creator.JobConfigSchema))
	case dyncfg.CommandUserconfig:
		return dcjc.userConfig(request, target)
	case dyncfg.CommandTest:
		config, failure := dcjc.parseConfig(request, target.module, target.name)
		if failure.valid {
			return rejectedResult(failure.failure), nil
		}
		if _, err := dcjc.runConfigOperation(ctx, config, configOperationTest, false); err != nil {
			if ctx.Err() != nil {
				return lifecycle.SealedResult{}, err
			}
			return rejectedResult(testFailure(err)), nil
		}
		return passedResult(), nil
	case dyncfg.CommandGet:
		if dcjc.templates != nil {
			if state := dcjc.candidates.view(target.resourceID); state != nil && state.Restore.blocked() && state.Binding == nil {
				if state.Identity != (jobIdentity{Module: target.module, Name: target.name}) {
					return rejectedResult(jobFailure{class: failureNotFound, message: "config not found."}), nil
				}
				return rejectedResult(unavailableRestore), nil
			}
			if failure := dcjc.checkRegistration(target); failure.valid {
				return rejectedResult(failure.failure), nil
			}
		}
		record, ok := dcjc.graph.Lookup(target.resourceID)
		if !ok || record.Module != target.module || record.Name != target.name {
			return rejectedResult(jobFailure{
				class:   failureNotFound,
				message: fmt.Sprintf("The specified module '%s' job '%s' is not registered.", target.module, target.name),
			}), nil
		}
		config, err := graphRecordConfig(record)
		if err != nil {
			return lifecycle.SealedResult{}, err
		}
		payload, err := dcjc.runConfigOperation(ctx, config, configOperationGet, false)
		if err != nil {
			if ctx.Err() != nil {
				return lifecycle.SealedResult{}, err
			}
			return rejectedResult(configurationFailure(err)), nil
		}
		return payloadResult("application/json", payload)
	default:
		return rejectedResult(notImplementedFailure(target.command)), nil
	}
}

func (dcjc *DynCfgJobController) Prepare(
	ctx context.Context,
	request DynCfgJobRequest,
	current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope,
	permit lifecycle.LongLivedPermit,
) (lifecycle.PreparedResourceTransaction, error) {
	if dcjc == nil || ctx == nil || !scope.Valid() {
		return nil, errors.New("job output: invalid DynCfg transaction preparation")
	}
	target, failure := dcjc.resolveRequest(request)
	if failure.valid {
		transaction, err := dcjc.reject(scope, current, permit, failure.failure)
		command, resource := dynCfgRequestDiagnosticIdentity(request, scope)
		return dcjc.observeTransaction(command, resource, transaction, err)
	}
	if target.resourceID != scope.ID {
		return nil, errors.New("job output: DynCfg target differs from transaction scope")
	}
	record, exists := dcjc.graph.Lookup(target.resourceID)
	if err := validateGraphResourcePair(record, exists, current, scope); err != nil {
		return nil, err
	}

	if failure := dcjc.identityFailure(target, record, exists); failure.valid {
		if dcjc.templates[target.module] != "" && (target.wire.child || target.command == dyncfg.CommandRemove) {
			return dcjc.prepareCompetingChild(ctx, target, failure.failure, current, scope, permit)
		}
		return dcjc.reject(scope, current, permit, failure.failure)
	}

	if dcjc.templates != nil {
		if failure := dcjc.checkRegistration(target); failure.valid {
			return dcjc.reject(scope, current, permit, failure.failure)
		}
		ctx = context.WithValue(ctx, restoreCommandKey{}, target.wire)
	}
	var transaction lifecycle.PreparedResourceTransaction
	var err error
	switch target.command {
	case commandRestore:
		transaction, err = dcjc.prepareRestore(ctx, request, target, current, scope, permit)
	case dyncfg.CommandAdd:
		transaction, err = dcjc.prepareAdd(ctx, request, target, current, scope)
	case dyncfg.CommandUpdate:
		transaction, err = dcjc.prepareUpdate(ctx, request, target, record, exists, current, scope, permit)
	case dyncfg.CommandEnable:
		transaction, err = dcjc.prepareEnable(ctx, target, record, exists, current, scope, permit)
	case dyncfg.CommandRestart:
		transaction, err = dcjc.prepareRestart(ctx, target, record, exists, current, scope, permit)
	case dyncfg.CommandDisable:
		transaction, err = dcjc.prepareDisable(ctx, target, record, exists, current, scope)
	case dyncfg.CommandRemove:
		transaction, err = dcjc.prepareRemove(ctx, target, record, exists, current, scope)
	default:
		transaction, err = dcjc.reject(scope, current, permit, notImplementedFailure(target.command))
	}
	var admission *configAdmissionError
	var preflight *candidatePreflightError
	if (errors.As(err, &admission) || errors.As(err, &preflight)) && ctx.Err() == nil && !lifecycle.OwnershipRetained(err) {
		// An admission failure, or a preflight that went stale while the
		// command prepared, keeps the job as it was.
		if rejection, ok := preparationFailure(classifyActivationError(err),
			validationBusyMessage, validationBusyMessage, validationBusyMessage); ok {
			transaction, err = dcjc.rejectKeeping(scope, current, permit, rejection, dyncfg.Status(record.Status))
		}
	}
	return dcjc.observeTransaction(target.command, target.resourceID, transaction, err)
}

func (dcjc *DynCfgJobController) configID(module string, name string) string {
	if dcjc.modules[module].InstancePolicy == collectorapi.InstancePolicySingle {
		return dcjc.prefix + module
	}
	return dcjc.prefix + module + ":" + name
}

func (dcjc *DynCfgJobController) externalID(resourceID string) string {
	record, ok := dcjc.graph.Lookup(resourceID)
	if ok {
		return dcjc.configID(record.Module, record.Name)
	}
	if dcjc.templates != nil {
		if state := dcjc.candidates.view(resourceID); state != nil && state.Restore.blocked() {
			return dcjc.configID(state.Identity.Module, state.Identity.Name)
		}
	}
	return ""
}

func (dcjc *DynCfgJobController) configType(creator collectorapi.Creator) dyncfg.ConfigType {
	if creator.InstancePolicy == collectorapi.InstancePolicySingle {
		return dyncfg.ConfigTypeSingle
	}
	return dyncfg.ConfigTypeJob
}

type dynCfgTarget struct {
	wire       restoreCommand
	command    dyncfg.Command       // parsed dyncfg command
	module     string               // collector module name
	name       string               // job name
	resourceID string               // graph resource ID (module or module_name)
	creator    collectorapi.Creator // resolved collector creator
}

// dynCfgFailure is a request that cannot become a command: it is rejected
// before any state is read.
type dynCfgFailure struct {
	valid   bool
	failure jobFailure
}

func newDynCfgFailure(class jobFailureClass, message string) dynCfgFailure {
	return dynCfgFailure{
		valid: true,
		failure: jobFailure{
			class:   class,
			message: message,
		},
	}
}

func graphRecordConfig(record dyncfg.GraphRecord) (confgroup.Config, error) {
	var config confgroup.Config
	if err := yaml.Unmarshal([]byte(record.Payload()), &config); err != nil {
		return nil, fmt.Errorf("job output: invalid stored DynCfg payload: %w", err)
	}
	if config == nil || config.Module() != record.Module || config.Name() != record.Name {
		return nil, errors.New("job output: stored DynCfg identity differs from graph")
	}
	return config, nil
}

func graphConfig(record dyncfg.GraphRecord, status dyncfg.Status) dyncfg.GraphConfig {
	return dyncfg.GraphConfig{
		ID:      record.ID,
		Module:  record.Module,
		Name:    record.Name,
		Status:  status.String(),
		Payload: []byte(record.Payload()),
	}
}

func validateGraphResourcePair(
	record dyncfg.GraphRecord,
	exists bool,
	current lifecycle.ReadyResource,
	scope lifecycle.ResourceTransactionScope,
) error {
	if (current == nil) != !scope.Current.Valid() {
		return errors.New("job output: DynCfg transaction current differs from scope")
	}
	if !exists {
		if current != nil {
			return errors.New("job output: missing DynCfg record retained a current job")
		}
		return nil
	}
	running := record.Status == dyncfg.StatusRunning.String()
	starting := record.Status == dyncfg.StatusAccepted.String()
	if running && current == nil || current != nil && !running && !starting {
		return errors.New("job output: DynCfg status differs from current-job slot")
	}
	return nil
}

func joinDynCfgCleanups(cleanups ...lifecycle.TaskCleanup) lifecycle.TaskCleanup {
	joined := make([]lifecycle.TaskCleanup, 0, len(cleanups))
	for _, cleanup := range cleanups {
		if cleanup != nil {
			joined = append(joined, cleanup)
		}
	}
	return func() error {
		var err error
		for _, cleanup := range joined {
			err = errors.Join(err, cleanup())
		}
		return err
	}
}

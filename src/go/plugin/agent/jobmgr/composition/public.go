// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/netipcenv"
	agentdiscovery "github.com/netdata/netdata/go/plugins/plugin/agent/discovery"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	functionadapter "github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/functions"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/joboutput"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/ownershipgate"
	"github.com/netdata/netdata/go/plugins/plugin/agent/secrets"
	"github.com/netdata/netdata/go/plugins/plugin/agent/secrets/secretstore"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
	"github.com/netdata/netdata/go/plugins/plugin/framework/runtimecomp"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"gopkg.in/yaml.v2"
)

var (
	ErrProcessStopped         = errors.New("jobmgr composition: process stopped")
	ErrProcessRestartRequired = errors.New("jobmgr composition: process restart required")
)

// ContainsOnlyProcessControlErrors reports whether every leaf in err matches
// one of the allowed control dispositions. Mixed and malformed trees fail
// closed.
func ContainsOnlyProcessControlErrors(err error, allowed ...error) bool {
	return jobmgr.ContainsOnlyErrorLeaves(err, allowed...)
}

// ProcessService runs alongside all run generations. It must return when ctx
// is canceled and handle its own operational failures without stopping jobs.
type ProcessService interface {
	Run(context.Context)
}

// DependencySource publishes process-owned prerequisite changes. Subscriptions
// belong to one run generation; unsubscribe must be bounded and idempotent.
// Notifications may overlap unsubscription and must not carry configuration data.
type DependencySource interface {
	SubscribeDependencies(notify func(kind, name string)) func()
}

// ProcessServiceFinalizer optionally saves pending state after Run has joined,
// before jobs are retired. Finalize is called once with the process shutdown
// budget. It must honor cancellation; the process stops waiting at the deadline.
type ProcessServiceFinalizer interface {
	Finalize(context.Context) error
}

type RuntimeService interface {
	runtimecomp.Service
	Start(pluginName string, output io.Writer)
	Stop()
}

// Config is the process-fixed production composition input. NewProcess freezes
// mutable inputs, retains explicitly supplied secret providers, and constructs
// discovery, vnode-metadata, UID and frame authorities exactly once.
type Config struct {
	SNMPVnodeAcquirer vnodes.SNMPAcquirer
	Input             io.Reader // plugin stdin
	Output            io.Writer // plugin stdout

	PluginName string                // plugin name (go.d / ibm.d / scripts.d / statsd)
	Modules    collectorapi.Registry // enabled collector module registry
	Defaults   confgroup.Registry    // per-module config defaults

	// DynCfgSection is the last part of the DynCfg path of the collector
	// templates and jobs, /collectors/<plugin>/<section>. Empty means "Jobs",
	// which the Dynamic Configuration UI shows as Collectors.
	DynCfgSection string

	DiscoveryBuildContext agentdiscovery.BuildContext      // discovery build context (paths, defaults)
	DiscoveryProviders    []agentdiscovery.ProviderFactory // discovery provider factories
	RunJob                []string                         // allow-list filter of job names (empty = allow all)
	AutoEnable            bool                             // publish discovered jobs as Running vs Accepted

	Secrets       *SecretsConfig            // nil disables all secret services
	InitialVnodes map[string]*vnodes.Config // file-configured vnodes

	// DisableVnodes leaves out virtual nodes: no vnode DynCfg template,
	// entries or commands, and a job that names a vnode is an invalid
	// configuration. It excludes InitialVnodes and SNMPVnodeAcquirer.
	DisableVnodes bool

	Services         []ProcessService                  // optional process-owned background services
	ProcessFunctions []funcapi.ProcessFunctionProvider // independent of collector selection

	Runtime RuntimeService // runtime service (charts/host-scope; nil disables runtime charts)

	// Ownership is the high availability gate of the plugin's shared jobs.
	// Nil builds one for a plugin with collector modules, connected to the
	// provider of the Agent run (see package netipcenv).
	Ownership *ownershipgate.Gate

	ShutdownTimeout time.Duration // per-run shutdown budget
	KeepAlive       bool          // emit keepalive frames (long-lived agent mode)
}

// SecretsConfig groups enabled providers with their initial Store configurations.
type SecretsConfig struct {
	Providers secrets.Config
	Initial   []secretstore.Config
}

func (c *SecretsConfig) validate() error {
	if c == nil {
		return nil
	}
	return c.Providers.Validate()
}

// Process owns the one process-lifetime ingress and rotates only complete run
// generations. Restart and Terminate are acknowledged by Run returning from
// the resulting transition or final shutdown.
type Process struct {
	core     *processCore    // the process core (owns ledgers, ingress, frames)
	controls processControls // independent Restart/Terminate delivery
	started  chan struct{}   // closed once Run starts
	done     chan struct{}   // closed once Run returns

	mu        sync.Mutex // guards attempted/result
	attempted bool       // Run has been attempted (once)
	result    error      // terminal run result

	services   []ProcessService
	runtime    RuntimeService // runtime service (started/stopped around Run)
	pluginName string         // plugin name
}

func NewProcess(config Config) (*Process, error) {
	if config.Input == nil ||
		config.Output == nil ||
		config.PluginName == "" ||
		(len(config.Modules) == 0 && len(config.ProcessFunctions) == 0) ||
		(len(config.Modules) != 0 && (len(config.Defaults) == 0 || len(config.DiscoveryProviders) == 0)) {
		return nil, errors.New("jobmgr composition: incomplete production configuration")
	}
	modules := make(collectorapi.Registry, len(config.Modules))
	maps.Copy(modules, config.Modules)
	defaults := make(confgroup.Registry, len(config.Defaults))
	maps.Copy(defaults, config.Defaults)
	var providers *agentdiscovery.ProviderCatalog
	if len(modules) != 0 {
		var err error
		providers, err = agentdiscovery.NewProviderCatalog(slices.Clone(config.DiscoveryProviders))
		if err != nil {
			return nil, err
		}
	}
	if err := functionadapter.ValidateProcessProviders(config.ProcessFunctions); err != nil {
		return nil, err
	}
	if err := config.Secrets.validate(); err != nil {
		return nil, err
	}
	if config.DisableVnodes && (len(config.InitialVnodes) != 0 || config.SNMPVnodeAcquirer != nil) {
		return nil, errors.New("jobmgr composition: vnodes are disabled but vnode inputs are set")
	}
	initialVnodes := make(map[string]*vnodes.Config, len(config.InitialVnodes))
	for id, vnode := range config.InitialVnodes {
		if vnode == nil {
			return nil, fmt.Errorf("jobmgr composition: initial vnode %q is nil", id)
		}
		if vnode.IsSNMP() && config.SNMPVnodeAcquirer == nil {
			return nil, fmt.Errorf("SNMP vnode mode is unavailable in this plugin")
		}
		initialVnodes[id] = vnode.Copy()
	}
	if err := validateInitialVNodeSet(initialVnodes); err != nil {
		return nil, err
	}
	build := config.DiscoveryBuildContext
	if build.Identity.Name == "" {
		build.Identity.Name = config.PluginName
	}
	if build.Identity.Name != config.PluginName {
		return nil, errors.New("jobmgr composition: discovery identity differs from plugin")
	}
	if len(modules) == 0 {
		build = agentdiscovery.BuildContext{
			Identity: build.Identity,
		}
	}
	build.Registry = defaults
	build.DyncfgOutput = nil
	build.FnReg = nil
	shutdownTimeout := config.ShutdownTimeout
	if shutdownTimeout == 0 {
		shutdownTimeout = lifecycle.DefaultShutdownTimeout
	}
	var secretConfig *SecretsConfig
	if config.Secrets != nil {
		initial, err := cloneSecretConfigs(config.Secrets.Initial)
		if err != nil {
			return nil, err
		}
		secretConfig = &SecretsConfig{
			Providers: config.Secrets.Providers,
			Initial:   initial,
		}
	}
	services := slices.Clone(config.Services)
	gate := config.Ownership
	if gate == nil && len(modules) != 0 {
		var err error
		if gate, err = newOwnershipGate(config.PluginName); err != nil {
			return nil, err
		}
	}
	if gate != nil {
		services = append(services, gate)
	}
	var finalizeOutput func()
	if config.Runtime != nil {
		finalizeOutput = config.Runtime.Stop
	}
	core, err := newProcessCore(processCoreConfig{
		Input:            config.Input,
		Output:           config.Output,
		ShutdownTimeout:  shutdownTimeout,
		KeepAlive:        config.KeepAlive,
		Modules:          modules,
		ProcessFunctions: slices.Clone(config.ProcessFunctions),
		Jobs: runJobServices{
			PluginName:        config.PluginName,
			DynCfgSection:     config.DynCfgSection,
			Defaults:          defaults,
			Runtime:           config.Runtime,
			InitialVnodes:     initialVnodes,
			SNMPVnodeAcquirer: config.SNMPVnodeAcquirer,
			DisableVnodes:     config.DisableVnodes,
			Ownership:         gate,
		},
		Secrets: secretConfig,
		Discovery: runDiscoveryServices{
			BuildContext: build,
			Disabled:     len(modules) == 0,
			Providers:    providers,
			RunJob:       slices.Clone(config.RunJob),
			AutoEnable:   config.AutoEnable,
		},
		DependencySources: processDependencySources(services),
		FinalizeOutput:    finalizeOutput,
		Diagnostics:       newProcessDiagnosticLogger(),
	})
	if err != nil {
		return nil, err
	}
	return &Process{
		core:       core,
		controls:   newProcessControls(),
		started:    make(chan struct{}),
		done:       make(chan struct{}),
		runtime:    config.Runtime,
		services:   services,
		pluginName: config.PluginName,
	}, nil
}

// newOwnershipGate builds the gate of a plugin from the Agent environment.
// Without an Agent invocation ID no provider can authenticate the plugin;
// the consumer then gets no answer and applies its no-answer rule.
func newOwnershipGate(pluginName string) (*ownershipgate.Gate, error) {
	log := logger.New().With(slog.String("component", "collection ownership"))
	token, err := netipcenv.AuthToken()
	if err != nil {
		log.Debugf("no Agent invocation ID: %v", err)
	}
	return ownershipgate.New(ownershipgate.Config{
		PluginName: pluginName,
		RunDir:     netipcenv.RunDir(),
		AuthToken:  token,
		Log:        log,
	})
}

func (p *Process) Run(ctx context.Context) error {
	if p == nil || ctx == nil {
		return errors.New("jobmgr composition: invalid production run")
	}
	p.mu.Lock()
	if p.attempted {
		p.mu.Unlock()
		return errors.New("jobmgr composition: production run already attempted")
	}
	p.attempted = true
	close(p.started)
	p.mu.Unlock()

	if p.runtime != nil {
		p.runtime.Start(p.pluginName, joboutput.FrameWriter{
			Owner: p.core.frames,
		})
	}
	stopServices := p.startServices(ctx)
	stop := func() error {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), p.core.config.ShutdownTimeout)
		defer cancel()
		return stopServices(shutdownCtx)
	}
	defer stop()
	p.core.config.StopServices = stopServices
	result := p.core.run(ctx, p.controls)
	if err := stop(); err != nil && !errors.Is(result, err) {
		result = errors.Join(result, err)
	}
	p.mu.Lock()
	p.result = result
	close(p.done)
	p.mu.Unlock()
	return result
}

func (p *Process) Restart(ctx context.Context) error {
	if p == nil {
		return errors.New("jobmgr composition: invalid process command")
	}
	return p.send(ctx, p.controls.restart)
}

func (p *Process) Terminate(ctx context.Context) error {
	if p == nil {
		return errors.New("jobmgr composition: invalid process command")
	}
	return p.send(ctx, p.controls.terminate)
}

func (p *Process) send(ctx context.Context, controls chan<- processControl) error {
	if p == nil || ctx == nil || controls == nil {
		return errors.New("jobmgr composition: invalid process command")
	}
	select {
	case <-p.done:
		return ErrProcessStopped
	default:
	}
	select {
	case <-p.started:
	case <-p.done:
		return ErrProcessStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	result := make(chan error, 1)
	select {
	case controls <- processControl{
		ctx:    ctx,
		result: result,
	}:
	case <-p.done:
		return ErrProcessStopped
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-result:
		return err
	case <-p.done:
		select {
		case err := <-result:
			return err
		default:
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.result
	}
}

func cloneSecretConfigs(configs []secretstore.Config) ([]secretstore.Config, error) {
	cloned := make([]secretstore.Config, len(configs))
	for index, config := range configs {
		payload, err := yaml.Marshal(config)
		if err != nil {
			return nil, errors.Join(errors.New("jobmgr composition: clone initial secret configuration"), err)
		}
		var clone secretstore.Config
		if err := yaml.Unmarshal(payload, &clone); err != nil {
			return nil, errors.Join(errors.New("jobmgr composition: clone initial secret configuration"), err)
		}
		cloned[index] = clone
	}
	return cloned, nil
}

func (p *Process) startServices(ctx context.Context) func(context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	type runningService struct {
		service ProcessService
		done    <-chan struct{}
	}
	var running []runningService
	for _, service := range p.services {
		if service == nil {
			continue
		}
		done := make(chan struct{})
		running = append(running, runningService{service, done})
		go func() {
			defer close(done)
			defer func() {
				if recovered := recover(); recovered != nil {
					jobmgr.ObserveDiagnostic(p.core.diagnostics, jobmgr.DiagnosticEvent{
						Level: jobmgr.DiagnosticError,
						Name:  "process service panicked",
						Err:   fmt.Errorf("%v", recovered),
					})
				}
			}()
			service.Run(ctx)
		}()
	}
	var once sync.Once
	var stopErr error
	return func(shutdownCtx context.Context) error {
		once.Do(func() {
			cancel()
			// Finalize independent services concurrently under the same budget.
			// A stuck Run must never overlap its own finalizer.
			var completions []<-chan error
			for _, entry := range running {
				result := make(chan error, 1)
				completions = append(completions, result)
				go func() { result <- finalizeProcessService(shutdownCtx, entry.service, entry.done) }()
			}
			for index, done := range completions {
				select {
				case err := <-done:
					stopErr = errors.Join(stopErr, err)
					continue
				default:
				}
				select {
				case err := <-done:
					stopErr = errors.Join(stopErr, err)
				case <-shutdownCtx.Done():
					stopErr = errors.Join(
						stopErr,
						fmt.Errorf("jobmgr composition: process services shutdown: %w", shutdownCtx.Err()),
					)
					// Preserve completed failures without waiting beyond the shared budget.
					for _, pending := range completions[index:] {
						select {
						case err := <-pending:
							stopErr = errors.Join(stopErr, err)
						default:
						}
					}
					return
				}
			}
		})
		return stopErr
	}
}

// A finalizer never overlaps its own Run; the caller bounds the wait even for
// service code or filesystem operations that do not respond to cancellation.
func finalizeProcessService(ctx context.Context, service ProcessService, done <-chan struct{}) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("process service finalization panicked: %v", recovered)
		}
	}()
	select {
	case <-done:
	default:
		select {
		case <-done:
		case <-ctx.Done():
			return fmt.Errorf("jobmgr composition: process services shutdown: %w", ctx.Err())
		}
	}
	if finalizer, ok := service.(ProcessServiceFinalizer); ok {
		if err := ctx.Err(); err != nil {
			return err
		}
		return finalizer.Finalize(ctx)
	}
	return nil
}

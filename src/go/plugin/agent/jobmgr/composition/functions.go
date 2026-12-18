// SPDX-License-Identifier: GPL-3.0-or-later

package composition

import (
	"context"
	"errors"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	functionadapter "github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/functions"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/joboutput"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

// FunctionAssembly seals the circular construction edge between the immutable
// Function catalog, which the kernel consumes, and the mutation capability,
// which the kernel publishes after construction.
type FunctionAssembly struct {
	controller  *functionadapter.Controller  // Function controller (route planning + publication)
	catalog     *functionadapter.Catalog     // the route catalog
	publication *functionadapter.Publication // external FUNCTION/FUNCTION_DEL registration set
	jobStager   *functionadapter.JobStager   // run-detached job Function staging
}

func NewContainedFunctionAssembly(
	ctx context.Context,
	epoch uint64,
	attempts jobmgr.ProcessAttemptAuthority,
	diagnostics jobmgr.DiagnosticObserver,
	modules collectorapi.Registry,
	frames *lifecycle.FrameOwner,
	initial ...functionadapter.InitialRoute,
) (*FunctionAssembly, error) {
	return newContainedFunctionAssembly(ctx, epoch, attempts, diagnostics, modules, nil, funcapi.ProcessFunctionContext{}, frames, initial...)
}

func newContainedFunctionAssembly(
	ctx context.Context,
	epoch uint64,
	attempts jobmgr.ProcessAttemptAuthority,
	diagnostics jobmgr.DiagnosticObserver,
	modules collectorapi.Registry,
	providers []funcapi.ProcessFunctionProvider,
	providerContext funcapi.ProcessFunctionContext,
	frames *lifecycle.FrameOwner,
	initial ...functionadapter.InitialRoute,
) (*FunctionAssembly, error) {
	if ctx == nil || epoch == 0 || attempts == nil || modules == nil || frames == nil {
		return nil, errors.New("jobmgr composition: invalid contained Function assembly")
	}
	if err := functionadapter.ValidateProcessProviders(providers); err != nil {
		return nil, err
	}
	providers = slices.Clone(providers)
	for i, provider := range providers {
		if provider.NewHandlerWithContext != nil {
			providers[i].NewHandler = func() funcapi.MethodHandler { return provider.NewHandlerWithContext(providerContext) }
			providers[i].NewHandlerWithContext = nil
		}
	}
	controller, catalog, err := functionadapter.NewContainedControllerWithProviders(
		ctx,
		epoch,
		attempts,
		diagnostics,
		modules,
		providers,
		initial...,
	)
	if err != nil {
		return nil, err
	}
	return newFunctionAssembly(epoch, controller, catalog, frames)
}

func newFunctionAssembly(
	epoch uint64,
	controller *functionadapter.Controller,
	catalog *functionadapter.Catalog,
	frames *lifecycle.FrameOwner,
) (*FunctionAssembly, error) {
	if epoch == 0 || controller == nil || catalog == nil || frames == nil {
		return nil, errors.New("jobmgr composition: invalid staged Function assembly")
	}
	jobStager, err := controller.JobStager()
	if err != nil {
		return nil, errors.Join(err, controller.AbortConstruction(context.Background()))
	}
	port, err := functionadapter.NewFramePublicationPort(frames)
	if err != nil {
		return nil, errors.Join(err, controller.AbortConstruction(context.Background()))
	}
	publication, err := functionadapter.NewPublication(epoch, port)
	if err != nil {
		return nil, errors.Join(err, controller.AbortConstruction(context.Background()))
	}
	assembly := &FunctionAssembly{
		controller:  controller,
		catalog:     catalog,
		publication: publication,
		jobStager:   jobStager,
	}
	return assembly, nil
}

// Catalog returns the exact catalog that must be injected into CommandKernel
// before Bind supplies the kernel's mutation capability back to the assembly.
func (fa *FunctionAssembly) Catalog() jobmgr.FunctionCatalogPort {
	if fa == nil {
		return nil
	}
	return fa.catalog
}

func (fa *FunctionAssembly) jobLifecycle() *functionJobLifecycle {
	if fa == nil {
		return nil
	}
	return &functionJobLifecycle{
		stager:     fa.jobStager,
		controller: fa.controller,
	}
}

func (fa *FunctionAssembly) ReconcileModule(ctx context.Context, module string) error {
	if fa == nil {
		return errors.New("jobmgr composition: nil Function reconciliation")
	}
	return fa.controller.ReconcileModule(ctx, module)
}

func (fa *FunctionAssembly) Bind(mutations jobmgr.FunctionMutationPort) error {
	if fa == nil || mutations == nil {
		return errors.New("jobmgr composition: invalid Function binding")
	}
	return fa.controller.Bind(mutations, fa.publication)
}

func (fa *FunctionAssembly) abortConstruction() error {
	if fa == nil {
		return nil
	}
	return fa.controller.AbortConstruction(context.Background())
}

// Activate publishes externally advertised collector Functions after the
// kernel loop is running and before process-fixed ingress is adopted. Private
// initial routes are already present in the catalog and are never announced.
func (fa *FunctionAssembly) Activate() error {
	if fa == nil {
		return errors.New("jobmgr composition: nil Function activation")
	}
	return fa.controller.Activate()
}

// BeforeFunctionCatalogClose is CommandKernel's supervised shutdown barrier.
// It withdraws every externally published route before the loop begins catalog
// close and before resource stop tasks can invoke their exact job handles.
func (fa *FunctionAssembly) BeforeFunctionCatalogClose(_ context.Context, generation uint64) error {
	if fa == nil {
		return nil
	}
	return fa.controller.BeginShutdown(generation)
}

// FinalizeRun terminalizes controller-owned Function state after the kernel has
// drained the catalog and every job handle.
func (fa *FunctionAssembly) FinalizeRun(ctx context.Context, generation uint64) error {
	if fa == nil {
		return nil
	}
	return fa.controller.Stop(ctx, generation)
}

type functionJobLifecycle struct {
	stager     *functionadapter.JobStager
	controller *functionadapter.Controller
}

func (fjl *functionJobLifecycle) TracksJobs(module string) bool {
	return fjl.controller.TracksJobs(module)
}

func (fjl *functionJobLifecycle) Stage(
	job joboutput.RuntimeJob,
) (joboutput.StagedHandlerLifecycle, error) {
	if fjl == nil || fjl.stager == nil || job == nil {
		return nil, errors.New("jobmgr composition: invalid Function job staging")
	}
	handle, err := fjl.stager.StageJob(job)
	if handle == nil {
		return nil, err
	}
	return handle, err
}

func (fjl *functionJobLifecycle) Attach(
	identity lifecycle.ResourceIdentity,
	staged joboutput.StagedHandlerLifecycle,
) (joboutput.ProcessHandlerLifecycle, error) {
	if fjl == nil || fjl.controller == nil || !identity.Valid() || staged == nil {
		return nil, errors.New("jobmgr composition: invalid Function job attachment")
	}
	handle, ok := staged.(*functionadapter.StagedJobHandle)
	if !ok {
		return nil, errors.New("jobmgr composition: foreign staged Function job")
	}
	attached, err := fjl.controller.AttachJob(identity, handle)
	if attached == nil {
		return nil, err
	}
	return attached, err
}

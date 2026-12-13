// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"context"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/confgroup"
)

// Admission failures reject malformed bindings or wait for their contained
// validation attempt without adopting an unvalidated dependency waiter.
type configAdmissionError struct{ cause error }

func (e *configAdmissionError) Error() string { return e.cause.Error() }
func (e *configAdmissionError) Unwrap() error { return e.cause }

// admissionState is what admission reads of a record: whether it is enabled,
// whether its source revoked it, and its binding's configuration.
type admissionState struct {
	enablement candidateEnablement
	manual     candidateManualReason
	binding    confgroup.Config
}

func recordAdmissionState(r *candidateRecord) admissionState {
	if r == nil {
		return admissionState{}
	}
	state := admissionState{
		enablement: r.Enablement,
		manual:     r.Manual,
	}
	if r.Binding != nil {
		state.binding = r.Binding.Config
	}
	return state
}

func (s admissionState) admits() bool {
	return s.enablement == candidateEnabled && s.manual != candidateManualSourceRevoked && s.binding != nil
}

// admissionConfig returns the binding a record change must admit: the one it
// ends with, when its module validates activation dependencies, the record
// ends enabled and not revoked, and the record did not already admit it.
// Health and retry changes keep an already admitted binding.
func (dcjc *DynCfgJobController) admissionConfig(before, after admissionState) (confgroup.Config, bool) {
	if !after.admits() {
		return nil, false
	}
	creator, exists := dcjc.modules.Lookup(after.binding.Module())
	if !exists || creator.ActivationDependencies == nil {
		return nil, false
	}
	if before.admits() && jobConfigIdentity(before.binding) == jobConfigIdentity(after.binding) {
		return nil, false
	}
	return after.binding, true
}

// validateCandidateAdmission validates a changed or newly enabled binding
// before dependency readiness can cause construction to return without
// applying its configuration. A binding the transaction already admitted is
// not validated again.
func (dcjc *DynCfgJobController) validateCandidateAdmission(ctx context.Context, delta *candidateDelta) error {
	if delta == nil {
		return nil
	}
	config, ok := dcjc.admissionConfig(recordAdmissionState(delta.before), recordAdmissionState(delta.after))
	if !ok {
		return nil
	}
	if admitted, ok := ctx.Value(admittedBindingKey{}).(collectorapi.JobConfigIdentity); ok && admitted == jobConfigIdentity(config) {
		return nil
	}
	return dcjc.runAdmission(ctx, config)
}

// admitActivationBinding admits the binding a changed-binding activation's
// outcome commits, before the activation decides that outcome: admission can
// yield the job graph claim. Every outcome but a rejection binds config to
// the committed record, with its enablement and source state, so this is the
// admission the commit would run. A proposal that is then rejected keeps the
// previous binding; its admission only validated the configuration it was
// rejected for. The returned context names the admitted binding, and the
// commit does not validate it again.
func (dcjc *DynCfgJobController) admitActivationBinding(ctx context.Context, state *candidateView, config confgroup.Config) (context.Context, error) {
	before := admissionState{
		enablement: state.Enablement,
		manual:     state.Manual,
	}
	if state.Binding != nil {
		before.binding = state.Binding.Config
	}
	after := before
	after.binding = config
	admitted, ok := dcjc.admissionConfig(before, after)
	if !ok {
		return ctx, nil
	}
	if err := dcjc.runAdmission(ctx, admitted); err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, admittedBindingKey{}, jobConfigIdentity(admitted)), nil
}

// admittedBindingKey keys the identity of the binding an activation admitted
// in the context of its transaction.
type admittedBindingKey struct{}

func (dcjc *DynCfgJobController) runAdmission(ctx context.Context, config confgroup.Config) error {
	if _, err := dcjc.runConfigOperation(ctx, config, configOperationAdmit, true); err != nil {
		return &configAdmissionError{cause: err}
	}
	return nil
}

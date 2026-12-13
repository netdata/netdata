// SPDX-License-Identifier: GPL-3.0-or-later

package joboutput

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	secretresolver "github.com/netdata/netdata/go/plugins/plugin/agent/secrets/resolver"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

type activationFailureKind uint8

const (
	activationFailureOperational activationFailureKind = iota
	activationFailureProposal
	activationFailureTransient
	activationFailureBusy
	// activationFailureStale: the candidate was prepared against state that
	// changed since, a Store generation, a configured vnode or the node index
	// its ownership decision read. A fresh build reads the current state.
	activationFailureStale
	activationFailureSuperseded
	activationFailureDeadline
	activationFailureQuarantined
)

// activationFailure preserves the cause while giving every activation path the
// same failure facts. Callers own cancellation, graph disposition and recovery.
type activationFailure struct {
	err  error
	kind activationFailureKind
}

// rebuilds reports whether the activation builds again once its wait ends:
// it was busy, stale or superseded, and nothing it pursues failed.
func (f activationFailure) rebuilds() bool {
	switch f.kind {
	case activationFailureBusy, activationFailureStale, activationFailureSuperseded:
		return true
	default:
		return false
	}
}

func classifyActivationError(err error) activationFailure {
	if err == nil {
		return activationFailure{}
	}
	failure := activationFailure{
		err: err,
	}
	var transient *transientJobConstructionError
	var resolveErr *secretresolver.AtomicResolveError
	var invalid *invalidJobConfigurationError
	var dependency *collectorapi.ActivationDependencyUnavailableError
	switch {
	case errors.Is(err, jobmgr.ErrProcessAttemptQuarantined):
		failure.kind = activationFailureQuarantined
	case errors.Is(err, jobmgr.ErrProcessAttemptBusy):
		failure.kind = activationFailureBusy
	case errors.Is(err, ErrStaleStoreGeneration), errors.Is(err, errStaleVnode), errors.Is(err, errStaleOwnership):
		failure.kind = activationFailureStale
	case errors.Is(err, jobmgr.ErrProcessAttemptSuperseded):
		failure.kind = activationFailureSuperseded
	case errors.Is(err, jobmgr.ErrProcessAttemptDeadline):
		// The containment fuse has its own recovery policy. Callers handle context
		// expiry; provider/scope deadlines keep their transient classification below.
		failure.kind = activationFailureDeadline
	case errors.As(err, &dependency):
		failure.kind = activationFailureTransient
	case errors.As(err, &transient):
		failure.kind = activationFailureTransient
	case errors.As(err, &resolveErr):
		switch resolveErr.Kind {
		case secretresolver.AtomicErrorProvider, secretresolver.AtomicErrorScope:
			failure.kind = activationFailureTransient
		default:
			failure.kind = activationFailureProposal
		}
	case errors.As(err, &invalid), jobmgr.IsProposalRejection(err):
		failure.kind = activationFailureProposal
	}
	return failure
}

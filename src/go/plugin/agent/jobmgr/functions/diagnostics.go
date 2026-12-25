// SPDX-License-Identifier: GPL-3.0-or-later

package functions

import (
	"errors"
	"fmt"
	"path"
	"runtime"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
)

// Stable categories let the production sink bound repeated poll diagnostics
// without keeping per-job or per-error logging state.
const (
	DiagnosticAvailabilityCallbackFailed       = "Function availability callback failed"
	DiagnosticAvailabilityAttemptFailed        = "Function availability attempt failed"
	DiagnosticAvailabilityReconciliationFailed = "Function availability reconciliation failed"
)

// DiagnosticHandlerPanicked needs no such bound: a panic closes the handler.
const DiagnosticHandlerPanicked = "Function handler panicked"

// functionPanic describes a panic of a Function handler: the Function, what went wrong, and the calls that led to it,
// innermost first. The deferred function that recovers must call it directly.
func functionPanic(method string, recovered any) error {
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(3, pcs[:])])
	var calls []string
	for more := true; more; {
		var frame runtime.Frame
		frame, more = frames.Next()
		if strings.HasSuffix(frame.Function, ".callFunctionInvocation") {
			break
		}
		if strings.HasPrefix(frame.Function, "runtime.") {
			continue
		}
		calls = append(calls, fmt.Sprintf("%s (%s:%d)", path.Base(frame.Function), path.Base(frame.File), frame.Line))
	}
	return fmt.Errorf("Function %q: %s, in %s", method, functionPanicReason(recovered), strings.Join(calls, " < "))
}

// Only runtime errors get a description. Other panic values may contain queries or credentials.
func functionPanicReason(recovered any) (reason string) {
	reason = fmt.Sprintf("panic with a value of type %T", recovered)
	if runtimeErr, ok := recovered.(runtime.Error); ok {
		// Keep the type if Error itself panics.
		defer func() { _ = recover() }()
		reason = runtimeErr.Error()
	}
	return reason
}

func (c *Controller) observeAvailabilityFailure(name string, bundle *functionBundle, err error) {
	if c == nil || c.diagnostics == nil || err == nil {
		return
	}
	level := jobmgr.DiagnosticWarning
	if name == DiagnosticAvailabilityReconciliationFailed {
		level = jobmgr.DiagnosticError
	}
	state := "failed"
	if errors.Is(err, lifecycle.ErrTaskPanic) {
		state = "panic"
	}
	// Callback errors can contain recovered values or credentials. Keep only
	// a fixed classification and the bundle's already-sanitized identity.
	jobmgr.ObserveDiagnostic(c.diagnostics, jobmgr.DiagnosticEvent{
		Name:       name,
		Resource:   bundle.resource,
		Generation: c.epoch,
		State:      state,
		Level:      level,
	})
}

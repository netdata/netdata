// SPDX-License-Identifier: GPL-3.0-or-later

package chartengine

import (
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/internal/chartbatch"
)

// EmissionAttempt keeps the transaction and the lifecycle actions needed after
// serialization. An update-only emission has HasActions set and no LifecycleActions.
type EmissionAttempt struct {
	attempt          PlanAttempt
	HasActions       bool
	LifecycleActions []EngineAction
}

func (a EmissionAttempt) Commit() error { return a.attempt.Commit() }
func (a EmissionAttempt) Abort()        { a.attempt.Abort() }

type updateBuffer = chartbatch.Buffer[UpdateChartAction, ActionKind]
type bufferedUpdate = chartbatch.Update[UpdateChartAction, ActionKind]

// The caller owns the headers. The engine lends a value block until emit returns.
// Both must stay exclusive if the callback resets the engine and starts another build.
type emissionWork struct {
	updates *updateBuffer
	owner   *buildScratch
	values  []UpdateDimensionValue
}

// PrepareEmission lends read-only ordered actions to emit for the duration of
// the call. The caller supplies an empty, non-nil buffer, owns it exclusively
// until return, and must not retain or modify the callback's actions.
// Returning an error or panicking in emit aborts the staged changes.
func (e *Engine) PrepareEmission(
	reader metrix.Reader, opts PlanOptions,
	buffer *chartbatch.Buffer[UpdateChartAction, ActionKind],
	emit func([]EngineAction) error,
) (EmissionAttempt, error) {
	if buffer == nil || len(*buffer) != 0 {
		return EmissionAttempt{}, errors.New("chartengine: emission requires a non-nil, empty update buffer")
	}
	if emit == nil {
		return EmissionAttempt{}, errors.New("chartengine: emission requires a callback")
	}
	work := emissionWork{updates: buffer}
	defer func() {
		if keepScratch(len(*buffer), cap(*buffer)) {
			clear(*buffer)
			*buffer = (*buffer)[:0]
		} else {
			*buffer = nil
		}
		e.releaseEmissionValues(&work)
	}()
	attempt, err := e.preparePlan(reader, opts, &work)
	if err != nil {
		return EmissionAttempt{}, err
	}
	// Move the action list out of the transaction before lending it to emit.
	actions := attempt.state.plan.Actions
	attempt.state.plan = Plan{}
	success := false
	defer func() {
		if !success {
			attempt.Abort()
		}
	}()
	if err := emit(actions); err != nil {
		return EmissionAttempt{}, err
	}
	result := EmissionAttempt{
		attempt:          attempt,
		HasActions:       len(actions) > 0,
		LifecycleActions: emissionLifecycleActions(actions, len(*buffer)),
	}
	success = true
	return result, nil
}

func (e *Engine) releaseEmissionValues(work *emissionWork) {
	if work.values == nil || !keepScratch(len(work.values), cap(work.values)) {
		return
	}
	clear(work.values)
	e.mu.Lock()
	// A nested emission may already have returned a newer block.
	if e.state.scratch == work.owner && work.owner.values == nil {
		work.owner.values = work.values[:0]
	}
	e.mu.Unlock()
}

func emissionLifecycleActions(actions []EngineAction, updates int) []EngineAction {
	if len(actions) == updates {
		return nil
	}
	if updates == 0 {
		return actions
	}
	// A mixed plan may have thousands of updates and a single definition.
	// Retain only the owned actions until the host publication commits.
	lifecycle := make([]EngineAction, 0, len(actions)-updates)
	for _, action := range actions {
		if _, borrowed := action.(*bufferedUpdate); !borrowed {
			lifecycle = append(lifecycle, action)
		}
	}
	return lifecycle
}

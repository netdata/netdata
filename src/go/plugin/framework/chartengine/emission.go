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
	defer func() {
		if keepScratch(len(*buffer), cap(*buffer)) {
			clear(*buffer)
			*buffer = (*buffer)[:0]
		} else {
			*buffer = nil
		}
	}()
	attempt, err := e.preparePlan(reader, opts, buffer)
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

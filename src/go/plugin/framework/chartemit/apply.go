// SPDX-License-Identifier: GPL-3.0-or-later

package chartemit

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/internal/chartbatch"
)

// ErrTypeIDBudgetExceeded identifies an emitted type/chart ID that cannot fit
// the Netdata wire-protocol limit.
var ErrTypeIDBudgetExceeded = errors.New("chartemit: type.id exceeds max length")

const (
	// Netdata wire protocol label sources (CLABEL third argument).
	labelSourceAuto         = 1
	labelSourceConf         = 2
	collectJobReservedLabel = "_collect_job"
	maxTypeIDLen            = 1200
)

type bufferedUpdate = chartbatch.Update[UpdateChartAction, chartengine.ActionKind]

type normalizedActions struct {
	createCharts     map[string]CreateChartAction
	createDimsByID   map[string][]CreateDimensionAction
	updateLabels     []UpdateChartLabelsAction
	hasUpdates       bool
	removeDimensions []RemoveDimensionAction
	removeCharts     []RemoveChartAction
}

type dimensionEmission struct {
	Name       string
	Hidden     bool
	Float      bool
	Algorithm  string
	Multiplier int
	Divisor    int
	Obsolete   bool
}

type definitionVisitor interface {
	visitChart(chartID string, meta chartengine.ChartMeta, labels map[string]string, emitLabels, obsolete bool)
	visitDimension(chartID string, dim dimensionEmission)
	// visitVariablePresets follows a created chart's dimensions; it defines the
	// chart variables as unknown (nan) while CHART still scopes the commands.
	visitVariablePresets(chartID string, names []string)
}

type emissionDefinitionVisitor struct {
	api *netdataapi.API
	env EmitEnv
}

func (v emissionDefinitionVisitor) visitChart(
	chartID string,
	meta chartengine.ChartMeta,
	labels map[string]string,
	emitLabels bool,
	obsolete bool,
) {
	emitChart(v.api, v.env, chartID, meta, obsolete)
	if emitLabels {
		emitChartLabels(v.api, v.env, labels)
		v.api.CLABELCOMMIT()
	}
}

func (v emissionDefinitionVisitor) visitDimension(_ string, dim dimensionEmission) {
	emitDimension(v.api, dim)
}

func (v emissionDefinitionVisitor) visitVariablePresets(_ string, names []string) {
	for _, name := range names {
		v.api.VARIABLE(name, math.NaN())
	}
}

// ApplyPlan emits chartengine actions to the Netdata wire API.
func ApplyPlan(api *netdataapi.API, plan Plan, env EmitEnv) error {
	if api == nil {
		return fmt.Errorf("chartemit: nil netdata api")
	}
	if err := validateEmitEnv(env); err != nil {
		return err
	}
	if env.UpdateEvery <= 0 {
		env.UpdateEvery = 1
	}
	if err := validateTypeIDBudget(env.TypeID, plan.Actions); err != nil {
		return err
	}
	normalized := normalizeActions(plan.Actions)
	if normalized.hasUpdates && env.CollectedAt.IsZero() {
		return fmt.Errorf("chartemit: emit env collection time is required for chart updates")
	}
	if !hasEmissions(normalized) {
		return nil
	}
	if err := emitHostSelection(api, env); err != nil {
		return err
	}
	visitor := emissionDefinitionVisitor{
		api: api,
		env: env,
	}
	visitCreatePhase(visitor, normalized)
	visitLabelUpdatePhase(visitor, normalized.updateLabels)
	if normalized.hasUpdates {
		emitUpdatePhase(api, env, plan.Actions)
	}
	visitRemovePhase(visitor, normalized)
	return nil
}

func validateEmitEnv(env EmitEnv) error {
	if strings.TrimSpace(env.TypeID) == "" {
		return fmt.Errorf("chartemit: emit env type_id is required")
	}
	return nil
}

func hasEmissions(actions normalizedActions) bool {
	return len(actions.createCharts) > 0 ||
		len(actions.createDimsByID) > 0 ||
		len(actions.updateLabels) > 0 ||
		actions.hasUpdates ||
		len(actions.removeDimensions) > 0 ||
		len(actions.removeCharts) > 0
}

func emitHostSelection(api *netdataapi.API, env EmitEnv) error {
	if env.HostScope == nil {
		api.HOST("")
		return nil
	}

	guid := strings.TrimSpace(env.HostScope.GUID)
	if guid == "" {
		return fmt.Errorf("chartemit: emit env host scope guid is required")
	}
	if sanitizeWireID(guid) != guid {
		return fmt.Errorf("chartemit: emit env host scope guid contains unsupported characters")
	}

	api.HOST(guid)
	return nil
}

// validateTypeIDBudget rejects a plan whose emitted type.id would exceed the wire
// limit. When several charts exceed it, the error names the chart of the first such
// action in plan order.
func validateTypeIDBudget(typeID string, actions []EngineAction) error {
	typeID = sanitizeWireID(typeID)
	if typeID == "" {
		return fmt.Errorf("chartemit: emit env type_id is required")
	}
	budget := maxTypeIDLen - len(typeID) - 1
	for _, action := range actions {
		chartID, ok := emittedChartID(action)
		// Sanitizing never lengthens an ID, so an ID within the budget raw needs no sanitizing.
		if !ok || len(chartID) <= budget {
			continue
		}
		if id := sanitizeWireID(chartID); len(id) > budget {
			return fmt.Errorf("%w (%d): %s.%s", ErrTypeIDBudgetExceeded, maxTypeIDLen, typeID, id)
		}
	}
	return nil
}

// emittedChartID returns the chart ID of an action normalizeActions keeps.
func emittedChartID(action EngineAction) (string, bool) {
	switch v := action.(type) {
	case CreateChartAction:
		return v.ChartID, true
	case CreateDimensionAction:
		return v.ChartID, true
	case UpdateChartLabelsAction:
		return v.ChartID, true
	case UpdateChartAction:
		return v.ChartID, true
	case *bufferedUpdate:
		return v.Action.ChartID, true
	case RemoveDimensionAction:
		return v.ChartID, true
	case RemoveChartAction:
		return v.ChartID, true
	}
	return "", false
}

func normalizeActions(actions []EngineAction) normalizedActions {
	var out normalizedActions
	for _, action := range actions {
		switch v := action.(type) {
		case CreateChartAction:
			if out.createCharts == nil {
				out.createCharts = make(map[string]CreateChartAction)
			}
			out.createCharts[v.ChartID] = v
		case CreateDimensionAction:
			if out.createDimsByID == nil {
				out.createDimsByID = make(map[string][]CreateDimensionAction)
			}
			out.createDimsByID[v.ChartID] = append(out.createDimsByID[v.ChartID], v)
		case UpdateChartLabelsAction:
			out.updateLabels = append(out.updateLabels, v)
		case UpdateChartAction, *bufferedUpdate:
			// Updates are emitted in plan order, directly from the original action list.
			out.hasUpdates = true
		case RemoveDimensionAction:
			out.removeDimensions = append(out.removeDimensions, v)
		case RemoveChartAction:
			out.removeCharts = append(out.removeCharts, v)
		}
	}
	return out
}

func visitCreatePhase[V definitionVisitor](visitor V, actions normalizedActions) {
	createdChartIDs := make([]string, 0, len(actions.createCharts))
	for chartID := range actions.createCharts {
		createdChartIDs = append(createdChartIDs, chartID)
	}
	sort.Strings(createdChartIDs)
	for _, chartID := range createdChartIDs {
		createChart := actions.createCharts[chartID]
		visitor.visitChart(createChart.ChartID, createChart.Meta, createChart.Labels, true, false)
		dims := actions.createDimsByID[chartID]
		for _, dim := range dims {
			visitor.visitDimension(chartID, dimensionEmission{
				Name:       dim.Name,
				Hidden:     dim.Hidden,
				Float:      dim.Float,
				Algorithm:  string(dim.Algorithm),
				Multiplier: dim.Multiplier,
				Divisor:    dim.Divisor,
			})
		}
		if len(createChart.Variables) > 0 {
			visitor.visitVariablePresets(chartID, createChart.Variables)
		}
		// Mark dimensions as emitted alongside explicit chart-create path.
		delete(actions.createDimsByID, chartID)
	}

	remainingChartIDs := make([]string, 0, len(actions.createDimsByID))
	for chartID := range actions.createDimsByID {
		remainingChartIDs = append(remainingChartIDs, chartID)
	}
	sort.Strings(remainingChartIDs)
	for _, chartID := range remainingChartIDs {
		dims := actions.createDimsByID[chartID]
		if len(dims) == 0 {
			continue
		}
		visitor.visitChart(chartID, dims[0].ChartMeta, nil, false, false)
		for _, dim := range dims {
			visitor.visitDimension(chartID, dimensionEmission{
				Name:       dim.Name,
				Hidden:     dim.Hidden,
				Float:      dim.Float,
				Algorithm:  string(dim.Algorithm),
				Multiplier: dim.Multiplier,
				Divisor:    dim.Divisor,
			})
		}
	}
}

func visitLabelUpdatePhase[V definitionVisitor](visitor V, updates []UpdateChartLabelsAction) {
	if len(updates) == 0 {
		return
	}
	if len(updates) > 1 {
		slices.SortFunc(updates, func(a, b UpdateChartLabelsAction) int {
			return cmp.Compare(a.ChartID, b.ChartID)
		})
	}
	for _, update := range updates {
		visitor.visitChart(update.ChartID, update.Meta, update.Labels, true, false)
	}
}

func emitUpdatePhase(api *netdataapi.API, env EmitEnv, actions []EngineAction) {
	for _, action := range actions {
		var update UpdateChartAction
		switch a := action.(type) {
		case UpdateChartAction:
			update = a
		case *bufferedUpdate:
			update = a.Action
		default:
			continue
		}
		api.BEGIN(sanitizeWireID(env.TypeID), sanitizeWireID(update.ChartID))
		for _, dim := range update.Values {
			if dim.IsEmpty {
				api.SETEMPTY(sanitizeWireID(dim.Name))
				continue
			}
			if dim.IsFloat {
				// Defensive: a non-finite float renders as 0 on the wire (the C parser accepts
				// only lowercase "nan"); emit a gap. The planner already maps these to IsEmpty.
				if math.IsNaN(dim.Float64) || math.IsInf(dim.Float64, 0) {
					api.SETEMPTY(sanitizeWireID(dim.Name))
					continue
				}
				api.SETFLOAT(sanitizeWireID(dim.Name), dim.Float64)
				continue
			}
			api.SET(sanitizeWireID(dim.Name), dim.Int64)
		}
		// Variable names are validated by the chart template; a non-finite value is sent as nan.
		for _, variable := range update.Variables {
			api.VARIABLE(variable.Name, variable.Value)
		}
		api.ENDTimed(env.CollectedAt)
	}
}

func visitRemovePhase[V definitionVisitor](visitor V, actions normalizedActions) {
	for _, removeDim := range actions.removeDimensions {
		visitor.visitChart(removeDim.ChartID, removeDim.ChartMeta, nil, false, false)
		visitor.visitDimension(removeDim.ChartID, dimensionEmission{
			Name:       removeDim.Name,
			Hidden:     removeDim.Hidden,
			Float:      removeDim.Float,
			Algorithm:  string(removeDim.Algorithm),
			Multiplier: removeDim.Multiplier,
			Divisor:    removeDim.Divisor,
			Obsolete:   true,
		})
	}
	for _, removeChart := range actions.removeCharts {
		visitor.visitChart(removeChart.ChartID, removeChart.Meta, nil, false, true)
	}
}

func emitDimension(api *netdataapi.API, dim dimensionEmission) {
	opts, ok := prepareDimension(dim)
	if !ok {
		return
	}
	api.DIMENSION(opts)
}

func prepareDimension(dim dimensionEmission) (netdataapi.DimensionOpts, bool) {
	name := sanitizeWireID(dim.Name)
	if name == "" {
		return netdataapi.DimensionOpts{}, false
	}
	return netdataapi.DimensionOpts{
		ID:         name,
		Name:       name,
		Algorithm:  dim.Algorithm,
		Multiplier: handleZero(dim.Multiplier),
		Divisor:    handleZero(dim.Divisor),
		Options:    makeDimensionOptions(dim.Hidden, dim.Obsolete, dim.Float),
	}, true
}

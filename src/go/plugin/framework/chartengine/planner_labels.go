// SPDX-License-Identifier: GPL-3.0-or-later

package chartengine

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine/internal/program"
)

const collectJobLabel = "_collect_job"

type compiledInstanceLabelPlan struct {
	explicitKeys []string
	explicitSet  map[string]struct{}
	optionalKeys []string
	excludeSet   map[string]struct{}
	includeAll   bool
}

type chartLabelPolicy struct {
	mode         program.PromotionMode
	promoteKeys  map[string]struct{}
	excluded     map[string]struct{}
	instancePlan compiledInstanceLabelPlan
}

type chartLabelAccumulator struct {
	policy      *chartLabelPolicy
	instance    map[string]string
	selected    map[string]string
	initialized bool

	resolvedScratch []instanceLabelValue
}

// SeriesID includes the visible name and labels. The role determines which
// of those labels, if any, names a flattened member.
type chartLabelMembership struct {
	seriesID metrix.SeriesID
	role     metrix.FlattenRole
}

type chartLabelTracker struct {
	previous *materializedChartPresentation
	change   *chartLabelChange
	observed int
}

type chartLabelChange struct {
	proposedMembership  []chartLabelMembership
	accumulator         *chartLabelAccumulator
	reconcileDuringScan bool
}

func compileChartLabelPolicy(chart program.Chart) *chartLabelPolicy {
	plan := compileInstanceLabelPlan(chart.Identity)
	exclusions := chart.Labels.Exclusions
	excludedCount := len(exclusions.SelectorConstrainedKeys) + len(exclusions.DimensionKeyLabels) + len(plan.optionalKeys)
	policy := &chartLabelPolicy{
		mode:         chart.Labels.Mode,
		promoteKeys:  make(map[string]struct{}, len(chart.Labels.PromoteKeys)),
		excluded:     make(map[string]struct{}, excludedCount),
		instancePlan: plan,
	}
	for _, key := range chart.Labels.PromoteKeys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		policy.promoteKeys[key] = struct{}{}
	}
	// Optional keys stay reserved even when their value is absent or blank.
	for _, keys := range [][]string{exclusions.SelectorConstrainedKeys, exclusions.DimensionKeyLabels, plan.optionalKeys} {
		for _, key := range keys {
			key = strings.TrimSpace(key)
			if key != "" {
				policy.excluded[key] = struct{}{}
			}
		}
	}
	return policy
}

func compileAutogenChartLabelPolicy() *chartLabelPolicy {
	return &chartLabelPolicy{
		mode:         program.PromotionModeAutoIntersection,
		promoteKeys:  make(map[string]struct{}),
		excluded:     make(map[string]struct{}),
		instancePlan: compileInstanceLabelPlan(program.ChartIdentity{}),
	}
}

func newChartLabelAccumulator(policy *chartLabelPolicy) *chartLabelAccumulator {
	plan := policy.instancePlan
	return &chartLabelAccumulator{
		policy:          policy,
		instance:        make(map[string]string, len(plan.explicitKeys)+len(plan.optionalKeys)),
		selected:        make(map[string]string, len(policy.promoteKeys)),
		resolvedScratch: make([]instanceLabelValue, 0, len(plan.explicitKeys)+len(plan.optionalKeys)),
	}
}

func (a *chartLabelAccumulator) reset() {
	if a == nil {
		return
	}
	clear(a.instance)
	clear(a.selected)
	a.resolvedScratch = a.resolvedScratch[:0]
	a.initialized = false
}

func newChartLabelTracker(previous *materializedChartPresentation) chartLabelTracker {
	return chartLabelTracker{previous: previous}
}

func (c *chartLabelChange) ensureAccumulator(policy *chartLabelPolicy) *chartLabelAccumulator {
	if c.accumulator == nil {
		c.accumulator = newChartLabelAccumulator(policy)
	}
	return c.accumulator
}

func (t *chartLabelTracker) observeMembership(id metrix.SeriesID, role metrix.FlattenRole) bool {
	previousMembership := t.previousMembership()
	membership := chartLabelMembership{
		seriesID: id,
		role:     role,
	}
	index := t.observed
	t.observed++
	if t.change == nil && index < len(previousMembership) && previousMembership[index] == membership {
		return false
	}

	if t.change == nil {
		t.change = &chartLabelChange{
			proposedMembership:  make([]chartLabelMembership, 0, t.observed),
			reconcileDuringScan: t.previous == nil || index == 0,
		}
		t.change.proposedMembership = append(t.change.proposedMembership, previousMembership[:index]...)
	}
	t.change.proposedMembership = append(t.change.proposedMembership, membership)
	return t.change.reconcileDuringScan
}

func (t *chartLabelTracker) observeDuringScan(policy *chartLabelPolicy, labels metrix.LabelView, memberLabel string) {
	t.change.ensureAccumulator(policy).observe(labels, memberLabel)
}

func (t *chartLabelTracker) finishMembership() bool {
	previousMembership := t.previousMembership()
	if t.change == nil && t.observed != len(previousMembership) {
		t.change = &chartLabelChange{
			proposedMembership: append(
				make([]chartLabelMembership, 0, t.observed),
				previousMembership[:t.observed]...,
			),
			reconcileDuringScan: t.previous == nil,
		}
	}
	return t.change != nil
}

func (t *chartLabelTracker) previousMembership() []chartLabelMembership {
	if t.previous == nil {
		return nil
	}
	return t.previous.labelMembership
}

func (t *chartLabelTracker) beginReplay(policy *chartLabelPolicy) {
	t.change.ensureAccumulator(policy).reset()
}

func (t *chartLabelTracker) observeReplay(labels metrix.LabelView, memberLabel string) {
	t.change.accumulator.observe(labels, memberLabel)
}

func (t *chartLabelTracker) needsReplay() bool {
	return t.change != nil && !t.change.reconcileDuringScan
}

func (t *chartLabelTracker) changed() bool {
	return t.change != nil
}

func (t *chartLabelTracker) membership() []chartLabelMembership {
	if t.change != nil {
		return t.change.proposedMembership
	}
	return t.previousMembership()
}

func (t *chartLabelTracker) accumulator() *chartLabelAccumulator {
	if t.change == nil {
		return nil
	}
	return t.change.accumulator
}

func compileInstanceLabelPlan(identity program.ChartIdentity) compiledInstanceLabelPlan {
	plan := compiledInstanceLabelPlan{
		explicitKeys: make([]string, 0, len(identity.InstanceByLabels)),
		explicitSet:  make(map[string]struct{}, len(identity.InstanceByLabels)),
		optionalKeys: make([]string, 0, len(identity.OptionalByLabels)),
		excludeSet:   make(map[string]struct{}),
	}

	for _, token := range identity.InstanceByLabels {
		switch {
		case token.Exclude:
			if token.Key != "" {
				plan.excludeSet[token.Key] = struct{}{}
			}
		case token.IncludeAll:
			plan.includeAll = true
		}
	}

	seenExplicit := make(map[string]struct{}, len(identity.InstanceByLabels))
	for _, token := range identity.InstanceByLabels {
		if token.Exclude || token.IncludeAll || token.Key == "" {
			continue
		}

		key := token.Key
		if _, excluded := plan.excludeSet[key]; excluded {
			continue
		}
		if _, exists := seenExplicit[key]; exists {
			continue
		}
		seenExplicit[key] = struct{}{}
		plan.explicitKeys = append(plan.explicitKeys, key)
		plan.explicitSet[key] = struct{}{}
	}

	plan.optionalKeys = append(plan.optionalKeys, identity.OptionalByLabels...)
	return plan
}

// Declared dimension keys and selector constraints are excluded at compile
// time. Inferred and autogen dimension keys are the flattened member label.
// Only the first contributor can add candidates. Removing a later member key
// therefore excludes it for the whole chart, even if its value is common.
func (a *chartLabelAccumulator) observe(labels metrix.LabelView, memberLabel string) {
	if labels.Len() == 0 {
		if len(a.policy.instancePlan.explicitKeys) == 0 {
			clear(a.selected)
			a.initialized = true
		}
		return
	}
	if !a.resolveInstanceLabelsForObserve(labels) {
		return
	}
	if !a.initialized {
		a.seed(labels, memberLabel)
		a.initialized = true
		return
	}
	if memberLabel != "" {
		delete(a.selected, memberLabel)
	}
	for key, value := range a.selected {
		if next, ok := labels.Get(key); !ok || next != value {
			delete(a.selected, key)
		}
	}
}

func (a *chartLabelAccumulator) seed(labels metrix.LabelView, memberLabel string) {
	if a.policy.mode == program.PromotionModeExplicitIntersection {
		for key := range a.policy.promoteKeys {
			if !a.canPromote(key, memberLabel) {
				continue
			}
			if value, ok := labels.Get(key); ok {
				a.selected[key] = value
			}
		}
		return
	}

	// The raw iterator exposes a slice. Walking it directly avoids an escaping
	// Range callback per chart while still supporting other LabelView readers.
	var items []metrix.Label
	switch view := labels.(type) {
	case *labelSliceView:
		items = view.items
	case labelSliceView:
		items = view.items
	default:
		labels.Range(func(key, value string) bool {
			a.selectLabel(key, value, memberLabel)
			return true
		})
		return
	}
	for _, item := range items {
		a.selectLabel(item.Key, item.Value, memberLabel)
	}
}

func (a *chartLabelAccumulator) selectLabel(key, value, memberLabel string) {
	if a.canPromote(key, memberLabel) {
		a.selected[key] = value
	}
}

func (a *chartLabelAccumulator) canPromote(key, memberLabel string) bool {
	if key == memberLabel {
		return false
	}
	if _, excluded := a.policy.excluded[key]; excluded {
		return false
	}
	_, identity := a.instance[key]
	return !identity
}

func (a *chartLabelAccumulator) resolveInstanceLabelsForObserve(labels metrix.LabelView) bool {
	plan := a.policy.instancePlan
	if !plan.includeAll && len(plan.explicitKeys) == 0 && len(plan.optionalKeys) == 0 {
		return true
	}
	resolved, ok := resolveInstanceLabelValuesWithPlan(plan, labelViewAccessor{view: labels}, a.resolvedScratch)
	a.resolvedScratch = resolved
	if !ok {
		return false
	}

	for _, item := range resolved {
		if _, exists := a.instance[item.Key]; !exists {
			a.instance[item.Key] = item.Value
		}
	}
	return true
}

func (a *chartLabelAccumulator) materialize() map[string]string {
	if a == nil {
		return nil
	}
	out := make(map[string]string, len(a.instance)+len(a.selected))
	for key, value := range a.instance {
		if strings.TrimSpace(key) == "" {
			continue
		}
		out[key] = value
	}
	for key, value := range a.selected {
		if strings.TrimSpace(key) == "" {
			continue
		}
		out[key] = value
	}
	delete(out, collectJobLabel)
	return out
}

func (a *chartLabelAccumulator) materializedEquals(values map[string]string) bool {
	if a == nil {
		return len(values) == 0
	}

	count := 0
	for key := range a.instance {
		if strings.TrimSpace(key) == "" || key == collectJobLabel {
			continue
		}
		if _, overridden := a.selected[key]; overridden {
			continue
		}
		count++
	}
	for key := range a.selected {
		if strings.TrimSpace(key) == "" || key == collectJobLabel {
			continue
		}
		count++
	}
	if count != len(values) {
		return false
	}

	for key, want := range values {
		got, ok := a.selected[key]
		if !ok {
			got, ok = a.instance[key]
		}
		if !ok || got != want {
			return false
		}
	}
	return true
}

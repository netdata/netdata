// SPDX-License-Identifier: GPL-3.0-or-later

package metrix

import (
	"math"
	"slices"
)

func (g *snapshotMeasureSetGaugeInstrument) ObserveOptional(fields map[string]SampleValue) {
	g.observeFixed(fields, false)
}

func (g *snapshotMeasureSetGaugeInstrument) ObserveExpected(fields map[string]SampleValue) {
	g.observeFixed(fields, true)
}

func (g *snapshotMeasureSetGaugeInstrument) observeFixed(fields map[string]SampleValue, expected bool) {
	var point MeasureSetPoint
	if fields != nil {
		var buf [inlineGaugeFields]SampleValue
		point = measureSetPointInto(fields, g.desc.measureSet, buf[:])
		validateMeasureSetPoint(point, g.desc.measureSet, true)
	}

	c := g.backend.(*storeCore)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active == nil && c.checkMembers == nil {
		panic(errCycleInactive)
	}
	if c.checkMembers != nil {
		g.validateCheckLabels(nil)
	}
	gap := g.gap
	if gap == nil {
		if !expected && !slices.ContainsFunc(point.Values, func(v float64) bool { return !math.IsNaN(v) }) {
			return
		}
		missing := gapPoint(len(g.desc.measureSet.fields))
		gap = &missing
	}
	if c.active != nil {
		if fields == nil {
			point = *gap
		}
		c.stageMeasureSetGaugePointLocked(g.desc, g.scope, point, g.base)
	}
	// A second write in this poll must see the first admission. Only the
	// first admission needs rollback if the poll or Check fails.
	if g.gap == nil {
		c.registerMemberLocked(g)
		g.gap = gap
	}
}

func (g *snapshotMeasureSetGaugeInstrument) validateMembership() error { return nil }

func (g *snapshotMeasureSetGaugeInstrument) endMembership(commit bool) {
	if !commit {
		g.gap = nil
	}
}

// Checks do not stage samples, so validate the bound labels here as well.
func (g *snapshotMeasureSetGaugeInstrument) validateCheckLabels(extra []LabelSet) {
	labels, _, err := labelsFromSet(appendLabelSets(g.base, extra), g.backend)
	if err != nil {
		panic(err)
	}
	if labelsContainKey(labels, MeasureSetFieldLabel) {
		panic(errMeasureSetLabelKey)
	}
}

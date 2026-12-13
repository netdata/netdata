// SPDX-License-Identifier: GPL-3.0-or-later

package chartengine

import (
	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine/internal/program"
)

type engineState struct {
	cfg          engineConfig
	templateSet  *TemplateSet
	program      *program.Program
	matchIndex   matchIndex
	routeCache   *routeCache
	materialized materializedState
	// outputContextCounts belongs to the last committed non-reset population.
	outputContextCounts map[string]int
	engineEpoch         uint64
	commitSeq           uint64
	nextAttempt         uint64
	outstanding         uint64
	// buildToken is unique per plan build; it marks objects a build created or recorded.
	buildToken uint64
	hints      plannerSizingHints
	// scratch is per-build working memory kept between builds. It is a pointer so a
	// candidate view shares it with its engine; both use it under Engine.mu.
	scratch  *buildScratch
	buildSeq buildSeqState
	// plannerBuildSeq is runtime-mode build-cycle sequence used only by
	// per-build dedupe/scratch bookkeeping.
	plannerBuildSeq uint64
	runtimeStore    metrix.RuntimeStore
	runtimeStats    *runtimeMetrics
	log             *logger.Logger
}

type plannerSizingHints struct {
	seenInfer int
	actions   int
	values    int
	// variables and variableValues size the chart variable map and value block.
	variables      int
	variableValues int
	journal        journalSizing
}

type buildSeqState struct {
	initialized bool
	violating   bool
	lastSuccess uint64
}

// buildScratch is working memory a plan build and its journal borrow and give back
// emptied. Taking moves it out, so storage a build never gives back is never reused,
// and nothing in it is reachable from a Plan, an attempt or committed state.
type buildScratch struct {
	values      []UpdateDimensionValue
	chartsByID  map[string]*chartState
	chartStates []chartState
	chartIDs    []string
	chartOrder  []int
	// peakCharts tracks the observed population of chartsByID before pruning.
	peakCharts int
	// chartHint is the candidate count from the last build that took chart scratch.
	chartHint int

	journalEntries []entryUndo
	journalSeqs    []seqUndo
}

const (
	// Kept scratch retains its allocation and growth, so drop it once a build
	// uses less than 1/scratchShrinkRatio of that size.
	scratchShrinkRatio = 4
	// scratchShrinkMinPeak exempts small scratch, which is cheaper to keep than to regrow.
	scratchShrinkMinPeak = 1024
)

func keepScratch(used, peak int) bool {
	return peak < scratchShrinkMinPeak || used*scratchShrinkRatio >= peak
}

// takeCharts hands the chart scratch to one build.
func (s *buildScratch) takeCharts() (map[string]*chartState, []chartState, []string, int) {
	if s == nil {
		return nil, nil, nil, 0
	}
	chartsByID, chartStates, chartIDs := s.chartsByID, s.chartStates, s.chartIDs
	s.chartsByID, s.chartStates, s.chartIDs = nil, nil, nil
	return chartsByID, chartStates, chartIDs, s.chartHint
}

// releaseCharts takes the chart scratch back from a finished build, emptied.
func (s *buildScratch) releaseCharts(
	chartsByID map[string]*chartState,
	chartStates []chartState,
	chartIDs []string,
	candidates int,
) {
	if s == nil || chartsByID == nil {
		return
	}
	// The map may have grown before pruning or before a failed scan stopped.
	charts := max(candidates, len(chartsByID))
	s.chartHint = charts
	s.peakCharts = max(s.peakCharts, charts)
	// The chart state block also covers the map's initial size hint.
	capacity := max(s.peakCharts, cap(chartStates), cap(chartIDs))
	if !keepScratch(max(charts, len(chartStates)), capacity) {
		s.peakCharts = 0
		s.chartOrder = nil
		return
	}
	clear(chartsByID)
	clear(chartStates)
	clear(chartIDs)
	s.chartsByID, s.chartStates, s.chartIDs = chartsByID, chartStates[:0], chartIDs[:0]
}

// takeJournal hands the journal record slices to one attempt.
func (s *buildScratch) takeJournal() ([]entryUndo, []seqUndo) {
	if s == nil {
		return nil, nil
	}
	entries, seqs := s.journalEntries, s.journalSeqs
	s.journalEntries, s.journalSeqs = nil, nil
	return entries, seqs
}

// releaseJournal takes back the record slices of a journal that committed or rolled
// back, emptied.
func (s *buildScratch) releaseJournal(entries []entryUndo, seqs []seqUndo) {
	if s == nil {
		return
	}
	if keepScratch(len(entries), cap(entries)) {
		clear(entries)
		s.journalEntries = entries[:0]
	}
	if keepScratch(len(seqs), cap(seqs)) {
		clear(seqs)
		s.journalSeqs = seqs[:0]
	}
}

// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// StoredSession holds the fields used for blocker ranking or report replay. Event distinguishes rows from markers.
type StoredSession struct {
	Event string
	Sample
	Session
}

// Samples reads the samples whose time is not before from, in the order in which they were written.
func (s *Stream) Samples(ctx context.Context, from time.Time) iter.Seq2[Sample, error] {
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir:      s.Dir(),
		Matches:  []eventjournal.FieldMatch{{Name: FieldEvent, Value: EventSample}},
		FromUsec: scanStart(from),
	}, func(r *Sample) (Sample, bool) { return *r, !r.Time.Before(from) },
		(*fieldParser).sample, (*fieldParser).validateSample)
}

// LastSample returns the sample that the Agent wrote last, or nil. Samples made from reports do not count,
// because they are written later than the time they are about.
func (s *Stream) LastSample(ctx context.Context) (*Sample, error) {
	samples := scanRows(ctx, eventjournal.ScanConfig{
		Dir: s.Dir(),
		Matches: []eventjournal.FieldMatch{
			{Name: FieldEvent, Value: EventSample},
			{Name: FieldSource, Value: SourceAgent},
		},
		NewestFirst: true,
	}, func(r *Sample) (Sample, bool) { return *r, true },
		(*fieldParser).sample, (*fieldParser).validateSample)
	for sample, err := range samples {
		if err != nil {
			return nil, err
		}
		return &sample, nil
	}
	return nil, nil
}

// Heads reads the top row of every blocking tree since from, in the order in which they were written.
func (s *Stream) Heads(ctx context.Context, from time.Time) iter.Seq2[StoredSession, error] {
	matches := make([]eventjournal.FieldMatch, len(heads))
	for i, head := range heads {
		matches[i] = eventjournal.FieldMatch{
			Name:  FieldHead,
			Value: string(head),
		}
	}
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir:      s.Dir(),
		Matches:  matches,
		FromUsec: scanStart(from),
	}, func(r *StoredSession) (StoredSession, bool) { return *r, !r.Time.Before(from) },
		(*fieldParser).head, (*fieldParser).validateHead)
}

// Reported reads the sample and session rows that were made from reports and written since from.
func (s *Stream) Reported(ctx context.Context, from time.Time) iter.Seq2[StoredSession, error] {
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir:      s.Dir(),
		Matches:  []eventjournal.FieldMatch{{Name: FieldSource, Value: SourceReport}},
		FromUsec: scanStart(from),
	}, func(r *StoredSession) (StoredSession, bool) { return *r, true },
		(*fieldParser).reported, (*fieldParser).validateReported)
}

// Failures reads the failures since from.
func (s *Stream) Failures(ctx context.Context, from time.Time) iter.Seq2[Failure, error] {
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir:      s.Dir(),
		Matches:  []eventjournal.FieldMatch{{Name: FieldEvent, Value: EventFailed}},
		FromUsec: scanStart(from),
	}, func(r *Failure) (Failure, bool) { return *r, !r.Time.Before(from) },
		(*fieldParser).failure, (*fieldParser).validateFailure)
}

// Gaps reads the rows of the gaps that end after from. A row is written after its gap, so none of these is
// before from.
func (s *Stream) Gaps(ctx context.Context, from time.Time) iter.Seq2[Gap, error] {
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir:      s.Dir(),
		Matches:  []eventjournal.FieldMatch{{Name: FieldEvent, Value: EventGap}},
		FromUsec: scanStart(from),
	}, func(g *Gap) (Gap, bool) { return *g, g.To.After(from) },
		(*fieldParser).gap, (*fieldParser).validateGap)
}

// OpenGaps returns the gaps that end after from and are not closed, in order of time.
func (s *Stream) OpenGaps(ctx context.Context, from time.Time) ([]Gap, error) {
	gaps, err := s.gaps(ctx, from, time.Time{})
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(gaps, func(g Gap) bool { return g.Result != GapOpen }), nil
}

// gaps returns the last row of each gap, in order of time. A nonzero to excludes gaps starting after it.
func (s *Stream) gaps(ctx context.Context, from, to time.Time) ([]Gap, error) {
	byStart := make(map[int64]Gap)
	for gap, err := range s.Gaps(ctx, from) {
		if err != nil {
			return nil, err
		}
		if to.IsZero() || !gap.From.After(to) {
			byStart[gap.From.UnixMicro()] = gap
		}
	}
	return slices.SortedFunc(maps.Values(byStart), func(a, b Gap) int { return a.From.Compare(b.From) }), nil
}

func scanStart(from time.Time) uint64 { return uint64(max(0, from.UnixMicro())) }

// scanRows checks the evidence in each entry before yielding the projected row.
func scanRows[R, T any](
	ctx context.Context,
	cfg eventjournal.ScanConfig,
	selected func(*R) (T, bool),
	parse func(*fieldParser, *R, string, []byte),
	validate func(*fieldParser, *R),
) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var none T
		var r, empty R
		var p fieldParser
		for entry, err := range eventjournal.Scan(ctx, cfg) {
			if err != nil {
				yield(none, err)
				return
			}
			r, p = empty, fieldParser{
				journalUsec: entry.JournalUsec(),
			}
			err = entry.Fields(func(name, value []byte) error {
				if string(name) == FieldEvent {
					p.readEvent(value)
				} else {
					parse(&p, &r, string(name), value)
				}
				if p.err != nil {
					return fmt.Errorf("session history field %s: %w", name, p.err)
				}
				return nil
			})
			if err != nil {
				yield(none, err)
				return
			}
			validate(&p, &r)
			if p.err != nil {
				yield(none, p.err)
				return
			}
			if value, ok := selected(&r); ok && !yield(value, nil) {
				return
			}
		}
	}
}

// A decoded zero is valid for these fields, so track their presence separately.
const (
	seenInterval uint8 = 1 << iota
	seenSessions
	seenHeads
	seenStoredSessions
	seenBlockedSessions
	seenLongestWait
	seenGapSamples
)

// fieldParser decodes the evidence from one row and keeps the first error.
type fieldParser struct {
	journalUsec uint64
	event       string
	seen        uint8
	err         error
}

func (p *fieldParser) readEvent(value []byte) {
	switch string(value) {
	case EventSample:
		p.event = EventSample
	case EventSession:
		p.event = EventSession
	case EventFailed:
		p.event = EventFailed
	case EventGap:
		p.event = EventGap
	}
}

func (p *fieldParser) sample(r *Sample, name string, value []byte) {
	switch name {
	case FieldInterval:
		p.seen |= seenInterval
		r.Interval = p.duration(value)
	case FieldServerTime:
		r.ServerTime = p.time(value)
	case FieldSessions:
		p.seen |= seenSessions
		r.Sessions = p.int(value)
	case FieldHeads:
		p.seen |= seenHeads
		r.Heads = p.int(value)
	case FieldStoredSessions:
		p.seen |= seenStoredSessions
		r.StoredSessions = p.int(value)
	case FieldBlockedSessions:
		p.seen |= seenBlockedSessions
		r.BlockedSessions = p.int(value)
	case FieldThreshold:
		r.Threshold = p.threshold(value)
	default:
		p.sampleHeader(r, name, value)
	}
}

func (p *fieldParser) sampleHeader(r *Sample, name string, value []byte) {
	switch name {
	case fieldTime:
		r.Time = time.UnixMicro(p.int64(value))
	case FieldSampleID:
		r.ID = string(value)
	case FieldSource:
		switch string(value) {
		case SourceAgent:
			r.Source = SourceAgent
		case SourceReport:
			r.Source = SourceReport
		}
	case FieldServer:
		r.Server.Name = string(value)
	case FieldServerStart:
		r.Server.Start = string(value)
	}
}

func (p *fieldParser) head(r *StoredSession, name string, value []byte) {
	switch name {
	case FieldInterval:
		r.Interval = p.duration(value)
	case FieldServerTime:
		r.ServerTime = p.time(value)
	case FieldSession:
		r.Session.ID = p.int(value)
	case FieldLoginTime:
		r.LoginTime = p.time(value)
	case FieldHead:
		r.Head = Head(value)
	case FieldBlockedSessions:
		r.Session.BlockedSessions = p.int(value)
	case FieldGroupBlockedSessions:
		r.GroupBlockedSessions = p.int(value)
	case FieldLongestWait:
		p.seen |= seenLongestWait
		r.LongestWait = p.duration(value)
	case FieldWaitedFor:
		r.WaitedFor = string(value)
	case FieldApplication:
		r.Application = string(value)
	case FieldHost:
		r.Host = string(value)
	case FieldLogin:
		r.Login = string(value)
	case FieldClientAddress:
		r.ClientAddress = string(value)
	case FieldDatabase:
		r.Database = string(value)
	case FieldStatus:
		r.Status = string(value)
	case FieldOpenTransactions:
		r.OpenTransactions = p.int(value)
	case FieldTransactionID:
		r.TransactionID = p.int64(value)
	case FieldTransactionStart:
		r.TransactionStart = p.time(value)
	case FieldRootBlocker:
		r.RootBlocker = string(value)
	case FieldQuery:
		r.Query = string(value)
	default:
		p.sampleHeader(&r.Sample, name, value)
	}
}

func (p *fieldParser) reported(r *StoredSession, name string, value []byte) {
	if name == FieldSession {
		r.Session.ID = p.int(value)
	} else {
		p.sample(&r.Sample, name, value)
	}
}

func (p *fieldParser) validateSample(r *Sample) {
	p.require(FieldEvent, p.event == EventSample)
	p.validateSampleHeader(r)
	p.require(FieldServerTime, !r.ServerTime.IsZero())
	p.require(FieldInterval, p.seen&seenInterval != 0 && r.Interval >= 0)
	p.require(FieldSessions, p.seen&seenSessions != 0 && r.Sessions >= 0)
	p.require(FieldHeads, p.seen&seenHeads != 0 && r.Heads >= 0)
	p.require(FieldStoredSessions, p.seen&seenStoredSessions != 0 && r.StoredSessions >= 0)
	p.require(FieldBlockedSessions, p.seen&seenBlockedSessions != 0 && r.BlockedSessions >= 0)
}

func (p *fieldParser) validateSampleHeader(r *Sample) {
	p.require(fieldTime, !r.Time.IsZero())
	p.require(FieldSampleID, r.ID != "" && r.ID != NoSampleID)
	p.require(FieldSource, r.Source != "")
}

func (p *fieldParser) validateHead(r *StoredSession) {
	p.require(FieldEvent, p.event == EventSession)
	p.validateSampleHeader(&r.Sample)
	p.require(FieldSession, r.Session.ID > 0)
	p.require(FieldHead, slices.Contains(heads, r.Head))
	p.require(FieldBlockedSessions, r.Session.BlockedSessions > 0)
	if r.Head != HeadSession {
		p.require(FieldGroupBlockedSessions, r.GroupBlockedSessions >= r.Session.BlockedSessions)
	}
	p.require(FieldLongestWait, p.seen&seenLongestWait != 0 && r.LongestWait >= 0)
	r.Event = p.event
}

func (p *fieldParser) validateReported(r *StoredSession) {
	switch p.event {
	case EventSample:
		p.validateSample(&r.Sample)
	case EventSession:
		p.validateSampleHeader(&r.Sample)
		p.require(FieldSession, r.Session.ID > 0)
	default:
		p.require(FieldEvent, false)
	}
	r.Event = p.event
}

func (p *fieldParser) require(field string, ok bool) {
	if !ok && p.err == nil {
		p.err = fmt.Errorf("missing or invalid session history field %s", field)
	}
}

func (p *fieldParser) failure(r *Failure, name string, value []byte) {
	switch name {
	case fieldTime:
		r.Time = time.UnixMicro(p.int64(value))
	case FieldReason:
		r.Reason = string(value)
	case FieldErrorNumber:
		r.ErrorNumber = p.int(value)
	}
}

func (p *fieldParser) validateFailure(r *Failure) {
	p.require(FieldEvent, p.event == EventFailed)
	p.require(fieldTime, !r.Time.IsZero())
	p.require(FieldReason, r.Reason != "")
}

func (p *fieldParser) gap(g *Gap, name string, value []byte) {
	switch name {
	case fieldTime:
		g.Time = time.UnixMicro(p.int64(value))
	case FieldGapFrom:
		g.From = p.time(value)
	case FieldGapTo:
		g.To = p.time(value)
	case FieldServer:
		g.Server.Name = string(value)
	case FieldServerStart:
		g.Server.Start = string(value)
	case FieldGapServerFrom:
		g.ServerFrom = p.time(value)
	case FieldGapServerTo:
		g.ServerTo = p.time(value)
	case FieldGapResult:
		g.Result = string(value)
	case FieldGapSamples:
		p.seen |= seenGapSamples
		g.Samples = p.int(value)
	case FieldThreshold:
		g.Threshold = p.threshold(value)
	case FieldGapMinWait:
		g.MinWait = p.duration(value)
	case FieldReason:
		g.Reason = string(value)
	}
}

func (p *fieldParser) validateGap(g *Gap) {
	p.require(FieldEvent, p.event == EventGap)
	p.require(fieldTime, !g.Time.IsZero())
	p.require(FieldGapFrom, !g.From.IsZero())
	p.require(FieldGapTo, !g.To.IsZero())
	switch g.Result {
	case GapOpen:
		p.require(FieldGapServerFrom, !g.ServerFrom.IsZero())
		p.require(FieldGapServerTo, !g.ServerTo.IsZero())
	case GapComplete, GapIncomplete, GapNotFilled:
		p.require(FieldGapSamples, p.seen&seenGapSamples != 0 && g.Samples >= 0)
	default:
		p.require(FieldGapResult, false)
	}
}

func (p *fieldParser) int(value []byte) int {
	n, err := strconv.Atoi(string(value))
	p.keep(err)
	return n
}

func (p *fieldParser) int64(value []byte) int64 {
	n, err := strconv.ParseInt(string(value), 10, 64)
	p.keep(err)
	return n
}

func (p *fieldParser) duration(value []byte) time.Duration {
	ms := p.int64(value)
	if ms > math.MaxInt64/int64(time.Millisecond) || ms < math.MinInt64/int64(time.Millisecond) {
		p.keep(strconv.ErrRange)
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

func (p *fieldParser) threshold(value []byte) Threshold {
	return Threshold{
		Duration: p.duration(value),
		Known:    true,
	}
}

func (p *fieldParser) time(value []byte) time.Time {
	t, err := time.Parse(timeLayout, string(value))
	p.keep(err)
	return t
}

func (p *fieldParser) keep(err error) {
	if p.err == nil {
		p.err = err
	}
}

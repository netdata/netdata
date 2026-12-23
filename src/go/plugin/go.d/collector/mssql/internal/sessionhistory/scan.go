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

// StoredSession is a session row together with its sample. The row has what every session of a sample repeats, so
// the counts of the sample are zero.
type StoredSession struct {
	Sample
	Session
}

// Samples reads the samples whose time is not before from, in the order in which they were written.
func (s *Stream) Samples(ctx context.Context, from time.Time) iter.Seq2[Sample, error] {
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir:      s.dir,
		Matches:  []eventjournal.FieldMatch{{Name: FieldEvent, Value: EventSample}},
		FromUsec: scanStart(from),
	}, func(r *StoredSession) (Sample, bool) { return r.Sample, !r.Time.Before(from) }, (*fieldParser).session)
}

// LastSample returns the sample that the Agent wrote last, or nil. Samples made from reports do not count,
// because they are written later than the time they are about.
func (s *Stream) LastSample(ctx context.Context) (*Sample, error) {
	samples := scanRows(ctx, eventjournal.ScanConfig{
		Dir: s.dir,
		Matches: []eventjournal.FieldMatch{
			{Name: FieldEvent, Value: EventSample},
			{Name: FieldSource, Value: SourceAgent},
		},
		NewestFirst: true,
	}, func(r *StoredSession) (Sample, bool) { return r.Sample, true }, (*fieldParser).session)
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
		Dir:      s.dir,
		Matches:  matches,
		FromUsec: scanStart(from),
	}, func(r *StoredSession) (StoredSession, bool) { return *r, !r.Time.Before(from) }, (*fieldParser).session)
}

// Reported reads the sample and session rows that were made from reports and written since from.
func (s *Stream) Reported(ctx context.Context, from time.Time) iter.Seq2[StoredSession, error] {
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir:      s.dir,
		Matches:  []eventjournal.FieldMatch{{Name: FieldSource, Value: SourceReport}},
		FromUsec: scanStart(from),
	}, func(r *StoredSession) (StoredSession, bool) { return *r, true }, (*fieldParser).session)
}

// Failures reads the failures since from.
func (s *Stream) Failures(ctx context.Context, from time.Time) iter.Seq2[Failure, error] {
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir:      s.dir,
		Matches:  []eventjournal.FieldMatch{{Name: FieldEvent, Value: EventFailed}},
		FromUsec: scanStart(from),
	}, func(r *Failure) (Failure, bool) { return *r, !r.Time.Before(from) }, (*fieldParser).failure)
}

// Gaps reads the rows of the gaps that end after from. A row is written after its gap, so none of these is
// before from.
func (s *Stream) Gaps(ctx context.Context, from time.Time) iter.Seq2[Gap, error] {
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir:      s.dir,
		Matches:  []eventjournal.FieldMatch{{Name: FieldEvent, Value: EventGap}},
		FromUsec: scanStart(from),
	}, func(g *Gap) (Gap, bool) { return *g, g.To.After(from) }, (*fieldParser).gap)
}

// OpenGaps returns the gaps that end after from and are not closed, in order of time.
func (s *Stream) OpenGaps(ctx context.Context, from time.Time) ([]Gap, error) {
	gaps, err := s.gaps(ctx, from)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(gaps, func(g Gap) bool { return g.Result != GapOpen }), nil
}

// gaps returns the last row of every gap that ends after from, in order of time.
func (s *Stream) gaps(ctx context.Context, from time.Time) ([]Gap, error) {
	byStart := make(map[int64]Gap)
	for gap, err := range s.Gaps(ctx, from) {
		if err != nil {
			return nil, err
		}
		byStart[gap.From.UnixMicro()] = gap
	}
	return slices.SortedFunc(maps.Values(byStart), func(a, b Gap) int { return a.From.Compare(b.From) }), nil
}

func scanStart(from time.Time) uint64 { return uint64(max(0, from.UnixMicro())) }

// scanRows reads rows of type R field by field and yields what selected returns for them.
func scanRows[R, T any](
	ctx context.Context,
	cfg eventjournal.ScanConfig,
	selected func(*R) (T, bool),
	parse func(*fieldParser, *R, string, []byte),
) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var none T
		for entry, err := range eventjournal.Scan(ctx, cfg) {
			if err != nil {
				yield(none, err)
				return
			}
			var r R
			var p fieldParser
			err = entry.Fields(func(name, value []byte) error {
				parse(&p, &r, string(name), value)
				if p.err != nil {
					return fmt.Errorf("session history field %s: %w", name, p.err)
				}
				return nil
			})
			if err != nil {
				yield(none, err)
				return
			}
			if value, ok := selected(&r); ok && !yield(value, nil) {
				return
			}
		}
	}
}

// fieldParser decodes the values of one row and keeps the first error.
type fieldParser struct {
	err error
}

func (p *fieldParser) session(r *StoredSession, name string, value []byte) {
	switch name {
	case fieldTime:
		r.Time = time.UnixMicro(p.int64(value))
	case FieldSampleID:
		r.Sample.ID = string(value)
	case FieldSource:
		r.Source = string(value)
	case FieldInterval:
		r.Interval = p.duration(value)
	case FieldServer:
		r.Server.Name = string(value)
	case FieldServerStart:
		r.Server.Start = string(value)
	case FieldServerTime:
		r.ServerTime = p.time(value)
	case FieldSessions:
		r.Sessions = p.int(value)
	case FieldHeads:
		r.Heads = p.int(value)
	case FieldStoredSessions:
		r.StoredSessions = p.int(value)
	case FieldBlockedSessions:
		// The field has the count of the row: of the whole sample, or of one session.
		n := p.int(value)
		r.Sample.BlockedSessions, r.Session.BlockedSessions = n, n
	case FieldThreshold:
		r.Threshold = p.threshold(value)
	default:
		p.sessionDetails(&r.Session, name, value)
	}
}

func (p *fieldParser) sessionDetails(r *Session, name string, value []byte) {
	switch name {
	case FieldSession:
		r.ID = p.int(value)
	case FieldLoginTime:
		r.LoginTime = p.time(value)
	case FieldRole:
		r.Role = string(value)
	case FieldHead:
		r.Head = Head(value)
	case FieldLongestWait:
		r.LongestWait = p.duration(value)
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
	case FieldCommand:
		r.Command = string(value)
	case FieldWaitType:
		r.WaitType = string(value)
	case FieldWaitCategory:
		r.WaitCategory = string(value)
	case FieldWaitTime:
		r.WaitTime = p.duration(value)
	case FieldWaitResource:
		r.WaitResource = string(value)
	case FieldBlockedBy:
		r.BlockedBy = string(value)
	case FieldDuration:
		r.Duration = p.duration(value)
	case FieldOpenTransactions:
		r.OpenTransactions = p.int(value)
	case FieldTransactionID:
		r.TransactionID = p.int64(value)
	case FieldTransactionStart:
		r.TransactionStart = p.time(value)
	case FieldIsolationLevel:
		r.IsolationLevel = string(value)
	case FieldQueryHash:
		r.QueryHash = string(value)
	case FieldQuery:
		r.Query = string(value)
	default:
		p.rootOrRequest(r, name, value)
	}
}

func (p *fieldParser) rootOrRequest(r *Session, name string, value []byte) {
	root := func() *Root {
		if r.Root == nil {
			r.Root = &Root{}
		}
		return r.Root
	}
	request := func() *Request {
		if r.Request == nil {
			r.Request = &Request{}
		}
		return r.Request
	}
	switch name {
	case FieldRootSession:
		root().Session = p.int(value)
	case FieldRootApplication:
		root().Application = string(value)
	case FieldRootHost:
		root().Host = string(value)
	case FieldRootLogin:
		root().Login = string(value)
	case FieldRequest:
		request().ID = p.int(value)
	case FieldRequestStart:
		request().Start = p.time(value)
	case FieldCPUTime:
		request().CPUTime = p.duration(value)
	case FieldLogicalReads:
		request().LogicalReads = p.int64(value)
	case FieldWrites:
		request().Writes = p.int64(value)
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
	case FieldGapFilledTo:
		g.FilledTo = p.time(value)
	case FieldGapSamples:
		g.Samples = p.int(value)
	case FieldThreshold:
		g.Threshold = p.threshold(value)
	case FieldGapMinWait:
		g.MinWait = p.duration(value)
	case FieldReason:
		g.Reason = string(value)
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

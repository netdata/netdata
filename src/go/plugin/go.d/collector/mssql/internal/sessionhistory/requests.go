// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"cmp"
	"context"
	"fmt"
	"iter"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// SampledTime is the part of a time frame for which the Agent sampled the sessions. Window is for blocking and also has
// the samples made from reports. Those contain blocked sessions only, so here their time counts as not sampled.
type SampledTime struct {
	// Samples are in order of time. The parts of the time frame that they stand for do not overlap.
	Samples []SampledPart
	// Unsampled lists the times without samples, in order.
	Unsampled []Unsampled

	stream   *Stream
	index    map[string]int // of Samples by ID
	lastUsec uint64         // journal time of the last marker of Samples
	hashed   map[QueryID]bool
}

// SampledPart is a sample and the part of the time frame that it stands for.
type SampledPart struct {
	From, To time.Time
	Sessions int // before applying the row limit
	// Found is the number of its rows that ReadRequests found. The others are over the row limit or no longer stored. It is
	// zero in a Window.
	Found int
	id    string
}

// SampledTime reads which part of a time frame has samples of the Agent.
func (s *Stream) SampledTime(ctx context.Context, from, to time.Time) (*SampledTime, error) {
	// First, because the samples that end a gap are written before its row.
	gaps, err := s.gaps(ctx, from, to)
	if err != nil {
		return nil, err
	}
	t := &SampledTime{
		stream: s,
		index:  make(map[string]int),
		hashed: make(map[QueryID]bool),
	}
	sampledAfter, err := t.readMarkers(ctx, from, to)
	if err != nil {
		return nil, err
	}
	t.countOnce(from, to)

	holes := t.holes(from, to, sampledAfter)
	if len(holes) == 0 {
		return t, nil
	}
	reasons, err := s.reasons(ctx, from)
	if err != nil {
		return nil, err
	}
	for _, hole := range holes {
		part := Unsampled{
			From: hole.from,
			To:   hole.to,
			Text: reasons(hole),
			Reported: slices.ContainsFunc(gaps, func(g Gap) bool {
				return g.Samples > 0 && g.From.Before(hole.to) && g.To.After(hole.from)
			}),
		}
		if part.Reported && part.Text == nothingStored {
			part.Text = "The sessions were not sampled"
		}
		t.Unsampled = append(t.Unsampled, part)
	}
	return t, nil
}

func (t *SampledTime) holes(from, to time.Time, sampledAfter bool) []span {
	covered := make([]span, len(t.Samples))
	for i, part := range t.Samples {
		covered[i] = span{part.From, part.To}
	}
	return holesOf(covered, from, to, sampledAfter)
}

// readMarkers reads the samples whose time overlaps the time frame, and whether there are later ones.
func (t *SampledTime) readMarkers(ctx context.Context, from, to time.Time) (sampledAfter bool, err error) {
	for marker, err := range t.stream.agentMarkers(ctx, from) {
		if err != nil {
			return false, err
		}
		if _, repeated := t.index[marker.ID]; repeated || !marker.Time.After(from) {
			continue
		}
		start := marker.Time.Add(-marker.Interval)
		if !start.Before(to) {
			// The next samples are later still. Only when the clock was wrong and then set back, they can be earlier. That
			// matters when a part of the time frame has no samples yet.
			if !sampledAfter && len(t.holes(from, to, true)) == 0 {
				return true, nil
			}
			sampledAfter = true
			continue
		}
		t.index[marker.ID] = len(t.Samples)
		t.Samples = append(t.Samples, SampledPart{
			From:     start,
			To:       marker.Time,
			Sessions: marker.Sessions,
			id:       marker.ID,
		})
		t.lastUsec = marker.journalUsec
	}
	return sampledAfter, nil
}

// countOnce cuts the samples at the ends of the time frame and where they overlap, and drops those that stand for no
// time of their own.
func (t *SampledTime) countOnce(from, to time.Time) {
	// After the clock was set back, this is not the order in which the samples were written.
	slices.SortStableFunc(t.Samples, func(a, b SampledPart) int { return a.To.Compare(b.To) })
	counted := t.Samples[:0]
	last := from
	for _, part := range t.Samples {
		part.From, part.To = later(part.From, last), earlier(part.To, to)
		if !part.From.Before(part.To) {
			delete(t.index, part.id)
			continue
		}
		last = part.To
		t.index[part.id] = len(counted)
		counted = append(counted, part)
	}
	t.Samples = counted
}

// agentMarker is a sample of the Agent and the journal time of its marker.
type agentMarker struct {
	Sample
	journalUsec uint64
}

// agentMarkers reads the samples of the Agent since from, in the order in which they were written.
func (s *Stream) agentMarkers(ctx context.Context, from time.Time) iter.Seq2[agentMarker, error] {
	return scanRows(ctx, eventjournal.ScanConfig{
		Dir: s.Dir(),
		Matches: []eventjournal.FieldMatch{
			{Name: FieldEvent, Value: EventSample},
			{Name: FieldSource, Value: SourceAgent},
		},
		FromUsec: scanStart(from),
	}, func(m *agentMarker) (agentMarker, bool) { return *m, true },
		func(p *fieldParser, m *agentMarker, name string, value []byte) { p.sample(&m.Sample, name, value) },
		func(p *fieldParser, m *agentMarker) {
			p.validateSample(&m.Sample)
			m.journalUsec = p.journalUsec
		})
}

// QueryID identifies a query in the samples. Statements such as BACKUP DATABASE have no hash, only a command. A query
// that still waits to be compiled, for example for a schema lock, has no hash yet.
type QueryID struct {
	Database string
	Hash     string
	Command  string // only without a hash
}

// Compare orders queries in a way that does not change.
func (q QueryID) Compare(other QueryID) int {
	return cmp.Or(
		strings.Compare(q.Database, other.Database),
		strings.Compare(q.Hash, other.Hash),
		strings.Compare(q.Command, other.Command),
	)
}

// ActiveRequest is a request that ran or waited in a sample.
type ActiveRequest struct {
	Sample int // index in SampledTime.Samples
	Query  QueryID
	// Activity is what the request did, and WaitType the wait that says so: waitcategory.CPU when it had none. Of the
	// request and the workers of a parallel query, the lowest activity counts, as in the active sessions chart.
	Activity waitcategory.Activity
	WaitType string

	Application string
	Host        string
	Login       string
	// Root is the session at the top of the blocking tree, without a session number when the request is not blocked by a
	// session.
	Root BlockingRoot
}

// BlockingRoot identifies a root blocker in the samples.
type BlockingRoot struct {
	Session     string
	Application string
}

// ReadRequests visits the requests of the samples that ran or waited, sample after sample. Sessions without a request
// and requests that wait for nothing but time do not count. The request is valid during the call only.
func (t *SampledTime) ReadRequests(ctx context.Context, visit func(*ActiveRequest)) error {
	if len(t.Samples) == 0 {
		return nil
	}
	var row requestRow
	for entry, err := range eventjournal.Scan(ctx, t.scanConfig()) {
		if err != nil {
			return err
		}
		if err := row.read(entry); err != nil {
			return err
		}
		if row.query.Hash != "" && row.query.Command != "" {
			t.hashed[QueryID{
				Database: row.query.Database,
				Command:  row.query.Command,
			}] = true
		}
		sample, ok := t.index[row.sampleID]
		if !ok {
			continue // It has no marker, or stands for no part of the time frame.
		}
		t.Samples[sample].Found++
		if request, ok := row.activeRequest(); ok {
			request.Sample = sample
			visit(&request)
		}
	}
	return nil
}

// CommandHasHash reports whether the command of a query without a hash also occurs with one in the same database. Then
// the command and the database do not identify the query. It is known after ReadRequests.
func (t *SampledTime) CommandHasHash(query QueryID) bool { return t.hashed[query] }

// scanConfig selects the session rows of the samples. They were written before the marker of their sample, and not
// before the time that they are about.
func (t *SampledTime) scanConfig() eventjournal.ScanConfig {
	return eventjournal.ScanConfig{
		Dir: t.stream.Dir(),
		Matches: []eventjournal.FieldMatch{
			{Name: FieldEvent, Value: EventSession},
			{Name: FieldSource, Value: SourceAgent},
		},
		FromUsec: scanStart(t.Samples[0].To),
		ToUsec:   t.lastUsec,
	}
}

// QueryTexts returns the texts of queries. Each one comes with the index of a sample that has it. The result lacks
// texts that are no longer stored.
func (t *SampledTime) QueryTexts(ctx context.Context, queries map[QueryID]int) (map[QueryID]string, error) {
	texts := make(map[QueryID]string, len(queries))
	if len(queries) == 0 {
		return texts, nil
	}
	cfg := t.scanConfig()
	samples, hashes := make(map[int]bool), make(map[string]bool)
	for query, sample := range queries {
		if !samples[sample] {
			samples[sample] = true
			cfg.Matches = append(cfg.Matches, eventjournal.FieldMatch{
				Name:  FieldSampleID,
				Value: t.Samples[sample].id,
			})
		}
		if !hashes[query.Hash] {
			hashes[query.Hash] = true
			cfg.Matches = append(cfg.Matches, eventjournal.FieldMatch{
				Name:  FieldQueryHash,
				Value: query.Hash,
			})
		}
	}
	var row requestRow
	for entry, err := range eventjournal.Scan(ctx, cfg) {
		if err != nil {
			return nil, err
		}
		if err := row.read(entry); err != nil {
			return nil, err
		}
		query := row.queryID()
		if _, wanted := queries[query]; !wanted {
			continue
		}
		if _, found := texts[query]; found {
			continue
		}
		text, err := entryValue(entry, FieldQuery)
		if err != nil {
			return nil, err
		}
		texts[query] = text
		if len(texts) == len(queries) {
			break
		}
	}
	return texts, nil
}

func entryValue(entry eventjournal.ScanEntry, field string) (text string, err error) {
	err = entry.Fields(func(name, value []byte) error {
		if string(name) == field {
			text = string(value)
		}
		return nil
	})
	return text, err
}

// requestRow has the fields of a session row that tell what a request did. A long time frame has a million of them, so
// this leaves out the other fields and the query text.
type requestRow struct {
	event, sampleID  string
	request          bool
	query            QueryID
	waitType, worker string
	application      string
	host, login      string
	rootSession      string
	rootApplication  string
}

func (r *requestRow) read(entry eventjournal.ScanEntry) error {
	*r = requestRow{
		sampleID: r.sampleID, // mostly the one of the row before
	}
	sampled := false
	err := entry.Fields(func(name, value []byte) error {
		switch string(name) {
		case FieldEvent:
			if string(value) == EventSession {
				r.event = EventSession
			}
		case FieldSampleID:
			sampled = true
			if string(value) != r.sampleID {
				r.sampleID = string(value)
			}
		case FieldRequest:
			r.request = true
		case FieldDatabase:
			r.query.Database = string(value)
		case FieldQueryHash:
			r.query.Hash = string(value)
		case FieldCommand:
			r.query.Command = string(value)
		case FieldWaitType:
			r.waitType = string(value)
		case FieldWorkerActivity:
			r.worker = string(value)
		case FieldApplication:
			r.application = string(value)
		case FieldHost:
			r.host = string(value)
		case FieldLogin:
			r.login = string(value)
		case FieldRootSession:
			r.rootSession = string(value)
		case FieldRootApplication:
			r.rootApplication = string(value)
		}
		return nil
	})
	switch {
	case err != nil:
		return err
	case r.event != EventSession:
		return fmt.Errorf("missing or invalid session history field %s", FieldEvent)
	case !sampled || r.sampleID == "":
		return fmt.Errorf("missing or invalid session history field %s", FieldSampleID)
	default:
		return nil
	}
}

func (r *requestRow) queryID() QueryID {
	query := r.query
	if query.Hash != "" {
		query.Command = ""
	}
	return query
}

func (r *requestRow) activeRequest() (ActiveRequest, bool) {
	if !r.request {
		return ActiveRequest{}, false
	}
	waitType, activity := r.waitType, waitcategory.ActivityOf(r.waitType)
	if waitType == "" {
		waitType = waitcategory.CPU
	}
	if r.worker != "" {
		workers := waitcategory.ActivityCPU
		if r.worker != waitcategory.CPU {
			workers = waitcategory.ActivityOf(r.worker)
		}
		if workers < activity {
			waitType, activity = r.worker, workers
		}
	}
	if activity == waitcategory.ActivityIdle {
		return ActiveRequest{}, false
	}
	return ActiveRequest{
		Query:       r.queryID(),
		Activity:    activity,
		WaitType:    waitType,
		Application: r.application,
		Host:        r.host,
		Login:       r.login,
		Root: BlockingRoot{
			Session:     r.rootSession,
			Application: r.rootApplication,
		},
	}, true
}

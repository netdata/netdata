// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"encoding/binary"
	"net"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/functions"
)

const QueryMethod = "query-history"

// AuthorizeQuery enforces signed, same-Space sensitive access even for raw
// plugins.d requests. Both ends check it before considering recorder state.
func AuthorizeQuery(req funcapi.RawMethodRequest) (uint64, *funcapi.FunctionResponse) {
	if req.Method != QueryMethod {
		return 0, funcapi.NotFoundResponse(req.Method)
	}
	const sensitiveAccess = 0x0013
	mask, err := strconv.ParseUint(req.Permissions, 0, 64)
	if err != nil || mask&sensitiveAccess != sensitiveAccess {
		return 0, funcapi.ErrorResponse(403, "Sensitive DNS history access is required.")
	}
	return mask, nil
}

func (s *Store) Isolated() bool { return s.isolated }

type querySession struct {
	ctx               context.Context
	conn              net.Conn
	session, sequence uint64
	pending           *queryCall // protected by Store.gate
	done              chan struct{}
}

type queryCall struct {
	header         queryHeader
	proof          Proof
	admittedAt     int64
	received, sent chan struct{}
	reply          chan QueryResult
}

// The supervisor owns conn and closes it to stop the reader. A reader also
// runs between calls to detect disconnects even when nobody is searching.
func (s *Store) connectQueries(ctx context.Context, conn net.Conn, session uint64) error {
	if err := conn.SetDeadline(time.Now().Add(openBudget)); err != nil {
		return err
	}
	if err := exchangeQueryHello(conn, session, true); err != nil {
		return err
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		return err
	}
	q := &querySession{
		ctx:     ctx,
		conn:    conn,
		session: session,
		done:    make(chan struct{}),
	}
	s.gate.Lock()
	if s.session != session || s.queriesRemote != nil {
		s.gate.Unlock()
		return errProtocol
	}
	s.queriesRemote = q
	s.gate.Unlock()
	defer func() {
		s.gate.Lock()
		if s.queriesRemote == q {
			s.queriesRemote = nil
		}
		close(q.done)
		s.gate.Unlock()
	}()
	for {
		var h queryHeader
		if err := binary.Read(conn, binary.LittleEndian, &h); err != nil {
			return err
		}
		s.gate.Lock()
		call := q.pending
		s.gate.Unlock()
		if call == nil || h.Magic != queryMagic || h.Kind != queryReply || h.Session != session ||
			h.ID != call.header.ID || h.Generation != call.header.Generation {
			return errProtocol
		}
		result, err := readQueryResult(conn, h.Size)
		if err != nil {
			return err
		}
		close(call.received)
		// A cancel racing this response must precede the next start.
		<-call.sent
		s.gate.Lock()
		q.pending = nil
		s.gate.Unlock()
		call.reply <- result
	}
}

// A blocked send cannot retain the Function handler. After dispatch, only
// the reader may return the slot, once this exact request has been drained.
func (s *Store) sendQuery(ctx context.Context, q *querySession, call *queryCall, params queryParams, body []byte) {
	defer close(call.sent)
	if ctx.Err() != nil {
		s.gate.Lock()
		q.pending = nil
		q.sequence--
		s.gate.Unlock()
		return
	}
	if err := writeQuery(q.conn, call.header, params, body); err != nil {
		_ = q.conn.Close()
		return
	}
	select {
	case <-call.received:
		return
	case <-q.done:
		return
	case <-ctx.Done():
	case <-q.ctx.Done():
	case <-s.stop:
	}
	cancel := call.header
	cancel.Kind = queryCancel
	if err := binary.Write(q.conn, binary.LittleEndian, cancel); err != nil {
		_ = q.conn.Close()
	}
}

func (s *Store) failedQuery(reason string) QueryResult {
	message := "DNS query history storage is unavailable. Retry the query."
	if reason == ReasonRecorderBusy {
		message = "DNS query history is busy. Retry the query."
	}
	return QueryResult{
		Response: funcapi.RawResponse(map[string]any{
			"status":       503,
			"errorMessage": message,
			"dns_coverage": Coverage{
				State:     StateUnknown,
				Reason:    reason,
				Recording: s.current.Load().recording(),
			},
		}),
	}
}

// Query admits at most one scan per session across all handler generations.
func (s *Store) Query(ctx context.Context, req funcapi.RawMethodRequest) QueryResult {
	start := time.Now()
	access, denied := AuthorizeQuery(req)
	if denied != nil {
		return QueryResult{
			Response: denied,
		}
	}
	if len(req.Payload) > functions.MaximumInputBodyBytes || len(req.Permissions) > functions.MaximumCommandLineBytes {
		return QueryResult{
			Response: funcapi.ErrorResponse(400, "DNS history request exceeds the Function limit."),
		}
	}
	budget := req.Timeout
	if budget <= 0 {
		budget = time.Minute
	}
	deadline := start.Add(budget)
	if earlier, ok := ctx.Deadline(); ok && earlier.Before(deadline) {
		deadline = earlier
	}
	// Leave time for the framework to serialize a local busy response.
	deadline = deadline.Add(-min(100*time.Millisecond, deadline.Sub(start)/10))
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	s.gate.Lock()
	q := s.queriesRemote
	if s.closed || !s.ready || q == nil || q.session != s.session || q.ctx.Err() != nil {
		s.gate.Unlock()
		return s.failedQuery(ReasonStorage)
	}
	remaining := time.Until(deadline)
	if q.pending != nil || ctx.Err() != nil || remaining <= 0 {
		s.gate.Unlock()
		return s.failedQuery(ReasonRecorderBusy)
	}
	q.sequence++
	now := s.sampleQueryClock(0)
	call := &queryCall{
		header: queryHeader{
			Magic:      queryMagic,
			Kind:       queryStart,
			Session:    s.session,
			ID:         q.sequence,
			Generation: s.generation,
		},
		proof:      s.proofLocked(),
		admittedAt: now,
		received:   make(chan struct{}),
		sent:       make(chan struct{}),
		reply:      make(chan QueryResult, 1),
	}
	q.pending = call
	s.gate.Unlock()
	params := queryParams{
		Access:  access,
		Timeout: remaining,
		Info:    flag(req.Info),
	}
	go s.sendQuery(ctx, q, call, params, req.Payload)
	select {
	case result := <-call.reply:
		s.gate.Lock()
		defer s.gate.Unlock()
		if s.closed || !s.ready || s.session != q.session || s.queriesRemote != q || q.ctx.Err() != nil {
			return s.failedQuery(ReasonStorage)
		}
		if ctx.Err() != nil {
			return s.failedQuery(ReasonRecorderBusy)
		}
		s.validateQuery(call, result)
		return result
	case <-ctx.Done():
		return s.failedQuery(ReasonRecorderBusy)
	case <-q.done:
		return s.failedQuery(ReasonStorage)
	case <-s.stop:
		return s.failedQuery(ReasonStorage)
	case <-q.ctx.Done():
		return s.failedQuery(ReasonStorage)
	}
}

// Called under the admission gate. A query can be the first observer of a
// wall-clock repeat, before the next capture checkpoint sees it.
func (s *Store) sampleQueryClock(admittedAt int64) int64 {
	now := s.now().UnixMicro()
	if run := s.current.Load(); run == nil {
		s.sampleOff(now)
	} else {
		run.queryHigh = max(run.queryHigh, now, admittedAt)
		if now < run.highWater() {
			run.noteClockOverlap(now)
			s.proof = Proof{}
		}
	}
	return now
}

func (s *Store) validateQuery(call *queryCall, result QueryResult) {
	raw := result.Response.RawResponse
	coverage, ok := raw["dns_coverage"].(Coverage)
	if !ok {
		return
	}
	now := s.sampleQueryClock(call.admittedAt)
	run := s.current.Load()
	coverage.Recording = run.recording()
	valid := true
	switch coverage.State {
	case StateVerified:
		// CoverageAt already intersected the child's pre- and post-scan
		// proofs. Neither a later receipt nor a newer scan can extend ours.
		for _, p := range []Proof{call.proof, result.Proof, s.proofLocked()} {
			if p.generation != s.generation || p.epoch != call.proof.epoch || p.revision != call.proof.revision ||
				!p.covers(result.After, result.Before) {
				valid = false
			}
		}
	case StateDisabled:
		valid = run == nil && s.offSince > 0 && result.After >= s.offSince &&
			result.Before <= now && result.Before > result.After
	}
	if !valid || s.generation != call.header.Generation && coverage.State != StateUnknown {
		coverage.State, coverage.Reason = StateUnknown, ReasonNoCheckpoint
	}
	raw["dns_coverage"] = coverage
}

// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"encoding/binary"
	"net"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func (s *Store) sessionReady() bool {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.ready && !s.closed
}

type QueryScan func(context.Context, funcapi.RawMethodRequest) QueryResult

// ServeQueries reads cancellation concurrently with the one outstanding
// scan. The owner must retain the lease until even a stuck scan has stopped.
func (s *Store) ServeQueries(ctx context.Context, conn net.Conn, session uint64, scan QueryScan) error {
	s.gate.Lock()
	valid := s.session == session && !s.isolated
	s.gate.Unlock()
	if !valid {
		return errProtocol
	}
	if err := exchangeQueryHello(conn, session, false); err != nil {
		return err
	}
	var active queryHeader
	var cancel context.CancelFunc
	var done chan struct{}
	defer func() {
		if done != nil {
			cancel()
			_ = conn.Close()
			<-done
		}
	}()
	for {
		var h queryHeader
		if err := binary.Read(conn, binary.LittleEndian, &h); err != nil {
			return err
		}
		if h.Magic != queryMagic || h.Session != session || h.ID == 0 {
			return errProtocol
		}
		if h.Kind == queryCancel {
			if active.Kind != queryStart || h.ID != active.ID || h.Generation != active.Generation || h.Size != 0 {
				return errProtocol
			}
			active.Kind = queryCancel
			cancel()
			continue
		}
		if h.Kind != queryStart || h.ID != active.ID+1 || h.Generation < active.Generation {
			return errProtocol
		}
		if done != nil {
			// The parent may have received the entire reply just before
			// the write goroutine returns.
			<-done
			cancel()
		}
		params, body, err := readQueryRequest(conn, h.Size)
		if err != nil {
			return err
		}
		active = h
		req := funcapi.RawMethodRequest{
			Method:      QueryMethod,
			Info:        params.Info == 1,
			Permissions: strconv.FormatUint(params.Access, 10),
			Timeout:     params.Timeout,
			Payload:     body,
		}
		callCtx, stop := context.WithTimeout(ctx, req.Timeout)
		cancel = stop
		finished := make(chan struct{})
		done = finished
		go func() {
			defer close(finished)
			defer stop()
			var result QueryResult
			if _, denied := AuthorizeQuery(req); denied != nil {
				result.Response = denied
			} else if !s.sessionReady() {
				result = s.failedQuery(ReasonStorage)
			} else {
				result = scan(callCtx, req)
			}
			if callCtx.Err() != nil {
				result = s.failedQuery(ReasonRecorderBusy)
			}
			if err := writeQueryResult(conn, h, result); err != nil {
				_ = conn.Close()
			}
		}()
	}
}

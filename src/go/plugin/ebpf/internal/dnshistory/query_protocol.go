// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"io"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/framework/functions"
)

const queryMagic = 0x444e5101 // DNQ, protocol version 1

const (
	queryHello uint8 = iota + 1
	queryWelcome
	queryStart
	queryCancel
	queryReply
)

// Size covers just the payload. Starts and replies have one additional,
// fixed-size header. Method, command arguments and source never cross the socket.
type queryHeader struct {
	Magic                   uint32
	Kind                    uint8
	Session, ID, Generation uint64
	Size                    uint32
}

type queryParams struct {
	Access  uint64
	Timeout time.Duration
	Info    uint8
}

type queryEvidence struct {
	Window, Empty               uint8
	After, Before               int64
	Generation, Revision, Epoch uint64
	From, Through               int64
}

// QueryResult carries the scan's normalized interval and its pre-scan proof.
// A verified Coverage in the response also requires the post-scan inventory.
type QueryResult struct {
	Response      *funcapi.FunctionResponse
	Window, Empty bool
	After, Before int64
	Proof         Proof
}

func (q QueryResult) evidence() queryEvidence {
	return queryEvidence{
		Window:     flag(q.Window),
		Empty:      flag(q.Empty),
		After:      q.After,
		Before:     q.Before,
		Generation: q.Proof.generation,
		Revision:   q.Proof.revision,
		Epoch:      q.Proof.epoch,
		From:       q.Proof.after,
		Through:    q.Proof.before,
	}
}

func exchangeQueryHello(conn io.ReadWriter, session uint64, parent bool) error {
	if session == 0 {
		return errProtocol
	}
	hello := queryHeader{
		Magic:   queryMagic,
		Kind:    queryHello,
		Session: session,
	}
	welcome := queryHeader{
		Magic:   queryMagic,
		Kind:    queryWelcome,
		Session: session,
	}
	if parent {
		if err := binary.Write(conn, binary.LittleEndian, hello); err != nil {
			return err
		}
	}
	var got queryHeader
	if err := binary.Read(conn, binary.LittleEndian, &got); err != nil {
		return err
	}
	if parent && got == welcome {
		return nil
	}
	if !parent && got == hello {
		return binary.Write(conn, binary.LittleEndian, welcome)
	}
	return errProtocol
}

func writeQuery(w io.Writer, header queryHeader, extra any, body []byte) error {
	header.Size = uint32(len(body))
	if err := binary.Write(w, binary.LittleEndian, header); err != nil {
		return err
	}
	if err := binary.Write(w, binary.LittleEndian, extra); err != nil {
		return err
	}
	if len(body) == 0 {
		return nil
	}
	n, err := w.Write(body)
	if err == nil && n != len(body) {
		return io.ErrShortWrite
	}
	return err
}

// The Function frame includes the final newline. Bound serialization before
// constructing a second copy of a potentially large result.
type queryBody struct{ buf bytes.Buffer }

func (b *queryBody) Write(p []byte) (int, error) {
	if len(p) >= lifecycle.FunctionPayloadBytes-b.buf.Len() {
		return 0, errProtocol
	}
	return b.buf.Write(p)
}

func writeQueryResult(w io.Writer, header queryHeader, result QueryResult) error {
	raw := result.Response.RawResponse
	if raw == nil {
		raw = map[string]any{"status": result.Response.Status, "errorMessage": result.Response.Message}
	}
	var encoded queryBody
	err := jsonv2.MarshalWrite(&encoded, raw, json.DefaultOptionsV1())
	body := encoded.buf.Bytes()
	if err != nil {
		result = QueryResult{}
		body = []byte(`{"status":500,"errorMessage":"Unable to encode DNS history result within the Function limit."}`)
	}
	header.Kind = queryReply
	return writeQuery(w, header, result.evidence(), body)
}

func readQueryResult(r io.Reader, size uint32) (QueryResult, error) {
	if size == 0 || size >= lifecycle.FunctionPayloadBytes {
		return QueryResult{}, errProtocol
	}
	var e queryEvidence
	if err := binary.Read(r, binary.LittleEndian, &e); err != nil {
		return QueryResult{}, err
	}
	if e.Window > 1 || e.Empty > e.Window || e.Window == 0 && e != (queryEvidence{}) ||
		e.Generation == 0 && (e.Revision != 0 || e.Epoch != 0 || e.From != 0 || e.Through != 0) ||
		e.Generation != 0 && (e.From <= 0 || e.Through <= e.From) {
		return QueryResult{}, errProtocol
	}
	body := make([]byte, size)
	if _, err := io.ReadFull(r, body); err != nil {
		return QueryResult{}, err
	}
	raw, err := decodeQueryResponse(body)
	if err != nil {
		return QueryResult{}, err
	}
	coverage, ok := raw["dns_coverage"].(Coverage)
	if e.Window == 1 && (!ok || e.After < 0 || e.Before <= 0) {
		return QueryResult{}, errProtocol
	}
	if coverage.State == StateVerified && (e.Window == 0 || raw["partial"] == true) {
		return QueryResult{}, errProtocol
	}
	if e.Empty == 1 {
		rows, _ := raw["data"].(json.RawMessage)
		if raw["status"] != 200 || raw["partial"] == true || !bytes.Equal(rows, []byte("[]")) {
			return QueryResult{}, errProtocol
		}
	}
	return QueryResult{
		Response: funcapi.RawResponse(raw),
		Window:   e.Window == 1,
		Empty:    e.Empty == 1,
		After:    e.After,
		Before:   e.Before,
		Proof: Proof{
			generation: e.Generation,
			revision:   e.Revision,
			epoch:      e.Epoch,
			after:      e.From,
			before:     e.Through,
		},
	}, nil
}

// Validate JSON (including nesting and duplicate names) without rebuilding
// large row, facet and histogram arrays. Keep slices of the owned frame so
// paging cursors and watermarks survive another marshal without float rounding.
func decodeQueryResponse(body []byte) (map[string]any, error) {
	dec := jsontext.NewDecoder(bytes.NewBuffer(body))
	if start, err := dec.ReadToken(); err != nil || start.Kind() != '{' {
		return nil, errProtocol
	}
	raw := make(map[string]any)
	for dec.PeekKind() != '}' {
		key, err := dec.ReadToken()
		if err != nil || key.Kind() != '"' {
			return nil, errProtocol
		}
		name := key.String()
		value, err := dec.ReadValue()
		if err != nil {
			return nil, errProtocol
		}
		end := dec.InputOffset()
		data := body[end-int64(len(value)) : end]
		switch name {
		case "status":
			var status int
			if json.Unmarshal(data, &status) != nil || status < 100 || status > 599 {
				return nil, errProtocol
			}
			raw[name] = status
		case "dns_coverage":
			var coverage Coverage
			if json.Unmarshal(data, &coverage) != nil || coverage.State == "" || coverage.Reason == "" {
				return nil, errProtocol
			}
			raw[name] = coverage
		case "partial":
			var partial bool
			if json.Unmarshal(data, &partial) != nil || value.Kind() == 'n' {
				return nil, errProtocol
			}
			raw[name] = partial
		case "errorMessage":
			var message string
			if json.Unmarshal(data, &message) != nil {
				return nil, errProtocol
			}
			raw[name] = message
		case "message":
			if kind := value.Kind(); kind != '"' && kind != '{' && kind != 'n' {
				return nil, errProtocol
			}
			var field any
			d := json.NewDecoder(bytes.NewReader(data))
			d.UseNumber()
			if d.Decode(&field) != nil {
				return nil, errProtocol
			}
			raw[name] = field
		default:
			raw[name] = json.RawMessage(data)
		}
	}
	if _, err := dec.ReadToken(); err != nil || raw["status"] == nil {
		return nil, errProtocol
	}
	if _, err := dec.ReadToken(); err != io.EOF {
		return nil, errProtocol
	}
	return raw, nil
}

func readQueryRequest(r io.Reader, size uint32) (queryParams, []byte, error) {
	var p queryParams
	if size > functions.MaximumInputBodyBytes {
		return p, nil, errProtocol
	}
	if err := binary.Read(r, binary.LittleEndian, &p); err != nil {
		return p, nil, err
	}
	if p.Timeout <= 0 || p.Info > 1 {
		return p, nil, errProtocol
	}
	body := make([]byte, size)
	_, err := io.ReadFull(r, body)
	return p, body, err
}

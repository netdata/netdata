// SPDX-License-Identifier: GPL-3.0-or-later
// The --cases mode: cases bring their datasets and storage faults to the unmodified pinned engine.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/storage"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
	"github.com/prometheus/prometheus/util/annotations"
)

// A storage fault for one selector ("name") or one of its series ("name/z-label value").
type caseFault struct {
	NextTimes   []int64 `json:"next_times,omitempty"`
	SeekTargets []int64 `json:"seek_targets,omitempty"`
	NextEOF     bool    `json:"next_eof,omitempty"`
	SeekEOF     bool    `json:"seek_eof,omitempty"`
	Message     string  `json:"message,omitempty"`
	SetError    string  `json:"set_error,omitempty"`
	// A storage warning on the selector's series set, as a provider would attach one.
	Warning string `json:"warning,omitempty"`
}

type faultSource struct {
	data   dataset
	faults map[string]caseFault
}

func (s faultSource) Querier(mint, maxt int64) (storage.Querier, error) {
	q, err := (source{Dataset: s.data}).Querier(mint, maxt)
	if err != nil {
		return nil, err
	}
	return &faultQuerier{q, s.faults}, nil
}

type faultQuerier struct {
	storage.Querier
	faults map[string]caseFault
}

func (q *faultQuerier) Select(ctx context.Context, sorted bool, hints *storage.SelectHints,
	ms ...*labels.Matcher) storage.SeriesSet {
	name := ""
	for _, m := range ms {
		if m.Name == labels.MetricName {
			name = m.Value
		}
	}
	return &faultSet{SeriesSet: q.Querier.Select(ctx, sorted, hints, ms...), faults: q.faults, name: name}
}

type faultSet struct {
	storage.SeriesSet
	faults map[string]caseFault
	name   string
}

func (s *faultSet) At() storage.Series {
	base := s.SeriesSet.At()
	fault, ok := s.faults[s.name+"/"+base.Labels().Get("z")]
	if !ok {
		fault = s.faults[s.name]
	}
	return &faultSeries{base, fault}
}
func (s *faultSet) Err() error {
	err := s.SeriesSet.Err()
	if msg := s.faults[s.name].SetError; msg != "" {
		err = errors.New(msg)
	}
	return err
}
func (s *faultSet) Warnings() annotations.Annotations {
	warnings := s.SeriesSet.Warnings()
	if msg := s.faults[s.name].Warning; msg != "" {
		var out annotations.Annotations
		out.Merge(warnings)
		out.Add(errors.New(msg))
		return out
	}
	return warnings
}

type faultSeries struct {
	storage.Series
	fault caseFault
}

func (s *faultSeries) Iterator(chunkenc.Iterator) chunkenc.Iterator {
	return &faultIterator{Iterator: s.Series.Iterator(nil), fault: s.fault}
}

// A faulted iterator ends at its fault and reports the fault's message from then on.
type faultIterator struct {
	chunkenc.Iterator
	fault  caseFault
	failed string
}

func member(xs []int64, t int64) bool {
	for _, x := range xs {
		if x == t {
			return true
		}
	}
	return false
}
func (p *faultIterator) Next() chunkenc.ValueType {
	if p.failed != "" {
		return chunkenc.ValNone
	}
	v := p.Iterator.Next()
	if (v == chunkenc.ValNone && p.fault.NextEOF) ||
		(v != chunkenc.ValNone && member(p.fault.NextTimes, p.Iterator.AtT())) {
		p.failed = p.fault.Message
		v = chunkenc.ValNone
	}
	return v
}
func (p *faultIterator) Seek(t int64) chunkenc.ValueType {
	if p.failed != "" {
		return chunkenc.ValNone
	}
	v := p.Iterator.Seek(t)
	if (v == chunkenc.ValNone && p.fault.SeekEOF) || member(p.fault.SeekTargets, t) {
		p.failed = p.fault.Message
		v = chunkenc.ValNone
	}
	return v
}
func (p *faultIterator) Err() error {
	err := p.Iterator.Err()
	if p.failed != "" {
		err = errors.New(p.failed)
	}
	return err
}

func caseAST(e parser.Expr) []map[string]any {
	out := []map[string]any{}
	parser.Inspect(e, func(n parser.Node, path []parser.Node) error {
		if n == nil {
			return nil
		}
		parents := []string{}
		for _, p := range path {
			parents = append(parents, fmt.Sprintf("%T", p))
		}
		item := map[string]any{"type": fmt.Sprintf("%T", n), "parents": parents, "text": n.String()}
		switch x := n.(type) {
		case *parser.VectorSelector:
			item["timestamp_ms"] = x.Timestamp
			item["start_or_end"] = x.StartOrEnd.String()
			item["original_offset_ns"] = int64(x.OriginalOffset)
		case *parser.AggregateExpr:
			item["grouping"] = x.Grouping
			item["without"] = x.Without
		case *parser.SubqueryExpr:
			item["timestamp_ms"] = x.Timestamp
			item["range_ns"] = int64(x.Range)
			item["step_ns"] = int64(x.Step)
		}
		out = append(out, item)
		return nil
	})
	return out
}

// A query that fails to parse or to construct has no prepared or evaluated scope; its error is its answer.
func constructionRecord(r request, raw []map[string]any, err error) map[string]any {
	value := result{ID: r.ID, Kind: "error", Rows: []series{}, Warnings: [][]byte{}, Infos: [][]byte{},
		Error: encodeError("construction", err)}
	return map[string]any{"request": r, "result": value, "raw_ast": raw,
		"prepared_ast": []map[string]any{}, "executed_ast": []map[string]any{}, "header": map[string]any{}}
}

// casesSchemaVersion versions the --cases input and output rows; the other modes keep wire.SchemaVersion.
const casesSchemaVersion = 2

// The --cases input is JSON Lines. A dataset row declares the current dataset and its storage faults; the request
// rows after it name that dataset. Only the current dataset is held, so memory does not grow with the cases.
type caseDatasetRow struct {
	Op        string               `json:"op"`
	DatasetID string               `json:"dataset_id"`
	Dataset   dataset              `json:"dataset"`
	Faults    map[string]caseFault `json:"faults"`
}
type caseRequestRow struct {
	Op        string  `json:"op"`
	DatasetID string  `json:"dataset_id"`
	Request   request `json:"request"`
}

// decodeStrict decodes one JSON value that must be all of raw and must use only fields of v.
func decodeStrict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return fmt.Errorf("trailing JSON data")
	}
	return nil
}

// sameKeys reports whether the object has exactly these keys: a missing one must not decode as its zero value.
func sameKeys(fields map[string]json.RawMessage, keys ...string) bool {
	if len(fields) != len(keys) {
		return false
	}
	for _, key := range keys {
		if _, ok := fields[key]; !ok {
			return false
		}
	}
	return true
}

func answerCase(r request, d dataset, faults map[string]caseFault) (map[string]any, error) {
	text, err := r.Text()
	if err != nil {
		return nil, err
	}
	eng, err := newEngine(r.Profile, r.SubqueryStep, r.DelayedNameRemoval)
	if err != nil {
		return nil, err
	}
	defer eng.Close()
	source := faultSource{d, faults}
	lookback := r.Lookback
	if lookback == 0 {
		lookback = 300000
	}
	opts := promql.NewPrometheusQueryOpts(false, time.Duration(lookback)*time.Millisecond)
	po, err := parserOptions(r.Profile)
	if err != nil {
		return nil, err
	}
	ast, err := parser.NewParser(po).ParseExpr(text)
	if err != nil {
		return constructionRecord(r, []map[string]any{}, err), nil
	}
	rawAST := caseAST(ast)
	var q promql.Query
	if r.Mode == "range" {
		q, err = eng.NewRangeQuery(context.Background(), source, opts, text, time.UnixMilli(r.Start),
			time.UnixMilli(r.End), time.Duration(r.Step)*time.Millisecond)
	} else {
		q, err = eng.NewInstantQuery(context.Background(), source, opts, text, time.UnixMilli(r.Time))
	}
	if err != nil {
		return constructionRecord(r, rawAST, err), nil
	}
	defer q.Close()
	stmt := q.Statement().(*parser.EvalStmt)
	mint, maxt := promql.FindMinMaxTime(stmt)
	item := map[string]any{"request": r, "raw_ast": rawAST, "prepared_ast": caseAST(stmt.Expr),
		"header": map[string]any{"start_ms": stmt.Start.UnixMilli(), "end_ms": stmt.End.UnixMilli(),
			"interval_ns": int64(stmt.Interval), "lookback_ns": int64(stmt.LookbackDelta), "mint": mint, "maxt": maxt}}
	item["result"] = encodeResult(r.ID, text, q.Exec(context.Background()))
	item["executed_ast"] = caseAST(stmt.Expr)
	return item, nil
}

// runCases answers the cases of a --cases input file. The output is JSON Lines too, each line flushed as it is
// written: a header row with the provenance, one answer row per request in input order, and an end row with the
// count. A reader that finds no end row knows the answers are incomplete.
func runCases(path string, w io.Writer) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	out := bufio.NewWriter(w)
	encoder := json.NewEncoder(out)
	emit := func(row any) error {
		if err := encoder.Encode(row); err != nil {
			return err
		}
		return out.Flush()
	}
	header := provenance(casesSchemaVersion)
	header["op"] = "header"
	if err := emit(header); err != nil {
		return err
	}
	in := bufio.NewReader(f)
	var current *caseDatasetRow
	declared := map[string]bool{}
	count := 0
	for number := 1; ; number++ {
		line, err := in.ReadBytes('\n')
		if err == io.EOF {
			if len(line) != 0 {
				return fmt.Errorf("line %d: the input ends without a newline", number)
			}
			break
		}
		if err != nil {
			return err
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(line, &fields); err != nil {
			return fmt.Errorf("line %d: %w", number, err)
		}
		var op string
		if err := json.Unmarshal(fields["op"], &op); err != nil {
			return fmt.Errorf("line %d: no op", number)
		}
		switch op {
		case "dataset":
			row := &caseDatasetRow{}
			if !sameKeys(fields, "op", "dataset_id", "dataset", "faults") {
				return fmt.Errorf("line %d: a dataset row has the fields op, dataset_id, dataset and faults", number)
			}
			if err := decodeStrict(line, row); err != nil {
				return fmt.Errorf("line %d: %w", number, err)
			}
			if row.DatasetID == "" || declared[row.DatasetID] {
				return fmt.Errorf("line %d: empty or repeated dataset id %q", number, row.DatasetID)
			}
			if err := row.Dataset.Validate(); err != nil {
				return fmt.Errorf("line %d: %w", number, err)
			}
			declared[row.DatasetID] = true
			current = row
		case "request":
			var row caseRequestRow
			if !sameKeys(fields, "op", "dataset_id", "request") {
				return fmt.Errorf("line %d: a request row has the fields op, dataset_id and request", number)
			}
			if err := decodeStrict(line, &row); err != nil {
				return fmt.Errorf("line %d: %w", number, err)
			}
			if current == nil || row.DatasetID != current.DatasetID {
				return fmt.Errorf("line %d: request %q names dataset %q, which is not the current dataset",
					number, row.Request.ID, row.DatasetID)
			}
			item, err := answerCase(row.Request, current.Dataset, current.Faults)
			if err != nil {
				return fmt.Errorf("line %d: %w", number, err)
			}
			if err := emit(item); err != nil {
				return err
			}
			count++
		default:
			return fmt.Errorf("line %d: unknown op %q", number, op)
		}
	}
	return emit(map[string]any{"op": "end", "cases": count})
}

// SPDX-License-Identifier: GPL-3.0-or-later
// The --cases mode: each case brings its own dataset and storage faults to the unmodified pinned engine.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
type queryCase struct {
	Request request              `json:"request"`
	Dataset dataset              `json:"dataset"`
	Faults  map[string]caseFault `json:"faults"`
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

func runCases(path string, w io.Writer) error {
	var cases []queryCase
	if err := readJSON(path, &cases); err != nil {
		return err
	}
	out := []map[string]any{}
	for _, c := range cases {
		if err := c.Dataset.Validate(); err != nil {
			return err
		}
		text, err := c.Request.Text()
		if err != nil {
			return err
		}
		eng, err := newEngine(c.Request.Profile, c.Request.SubqueryStep, c.Request.DelayedNameRemoval)
		if err != nil {
			return err
		}
		source := faultSource{c.Dataset, c.Faults}
		lookback := c.Request.Lookback
		if lookback == 0 {
			lookback = 300000
		}
		opts := promql.NewPrometheusQueryOpts(false, time.Duration(lookback)*time.Millisecond)
		po, err := parserOptions(c.Request.Profile)
		if err != nil {
			return err
		}
		ast, err := parser.NewParser(po).ParseExpr(text)
		if err != nil {
			out = append(out, constructionRecord(c.Request, []map[string]any{}, err))
			eng.Close()
			continue
		}
		rawAST := caseAST(ast)
		var q promql.Query
		if c.Request.Mode == "range" {
			q, err = eng.NewRangeQuery(context.Background(), source, opts, text, time.UnixMilli(c.Request.Start),
				time.UnixMilli(c.Request.End), time.Duration(c.Request.Step)*time.Millisecond)
		} else {
			q, err = eng.NewInstantQuery(context.Background(), source, opts, text, time.UnixMilli(c.Request.Time))
		}
		if err != nil {
			out = append(out, constructionRecord(c.Request, rawAST, err))
			eng.Close()
			continue
		}
		stmt := q.Statement().(*parser.EvalStmt)
		mint, maxt := promql.FindMinMaxTime(stmt)
		item := map[string]any{"request": c.Request, "raw_ast": rawAST, "prepared_ast": caseAST(stmt.Expr),
			"header": map[string]any{"start_ms": stmt.Start.UnixMilli(), "end_ms": stmt.End.UnixMilli(),
				"interval_ns": int64(stmt.Interval), "lookback_ns": int64(stmt.LookbackDelta), "mint": mint, "maxt": maxt}}
		item["result"] = encodeResult(c.Request.ID, text, q.Exec(context.Background()))
		item["executed_ast"] = caseAST(stmt.Expr)
		q.Close()
		eng.Close()
		out = append(out, item)
	}
	return json.NewEncoder(w).Encode(envelope("cases", out))
}

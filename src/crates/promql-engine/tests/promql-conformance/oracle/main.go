// SPDX-License-Identifier: GPL-3.0-or-later
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"runtime"
	"sort"
	"time"
	"unicode"

	"github.com/prometheus/prometheus/promql"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/prometheus/prometheus/util/almost"
	"netdata-promql-conformance-oracle/codec"
)

func parserOptions(profile string) (parser.Options, error) {
	switch profile {
	case "server-default":
		return parser.Options{ExperimentalDurationExpr: true}, nil
	case "upstream-tests":
		return parser.Options{ExperimentalDurationExpr: true, EnableExperimentalFunctions: true, EnableExtendedRangeSelectors: true, EnableBinopFillModifiers: true}, nil
	default:
		return parser.Options{}, fmt.Errorf("unknown profile %q", profile)
	}
}

func newEngine(profile string, subqueryStep int64, delayedNameRemoval *bool) (*promql.Engine, error) {
	options, err := parserOptions(profile)
	if err != nil {
		return nil, err
	}
	if subqueryStep == 0 {
		subqueryStep = 60000
	}
	if subqueryStep < 1 || subqueryStep > math.MaxInt64/int64(time.Millisecond) {
		return nil, fmt.Errorf("subquery step must be positive")
	}
	delayed := profile == "upstream-tests"
	if delayedNameRemoval != nil {
		delayed = *delayedNameRemoval
	}
	return promql.NewEngine(promql.EngineOpts{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		MaxSamples: 10000000, Timeout: time.Minute, LookbackDelta: 5 * time.Minute,
		EnableAtModifier: true, EnableNegativeOffset: true, EnableDelayedNameRemoval: delayed,
		UseStartTimestamps: profile == "upstream-tests", NoStepSubqueryIntervalFn: func(int64) int64 { return subqueryStep },
		Parser: parser.NewParser(options)}), nil
}

func encodeError(phase string, err error) *failure           { return codec.Error(phase, err) }
func encodeResult(id, query string, v *promql.Result) result { return codec.Result(id, query, v) }

func evaluate(d dataset, r request) result {
	out := result{ID: r.ID, Kind: "error", Rows: []series{}, Warnings: [][]byte{}, Infos: [][]byte{}}
	query, err := r.Text()
	if err != nil {
		out.Error = encodeError("request", err)
		return out
	}
	engine, err := newEngine(r.Profile, r.SubqueryStep, r.DelayedNameRemoval)
	if err != nil {
		out.Error = encodeError("request", err)
		return out
	}
	lookback := r.Lookback
	if lookback == 0 {
		lookback = 300000
	}
	if lookback < 1 || lookback > math.MaxInt64/int64(time.Millisecond) {
		out.Error = encodeError("request", fmt.Errorf("lookback must be positive"))
		return out
	}
	opts := promql.NewPrometheusQueryOpts(false, time.Duration(lookback)*time.Millisecond)
	var q promql.Query
	switch r.Mode {
	case "instant":
		q, err = engine.NewInstantQuery(context.Background(), source{d}, opts, query, time.UnixMilli(r.Time))
	case "range":
		if r.Step < 1 || r.Step > math.MaxInt64/int64(time.Millisecond) || r.End < r.Start {
			out.Error = encodeError("request", fmt.Errorf("range needs positive step and ordered endpoints"))
			return out
		}
		q, err = engine.NewRangeQuery(context.Background(), source{d}, opts, query, time.UnixMilli(r.Start), time.UnixMilli(r.End), time.Duration(r.Step)*time.Millisecond)
	default:
		out.Error = encodeError("request", fmt.Errorf("unknown mode %q", r.Mode))
		return out
	}
	if err != nil {
		out.Error = encodeError("construction", err)
		return out
	}
	defer q.Close()
	return encodeResult(r.ID, query, q.Exec(context.Background()))
}

type analysis struct {
	ID           string           `json:"id"`
	Type         parser.ValueType `json:"type,omitempty"`
	Functions    []string         `json:"functions"`
	Aggregations []string         `json:"aggregations"`
	Operators    []string         `json:"operators"`
	ExactNumeric bool             `json:"exact_numeric"`
	Error        *failure         `json:"error,omitempty"`
}

func analyze(r request) analysis {
	out := analysis{ID: r.ID, Functions: []string{}, Aggregations: []string{}, Operators: []string{}}
	query, err := r.Text()
	if err != nil {
		out.Error = encodeError("request", err)
		return out
	}
	opts, err := parserOptions(r.Profile)
	if err != nil {
		out.Error = encodeError("request", err)
		return out
	}
	expr, err := parser.NewParser(opts).ParseExpr(query)
	if err != nil {
		out.Error = encodeError("construction", err)
		return out
	}
	out.Type = expr.Type()
	out.ExactNumeric = exactNumeric(expr)
	fs, as, ops := map[string]bool{}, map[string]bool{}, map[string]bool{}
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		switch n := node.(type) {
		case *parser.Call:
			fs[n.Func.Name] = true
		case *parser.AggregateExpr:
			as[n.Op.String()] = true
		case *parser.BinaryExpr:
			ops[n.Op.String()] = true
		}
		return nil
	})
	for f := range fs {
		out.Functions = append(out.Functions, f)
	}
	for a := range as {
		out.Aggregations = append(out.Aggregations, a)
	}
	for op := range ops {
		out.Operators = append(out.Operators, op)
	}
	sort.Strings(out.Functions)
	sort.Strings(out.Aggregations)
	sort.Strings(out.Operators)
	return out
}

func readJSON(path string, v any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	d := json.NewDecoder(f)
	d.DisallowUnknownFields()
	if err = d.Decode(v); err != nil {
		return err
	}
	var extra any
	if err = d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("trailing JSON data")
	}
	return nil
}

// provenance names the reference and the Go build that answer, with the version of the output's format.
func provenance(version int) map[string]any {
	return map[string]any{"schema_version": version, "reference": referenceModule, "commit": referenceCommit,
		"go_version": runtime.Version(), "go_os": runtime.GOOS, "go_arch": runtime.GOARCH,
		"unicode_version": unicode.Version}
}

func envelope(field string, value any) map[string]any {
	out := provenance(schemaVersion)
	out[field] = value
	return out
}

func catalog() map[string]any {
	functions := []map[string]any{}
	for name, f := range parser.Functions {
		functions = append(functions, map[string]any{"name": name, "arguments": f.ArgTypes,
			"return": f.ReturnType, "variadic": f.Variadic, "experimental": f.Experimental})
	}
	sort.Slice(functions, func(i, j int) bool { return functions[i]["name"].(string) < functions[j]["name"].(string) })
	aggregations, operators := []map[string]any{}, []string{}
	for item, name := range parser.ItemTypeStr {
		if item.IsAggregator() {
			aggregations = append(aggregations, map[string]any{"name": name, "experimental": item.IsExperimentalAggregator()})
		}
		if item.IsOperator() {
			operators = append(operators, name)
		}
	}
	sort.Slice(aggregations, func(i, j int) bool { return aggregations[i]["name"].(string) < aggregations[j]["name"].(string) })
	sort.Strings(operators)
	profiles := map[string]any{}
	for _, name := range []string{"server-default", "upstream-tests"} {
		options, _ := parserOptions(name)
		profiles[name] = map[string]any{"parser": options, "at_modifier": true, "negative_offset": true,
			"delayed_name_removal": name == "upstream-tests", "start_timestamps": name == "upstream-tests"}
	}
	out := envelope("functions", functions)
	out["aggregations"], out["operators"], out["profiles"] = aggregations, operators, profiles
	return out
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "--catalog" {
		return json.NewEncoder(os.Stdout).Encode(catalog())
	}
	if len(args) == 2 && args[0] == "--numbers" {
		var pairs [][2]binary64
		if err := readJSON(args[1], &pairs); err != nil {
			return err
		}
		out := make([]bool, len(pairs))
		for i, pair := range pairs {
			out[i] = almost.Equal(pair[0].Value(), pair[1].Value(), 1e-6)
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	if len(args) == 2 && args[0] == "--compact-histograms" {
		var inputs []floatHistogram
		if err := readJSON(args[1], &inputs); err != nil {
			return err
		}
		out := make([]*floatHistogram, len(inputs))
		for i, h := range inputs {
			out[i] = encodeFloatHistogram(h.Decode().Compact(0))
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	if len(args) == 2 && args[0] == "--analyze" {
		var requests []request
		if err := readJSON(args[1], &requests); err != nil {
			return err
		}
		if err := validateRequestIDs(requests); err != nil {
			return err
		}
		out := []analysis{}
		for _, r := range requests {
			out = append(out, analyze(r))
		}
		return json.NewEncoder(os.Stdout).Encode(envelope("analyses", out))
	}
	if len(args) == 2 && args[0] == "--cases" {
		return runCases(args[1], os.Stdout)
	}
	if len(args) != 2 {
		return fmt.Errorf("usage: oracle dataset.json requests.json | --analyze requests.json | --cases cases.jsonl")
	}
	var data dataset
	var requests []request
	if err := readJSON(args[0], &data); err != nil {
		return err
	}
	if err := data.Validate(); err != nil {
		return err
	}
	if err := readJSON(args[1], &requests); err != nil {
		return err
	}
	if err := validateRequestIDs(requests); err != nil {
		return err
	}
	out := []result{}
	for _, r := range requests {
		out = append(out, evaluate(data, r))
	}
	return json.NewEncoder(os.Stdout).Encode(envelope("results", out))
}

func validateRequestIDs(requests []request) error {
	seen := map[string]bool{}
	for _, r := range requests {
		if r.ID == "" || seen[r.ID] {
			return fmt.Errorf("empty or duplicate request id")
		}
		seen[r.ID] = true
	}
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

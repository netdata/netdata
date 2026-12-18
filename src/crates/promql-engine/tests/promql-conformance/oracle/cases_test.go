// SPDX-License-Identifier: GPL-3.0-or-later
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
)

type caseRecord struct {
	Request     request          `json:"request"`
	Result      result           `json:"result"`
	Header      map[string]any   `json:"header"`
	RawAST      []map[string]any `json:"raw_ast"`
	PreparedAST []map[string]any `json:"prepared_ast"`
	ExecutedAST []map[string]any `json:"executed_ast"`
}

func askCases(t *testing.T, cases []queryCase) []caseRecord {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cases.json")
	raw, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = runCases(path, &out); err != nil {
		t.Fatal(err)
	}
	var document struct {
		Cases []json.RawMessage `json:"cases"`
	}
	if err = json.Unmarshal(out.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	records := []caseRecord{}
	for _, item := range document.Cases {
		// Every record carries exactly these fields; anything else would reach the stored answers unchecked.
		decoder := json.NewDecoder(bytes.NewReader(item))
		decoder.DisallowUnknownFields()
		var record caseRecord
		if err = decoder.Decode(&record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	return records
}

func TestCasesRecordConstructionErrorsAsAnswers(t *testing.T) {
	d := fixture("m", floatPoint(0, 1))
	bad, unknown := instant("sum(", 0), instant("m", 0)
	bad.ID, unknown.ID = "parse", "profile"
	records := askCases(t, []queryCase{{bad, d, nil}, {instant("m", 0), d, nil}})
	if len(records) != 2 {
		t.Fatalf("got %d records", len(records))
	}
	parse := records[0]
	if parse.Result.ID != "parse" || parse.Result.Kind != "error" || parse.Result.Error.Phase != "construction" ||
		len(parse.RawAST) != 0 || len(parse.PreparedAST) != 0 || len(parse.Header) != 0 {
		t.Fatalf("parse failure: %+v", parse)
	}
	ok := records[1]
	if ok.Result.Kind != "vector" || len(ok.RawAST) != 1 || len(ok.PreparedAST) != 1 || ok.Header["mint"] == nil {
		t.Fatalf("plain case: %+v", ok)
	}
	unknown.Profile = "no-such-profile"
	path := filepath.Join(t.TempDir(), "cases.json")
	raw, _ := json.Marshal([]queryCase{{unknown, d, nil}})
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runCases(path, &bytes.Buffer{}); err == nil {
		t.Fatal("an unknown profile is a broken input, not an answer")
	}
}

func TestCasesApplyStorageFaults(t *testing.T) {
	d := fixture("m", floatPoint(0, 1), floatPoint(60000, 2))
	q := instant("m", 60000)
	records := askCases(t, []queryCase{
		{q, d, map[string]caseFault{"m": {Warning: "provider warning"}}},
		{q, d, map[string]caseFault{"m": {SetError: "set failed"}}},
		{q, d, map[string]caseFault{"m/": {NextTimes: []int64{60000}, Message: "read failed"}}},
		{q, d, map[string]caseFault{"other": {SetError: "not this selector"}}},
	})
	warned := records[0].Result
	if warned.Kind != "vector" || len(warned.Warnings) != 1 ||
		!strings.Contains(string(warned.Warnings[0]), "provider warning") {
		t.Fatalf("warning fault: %+v", warned)
	}
	for i, want := range []string{"set failed", "read failed"} {
		r := records[i+1].Result
		if r.Kind != "error" || r.Error == nil || !strings.Contains(string(r.Error.Message), want) {
			t.Fatalf("fault %q: %+v", want, r)
		}
	}
	if plain := records[3].Result; plain.Kind != "vector" || len(plain.Rows) != 1 {
		t.Fatalf("a fault on another selector changed the answer: %+v", plain)
	}
}

func TestCasesRecordQueryConstructionErrors(t *testing.T) {
	// A range vector parses but cannot be a range query's root: the engine refuses it when building the query.
	q := instant("m[1m]", 0)
	q.Mode, q.Start, q.End, q.Step = "range", 0, 60000, 1000
	record := askCases(t, []queryCase{{q, fixture("m", floatPoint(0, 1)), nil}})[0]
	if record.Result.Kind != "error" || record.Result.Error.Phase != "construction" || len(record.RawAST) == 0 ||
		len(record.PreparedAST) != 0 || len(record.ExecutedAST) != 0 || len(record.Header) != 0 {
		t.Fatalf("construction failure: %+v", record)
	}
}

func TestCasesIteratorFaults(t *testing.T) {
	d := fixture("m", floatPoint(0, 1), floatPoint(60000, 2))
	for _, c := range []struct {
		name   string
		faults map[string]caseFault
		want   string
	}{
		{"next at a sample time", map[string]caseFault{"m": {NextTimes: []int64{60000}, Message: "at time"}}, "at time"},
		{"next past the last sample", map[string]caseFault{"m": {NextEOF: true, Message: "at end"}}, "at end"},
		{"series key before selector key", map[string]caseFault{
			"m":  {NextTimes: []int64{60000}, Message: "selector"},
			"m/": {NextTimes: []int64{60000}, Message: "series"}}, "series"},
	} {
		// The window reaches past the last sample, so reading it ends with a Next that finds no sample.
		r := askCases(t, []queryCase{{instant("m[2m]", 120000), d, c.faults}})[0].Result
		if r.Kind != "error" || r.Error == nil || string(r.Error.Message) != c.want {
			t.Fatalf("%s: %+v", c.name, r)
		}
	}
}

func TestFailedIteratorStaysFailed(t *testing.T) {
	d := fixture("m", floatPoint(0, 1), floatPoint(60000, 2), floatPoint(120000, 3))
	q, err := faultSource{d, map[string]caseFault{"m": {NextTimes: []int64{60000}, Message: "read failed"}}}.
		Querier(0, 120000)
	if err != nil {
		t.Fatal(err)
	}
	set := q.Select(context.Background(), false, nil, labels.MustNewMatcher(labels.MatchEqual, labels.MetricName, "m"))
	if !set.Next() {
		t.Fatal("no series")
	}
	it := set.At().Iterator(nil)
	if it.Next() != chunkenc.ValFloat || it.AtT() != 0 {
		t.Fatal("the sample before the fault must be read")
	}
	// Samples remain after the fault; none of them may be read again, by Next or by Seek.
	for i, v := range []chunkenc.ValueType{it.Next(), it.Next(), it.Seek(120000)} {
		if v != chunkenc.ValNone {
			t.Fatalf("call %d after the fault returned %v", i, v)
		}
	}
	if err := it.Err(); err == nil || err.Error() != "read failed" {
		t.Fatalf("error after the fault: %v", err)
	}
}

func TestSeekFaults(t *testing.T) {
	d := fixture("m", floatPoint(0, 1), floatPoint(60000, 2))
	for _, c := range []struct {
		name   string
		fault  caseFault
		target int64
		fails  bool
	}{
		// A Seek fault is keyed to the target of the call, not to the sample the call lands on.
		{"seek to a listed target", caseFault{SeekTargets: []int64{30000}, Message: "seek failed"}, 30000, true},
		{"seek to another target", caseFault{SeekTargets: []int64{30000}, Message: "seek failed"}, 60000, false},
		{"seek past the last sample", caseFault{SeekEOF: true, Message: "seek failed"}, 60001, true},
		{"seek to a sample with the end fault", caseFault{SeekEOF: true, Message: "seek failed"}, 60000, false},
	} {
		q, err := faultSource{d, map[string]caseFault{"m": c.fault}}.Querier(0, 120000)
		if err != nil {
			t.Fatal(err)
		}
		set := q.Select(context.Background(), false, nil,
			labels.MustNewMatcher(labels.MatchEqual, labels.MetricName, "m"))
		if !set.Next() {
			t.Fatalf("%s: no series", c.name)
		}
		it := set.At().Iterator(nil)
		v, err := it.Seek(c.target), it.Err()
		if c.fails && (v != chunkenc.ValNone || err == nil || err.Error() != "seek failed") {
			t.Fatalf("%s: got %v, %v", c.name, v, err)
		}
		if !c.fails && (v != chunkenc.ValFloat || err != nil || it.AtT() != 60000) {
			t.Fatalf("%s: got %v, %v", c.name, v, err)
		}
	}
}

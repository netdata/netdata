// SPDX-License-Identifier: GPL-3.0-or-later
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/tsdb/chunkenc"
)

type caseRecord struct {
	Request request    `json:"request"`
	Result  result     `json:"result"`
	Stats   *caseStats `json:"stats"`
}

// One case of a test: a request with its own dataset and faults.
type queryCase struct {
	Request request
	Dataset dataset
	Faults  map[string]caseFault
}

// casesInput is the --cases input of the cases, each under a dataset row of its own.
func casesInput(t *testing.T, cases []queryCase) []byte {
	t.Helper()
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	for i, c := range cases {
		id := fmt.Sprintf("dataset-%d", i)
		faults := c.Faults
		if faults == nil {
			faults = map[string]caseFault{}
		}
		for _, row := range []any{
			caseDatasetRow{Op: "dataset", DatasetID: id, Dataset: c.Dataset, Faults: faults},
			caseRequestRow{Op: "request", DatasetID: id, Request: c.Request},
		} {
			if err := encoder.Encode(row); err != nil {
				t.Fatal(err)
			}
		}
	}
	return out.Bytes()
}

// runInput runs --cases on the input text; it returns the output rows and the error.
func runInput(t *testing.T, input []byte) ([]json.RawMessage, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "cases.jsonl")
	if err := os.WriteFile(path, input, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := runCases(path, &out)
	rows := []json.RawMessage{}
	for _, line := range bytes.SplitAfter(out.Bytes(), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		if line[len(line)-1] != '\n' {
			t.Fatalf("an output row without its newline: %q", line)
		}
		rows = append(rows, json.RawMessage(line))
	}
	return rows, err
}

// answers checks the header and end rows of a complete output and returns its answer rows.
func answers(t *testing.T, rows []json.RawMessage) []caseRecord {
	t.Helper()
	if len(rows) < 2 {
		t.Fatalf("got %d output rows", len(rows))
	}
	var header map[string]any
	if err := json.Unmarshal(rows[0], &header); err != nil {
		t.Fatal(err)
	}
	want := provenance(casesSchemaVersion)
	want["op"] = "header"
	for key, value := range want {
		if fmt.Sprint(header[key]) != fmt.Sprint(value) {
			t.Fatalf("header %s: got %v, want %v", key, header[key], value)
		}
	}
	if len(header) != len(want) {
		t.Fatalf("header fields: %v", header)
	}
	records := []caseRecord{}
	for _, item := range rows[1 : len(rows)-1] {
		// Every record carries exactly these fields; anything else would reach the stored answers unchecked.
		decoder := json.NewDecoder(bytes.NewReader(item))
		decoder.DisallowUnknownFields()
		var record caseRecord
		if err := decoder.Decode(&record); err != nil {
			t.Fatal(err)
		}
		records = append(records, record)
	}
	var end map[string]any
	if err := json.Unmarshal(rows[len(rows)-1], &end); err != nil {
		t.Fatal(err)
	}
	if len(end) != 2 || end["op"] != "end" || end["cases"] != float64(len(records)) {
		t.Fatalf("end row %v after %d answers", end, len(records))
	}
	return records
}

func askCases(t *testing.T, cases []queryCase) []caseRecord {
	t.Helper()
	rows, err := runInput(t, casesInput(t, cases))
	if err != nil {
		t.Fatal(err)
	}
	return answers(t, rows)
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
		len(parse.Result.Error.ParseErrors) == 0 {
		t.Fatalf("parse failure: %+v", parse)
	}
	ok := records[1]
	if ok.Result.Kind != "vector" {
		t.Fatalf("plain case: %+v", ok)
	}
	// Only a query that ran has statistics.
	if parse.Stats != nil || ok.Stats == nil {
		t.Fatalf("statistics: parse %+v, plain %+v", parse.Stats, ok.Stats)
	}
	unknown.Profile = "no-such-profile"
	if _, err := runInput(t, casesInput(t, []queryCase{{unknown, d, nil}})); err == nil {
		t.Fatal("an unknown profile is a broken input, not an answer")
	}
}

func TestCasesReportPrometheusSampleStatistics(t *testing.T) {
	// Six samples, one a second. A range function adds its whole window at every step to the total; the read count
	// takes only the samples new since the previous step (util/stats/query_stats.go); the peak holds one window and
	// the three output points.
	d := fixture("m", floatPoint(1000, 1), floatPoint(2000, 2), floatPoint(3000, 3), floatPoint(4000, 4),
		floatPoint(5000, 5), floatPoint(6000, 6))
	rate := instant("sum_over_time(m[3s])", 0)
	rate.Mode, rate.Start, rate.End, rate.Step = "range", 4000, 6000, 1000
	failed := instant("m", 6000)
	records := askCases(t, []queryCase{
		{instant("m", 6000), d, nil},
		{rate, d, nil},
		{failed, d, map[string]caseFault{"m": {SetError: "set failed"}}},
	})
	for i, want := range []caseStats{{1, 1, 1}, {9, 5, 6}} {
		if got := records[i].Stats; got == nil || *got != want {
			t.Fatalf("case %d: statistics %+v, want %+v", i, got, want)
		}
	}
	// An execution error still ran: Prometheus reports what it counted until then.
	if records[2].Result.Kind != "error" || records[2].Stats == nil {
		t.Fatalf("an execution error has statistics: %+v", records[2])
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
	if record.Result.Kind != "error" || record.Result.Error.Phase != "construction" ||
		len(record.Result.Error.ParseErrors) != 0 {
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

// line is one input row as JSON text with its newline.
func line(t *testing.T, row any) string {
	t.Helper()
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}

func TestCasesShareOneDatasetRowAndKeepInputOrder(t *testing.T) {
	// Three datasets in turn, the third equal to the first under its own id: each request reads its own.
	one, two := fixture("m", floatPoint(0, 1)), fixture("m", floatPoint(0, 2))
	ask := func(id string) request {
		r := instant("m", 0)
		r.ID = id
		return r
	}
	none := map[string]caseFault{}
	input := line(t, caseDatasetRow{"dataset", "a", one, none}) + line(t, caseRequestRow{"request", "a", ask("a1")}) +
		line(t, caseRequestRow{"request", "a", ask("a2")}) + line(t, caseDatasetRow{"dataset", "b", two, none}) +
		line(t, caseRequestRow{"request", "b", ask("b1")}) + line(t, caseDatasetRow{"dataset", "c", one, none}) +
		line(t, caseRequestRow{"request", "c", ask("c1")})
	rows, err := runInput(t, []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	records := answers(t, rows)
	want := []struct {
		id    string
		value float64
	}{{"a1", 1}, {"a2", 1}, {"b1", 2}, {"c1", 1}}
	if len(records) != len(want) {
		t.Fatalf("got %d answers", len(records))
	}
	for i, w := range want {
		if records[i].Request.ID != w.id || records[i].Result.ID != w.id {
			t.Fatalf("answer %d is for %s", i, records[i].Result.ID)
		}
		assertFloat(t, records[i].Result, w.value)
	}
}

func TestCasesWithoutRequestsAnswerNothing(t *testing.T) {
	for name, input := range map[string]string{
		"empty file":               "",
		"dataset without requests": line(t, caseDatasetRow{"dataset", "a", fixture("m"), map[string]caseFault{}}),
	} {
		rows, err := runInput(t, []byte(input))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if records := answers(t, rows); len(records) != 0 {
			t.Fatalf("%s: %d answers", name, len(records))
		}
	}
}

func TestCasesRefuseMalformedInput(t *testing.T) {
	d, none, q := fixture("m", floatPoint(0, 1)), map[string]caseFault{}, instant("m", 0)
	a, b := line(t, caseDatasetRow{"dataset", "a", d, none}), line(t, caseDatasetRow{"dataset", "b", d, none})
	for name, c := range map[string]struct{ input, want string }{
		"request before any dataset": {line(t, caseRequestRow{"request", "a", q}), "not the current dataset"},
		"request for an earlier dataset": {a + b + line(t, caseRequestRow{"request", "a", q}),
			"not the current dataset"},
		"request for an unknown dataset": {a + line(t, caseRequestRow{"request", "x", q}), "not the current dataset"},
		"unknown op":                     {a + `{"op":"answer","dataset_id":"a"}` + "\n", "unknown op"},
		"no op":                          {`{"dataset_id":"a"}` + "\n", "no op"},
		"dataset id declared twice":      {a + a, "repeated dataset id"},
		"empty dataset id":               {line(t, caseDatasetRow{"dataset", "", d, none}), "repeated dataset id"},
		"dataset row without faults":     {`{"op":"dataset","dataset_id":"a","dataset":{"schema_version":1,"series":[]}}` + "\n", "fields"},
		"request row with a dataset": {a + `{"op":"request","dataset_id":"a","dataset":{},"request":{"id":"x"}}` + "\n",
			"fields"},
		"unknown request field": {a + `{"op":"request","dataset_id":"a","request":{"id":"x","shape":1}}` + "\n",
			"unknown field"},
		"invalid dataset":    {line(t, caseDatasetRow{"dataset", "a", dataset{Schema: 7}, none}), "schema"},
		"no final newline":   {a + strings.TrimSuffix(line(t, caseRequestRow{"request", "a", q}), "\n"), "newline"},
		"two rows on a line": {strings.TrimSuffix(a, "\n") + a, "after top-level value"},
	} {
		rows, err := runInput(t, []byte(c.input))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s: got %v, want an error with %q", name, err, c.want)
		}
		// The rows written before the error are complete lines, but no end row follows them.
		if last := rows[len(rows)-1]; bytes.Contains(last, []byte(`"op":"end"`)) {
			t.Fatalf("%s: an end row after an error", name)
		}
	}
}

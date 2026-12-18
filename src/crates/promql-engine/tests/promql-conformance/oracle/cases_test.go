// SPDX-License-Identifier: GPL-3.0-or-later
package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

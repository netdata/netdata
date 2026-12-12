//go:build cgo

package as400

import "testing"

func TestParseActiveJobTargetsAcceptsWildcardJobNumber(t *testing.T) {
	targets, err := parseActiveJobTargets([]string{"*/APPMGR/MYAPP"})
	if err != nil {
		t.Fatalf("parseActiveJobTargets returned an error: %v", err)
	}
	if len(targets) != 1 {
		t.Fatalf("got %d targets, want 1", len(targets))
	}

	got := targets[0]
	if got.Number != "*" || got.User != "APPMGR" || got.Name != "MYAPP" {
		t.Errorf("got %q/%q/%q, want */APPMGR/MYAPP", got.Number, got.User, got.Name)
	}
}

func TestParseActiveJobTargetsAcceptsMixedEntries(t *testing.T) {
	targets, err := parseActiveJobTargets([]string{
		"*/APPMGR/MYAPP",
		"000123/APPMGR/BATCHJOB",
	})
	if err != nil {
		t.Fatalf("parse mixed active jobs: %v", err)
	}

	want := []activeJobTarget{
		{Number: "*", User: "APPMGR", Name: "MYAPP"},
		{Number: "000123", User: "APPMGR", Name: "BATCHJOB"},
	}
	if len(targets) != len(want) {
		t.Fatalf("got %d targets, want %d", len(targets), len(want))
	}
	for i, target := range targets {
		if target != want[i] {
			t.Errorf("target %d = %+v, want %+v", i, target, want[i])
		}
	}
}

func TestParseActiveJobTargetsRejectsInvalidEntries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		entry string
	}{
		{"empty user", "*//MYAPP"},
		{"empty job name", "*/APPMGR/"},
		{"whitespace-only user", "*/   /MYAPP"},
		{"wildcard user", "*/*/MYAPP"},
		{"wildcard job name", "*/APPMGR/*"},
		{"partial wildcard job name", "*/APPMGR/MY*"},
		{"wildcard inside job number", "12345*/APPMGR/MYAPP"},
		{"short job number", "12345/APPMGR/MYAPP"},
		{"long job number", "1234567/APPMGR/MYAPP"},
		{"letter in job number", "12345A/APPMGR/MYAPP"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseActiveJobTargets([]string{tc.entry}); err == nil {
				t.Errorf("parseActiveJobTargets accepted invalid entry %q", tc.entry)
			}
		})
	}
}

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

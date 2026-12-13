// SPDX-License-Identifier: GPL-3.0-or-later

package snmp_traps

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/snmp_traps/internal/output/journal"
)

func TestJournalRoot(t *testing.T) {
	cacheDir := withTestCacheDir(t)
	root := journal.Root("local")
	want := filepath.Join(cacheDir, "log", "traps", "local")
	if root != want {
		t.Fatalf("expected %q, got %q", want, root)
	}
}

func TestJournalRootPrefersNetdataLogDirEnv(t *testing.T) {
	logDir := filepath.Join(t.TempDir(), "env-log")
	withNetdataLogDir(t, logDir)

	root := journal.Root("local")
	want := filepath.Join(logDir, "traps", "local")
	if root != want {
		t.Fatalf("expected %q, got %q", want, root)
	}
}

func TestValidateNetdataLogRootRequiresExistingDirectory(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	withNetdataLogDir(t, root)

	err := journal.ValidateLogRoot()
	if err == nil {
		t.Fatal("expected missing Netdata log root error")
	}
	if !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing root error, got %v", err)
	}
	if _, statErr := os.Stat(root); !os.IsNotExist(statErr) {
		t.Fatalf("Netdata log root was created unexpectedly: %v", statErr)
	}
}

func TestValidateNetdataLogRootRejectsFile(t *testing.T) {
	root := filepath.Join(t.TempDir(), "log")
	if err := os.WriteFile(root, []byte("not a directory"), 0640); err != nil {
		t.Fatalf("create test file: %v", err)
	}
	withNetdataLogDir(t, root)

	err := journal.ValidateLogRoot()
	if err == nil {
		t.Fatal("expected non-directory Netdata log root error")
	}
	if !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("expected non-directory root error, got %v", err)
	}
}

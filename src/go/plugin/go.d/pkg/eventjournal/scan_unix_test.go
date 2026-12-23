// SPDX-License-Identifier: GPL-3.0-or-later

//go:build unix

package eventjournal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file that shrinks while it is mapped gives the same fault as a disk that cannot read it.
func TestScan_SurvivesUnreadableFile(t *testing.T) {
	tests := map[string]struct {
		newestFirst bool
		read        func(ScanEntry) error
	}{
		"while it reads the fields": {
			read: func(entry ScanEntry) error {
				return entry.Fields(func(_, _ []byte) error { return nil })
			},
		},
		"while it looks for the next entry": {},
		"while it looks for the entry before": {
			newestFirst: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			writeTestStream(t, dir, "owner", "one", "red")
			writeTestStream(t, dir, "owner", "two", "red")
			var err error
			for entry, scanErr := range Scan(t.Context(), ScanConfig{
				Dir:         filepath.Join(dir, "owner"),
				NewestFirst: test.newestFirst,
			}) {
				if err = scanErr; err != nil {
					break
				}
				for _, path := range streamFiles(t, filepath.Join(dir, "owner")) {
					require.NoError(t, os.Truncate(path, 0))
				}
				if test.read != nil {
					err = test.read(entry)
					break
				}
			}
			assert.ErrorIs(t, err, errJournalFault)
		})
	}
}

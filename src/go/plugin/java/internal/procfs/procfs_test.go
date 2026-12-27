// SPDX-License-Identifier: GPL-3.0-or-later

package procfs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStartTime(t *testing.T) {
	fields := strings.Repeat("0 ", 18) + "12345 0"
	tests := map[string]struct {
		stat    string
		want    uint64
		wantErr error
		fails   bool
	}{
		"command with parentheses": {stat: "42 (name with ) inside) S " + fields, want: 12345},
		"zombie":                   {stat: "42 (java) Z " + fields, wantErr: ErrExited},
		"dead":                     {stat: "42 (java) X " + fields, wantErr: ErrExited},
		"no entry":                 {wantErr: os.ErrNotExist},
		"no command":               {stat: "42 broken", fails: true},
		"short":                    {stat: "42 (java) S 0 0", fails: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if test.stat != "" {
				require.NoError(t, os.Mkdir(filepath.Join(root, "42"), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(root, "42/stat"), []byte(test.stat), 0o600))
			}

			got, err := StartTime(root, 42)

			switch {
			case test.wantErr != nil:
				require.ErrorIs(t, err, test.wantErr)
			case test.fails:
				require.Error(t, err)
				require.NotErrorIs(t, err, ErrExited)
			default:
				require.NoError(t, err)
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func TestParseID(t *testing.T) {
	tests := map[string]struct {
		text string
		want ID
		ok   bool
	}{
		"valid":             {text: "42:12345", want: ID{PID: 42, StartTime: 12345}, ok: true},
		"empty":             {},
		"no start time":     {text: "42"},
		"zero PID":          {text: "0:1"},
		"zero start time":   {text: "42:0"},
		"signed PID":        {text: "+42:1"},
		"negative PID":      {text: "-42:1"},
		"leading zero":      {text: "042:1"},
		"surrounding space": {text: " 42:1"},
		"further field":     {text: "42:1:1"},
		"path":              {text: "42:1/../1"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := ParseID(test.text)
			assert.Equal(t, test.ok, ok)
			assert.Equal(t, test.want, got)
			if test.ok {
				assert.Equal(t, test.text, got.String())
			}
		})
	}
}

func TestExited(t *testing.T) {
	// No process has this PID, which exceeds the kernel's maximum.
	const pid = 1 << 23
	running := strings.Repeat("0 ", 18) + "7 0"
	tests := map[string]struct {
		pid  int
		stat string
		want bool
	}{
		"same process":                   {pid: pid, stat: "1 (java) S " + running, want: false},
		"reused PID":                     {pid: pid, stat: "1 (java) S " + strings.Repeat("0 ", 18) + "8 0", want: true},
		"zombie":                         {pid: pid, stat: "1 (java) Z " + running, want: true},
		"unreadable entry":               {pid: pid, stat: "broken", want: false},
		"no such process":                {pid: pid, want: true},
		"hidden entry of a live process": {pid: os.Getpid(), want: false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if test.stat != "" {
				path := Path(root, test.pid, "stat")
				require.NoError(t, os.Mkdir(filepath.Dir(path), 0o700))
				require.NoError(t, os.WriteFile(path, []byte(test.stat), 0o600))
			}
			assert.Equal(t, test.want, Exited(root, ID{PID: test.pid, StartTime: 7}))
		})
	}
}

func TestReadBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(path, []byte("12345"), 0o600))

	got, err := ReadBounded(path, 5)
	require.NoError(t, err)
	assert.Equal(t, "12345", string(got))

	got, err = ReadBounded(path, 4)
	require.ErrorIs(t, err, ErrTooLarge)
	assert.Equal(t, "1234", string(got))
}

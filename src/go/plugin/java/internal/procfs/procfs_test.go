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

func TestBootID(t *testing.T) {
	const id = "11111111-1111-1111-1111-111111111111"
	root := t.TempDir()
	path := filepath.Join(root, "sys/kernel/random/boot_id")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))

	_, err := BootID(root)
	require.ErrorIs(t, err, os.ErrNotExist)

	require.NoError(t, os.WriteFile(path, []byte("\n"), 0o600))
	_, err = BootID(root)
	require.Error(t, err)

	require.NoError(t, os.WriteFile(path, []byte(id+"\n"), 0o600))
	got, err := BootID(root)
	require.NoError(t, err)
	assert.Equal(t, id, got)
}

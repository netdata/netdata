// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

const (
	sidSystem         = "S-1-5-18"
	sidAdministrators = "S-1-5-32-544"
	sidUsers          = "S-1-5-32-545"
)

func TestStore_RestrictsAccess(t *testing.T) {
	if !windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("only an elevated process can use a directory of SYSTEM and administrators")
	}
	const usersCanRead = "D:P(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)(A;OICI;0x1200a9;;;BU)"

	// The names are short, because they are in the path of the journal and Windows Server 2016 allows 259 characters.
	tests := map[string]struct {
		prepare func(t *testing.T, root string)
		want    []string
	}{
		"new": {
			prepare: func(*testing.T, string) {},
			want:    []string{sidSystem, sidAdministrators},
		},
		"inherits": {
			prepare: func(t *testing.T, root string) {
				old := filepath.Join(root, "old-01234567", "machine")
				require.NoError(t, os.MkdirAll(old, 0o750))
				file := filepath.Join(old, "file")
				require.NoError(t, os.WriteFile(file, []byte("query"), 0o640))
				require.Contains(t, trustees(t, file), sidUsers)
			},
			want: []string{sidSystem, sidAdministrators},
		},
		"by administrator": {
			prepare: func(t *testing.T, root string) {
				require.NoError(t, os.MkdirAll(root, 0o750))
				setAccess(t, root, usersCanRead)
			},
			want: []string{sidSystem, sidAdministrators, sidUsers},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			logDir := t.TempDir()
			setAccess(t, logDir, usersCanRead)
			root := filepath.Join(logDir, "history")
			test.prepare(t, root)

			r := newTestRecorder(t, newTestStore(t, root), "local", DefaultPolicy())
			require.NoError(t, r.AddSample(t.Context(), Sample{
				ID:     "a",
				Source: SourceAgent,
				Time:   time.Now(),
			}, nil))
			require.NoError(t, r.Flush(t.Context()))

			files := 0
			require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !entry.IsDir() {
					files++
				}
				assert.ElementsMatch(t, test.want, trustees(t, path), path)
				return nil
			}))
			assert.GreaterOrEqual(t, files, 2, "the limits and the journal")
		})
	}
}

func setAccess(t *testing.T, path, sddl string) {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	require.NoError(t, err)
	dacl, _, err := sd.DACL()
	require.NoError(t, err)
	require.NoError(t, windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	))
}

// trustees returns who has any access to the path.
func trustees(t *testing.T, path string) []string {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	require.NoError(t, err)
	dacl, _, err := sd.DACL()
	require.NoError(t, err)
	var sids []string
	for i := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		require.NoError(t, windows.GetAce(dacl, i, &ace))
		sids = append(sids, (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String())
	}
	return sids
}

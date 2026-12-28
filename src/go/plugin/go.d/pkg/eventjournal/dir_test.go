// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
)

func withBuildinfoLogDir(t *testing.T, dir string) {
	t.Helper()
	old := buildinfo.LogDir
	buildinfo.LogDir = dir
	t.Cleanup(func() { buildinfo.LogDir = old })
}

func TestStreamLayout(t *testing.T) {
	logDir := filepath.Join(t.TempDir(), "log")
	withBuildinfoLogDir(t, logDir)

	assert.Equal(t, logDir, LogDir())
	assert.Equal(t, filepath.Join(logDir, "events"), NamespaceDir("events"))
	assert.Equal(t, filepath.Join(logDir, "events", "local"), StreamDir("events", "local"))
}

func TestValidateLogDir(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		logDir := filepath.Join(t.TempDir(), "missing")
		withBuildinfoLogDir(t, logDir)

		err := ValidateLogDir()
		require.EqualError(t, err, "Netdata log directory "+logDir+" does not exist")
		assert.ErrorIs(t, err, fs.ErrNotExist)
		assert.NoDirExists(t, logDir, "validation must not create the log directory")
	})

	t.Run("file", func(t *testing.T) {
		logDir := filepath.Join(t.TempDir(), "log")
		require.NoError(t, os.WriteFile(logDir, []byte("not a directory"), 0o640))
		withBuildinfoLogDir(t, logDir)

		assert.EqualError(t, ValidateLogDir(), "Netdata log path "+logDir+" is not a directory")
	})

	t.Run("directory", func(t *testing.T) {
		withBuildinfoLogDir(t, t.TempDir())

		assert.NoError(t, ValidateLogDir())
	})
}

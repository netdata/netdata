// SPDX-License-Identifier: GPL-3.0-or-later

package secretresolver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

// A file reference in a job file names a Windows path as an operator writes it: a drive letter, backslashes and a
// space, unquoted in YAML. The file may end with CRLF.
func TestFileReferenceWithWindowsPathInYAML(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "Netdata etc")
	require.NoError(t, os.Mkdir(dir, 0o700))
	path := filepath.Join(dir, "ha-pollers.key")
	require.Equal(t, ':', rune(path[1]), "the test needs a path with a drive letter")
	require.True(t, strings.Contains(path, `\`))

	const key = "c2VjcmV0LWtleS1jb250ZW50LTMyLWJ5dGVzLWxvbmc="
	require.NoError(t, os.WriteFile(path, []byte(key+"\r\n"), 0o600))

	var job map[string]any
	require.NoError(t, yaml.Unmarshal([]byte("key: ${file:"+path+"}\n"), &job))
	require.Equal(t, "${file:"+path+"}", job["key"])

	resolver, err := NewDefaultAtomicResolver()
	require.NoError(t, err)
	value, err := resolver.Resolve(t.Context(), job["key"], nil)
	require.NoError(t, err)
	assert.Equal(t, key, value)
}

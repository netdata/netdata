// SPDX-License-Identifier: GPL-3.0-or-later

package collecttest

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallFakeExecutable(t *testing.T) {
	path := InstallFakeExecutable(t, "fake-tool")

	found, err := exec.LookPath("fake-tool")
	require.NoError(t, err)
	assert.Equal(t, path, found)

	_, err = exec.LookPath("go")
	assert.Error(t, err, "PATH holds only the fake executable's directory")
}

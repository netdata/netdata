// SPDX-License-Identifier: GPL-3.0-or-later

package tcpaccept

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNestedListenerObservations(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("checking the BPF listener accounting requires a C compiler")
	}
	bin := filepath.Join(t.TempDir(), "accept-pairs")
	output, err := exec.Command(cc, "-o", bin, "testdata/pair.c").CombinedOutput()
	require.NoError(t, err, "%s", output)
	output, err = exec.Command(bin).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

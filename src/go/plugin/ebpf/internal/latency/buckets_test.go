// SPDX-License-Identifier: GPL-3.0-or-later

package latency

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInclusiveKernelBuckets(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("checking the BPF bucket function requires a C compiler")
	}
	bin := filepath.Join(t.TempDir(), "latency-buckets")
	output, err := exec.Command(cc, "-o", bin, "testdata/buckets.c").CombinedOutput()
	require.NoError(t, err, "%s", output)
	output, err = exec.Command(bin).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

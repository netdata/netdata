// SPDX-License-Identifier: GPL-3.0-or-later
//go:build !linux || (!amd64 && !arm64) || !cgo || !netdata_ebpf_libbpf

package fd

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenUnsupportedBuild(t *testing.T) {
	r, err := Open(false)
	assert.Nil(t, r)
	if runtime.GOOS != "linux" || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		require.ErrorContains(t, err, "fd requires Linux amd64 or arm64")
		return
	}
	require.ErrorContains(t, err, "fd requires cgo and the netdata_ebpf_libbpf build tag")
}

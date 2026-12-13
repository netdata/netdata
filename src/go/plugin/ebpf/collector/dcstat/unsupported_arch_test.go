// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && !amd64 && !arm64

package dcstat

import (
	"testing"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/stretchr/testify/require"
)

func TestManagedUnsupportedArchitecture(t *testing.T) {
	c := New(pidpublish.New())
	job := ebpftest.NewJob[native.Snapshot](t, "dcstat", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Done)
	require.ErrorContains(t, job.Run.StartupErr(), "dcstat requires Linux amd64 or arm64")
}

// SPDX-License-Identifier: GPL-3.0-or-later

package fakeproc

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// Tests add and remove JVMs while the plugin lists them. A real process has all its
// entries at once, so a list must never see a part of them.
func TestJVMAppearsAndEndsAtOnce(t *testing.T) {
	r := New(t)
	// Each JVM has its own PID. The kernel does not reuse one while a list reads a process.
	var jvms []jvm.Process
	for pid := PID; pid < PID+200; pid += 2 {
		outside := JVM(pid+1, 1002, "orders.jar")
		outside.Application.Service, outside.Application.Account = "", "alice"
		outside.Unit, outside.RunningUnit = "", ""
		jvms = append(jvms, JVM(pid, 1001, "checkout.jar"), outside)
	}

	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		for pair := range slices.Chunk(jvms, 2) {
			for _, p := range pair {
				r.Add(p)
			}
			for _, p := range pair {
				r.Remove(p.PID)
			}
		}
	}()
	for {
		listed, err := jvm.List(t.Context(), r.Dir)
		require.NoError(t, err)
		require.Subset(t, jvms, listed)
		select {
		case <-done:
			return
		default:
		}
	}
}

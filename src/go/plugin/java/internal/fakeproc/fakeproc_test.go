// SPDX-License-Identifier: GPL-3.0-or-later

package fakeproc

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
)

// Tests add and remove JVMs while the plugin lists them. A real process has all its
// entries at once, so a list must never see a part of them.
func TestJVMAppearsAndEndsAtOnce(t *testing.T) {
	r := New(t)
	service := JVM(PID, 1001, "checkout.jar")
	outside := JVM(PID+1, 1002, "orders.jar")
	outside.Application.Service, outside.Application.Account = "", "alice"
	outside.Unit, outside.RunningUnit = "", ""

	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	go func() {
		defer close(done)
		for range 300 {
			r.Add(service)
			r.Add(outside)
			r.Remove(service.PID)
			r.Remove(outside.PID)
		}
	}()
	for {
		listed, err := jvm.List(t.Context(), r.Dir)
		require.NoError(t, err)
		require.Subset(t, []jvm.Process{service, outside}, listed)
		select {
		case <-done:
			return
		default:
		}
	}
}

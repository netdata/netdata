// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestTestSaysWhatTheTableWouldSay(t *testing.T) {
	const helper = "detail of the helper"
	second := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR)
	launched := func(option string) func(*fakehost.Host) {
		return func(f *fakehost.Host) {
			f.Proc.WriteOf(f.JVM.PID, "cmdline", "java\x00"+option+"\x00-jar\x00"+fakehost.JAR+"\x00")
		}
	}
	full := func(f *fakehost.Host) {
		for i := range maxProducers {
			p := fakeproc.JVM(fakeproc.PID+1+i, fakehost.Account, "orders.jar")
			f.Mark(p.ID)
			f.Proc.Add(p)
		}
	}
	ofSecond := func(detail string) string { return fmt.Sprintf("process %d: %s", second.PID, detail) }
	tests := map[string]struct {
		change func(*fakehost.Host)
		load   Load
		// outcome is the answer of the helper. By default, there is no reason against it.
		outcome string
		wantErr string
		// wantChecks has one entry for each check, and whether it was about the running JVM.
		wantChecks []bool
	}{
		"never":              {load: LoadNever},
		"never, unsupported": {load: LoadNever, change: launched("-javaagent:other.jar")},
		"runtime":            {load: LoadRuntime, wantChecks: []bool{true}},
		"startup":            {load: LoadStartup, wantChecks: []bool{false}},
		"refused for runtime": {
			load: LoadRuntime, outcome: protocol.Blocked,
			wantErr: helper, wantChecks: []bool{true},
		},
		"refused for startup": {
			load: LoadStartup, outcome: protocol.Blocked,
			wantErr: helper, wantChecks: []bool{false},
		},
		"helper gives no answer": {
			load: LoadRuntime, outcome: protocol.Unknown,
			wantErr: detailNotTested, wantChecks: []bool{true},
		},
		"not running": {
			load:    LoadRuntime,
			change:  func(f *fakehost.Host) { f.Proc.Remove(f.JVM.PID) },
			wantErr: errNotRunning.Error(),
		},
		"not running, never": {
			load:    LoadNever,
			change:  func(f *fakehost.Host) { f.Proc.Remove(f.JVM.PID) },
			wantErr: errNotRunning.Error(),
		},
		"young": {
			load:    LoadRuntime,
			change:  func(f *fakehost.Host) { f.Proc.SetAge(0) },
			wantErr: jvm.ReasonStarting,
		},
		"unsupported launch": {
			load: LoadStartup, change: launched("-javaagent:other.jar"),
			wantErr: protocol.RefusalDetail("other other.jar"),
		},
		"no load while it runs": {
			load: LoadRuntime, change: launched("-XX:+DisableAttachMechanism"),
			wantErr: protocol.RefusalDetail(protocol.RefusedAttach),
		},
		"no load while it runs, startup": {
			load: LoadStartup, change: launched("-XX:+DisableAttachMechanism"),
			wantChecks: []bool{false},
		},
		"agent runs, runtime": {load: LoadRuntime, change: func(f *fakehost.Host) { f.Load(f.JVM.ID) }},
		"agent runs, startup": {load: LoadStartup, change: func(f *fakehost.Host) { f.Proc.StartAgent(f.JVM.PID) }},
		"loaded, startup": {
			load: LoadStartup, change: func(f *fakehost.Host) { f.Load(f.JVM.ID) },
			wantChecks: []bool{false},
		},
		"loaded, refused for startup": {
			load: LoadStartup, change: func(f *fakehost.Host) { f.Load(f.JVM.ID) }, outcome: protocol.Blocked,
			wantErr: detailLastRun + "The application cannot have the launch option as it is. " + helper, wantChecks: []bool{false},
		},
		"loaded, no answer for startup": {
			load: LoadStartup, change: func(f *fakehost.Host) { f.Load(f.JVM.ID) }, outcome: protocol.Unknown,
			wantErr: detailLastRun + detailNotTested, wantChecks: []bool{false},
		},
		"unconfirmed load, startup": {
			load: LoadStartup, change: func(f *fakehost.Host) { f.Mark(f.JVM.ID) }, outcome: protocol.Blocked,
			wantErr: detailPriorLoad, wantChecks: []bool{false},
		},
		"unconfirmed load": {
			load: LoadRuntime, change: func(f *fakehost.Host) { f.Mark(f.JVM.ID) },
			wantErr: detailPriorLoad,
		},
		"six JVMs are loaded": {
			load: LoadRuntime, change: full,
			wantErr: detailDeferred, wantChecks: []bool{false},
		},
		"six JVMs are loaded, refused": {
			load: LoadRuntime, change: full, outcome: protocol.Blocked,
			wantErr: detailLimitRefused + helper, wantChecks: []bool{false},
		},
		"six JVMs are loaded, startup": {load: LoadStartup, change: full, wantChecks: []bool{false}},
		"two JVMs": {
			load: LoadRuntime, change: func(f *fakehost.Host) { f.Proc.Add(second) },
			wantChecks: []bool{true, true},
		},
		"one of two JVMs has the agent": {
			load: LoadRuntime,
			change: func(f *fakehost.Host) {
				f.Proc.Add(second)
				f.Load(second.ID)
			},
			wantChecks: []bool{true},
		},
		"the option would also reach a JVM with the agent": {
			load: LoadStartup,
			change: func(f *fakehost.Host) {
				f.Proc.Add(second)
				f.Load(second.ID)
			},
			wantChecks: []bool{false, false},
		},
		"the option would also reach an unsupported JVM": {
			load: LoadStartup,
			change: func(f *fakehost.Host) {
				f.Proc.Add(second)
				f.Proc.WriteOf(second.PID, "status", fakeproc.Status(0, 0))
			},
			wantErr: ofSecond("Root-owned JVMs are unsupported. Run the application with another account."),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			if test.outcome != "" {
				f.CheckOutcome = test.outcome
			}
			if test.change != nil {
				test.change(f)
			}
			h.refresh(t.Context())
			before := applications(t, h)

			err := h.Test(t.Context(), checkout, test.load)
			if test.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, test.wantErr)
			}
			var checks []bool
			for _, req := range f.Checked() {
				checks = append(checks, req.Running)
			}
			assert.Equal(t, test.wantChecks, checks)

			// It leaves nothing behind.
			assert.Empty(t, f.Attached())
			assert.Equal(t, before, applications(t, h))
			assert.Empty(t, h.registrations)
			assert.Nil(t, h.receiver)
			h.refresh(t.Context())
			assert.Empty(t, h.pending)
		})
	}
}

func TestTestNeedsTheHostPart(t *testing.T) {
	broken := errors.New("port in use")
	f, h := newHost(t)
	require.ErrorIs(t, h.Test(t.Context(), checkout, LoadRuntime), errNotListed)
	h.refresh(t.Context())
	h.sys.Listen = func(string, string) (net.Listener, error) { return nil, broken }
	require.ErrorIs(t, h.Test(t.Context(), checkout, LoadRuntime), broken)
	require.NoError(t, h.Test(t.Context(), checkout, LoadNever))
	require.Empty(t, h.failures, "no job has failed")
	require.Empty(t, f.Checked())
	h.sys.Listen = f.Listen

	ctx, cancel := context.WithCancelCause(t.Context())
	closed := errors.New("the form was closed")
	h.sys.Check = func(ctx context.Context, _ protocol.Request) protocol.Result {
		cancel(closed)
		<-ctx.Done()
		return protocol.Result{
			Status: protocol.Unknown,
		}
	}
	require.Equal(t, closed, h.Test(ctx, checkout, LoadRuntime))
	require.Nil(t, h.receiver)

	close(h.stopped)
	require.ErrorIs(t, h.Test(t.Context(), checkout, LoadRuntime), ErrStopped)
}

// The helper loads the agent into one JVM and takes long.
func TestTestDuringALoad(t *testing.T) {
	f, h := newHost(t)
	orders := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "orders.jar")
	f.Proc.Add(orders)
	loading, finish := make(chan struct{}), make(chan struct{})
	h.sys.Attach = func(ctx context.Context, req protocol.Request) protocol.Result {
		close(loading)
		<-finish
		return f.Attach(ctx, req)
	}
	start(t, h)
	register(t, h, checkout, LoadRuntime)
	<-loading

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, h.Test(ctx, checkout, LoadRuntime), "the JVM gets the agent now")
	require.Empty(t, f.Checked())
	require.NoError(t, h.Test(ctx, orders.Application, LoadRuntime), "another application does not wait")
	require.Len(t, f.Checked(), 1)

	close(finish)
	waitForStatuses(t, h, statusWaitingForData, statusNotMonitored)
	require.Len(t, f.Attached(), 1)
	require.NoError(t, h.Test(ctx, checkout, LoadRuntime))
}

// A job has asked for the same check. Its answer is not for the test.
func TestTestDuringACheck(t *testing.T) {
	f, h := newHost(t)
	checking, finish := make(chan struct{}, 2), make(chan struct{})
	h.sys.Check = func(ctx context.Context, req protocol.Request) protocol.Result {
		checking <- struct{}{}
		<-finish
		return f.Check(ctx, req)
	}
	start(t, h)
	register(t, h, checkout, LoadStartup)
	<-checking
	done := make(chan error, 1)
	go func() { done <- h.Test(t.Context(), checkout, LoadStartup) }()
	<-checking
	close(finish)
	require.NoError(t, <-done)
	waitForStatus(t, h, statusNoOption)
	require.Len(t, f.Checked(), 2)
}

// An older agent has no thread, but it can still export.
func TestTestAcceptsAJVMThatExports(t *testing.T) {
	f, h := newHost(t)
	f.Mark(f.JVM.ID)
	h.sys.Now = func() time.Time { return exportTime }
	h.refresh(t.Context())
	require.EqualError(t, h.Test(t.Context(), checkout, LoadRuntime), detailPriorLoad)
	enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	body := fakehost.EncodeExport(t, readExport(t))
	require.Equal(t, 200, sendExport(t, h, fakehost.Account, fakehost.Instance, body).Code)
	require.NoError(t, h.Test(t.Context(), checkout, LoadRuntime))
}

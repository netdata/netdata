// SPDX-License-Identifier: GPL-3.0-or-later

package jvm_test

import (
	"context"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

func TestInspect(t *testing.T) {
	orders := fakeproc.JVM(fakeproc.PID, 1001, "orders.jar")
	// refused describes the JVM after the change that makes it ineligible.
	refused := func(reason string, changes ...func(*jvm.Process)) *jvm.Process {
		p := orders
		p.Eligible, p.Reason = false, reason
		for _, change := range changes {
			change(&p)
		}
		return &p
	}
	unnamed := func(p *jvm.Process) { p.Application = jvm.UnnamedApplication }
	credentials := func(uid, gid uint32) func(*jvm.Process) {
		return func(p *jvm.Process) { p.UID, p.GID = uid, gid }
	}

	tests := map[string]struct {
		change  func(r fakeproc.Root)
		want    *jvm.Process
		wantErr error
	}{
		"eligible": {
			change: func(fakeproc.Root) {},
			want:   &orders,
		},
		"other program": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "comm", "javac\n") },
		},
		"other program started as java": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "comm", "sleep\n") },
		},
		"script named java": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "cmdline", "/bin/sh\x00/tmp/java\x00-jar\x00orders.jar\x00")
			},
		},
		"Attach client": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "cmdline", jvm.BundledJava()+"\x00-cp\x00/x\x00NetdataAttach\x00")
			},
		},
		"exited": {
			change:  func(r fakeproc.Root) { r.WriteOf(orders.PID, "stat", fakeproc.Stat("java", "Z", 12345)) },
			wantErr: procfs.ErrExited,
		},
		"starting": {
			change: func(r fakeproc.Root) { r.Write("uptime", "133.44 0.00\n") },
			want:   refused("Waiting for JVM startup"),
		},
		"refused launch": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "cmdline", "java\x00-cp\x00/x\x00Main\x00") },
			want:   refused("Requires a direct java -jar launch", unnamed),
		},
		"oversized command line": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "cmdline", "java\x00-jar\x00orders.jar\x00"+strings.Repeat("\x00", 64<<10))
			},
			want: refused("Cannot verify complete Java launch", unnamed),
		},
		"different PID namespace": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "status", strings.Replace(fakeproc.Status(1001, 1002), "\t42\n", "\t42\t1\n", 1))
			},
			want: refused("Different pid namespace is unsupported"),
		},
		"mixed credentials": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "status", "Uid: 0 1001 0 1001\nGid: 1002 1002 1002 1002\nNSpid: 42\n")
			},
			want: refused("Mixed process credentials are unsupported"),
		},
		"root user": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "status", fakeproc.Status(0, 0)) },
			want:   refused("Root-owned JVMs are unsupported", credentials(0, 0)),
		},
		"root group": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "status", fakeproc.Status(1001, 0)) },
			want:   refused("Root group JVMs are unsupported", credentials(1001, 0)),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			r := fakeproc.New(t)
			r.Add(orders)
			test.change(r)
			got, err := jvm.Inspect(r.Dir, orders.PID)
			require.ErrorIs(t, err, test.wantErr)
			require.Equal(t, test.want, got)
		})
	}
}

func TestList(t *testing.T) {
	orders := fakeproc.JVM(fakeproc.PID, 1001, "orders.jar")
	billing := fakeproc.JVM(fakeproc.PID+1, 1003, "billing.jar")
	r := fakeproc.New(t)

	got, err := jvm.List(t.Context(), r.Dir)
	require.NoError(t, err)
	assert.Empty(t, got)

	r.Add(orders)
	r.Add(billing)
	r.WriteOf(fakeproc.PID+2, "comm", "java\n")
	got, err = jvm.List(t.Context(), r.Dir)
	require.NoError(t, err)
	assert.ElementsMatch(t, []jvm.Process{orders, billing}, got, "a process that cannot be inspected is skipped")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = jvm.List(ctx, r.Dir)
	require.ErrorIs(t, err, context.Canceled)
}

// Any account can run a process named java and fill its procfs entries.
func TestListReadsHostileProcessBounded(t *testing.T) {
	const entrySize, maxAllocated = 64 << 20, 2 << 20
	orders := fakeproc.JVM(fakeproc.PID, 1001, "orders.jar")
	hostile := fakeproc.JVM(fakeproc.PID+1, 1002, "hostile.jar")
	for _, entry := range []string{"cmdline", "status", "mountinfo", "environ", "maps", "uid_map", "cgroup"} {
		t.Run(entry, func(t *testing.T) {
			r := fakeproc.New(t)
			r.Add(orders)
			r.Add(hostile)
			r.Extend(hostile.PID, entry, entrySize)

			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			got, err := jvm.List(t.Context(), r.Dir)
			runtime.ReadMemStats(&after)

			require.NoError(t, err)
			assert.Contains(t, got, orders)
			assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(maxAllocated))
		})
	}
}

func TestListHiddenProcesses(t *testing.T) {
	r := fakeproc.New(t)
	r.Remove(1)
	_, err := jvm.List(t.Context(), r.Dir)
	require.ErrorIs(t, err, jvm.ErrHidden)
}

func TestHasAgentThread(t *testing.T) {
	orders := fakeproc.JVM(fakeproc.PID, 1001, "orders.jar")
	r := fakeproc.New(t)
	assert.False(t, jvm.HasAgentThread(r.Dir, orders.PID))
	r.Add(orders)
	assert.False(t, jvm.HasAgentThread(r.Dir, orders.PID))
	r.StartAgent(orders.PID)
	assert.True(t, jvm.HasAgentThread(r.Dir, orders.PID))
}

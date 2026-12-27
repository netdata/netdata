// SPDX-License-Identifier: GPL-3.0-or-later

package jvm_test

import (
	"context"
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
		"different user namespace": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "uid_map", "0 100000 65536\n") },
			want:   refused("Different user namespace is unsupported"),
		},
		"different network namespace": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "net/dev", "") },
			want:   refused("Different net namespace is unsupported"),
		},
		"different root directory": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "mountinfo", "50 1 254:0 /srv/app / rw - ext4 /dev/root rw\n")
			},
			want: refused("Different root filesystem is unsupported"),
		},
		"different root device": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "mountinfo", "50 1 254:0 / / rw - ext4 /dev/root rw\n51 50 0:60 / / rw - overlay overlay rw\n")
			},
			want: refused("Different root filesystem is unsupported"),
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

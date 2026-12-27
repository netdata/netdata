// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"github.com/stretchr/testify/require"
)

// fakeProcfs is a procfs directory. It starts with one JVM that is just old
// enough to be eligible.
type fakeProcfs struct {
	t    *testing.T
	root string
}

func newFakeProcfs(t *testing.T) fakeProcfs {
	t.Helper()
	p := fakeProcfs{t: t, root: t.TempDir()}
	p.write("sys/kernel/random/boot_id", testBootID+"\n")
	p.write("uptime", "133.45 0.00\n")
	p.write("42/stat", procStat("S", "12345"))
	p.write("42/status", "Uid: 1001 1001 1001 1001\nGid: 1002 1002 1002 1002\n")
	p.write("42/cmdline", "java\x00-jar\x00/private/orders.jar\x00--password=not-returned\x00")
	p.link("42/exe", "/usr/bin/java")
	for _, ns := range []string{"pid", "user", "net"} {
		p.write("self/ns/"+ns, "")
		p.link("42/ns/"+ns, filepath.Join(p.root, "self/ns", ns))
	}
	p.link("self/root", p.root)
	p.link("42/root", p.root)
	// systemd PrivateTmp gives a service its own mount namespace.
	p.write("self/ns/mnt", "")
	p.write("42/ns/mnt", "")
	return p
}

func fakeJVM() protocol.Process {
	return protocol.Process{
		PID:         42,
		StartTime:   12345,
		BootID:      testBootID,
		UID:         1001,
		GID:         1002,
		Application: "orders.jar",
		Location:    "Native host",
		Eligible:    true,
	}
}

func procStat(state, start string) string {
	return "42 (java) " + state + " " + strings.Repeat("0 ", 18) + start + " 0"
}

func (p fakeProcfs) write(path, content string) {
	p.t.Helper()
	path = p.replace(path)
	require.NoError(p.t, os.WriteFile(path, []byte(content), 0600))
}

func (p fakeProcfs) link(path, target string) {
	p.t.Helper()
	require.NoError(p.t, os.Symlink(target, p.replace(path)))
}

func (p fakeProcfs) remove(path string) {
	p.t.Helper()
	require.NoError(p.t, os.RemoveAll(filepath.Join(p.root, path)))
}

func (p fakeProcfs) replace(path string) string {
	p.t.Helper()
	p.remove(path)
	path = filepath.Join(p.root, path)
	require.NoError(p.t, os.MkdirAll(filepath.Dir(path), 0700))
	return path
}

func TestInspect(t *testing.T) {
	// refused describes the JVM after the change that makes it ineligible.
	refused := func(reason string, changes ...func(*protocol.Process)) *protocol.Process {
		p := fakeJVM()
		p.Eligible, p.Reason = false, reason
		for _, change := range changes {
			change(&p)
		}
		return &p
	}
	isolated := func(p *protocol.Process) { p.Location = "Unsupported namespace/root filesystem" }
	unnamed := func(p *protocol.Process) { p.Application = protocol.UnnamedApplication }
	credentials := func(uid, gid uint32) func(*protocol.Process) {
		return func(p *protocol.Process) { p.UID, p.GID = uid, gid }
	}
	eligible := fakeJVM()

	tests := map[string]struct {
		change  func(p fakeProcfs)
		want    *protocol.Process
		wantErr error
	}{
		"eligible": {
			change: func(fakeProcfs) {},
			want:   &eligible,
		},
		"other program": {
			change: func(p fakeProcfs) { p.link("42/exe", "/usr/bin/javac") },
		},
		"Attach client": {
			change: func(p fakeProcfs) { p.link("42/exe", bundlePath(bundledJava)) },
		},
		"exited": {
			change:  func(p fakeProcfs) { p.write("42/stat", procStat("Z", "12345")) },
			wantErr: procfs.ErrExited,
		},
		"starting": {
			change: func(p fakeProcfs) { p.write("uptime", "133.44 0.00\n") },
			want:   refused("Waiting for JVM startup"),
		},
		"replaced executable": {
			change: func(p fakeProcfs) { p.link("42/exe", "/usr/bin/java (deleted)") },
			want:   refused("Java executable has been replaced"),
		},
		"refused launch": {
			change: func(p fakeProcfs) { p.write("42/cmdline", "java\x00-cp\x00/x\x00Main\x00") },
			want:   refused(unsupportedLaunch, unnamed),
		},
		"oversized command line": {
			change: func(p fakeProcfs) {
				p.write("42/cmdline", "java\x00-jar\x00orders.jar\x00"+strings.Repeat("x", maxCmdline))
			},
			want: refused("Cannot verify complete Java launch", unnamed),
		},
		"different pid namespace": {
			change: func(p fakeProcfs) { p.write("42/ns/pid", "") },
			want:   refused("Different pid namespace is unsupported", isolated),
		},
		"different user namespace": {
			change: func(p fakeProcfs) { p.write("42/ns/user", "") },
			want:   refused("Different user namespace is unsupported", isolated),
		},
		"different net namespace": {
			change: func(p fakeProcfs) { p.write("42/ns/net", "") },
			want:   refused("Different net namespace is unsupported", isolated),
		},
		"different root filesystem": {
			change: func(p fakeProcfs) { p.link("42/root", t.TempDir()) },
			want:   refused("Different root filesystem is unsupported", isolated),
		},
		"mixed credentials": {
			change: func(p fakeProcfs) { p.write("42/status", "Uid: 0 1001 0 1001\nGid: 1002 1002 1002 1002\n") },
			want:   refused("Mixed process credentials are unsupported"),
		},
		"root user": {
			change: func(p fakeProcfs) { p.write("42/status", "Uid: 0 0 0 0\nGid: 0 0 0 0\n") },
			want:   refused("Root-owned JVMs are unsupported", credentials(0, 0)),
		},
		"root group": {
			change: func(p fakeProcfs) { p.write("42/status", "Uid: 1001 1001 1001 1001\nGid: 0 0 0 0\n") },
			want:   refused("Root group JVMs are unsupported", credentials(1001, 0)),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			p := newFakeProcfs(t)
			test.change(p)
			got, err := inspect(p.root, 42, testBootID)
			require.ErrorIs(t, err, test.wantErr)
			require.Equal(t, test.want, got)
		})
	}
}

// SPDX-License-Identifier: GPL-3.0-or-later

package jvm_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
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
	unnamed := func(p *jvm.Process) { p.JAR, p.Application.Name, p.Monitorable = "", "", false }
	never := func(p *jvm.Process) { p.Monitorable = false }
	aged := func(age time.Duration) func(*jvm.Process) {
		return func(p *jvm.Process) { p.Age = age }
	}
	credentials := func(uid, gid uint32) func(*jvm.Process) {
		return func(p *jvm.Process) { p.UID, p.GID, p.Monitorable = uid, gid, false }
	}
	const tick = 10 * time.Millisecond
	attachDisabled := new(orders)
	attachDisabled.AttachDisabled = true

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
			change: func(r fakeproc.Root) { r.SetAge(fakeproc.JVMAge - tick) },
			want:   refused("Waiting for JVM startup", aged(fakeproc.JVMAge-tick)),
		},
		"started after the uptime was read": {
			change: func(r fakeproc.Root) { r.SetAge(-tick) },
			want:   refused("Waiting for JVM startup", aged(0)),
		},
		"unknown uptime": {
			change: func(r fakeproc.Root) { r.Write("uptime", "broken") },
			want:   refused("Waiting for JVM startup", aged(0)),
		},
		"refused launch": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "cmdline", "java\x00-javaagent:x.jar\x00-jar\x00orders.jar\x00")
			},
			want: refused(protocol.RefusalDetail(protocol.RefusedConfig)),
		},
		"attachment disabled": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "cmdline", "java\x00-XX:+DisableAttachMechanism\x00-jar\x00orders.jar\x00")
			},
			want: attachDisabled,
		},
		"unknown JAR": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "cmdline", "java\x00-cp\x00/x\x00Main\x00") },
			want:   refused("Requires a direct java -jar launch. Start the application with java -jar and the path of the JAR file.", unnamed),
		},
		"oversized command line": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "cmdline", "java\x00-jar\x00orders.jar\x00"+strings.Repeat("\x00", 64<<10))
			},
			want: refused("Cannot verify complete Java launch. Restart the application without changing its process title.", unnamed),
		},
		"different PID namespace": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "status", strings.Replace(fakeproc.Status(1001, 1002), "\t42\n", "\t42\t1\n", 1))
			},
			want: refused("Different pid namespace is unsupported. Run the application without this isolation.", never),
		},
		"different user namespace": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "uid_map", "         0     100000      65536\n")
			},
			want: refused("Different user namespace is unsupported. Run the application without this isolation.", never),
		},
		"user namespace without IDs": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "uid_map", "") },
			want:   refused("Different user namespace is unsupported. Run the application without this isolation.", never),
		},
		"kernel without user namespaces": {
			change: func(r fakeproc.Root) {
				require.NoError(t, os.Remove(filepath.Join(r.Dir, "self/uid_map")))
				require.NoError(t, os.Remove(procfs.Path(r.Dir, orders.PID, "uid_map")))
			},
			want: &orders,
		},
		"mixed credentials": {
			change: func(r fakeproc.Root) {
				r.WriteOf(orders.PID, "status", "Uid: 0 1001 0 1001\nGid: 1002 1002 1002 1002\nNSpid: 42\n")
			},
			want: refused("Mixed process credentials are unsupported. Run the application with one account.", never),
		},
		"root user": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "status", fakeproc.Status(0, 0)) },
			want:   refused("Root-owned JVMs are unsupported. Run the application with another account.", credentials(0, 0)),
		},
		"root group": {
			change: func(r fakeproc.Root) { r.WriteOf(orders.PID, "status", fakeproc.Status(1001, 0)) },
			want:   refused("Root group JVMs are unsupported. Run the application with another group.", credentials(1001, 0)),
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

func TestApplication(t *testing.T) {
	const (
		service = "0::/system.slice/shop.service\n"
		session = "0::/user.slice/user-1001.slice/session-3.scope\n"
	)
	tests := map[string]struct {
		jar    string
		cgroup string
		passwd string
		want   jvm.Application
	}{
		"service":            {jar: "orders.jar", cgroup: service, want: jvm.Application{Name: "orders", Service: "shop"}},
		"version":            {jar: "orders-1.4.jar", cgroup: service, want: jvm.Application{Name: "orders", Service: "shop"}},
		"account":            {jar: "orders.jar", cgroup: session, want: jvm.Application{Name: "orders", Account: "deploy"}},
		"no local name":      {jar: "orders.jar", cgroup: session, passwd: "root:x:0:0::/:/bin/sh\n", want: jvm.Application{Name: "orders", Account: "1001"}},
		"JAR named java":     {jar: "java.jar", cgroup: service, want: jvm.Application{Name: "java", Service: "shop"}},
		"JAR of only a name": {jar: "-1.4.jar", cgroup: service, want: jvm.Application{Name: "-1.4", Service: "shop"}},
		"suffix twice":       {jar: "orders.jar.jar", cgroup: service, want: jvm.Application{Name: "orders", Service: "shop"}},
		"suffix and version": {jar: "orders.jar-1.4.jar", cgroup: service, want: jvm.Application{Name: "orders", Service: "shop"}},
		"number and version": {jar: "orders-1-2.0.jar", cgroup: service, want: jvm.Application{Name: "orders-1", Service: "shop"}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			p := fakeproc.JVM(fakeproc.PID, 1001, test.jar)
			r := fakeproc.New(t)
			r.Add(p)
			r.WriteOf(p.PID, "cgroup", test.cgroup)
			if test.passwd == "" {
				r.AddAccount(p.UID, "deploy")
			}

			got, err := jvm.Inspect(r.Dir, p.PID)

			require.NoError(t, err)
			require.Equal(t, test.want, got.Application)
			require.Equal(t, test.jar, got.JAR)
			listed, err := jvm.List(t.Context(), r.Dir)
			require.NoError(t, err)
			require.Equal(t, []jvm.Process{*got}, listed)
		})
	}
}

// Without its owner, the JVM could be mistaken for that of another application.
func TestUnknownOwner(t *testing.T) {
	for _, missing := range []string{"8388608/cgroup", "self/root/etc/passwd"} {
		t.Run(missing, func(t *testing.T) {
			p := fakeproc.JVM(fakeproc.PID, 1001, "orders.jar")
			p.Unit, p.Application.Service, p.Application.Account = "", "", "deploy"
			r := fakeproc.New(t)
			r.Add(p)
			require.NoError(t, os.Remove(filepath.Join(r.Dir, missing)))
			_, err := jvm.Inspect(r.Dir, p.PID)
			require.ErrorIs(t, err, os.ErrNotExist)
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

func TestListLimit(t *testing.T) {
	r := fakeproc.New(t)
	for i := range 2048 {
		r.Add(fakeproc.JVM(fakeproc.PID+i, 1001, "orders.jar"))
	}
	got, err := jvm.List(t.Context(), r.Dir)
	require.NoError(t, err)
	require.Len(t, got, 2048)

	r.Add(fakeproc.JVM(fakeproc.PID+2048, 1001, "orders.jar"))
	_, err = jvm.List(t.Context(), r.Dir)
	require.ErrorIs(t, err, jvm.ErrTooMany)
}

func TestReadAgent(t *testing.T) {
	orders := fakeproc.JVM(fakeproc.PID, 1001, "orders.jar")
	r := fakeproc.New(t)
	assert.Equal(t, jvm.Agent{}, jvm.ReadAgent(r.Dir, orders.PID), "no process")
	r.Add(orders)
	for name, want := range map[string]jvm.Agent{
		"java":            {},
		"netdata-agent":   {Running: true},
		"netdata-options": {Refusal: "options"},
		"netdata-other":   {},
		"netdata-OPTIONS": {},
		"netdata-":        {},
		"options":         {},
	} {
		r.StartThread(orders.PID, name)
		assert.Equal(t, want, jvm.ReadAgent(r.Dir, orders.PID), name)
	}

	r.WriteOf(orders.PID, "task/3/comm", "netdata-stack\n")
	r.StartAgent(orders.PID)
	assert.Equal(t, jvm.Agent{Running: true}, jvm.ReadAgent(r.Dir, orders.PID), "whatever else a thread says")
}

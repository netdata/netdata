// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// newTarget returns a procfs with the JVM of testRequest, including the entries
// that need privileges.
func newTarget(t *testing.T) fakeproc.Root {
	t.Helper()
	req := testRequest()
	r := fakeproc.New(t)
	p := fakeproc.JVM(req.PID, req.UID, req.JAR)
	p.StartTime = req.StartTime
	r.Add(p)
	r.Link(req.PID, "exe", "/usr/bin/java")
	for _, ns := range []string{"pid", "user", "net"} {
		r.Write("self/ns/"+ns, "")
		r.Link(req.PID, "ns/"+ns, filepath.Join(r.Dir, "self/ns", ns))
	}
	r.WriteOf(req.PID, "attr/current", "unconfined\n")
	r.Link(req.PID, "root", filepath.Join(r.Dir, "self/root"))
	return r
}

func TestCheckTarget(t *testing.T) {
	const (
		changed  = "Process identity changed" + tryAgain
		isolated = " is unsupported. Run the application without this isolation."
	)
	req := testRequest()
	tests := map[string]struct {
		process func(r fakeproc.Root)
		request func(*protocol.Request)
		wantErr string
	}{
		"eligible": {},
		"other executable started as java": {
			process: func(r fakeproc.Root) { r.Link(req.PID, "exe", "/usr/bin/sleep") },
			wantErr: "Unsupported Java executable. Start the application with the java command.",
		},
		"bundled runtime": {
			process: func(r fakeproc.Root) { r.Link(req.PID, "exe", jvm.BundledJava()) },
			wantErr: "Unsupported Java executable. Start the application with the java command.",
		},
		"replaced executable": {
			process: func(r fakeproc.Root) { r.Link(req.PID, "exe", "/usr/bin/java (deleted)") },
			wantErr: "Java executable has been replaced. Restart the application.",
		},
		"different PID namespace": {
			process: func(r fakeproc.Root) { r.WriteOf(req.PID, "ns/pid", "") },
			wantErr: "Different pid namespace" + isolated,
		},
		"different user namespace": {
			process: func(r fakeproc.Root) { r.WriteOf(req.PID, "ns/user", "") },
			wantErr: "Different user namespace" + isolated,
		},
		"different network namespace": {
			process: func(r fakeproc.Root) { r.WriteOf(req.PID, "ns/net", "") },
			wantErr: "Different net namespace" + isolated,
		},
		"different root filesystem": {
			process: func(r fakeproc.Root) { r.Link(req.PID, "root", t.TempDir()) },
			wantErr: "Different root filesystem" + isolated,
		},
		"ineligible": {
			process: func(r fakeproc.Root) {
				r.WriteOf(req.PID, "cmdline", "java\x00-Dotel.x=y\x00-jar\x00orders.jar\x00")
			},
			wantErr: protocol.RefusalDetail(protocol.RefusedConfig),
		},
		"exited":        {process: func(r fakeproc.Root) { r.WriteOf(req.PID, "stat", "") }, wantErr: changed},
		"reused PID":    {request: func(r *protocol.Request) { r.StartTime++ }, wantErr: changed},
		"other user":    {request: func(r *protocol.Request) { r.UID++ }, wantErr: changed},
		"other group":   {request: func(r *protocol.Request) { r.GID++ }, wantErr: changed},
		"other program": {request: func(r *protocol.Request) { r.JAR = "billing.jar" }, wantErr: changed},
		"no such process": {
			request: func(r *protocol.Request) { r.PID++ },
			wantErr: "Cannot inspect Java executable" + tryAgain,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			r, req := newTarget(t), req
			if test.process != nil {
				test.process(r)
			}
			if test.request != nil {
				test.request(&req)
			}
			for _, check := range []func(string, protocol.Request) error{checkTarget, checkAttachable, checkLaunchable} {
				err := check(r.Dir, req)
				if test.wantErr == "" {
					require.NoError(t, err)
					continue
				}
				require.EqualError(t, err, test.wantErr)
			}
		})
	}
}

// A load into the running JVM does not depend on this.
func TestCheckLaunchable(t *testing.T) {
	const confined = protocol.RefusedConfined
	req := testRequest()
	label := func(text string) func(fakeproc.Root) {
		return func(r fakeproc.Root) { r.WriteOf(req.PID, "attr/current", text) }
	}
	for name, test := range map[string]struct {
		change func(fakeproc.Root)
		reason string
	}{
		"no security module":              {change: func(r fakeproc.Root) { r.Link(req.PID, "attr", "/nonexistent") }},
		"AppArmor, unconfined":            {change: label("unconfined\n")},
		"AppArmor, unconfined profile":    {change: label("orders (unconfined)\n")},
		"AppArmor, complain mode":         {change: label("orders (complain)\n")},
		"AppArmor, enforced":              {change: label("orders (enforce)\n"), reason: confined},
		"AppArmor, named like a mode":     {change: label("unconfined (enforce)\n"), reason: confined},
		"AppArmor, several profiles":      {change: label("orders//&unconfined (mixed)\n"), reason: confined},
		"SELinux, no policy of its own":   {change: label("system_u:system_r:unconfined_service_t:s0\x00")},
		"SELinux, session of a user":      {change: label("unconfined_u:unconfined_r:unconfined_t:s0-s0:c0.c1023\x00")},
		"SELinux, domain with a policy":   {change: label("system_u:system_r:tomcat_t:s0\x00"), reason: confined},
		"SELinux, only the user is known": {change: label("unconfined_u:system_r:tomcat_t:s0\x00"), reason: confined},
		"another module":                  {change: label("_"), reason: confined},
		"same profile as the helper": {change: func(r fakeproc.Root) {
			label("container (enforce)\n")(r)
			r.Write("self/attr/current", "container (enforce)\n")
		}},
		"no label, like the helper": {
			change: func(r fakeproc.Root) {
				label("")(r)
				r.Write("self/attr/current", "")
			},
			reason: confined,
		},
		"other profile than the helper": {
			change: func(r fakeproc.Root) {
				label("orders (enforce)\n")(r)
				r.Write("self/attr/current", "container (enforce)\n")
			},
			reason: confined,
		},
		"no label": {change: label(""), reason: confined},
		"unreadable label": {
			change: func(r fakeproc.Root) { r.Link(req.PID, "attr/current", r.Dir) },
			reason: confined,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newTarget(t)
			test.change(r)
			running := req
			running.Running = true
			require.NoError(t, checkRequested(r.Dir, running))
			err := checkRequested(r.Dir, req)
			if test.reason == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, protocol.RefusalDetail(test.reason))
		})
	}
}

// Such a JVM can still start with the launch option.
func TestCheckDisabledAttachment(t *testing.T) {
	r, req := newTarget(t), testRequest()
	r.WriteOf(req.PID, "cmdline", "java\x00-XX:+DisableAttachMechanism\x00-jar\x00orders.jar\x00")
	require.NoError(t, checkRequested(r.Dir, req))
	req.Running = true
	require.EqualError(t, checkRequested(r.Dir, req), "JVM launch disallows attachment or agent loading")
}

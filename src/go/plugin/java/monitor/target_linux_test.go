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
			for _, check := range []func(string, protocol.Request) error{checkTarget, checkAttachable} {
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

// Such a JVM can still start with the launch option.
func TestCheckDisabledAttachment(t *testing.T) {
	r, req := newTarget(t), testRequest()
	r.WriteOf(req.PID, "cmdline", "java\x00-XX:+DisableAttachMechanism\x00-jar\x00orders.jar\x00")
	require.NoError(t, checkTarget(r.Dir, req))
	require.EqualError(t, checkAttachable(r.Dir, req), "JVM launch disallows attachment or agent loading")
}

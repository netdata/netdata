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
	const changed = "Process identity changed"
	req := testRequest()
	tests := map[string]struct {
		process func(r fakeproc.Root)
		request func(*protocol.AttachRequest)
		wantErr string
	}{
		"eligible": {},
		"other executable started as java": {
			process: func(r fakeproc.Root) { r.Link(req.PID, "exe", "/usr/bin/sleep") },
			wantErr: "Unsupported Java executable",
		},
		"bundled runtime": {
			process: func(r fakeproc.Root) { r.Link(req.PID, "exe", jvm.BundledJava()) },
			wantErr: "Unsupported Java executable",
		},
		"replaced executable": {
			process: func(r fakeproc.Root) { r.Link(req.PID, "exe", "/usr/bin/java (deleted)") },
			wantErr: "Java executable has been replaced",
		},
		"different PID namespace": {
			process: func(r fakeproc.Root) { r.WriteOf(req.PID, "ns/pid", "") },
			wantErr: "Different pid namespace is unsupported",
		},
		"different user namespace": {
			process: func(r fakeproc.Root) { r.WriteOf(req.PID, "ns/user", "") },
			wantErr: "Different user namespace is unsupported",
		},
		"different network namespace": {
			process: func(r fakeproc.Root) { r.WriteOf(req.PID, "ns/net", "") },
			wantErr: "Different net namespace is unsupported",
		},
		"different root filesystem": {
			process: func(r fakeproc.Root) { r.Link(req.PID, "root", t.TempDir()) },
			wantErr: "Different root filesystem is unsupported",
		},
		"ineligible": {
			process: func(r fakeproc.Root) {
				r.WriteOf(req.PID, "cmdline", "java\x00-Dotel.x=y\x00-jar\x00orders.jar\x00")
			},
			wantErr: "Existing instrumentation or OpenTelemetry configuration",
		},
		"attachment disabled": {
			process: func(r fakeproc.Root) {
				r.WriteOf(req.PID, "cmdline", "java\x00-XX:+DisableAttachMechanism\x00-jar\x00orders.jar\x00")
			},
			wantErr: "JVM launch disallows attachment or agent loading",
		},
		"exited":          {process: func(r fakeproc.Root) { r.WriteOf(req.PID, "stat", "") }, wantErr: changed},
		"reused PID":      {request: func(r *protocol.AttachRequest) { r.StartTime++ }, wantErr: changed},
		"other user":      {request: func(r *protocol.AttachRequest) { r.UID++ }, wantErr: changed},
		"other group":     {request: func(r *protocol.AttachRequest) { r.GID++ }, wantErr: changed},
		"other program":   {request: func(r *protocol.AttachRequest) { r.JAR = "billing.jar" }, wantErr: changed},
		"no such process": {request: func(r *protocol.AttachRequest) { r.PID++ }, wantErr: "Cannot inspect Java executable"},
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
			err := checkTarget(r.Dir, req)
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, test.wantErr)
		})
	}
}

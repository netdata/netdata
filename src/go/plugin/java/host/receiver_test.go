// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestReceiverRecognizesJVM(t *testing.T) {
	accept := func(*fakehost.Host, *Host) {}
	for name, test := range map[string]struct {
		process string
		account uint32
		change  func(*fakehost.Host, *Host)
		// jobs replaces the job that collects from the JVM.
		jobs func(*Host)
		ok   bool
	}{
		"marked JVM of the account": {process: fakehost.Instance, account: fakehost.Account, change: accept, ok: true},
		"another account":           {process: fakehost.Instance, account: fakehost.Account + 1, change: accept},
		"root":                      {process: fakehost.Instance, account: 0, change: accept},
		"no process":                {account: fakehost.Account, change: accept},
		"malformed process":         {process: "8388608:012345", account: fakehost.Account, change: accept},
		"another start time":        {process: "8388608:12346", account: fakehost.Account, change: accept},
		"another process":           {process: "8388609:12345", account: fakehost.Account, change: accept},
		"exited": {process: fakehost.Instance, account: fakehost.Account, change: func(f *fakehost.Host, _ *Host) {
			f.Proc.Remove(f.JVM.PID)
		}},
		"reused PID": {process: fakehost.Instance, account: fakehost.Account, change: func(f *fakehost.Host, _ *Host) {
			f.Proc.WriteOf(f.JVM.PID, "stat", fakeproc.Stat("java", "S", 12399))
		}},
		"mixed credentials": {process: fakehost.Instance, account: fakehost.Account, change: func(f *fakehost.Host, _ *Host) {
			f.Proc.WriteOf(f.JVM.PID, "status", "Uid:\t1001\t1001\t1001\t0\nGid:\t1\t1\t1\t1\nNSpid:\t42\n")
		}},
		"no marker": {process: fakehost.Instance, account: fakehost.Account, change: func(f *fakehost.Host, _ *Host) {
			require.NoError(t, os.RemoveAll(f.Markers))
		}},
		"unreadable marker": {process: fakehost.Instance, account: fakehost.Account, change: func(f *fakehost.Host, h *Host) {
			h.sys.MarkerDir = f.Proc.Dir + "/uptime"
		}},
		"no job": {process: fakehost.Instance, account: fakehost.Account, change: accept, jobs: func(*Host) {}},
		"job never loads": {process: fakehost.Instance, account: fakehost.Account, change: accept, jobs: func(h *Host) {
			enroll(h, checkout, LoadNever)
		}},
		"only another application": {process: fakehost.Instance, account: fakehost.Account, change: accept, jobs: func(h *Host) {
			enroll(h, jvm.Application{Name: "checkout", Service: "other"}, LoadRuntime)
			enroll(h, jvm.Application{Name: "checkout", Account: "checkout"}, LoadRuntime)
			enroll(h, jvm.Application{Name: "other", Service: "checkout"}, LoadRuntime)
		}},
		"unsupported": {process: fakehost.Instance, account: fakehost.Account, change: func(f *fakehost.Host, _ *Host) {
			f.Proc.WriteOf(f.JVM.PID, "cmdline", "java\x00-javaagent:/x.jar\x00-jar\x00/srv/"+fakehost.JAR+"\x00")
		}},
		"unknown JAR": {process: fakehost.Instance, account: fakehost.Account, change: func(f *fakehost.Host, _ *Host) {
			f.Proc.WriteOf(f.JVM.PID, "cmdline", "java\x00-cp\x00/x\x00Main\x00")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			f.Load(f.JVM.ID)
			if test.jobs == nil {
				enroll(h, checkout, LoadRuntime)
			} else {
				test.jobs(h)
			}
			test.change(f, h)
			body := &countingReader{}
			req := httptest.NewRequest(http.MethodPost, protocol.MetricsPath, body)
			req.Header.Set("Content-Type", contentTypeProtobuf)
			req.Header.Set("x-netdata-java-process", test.process)
			w := httptest.NewRecorder()
			h.handleExport(w, req.WithContext(withAccount(t.Context(), &accountConn{
				account: test.account,
			})))

			assert.Equal(t, test.ok, h.collector(f.JVM.ID) != nil)
			if test.ok {
				assert.Equal(t, http.StatusOK, w.Code)
				assert.NotZero(t, body.reads)
				return
			}
			assert.Equal(t, http.StatusForbidden, w.Code)
			assert.Equal(t, "close", w.Header().Get("Connection"))
			assert.Zero(t, body.reads, "refuse before reading the export")
		})
	}
}

// An admission does not outlive the evidence for it.
func TestReceiverChecksEveryExport(t *testing.T) {
	for name, test := range map[string]struct {
		account uint32
		change  func(*fakehost.Host)
		want    int
	}{
		"unchanged":       {account: fakehost.Account, change: func(*fakehost.Host) {}, want: http.StatusOK},
		"another account": {account: fakehost.Account + 1, change: func(*fakehost.Host) {}, want: http.StatusForbidden},
		"changed credentials": {account: fakehost.Account, want: http.StatusForbidden, change: func(f *fakehost.Host) {
			f.Proc.WriteOf(f.JVM.PID, "status", "Uid:\t1001\t1001\t1001\t0\nGid:\t1\t1\t1\t1\nNSpid:\t42\n")
		}},
		"PID reused by the same account": {account: fakehost.Account, want: http.StatusForbidden, change: func(f *fakehost.Host) {
			f.Proc.WriteOf(f.JVM.PID, "stat", fakeproc.Stat("java", "S", f.JVM.StartTime+1))
		}},
		"exited": {account: fakehost.Account, want: http.StatusForbidden, change: func(f *fakehost.Host) { f.Proc.Remove(f.JVM.PID) }},
		"no marker": {account: fakehost.Account, want: http.StatusForbidden, change: func(f *fakehost.Host) {
			require.NoError(t, os.RemoveAll(f.Markers))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			f.Load(f.JVM.ID)
			enroll(h, checkout, LoadRuntime)
			body := fakehost.EncodeExport(t, readExport(t))
			require.Equal(t, http.StatusOK, sendExport(t, h, fakehost.Account, fakehost.Instance, body).Code)
			test.change(f)
			assert.Equal(t, test.want, sendExport(t, h, test.account, fakehost.Instance, body).Code)
		})
	}
}

func TestReceiverRefusesJVMRevokedWhileReading(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	reg := enroll(h, checkout, LoadRuntime)
	body := &countingReader{
		onRead: func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			reg.revoke(fakehost.Instance)
		},
	}
	req := httptest.NewRequest(http.MethodPost, protocol.MetricsPath, body)
	req.Header.Set("Content-Type", contentTypeProtobuf)
	req.Header.Set("x-netdata-java-process", fakehost.Instance)
	w := httptest.NewRecorder()
	h.handleExport(w, req.WithContext(withAccount(t.Context(), &accountConn{
		account: fakehost.Account,
	})))
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.False(t, reg.ingress.Admitted(fakehost.Instance))
}

func TestReceiverRefusesBeforeBody(t *testing.T) {
	f, h := newHost(t)
	f.Outcome = protocol.Blocked
	// Another JVM of the account is monitored, so the connection itself is accepted.
	other := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.JAR)
	f.Proc.Add(other)
	f.Load(other.ID)
	register(t, h, checkout, LoadRuntime)
	conn, err := net.Dial("tcp4", f.Address())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = fmt.Fprintf(conn, "POST /v1/metrics HTTP/1.1\r\nHost: localhost\r\nContent-Length: 300000\r\n"+
		"Content-Type: application/x-protobuf\r\nx-netdata-java-process: %s\r\n\r\n", fakehost.Instance)
	require.NoError(t, err)
	replies := bufio.NewReader(conn)
	resp, err := http.ReadResponse(replies, nil)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	_, err = replies.ReadByte()
	require.ErrorIs(t, err, io.EOF)
}

// Every job gets the exports of its own application only.
func TestExportsReachTheirOwnJob(t *testing.T) {
	f, h := newHost(t)
	now := time.Now()
	h.sys.Now = func() time.Time { return now }
	orders := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "orders.jar")
	f.Proc.Add(orders)
	billing := fakeproc.JVM(fakeproc.PID+2, fakehost.Account, "billing.jar")
	f.Proc.Add(billing)
	jobs := map[procfs.ID]*Registration{
		f.JVM.ID:   enroll(h, checkout, LoadRuntime),
		orders.ID:  enroll(h, orders.Application, LoadRuntime),
		billing.ID: enroll(h, billing.Application, LoadNever),
	}
	for id := range jobs {
		f.Load(id)
	}
	export := readExport(t)
	for _, listed := range []bool{false, true} {
		if listed {
			h.refresh(t.Context())
		}
		now = now.Add(time.Second)
		fakehost.StampExport(export, now)
		body := fakehost.EncodeExport(t, export)
		for id, reg := range jobs {
			want := http.StatusOK
			if id == billing.ID {
				want = http.StatusForbidden
			}
			require.Equal(t, want, sendExport(t, h, fakehost.Account, id.String(), body).Code)
			for other, reg := range jobs {
				exports := reg.Collect().Exports
				if other != id || id == billing.ID {
					require.Empty(t, exports)
					continue
				}
				require.Len(t, exports, 1)
				require.Equal(t, id.String(), exports[0].Instance)
				require.Equal(t, reg.application.Name, exports[0].Name)
			}
			require.LessOrEqual(t, len(reg.ingress.Instances()), 1)
		}
	}
	require.Equal(t, []string{statusCollecting, statusCollecting, statusNotMonitored}, statuses(applications(t, h)))
}

// countingReader is an empty request body.
type countingReader struct {
	reads  int
	onRead func()
}

func (r *countingReader) Read([]byte) (int, error) {
	r.reads++
	if r.onRead != nil {
		r.onRead()
	}
	return 0, io.EOF
}

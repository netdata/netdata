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
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestReceiverRecognizesJVM(t *testing.T) {
	accept := func(*fakehost.Host, *Host) {}
	for name, test := range map[string]struct {
		process string
		account uint32
		change  func(*fakehost.Host, *Host)
		// excluded is set when the job does not select the JVM.
		excluded bool
		ok       bool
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
		"excluded": {process: fakehost.Instance, account: fakehost.Account, change: accept, excluded: true},
		"unsupported": {process: fakehost.Instance, account: fakehost.Account, change: func(f *fakehost.Host, _ *Host) {
			f.Proc.WriteOf(f.JVM.PID, "cmdline", "java\x00-cp\x00/x\x00Main\x00")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f, h := newHost(t)
			f.Load(f.JVM.ID)
			reg := enroll(h, func(string) bool { return !test.excluded })
			test.change(f, h)
			body := &countingReader{}
			req := httptest.NewRequest(http.MethodPost, protocol.MetricsPath, body)
			req.Header.Set("Content-Type", contentTypeProtobuf)
			req.Header.Set("x-netdata-java-process", test.process)
			w := httptest.NewRecorder()
			reg.handleExport(w, req.WithContext(withAccount(t.Context(), &accountConn{
				account: test.account,
			})))

			assert.Equal(t, test.ok, reg.ingress.Admitted(fakehost.Instance))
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
			reg := enroll(h, everything)
			body := fakehost.EncodeExport(t, readExport(t))
			require.Equal(t, http.StatusOK, sendExport(t, reg, fakehost.Account, fakehost.Instance, body).Code)
			test.change(f)
			assert.Equal(t, test.want, sendExport(t, reg, test.account, fakehost.Instance, body).Code)
		})
	}
}

func TestReceiverRefusesJVMRevokedWhileReading(t *testing.T) {
	f, h := newHost(t)
	f.Load(f.JVM.ID)
	reg := enroll(h, everything)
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
	reg.handleExport(w, req.WithContext(withAccount(t.Context(), &accountConn{
		account: fakehost.Account,
	})))
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.False(t, reg.ingress.Admitted(fakehost.Instance))
}

func TestReceiverRefusesBeforeBody(t *testing.T) {
	f, h := newHost(t)
	f.Outcome = protocol.Blocked
	// Another JVM of the account is monitored, so the connection itself is accepted.
	other := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, fakehost.Application)
	f.Proc.Add(other)
	f.Load(other.ID)
	register(t, h, everything)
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

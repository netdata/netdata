// SPDX-License-Identifier: GPL-3.0-or-later

package java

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

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestReceiverRecognizesJVM(t *testing.T) {
	accept := func(*host, *Collector) {}
	for name, test := range map[string]struct {
		process string
		account uint32
		change  func(*host, *Collector)
		ok      bool
	}{
		"marked JVM of the account": {process: testInstance, account: testAccount, change: accept, ok: true},
		"another account":           {process: testInstance, account: testAccount + 1, change: accept},
		"root":                      {process: testInstance, account: 0, change: accept},
		"no process":                {account: testAccount, change: accept},
		"malformed process":         {process: "8388608:012345", account: testAccount, change: accept},
		"another start time":        {process: "8388608:12346", account: testAccount, change: accept},
		"another process":           {process: "8388609:12345", account: testAccount, change: accept},
		"exited": {process: testInstance, account: testAccount, change: func(h *host, _ *Collector) {
			h.proc.Remove(h.jvm.PID)
		}},
		"reused PID": {process: testInstance, account: testAccount, change: func(h *host, _ *Collector) {
			h.proc.WriteOf(h.jvm.PID, "stat", fakeproc.Stat("java", "S", 12399))
		}},
		"mixed credentials": {process: testInstance, account: testAccount, change: func(h *host, _ *Collector) {
			h.proc.WriteOf(h.jvm.PID, "status", "Uid:\t1001\t1001\t1001\t0\nGid:\t1\t1\t1\t1\nNSpid:\t42\n")
		}},
		"no marker": {process: testInstance, account: testAccount, change: func(h *host, _ *Collector) {
			require.NoError(h.t, os.RemoveAll(h.markers))
		}},
		"unreadable marker": {process: testInstance, account: testAccount, change: func(h *host, c *Collector) {
			c.markerDir = h.proc.Dir + "/uptime"
		}},
		"excluded": {process: testInstance, account: testAccount, change: func(_ *host, c *Collector) {
			c.Include = "!" + testApplication + " *"
			require.NoError(t, c.Init(t.Context()))
		}},
		"unsupported": {process: testInstance, account: testAccount, change: func(h *host, _ *Collector) {
			h.proc.WriteOf(h.jvm.PID, "cmdline", "java\x00-cp\x00/x\x00Main\x00")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.load(h.jvm.ID)
			c := h.collector()
			test.change(h, c)
			body := &countingReader{}
			req := httptest.NewRequest(http.MethodPost, protocol.MetricsPath, body)
			req.Header.Set("Content-Type", contentTypeProtobuf)
			req.Header.Set("x-netdata-java-process", test.process)
			w := httptest.NewRecorder()
			c.handleExport(w, req.WithContext(withAccount(t.Context(), &accountConn{account: test.account})))

			assert.Equal(t, test.ok, c.ingress.Admitted(testInstance))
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
		change  func(h *host)
		want    int
	}{
		"unchanged":       {account: testAccount, change: func(*host) {}, want: http.StatusOK},
		"another account": {account: testAccount + 1, change: func(*host) {}, want: http.StatusForbidden},
		"changed credentials": {account: testAccount, want: http.StatusForbidden, change: func(h *host) {
			h.proc.WriteOf(h.jvm.PID, "status", "Uid:\t1001\t1001\t1001\t0\nGid:\t1\t1\t1\t1\nNSpid:\t42\n")
		}},
		"PID reused by the same account": {account: testAccount, want: http.StatusForbidden, change: func(h *host) {
			h.proc.WriteOf(h.jvm.PID, "stat", fakeproc.Stat("java", "S", h.jvm.StartTime+1))
		}},
		"exited": {account: testAccount, want: http.StatusForbidden, change: func(h *host) { h.proc.Remove(h.jvm.PID) }},
		"no marker": {account: testAccount, want: http.StatusForbidden, change: func(h *host) {
			require.NoError(h.t, os.RemoveAll(h.markers))
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.load(h.jvm.ID)
			c := h.collector()
			body := encodeExport(t, readExport(t))
			require.Equal(t, http.StatusOK, sendExport(t, c, testAccount, testInstance, body).Code)
			test.change(h)
			assert.Equal(t, test.want, sendExport(t, c, test.account, testInstance, body).Code)
		})
	}
}

func TestReceiverRefusesJVMRevokedWhileReading(t *testing.T) {
	h := newHost(t)
	h.load(h.jvm.ID)
	c := h.collector()
	body := &countingReader{
		onRead: func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.revoke(h.jvm.ID)
		},
	}
	req := httptest.NewRequest(http.MethodPost, protocol.MetricsPath, body)
	req.Header.Set("Content-Type", contentTypeProtobuf)
	req.Header.Set("x-netdata-java-process", testInstance)
	w := httptest.NewRecorder()
	c.handleExport(w, req.WithContext(withAccount(t.Context(), &accountConn{account: testAccount})))
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.False(t, c.ingress.Admitted(testInstance))
}

func TestReceiverRefusesBeforeBody(t *testing.T) {
	h := newHost(t)
	h.outcome = protocol.Blocked
	// Another JVM of the account is monitored, so the connection itself is accepted.
	other := fakeproc.JVM(fakeproc.PID+1, testAccount, testApplication)
	h.proc.Add(other)
	h.load(other.ID)
	h.start()
	conn, err := net.Dial("tcp4", h.address)
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
	_, err = fmt.Fprintf(conn, "POST /v1/metrics HTTP/1.1\r\nHost: localhost\r\nContent-Length: 300000\r\n"+
		"Content-Type: application/x-protobuf\r\nx-netdata-java-process: %s\r\n\r\n", testInstance)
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

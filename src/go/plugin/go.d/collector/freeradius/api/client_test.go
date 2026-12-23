// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"runtime"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"layeh.com/radius"
	"layeh.com/radius/rfc2865"
	"layeh.com/radius/rfc2869"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

const testSecret = "test-secret"

func TestClient_Status(t *testing.T) {
	want := &Status{
		Server: Traffic{
			AccessRequests:        128,
			AccessAccepts:         129,
			AccessRejects:         130,
			AccessChallenges:      131,
			AuthResponses:         132,
			AuthDuplicateRequests: 133,
			AuthMalformedRequests: 134,
			AuthInvalidRequests:   135,
			AuthDroppedRequests:   136,
			AuthUnknownTypes:      137,
			AccountingRequests:    148,
			AccountingResponses:   149,
			AcctDuplicateRequests: 150,
			AcctMalformedRequests: 151,
			AcctInvalidRequests:   152,
			AcctDroppedRequests:   153,
			AcctUnknownTypes:      154,
		},
		Proxy: Traffic{
			AccessRequests:        138,
			AccessAccepts:         139,
			AccessRejects:         140,
			AccessChallenges:      141,
			AuthResponses:         142,
			AuthDuplicateRequests: 143,
			AuthMalformedRequests: 144,
			AuthInvalidRequests:   145,
			AuthDroppedRequests:   146,
			AuthUnknownTypes:      147,
			AccountingRequests:    155,
			AccountingResponses:   156,
			AcctDuplicateRequests: 157,
			AcctMalformedRequests: 158,
			AcctInvalidRequests:   159,
			AcctDroppedRequests:   160,
			AcctUnknownTypes:      161,
		},
	}

	requests := make(chan *radius.Packet, 1)
	client := newTestClient(t, func(req *radius.Packet) *radius.Packet {
		requests <- req
		resp := req.Response(radius.CodeAccessAccept)
		addStatistics(t, resp, func(typ byte) uint32 { return uint32(typ) })
		return resp
	})

	status, err := client.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, want, status)

	req := <-requests
	assert.Equal(t, radius.CodeStatusServer, req.Code)
	// Vendor 11344 (FreeRADIUS), attribute 127 (Statistics-Type), length 6, value 31 (All).
	wantStatisticsType := radius.Attribute{0x00, 0x00, 0x2c, 0x50, 127, 6, 0, 0, 0, 31}
	assert.Equal(t, wantStatisticsType, req.Get(rfc2865.VendorSpecific_Type))
	assertMessageAuthenticator(t, req)
}

func TestClient_StatusWithoutTraffic(t *testing.T) {
	client := newTestClient(t, func(req *radius.Packet) *radius.Packet {
		resp := req.Response(radius.CodeAccessAccept)
		addStatistics(t, resp, func(byte) uint32 { return 0 })
		return resp
	})

	status, err := client.Status(t.Context())
	require.NoError(t, err)
	assert.Equal(t, &Status{}, status)
}

func TestClient_StatusResendsLostRequest(t *testing.T) {
	var requests atomic.Int32
	client := newTestClient(t, func(req *radius.Packet) *radius.Packet {
		if requests.Add(1) == 1 {
			return nil
		}
		resp := req.Response(radius.CodeAccessAccept)
		addStatistics(t, resp, func(byte) uint32 { return 0 })
		return resp
	})

	_, err := client.Status(t.Context())
	require.NoError(t, err)
	assert.EqualValues(t, 2, requests.Load())
}

func TestClient_StatusErrors(t *testing.T) {
	tests := map[string]struct {
		respond    func(req *radius.Packet) *radius.Packet
		wantPublic string
	}{
		"no response": {
			respond:    func(*radius.Packet) *radius.Packet { return nil },
			wantPublic: "no response to the status request",
		},
		"response signed with another secret": {
			respond: func(req *radius.Packet) *radius.Packet {
				resp := req.Response(radius.CodeAccessAccept)
				resp.Secret = []byte("another-secret")
				return resp
			},
			wantPublic: "no response to the status request",
		},
		"request rejected": {
			respond: func(req *radius.Packet) *radius.Packet {
				return req.Response(radius.CodeAccessReject)
			},
			wantPublic: "the server answered the status request with Access-Reject, expected Access-Accept",
		},
		"response without statistics": {
			respond: func(req *radius.Packet) *radius.Packet {
				return req.Response(radius.CodeAccessAccept)
			},
			wantPublic: "the response to the status request has no FreeRADIUS statistics",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := newTestClient(t, test.respond)
			client.timeout = 200 * time.Millisecond

			status, err := client.Status(t.Context())

			assert.Nil(t, status)
			require.Error(t, err)
			public, ok := dyncfg.PublicMessage(err)
			require.True(t, ok, "%v has no public message", err)
			assert.Equal(t, test.wantPublic, public)
		})
	}
}

func TestClient_StatusConnectionRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Go does not report refused UDP requests on Windows")
	}

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	port := conn.LocalAddr().(*net.UDPAddr).Port
	require.NoError(t, conn.Close())

	client := New(Config{Address: "127.0.0.1", Port: port, Secret: testSecret, Timeout: 5 * time.Second})
	_, err = client.Status(t.Context())

	public, ok := dyncfg.PublicMessage(err)
	require.True(t, ok, "%v has no public message", err)
	assert.Equal(t, "the status request failed: connection refused", public)
}

func TestClient_ExplainExchangeError(t *testing.T) {
	tests := map[string]struct {
		err        error
		wantPublic string
	}{
		"host unreachable": {
			err:        &net.OpError{Op: "read", Net: "udp", Err: os.NewSyscallError("read", syscall.EHOSTUNREACH)},
			wantPublic: "the status request failed: the server is unreachable",
		},
		"network unreachable": {
			err:        &net.OpError{Op: "dial", Net: "udp", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)},
			wantPublic: "the status request failed: the server is unreachable",
		},
		"unknown host": {
			err: &net.OpError{
				Op:  "dial",
				Net: "udp",
				Err: &net.DNSError{Err: "no such host", Name: "radius.example", IsNotFound: true},
			},
			wantPublic: "the status request failed: cannot resolve the host name",
		},
		"unknown cause": {
			err: errors.New("other failure"),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := New(Config{}).explainExchangeError(test.err)

			require.ErrorIs(t, err, test.err)
			assert.ErrorContains(t, err, test.err.Error())
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)
		})
	}
}

func TestClient_StatusCancellation(t *testing.T) {
	received := make(chan struct{}, 1)
	client := newTestClient(t, func(*radius.Packet) *radius.Packet {
		received <- struct{}{}
		return nil
	})
	client.timeout = time.Minute

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		<-received
		cancel()
	}()

	_, err := client.Status(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

// newTestClient returns a client of a local RADIUS server that sends what respond returns, or nothing for nil.
func newTestClient(t *testing.T, respond func(req *radius.Packet) *radius.Packet) *Client {
	t.Helper()

	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)

	server := &radius.PacketServer{
		SecretSource: radius.StaticSecretSource([]byte(testSecret)),
		Handler: radius.HandlerFunc(func(w radius.ResponseWriter, r *radius.Request) {
			if resp := respond(r.Packet); resp != nil {
				_ = w.Write(resp)
			}
		}),
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = server.Serve(conn)
	}()
	t.Cleanup(func() {
		_ = server.Shutdown(context.Background())
		<-done
	})

	addr := conn.LocalAddr().(*net.UDPAddr)
	return New(Config{Address: addr.IP.String(), Port: addr.Port, Secret: testSecret, Timeout: 5 * time.Second})
}

// addStatistics adds the attributes FreeRADIUS-Total-Access-Requests (128) to FreeRADIUS-Total-Proxy-Acct-Unknown-Types
// (161) by their number in the FreeRADIUS dictionary.
func addStatistics(t *testing.T, resp *radius.Packet, value func(typ byte) uint32) {
	t.Helper()

	const freeRADIUSVendorID = 11344
	for typ := byte(128); typ <= 161; typ++ {
		attr := binary.BigEndian.AppendUint32([]byte{typ, 6}, value(typ))
		vsa, err := radius.NewVendorSpecific(freeRADIUSVendorID, attr)
		if !assert.NoError(t, err) {
			return
		}
		resp.Add(rfc2865.VendorSpecific_Type, vsa)
	}
}

// assertMessageAuthenticator checks the attribute as a server does: its value is the HMAC-MD5 of the packet with the
// attribute set to zeros.
func assertMessageAuthenticator(t *testing.T, packet *radius.Packet) {
	t.Helper()

	got := bytes.Clone(rfc2869.MessageAuthenticator_Get(packet))
	require.NoError(t, rfc2869.MessageAuthenticator_Set(packet, make([]byte, 16)))
	data, err := packet.Encode()
	require.NoError(t, err)
	mac := hmac.New(md5.New, []byte(testSecret))
	_, _ = mac.Write(data)
	assert.Equal(t, mac.Sum(nil), got)
}

// SPDX-License-Identifier: GPL-3.0-or-later

package wmiquery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"syscall"
	"testing"

	"github.com/oiweiwei/go-msrpc/dcerpc"
	"github.com/oiweiwei/go-msrpc/msrpc/dcom/wmi"
	"github.com/oiweiwei/go-msrpc/msrpc/erref/hresult"
	wmistatus "github.com/oiweiwei/go-msrpc/msrpc/erref/wmi"
	"github.com/stretchr/testify/assert"
)

func TestSafeMessageRedactsRawErrors(t *testing.T) {
	ctx := t.Context()
	raw := fmt.Errorf("untrusted detail: %w", &net.DNSError{
		Err:  "synthetic secret",
		Name: "private-name",
	})
	assert.Empty(t, SafeMessage(raw))
	assert.Equal(t, "bind: could not resolve the WMI host", SafeMessage(rpcFailure(ctx, "NTLM", "bind", raw)))
	assert.Equal(t, "bind: connection refused",
		SafeMessage(rpcFailure(ctx, "NTLM", "bind", fmt.Errorf("untrusted detail: %w", syscall.ECONNREFUSED))))
	assert.Equal(
		t,
		"open namespace: RPC_E_ACCESS_DENIED (0x8001011b)",
		SafeMessage(
			rpcFailure(ctx, "NTLM", "open namespace", fmt.Errorf("untrusted detail: %w", hresult.RpcEAccessDenied)),
		),
	)
	rejection := &dcerpc.Result{
		DefResult:      dcerpc.ProviderRejection,
		ProviderReason: dcerpc.AbstractSyntaxNotSupported,
	}
	assert.Equal(
		t,
		"read results: provider_rejection: abstract syntax not supported",
		SafeMessage(rpcFailure(ctx, "NTLM", "read results", fmt.Errorf("untrusted detail: %w", rejection))),
	)
	assert.Equal(t, "bind: RPC failed", SafeMessage(rpcFailure(ctx, "NTLM", "bind", errors.New("synthetic secret"))))
	assert.Equal(
		t,
		"WMI collection timed out",
		SafeMessage(fmt.Errorf("untrusted detail: %w", context.DeadlineExceeded)),
	)
}

// TestNetworkFailure checks that connection failures are named the same way
// on every platform, whether Go or the Windows error code reports them.
func TestNetworkFailure(t *testing.T) {
	// connectFailure is the error net.Dial returns when connect fails.
	connectFailure := func(errno syscall.Errno) error {
		return &net.OpError{
			Op:  "dial",
			Net: "tcp",
			Err: os.NewSyscallError("connectex", errno),
		}
	}
	deadline := &net.OpError{
		Op:  "dial",
		Net: "tcp",
		Err: os.ErrDeadlineExceeded,
	}
	unresolved := &net.DNSError{
		Err:  "no such host",
		Name: "host.example.com",
	}
	tests := map[string]struct {
		err  error
		want string
	}{
		"deadline":                    {err: deadline, want: "network request timed out"},
		"Windows connect timeout":     {err: connectFailure(10060), want: "network request timed out"},
		"unresolved name":             {err: unresolved, want: "could not resolve the WMI host"},
		"refused":                     {err: connectFailure(syscall.ECONNREFUSED), want: "connection refused"},
		"Windows refused":             {err: connectFailure(10061), want: "connection refused"},
		"host unreachable":            {err: connectFailure(syscall.EHOSTUNREACH), want: "host or network unreachable"},
		"network unreachable":         {err: connectFailure(syscall.ENETUNREACH), want: "host or network unreachable"},
		"Windows host unreachable":    {err: connectFailure(10065), want: "host or network unreachable"},
		"Windows network unreachable": {err: connectFailure(10051), want: "host or network unreachable"},
		"other":                       {err: errors.New("synthetic failure")},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, networkFailure(fmt.Errorf("untrusted detail: %w", tc.err)))
		})
	}
}

// TestMissingClass checks that only WBEM_E_INVALID_CLASS marks a missing
// class, whether a page status or an RPC fault carries it, and that the
// marker keeps the diagnostic text.
func TestMissingClass(t *testing.T) {
	ctx := t.Context()
	invalidClass := uint32(wmi.StatusInvalidClass)
	tests := map[string]struct {
		err         error
		wantMessage string
		wantMissing bool
	}{
		"invalid class status": {
			err:         statusError("read WMI query results", invalidClass),
			wantMessage: "read WMI query results: StatusInvalidClass (0x80041010)",
			wantMissing: true,
		},
		"invalid class RPC fault": {
			err: rpcFailure(
				ctx,
				"NTLM",
				"execute WMI query",
				fmt.Errorf("wrapped: %w", wmistatus.FromCode(int32(invalidClass))),
			),
			wantMessage: "execute WMI query: StatusInvalidClass (0x80041010)",
			wantMissing: true,
		},
		"invalid query status": {
			err:         statusError("read WMI query results", uint32(wmi.StatusInvalidQuery)),
			wantMessage: "read WMI query results: StatusInvalidQuery (0x80041017)",
		},
		"access denied": {
			err:         statusError("read WMI query results", uint32(wmi.StatusAccessDenied)),
			wantMessage: "read WMI query results: StatusAccessDenied (0x80041003)",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.wantMessage, SafeMessage(tc.err))
			assert.Equal(t, tc.wantMissing, MissingClass(tc.err))
			assert.False(t, SessionFailed(tc.err))
		})
	}
}

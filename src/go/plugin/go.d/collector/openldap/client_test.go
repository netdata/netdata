// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

func TestLDAPClient_ServerResults(t *testing.T) {
	const (
		success            = 0
		noSuchObject       = 32
		invalidCredentials = 49
		unwillingToPerform = 53
	)
	tests := map[string]struct {
		noPassword bool
		replies    [][]byte
		wantErr    string
		wantPublic string
	}{
		"success": {
			replies: [][]byte{bindReply(success, ""), searchDoneReply(success, "")},
		},
		"success without a password": {
			noPassword: true,
			replies:    [][]byte{bindReply(success, ""), searchDoneReply(success, "")},
		},
		"rejected bind": {
			replies:    [][]byte{bindReply(invalidCredentials, "")},
			wantErr:    `bind: LDAP result code 49 "Invalid Credentials"`,
			wantPublic: `bind: LDAP result code 49 "Invalid Credentials"`,
		},
		"the text of the server is not public": {
			replies:    [][]byte{bindReply(unwillingToPerform, "text of the server")},
			wantErr:    `bind: LDAP result code 53 "Unwilling To Perform": text of the server`,
			wantPublic: `bind: LDAP result code 53 "Unwilling To Perform"`,
		},
		"rejected search": {
			replies:    [][]byte{bindReply(success, ""), searchDoneReply(noSuchObject, "")},
			wantErr:    `search cn=Monitor: LDAP result code 32 "No Such Object"`,
			wantPublic: `search cn=Monitor: LDAP result code 32 "No Such Object"`,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := serveReplies(t, test.replies...)
			cfg := newClientConfig(server, 5*time.Second)
			if test.noPassword {
				cfg.Password = ""
			}
			err := connectAndSearch(t, cfg)
			select {
			case <-server.disconnected:
			case <-time.After(5 * time.Second):
				t.Error("the client left its connection open")
			}
			if test.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.EqualError(t, err, test.wantErr)
			public, ok := dyncfg.PublicMessage(err)
			assert.True(t, ok)
			assert.Equal(t, test.wantPublic, public)
		})
	}
}

func TestLDAPClient_RequestTimeout(t *testing.T) {
	tests := map[string]struct {
		replies [][]byte
		wantErr string
	}{
		"bind": {
			wantErr: `bind: LDAP Result Code 200 "Network Error": ldap: connection timed out`,
		},
		"search": {
			replies: [][]byte{bindReply(0, "")},
			wantErr: `search cn=Monitor: LDAP Result Code 200 "Network Error": ldap: connection timed out`,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := newClientConfig(serveReplies(t, test.replies...), 250*time.Millisecond)
			errs := make(chan error, 1)
			go func() { errs <- connectAndSearch(t, cfg) }()
			select {
			case err := <-errs:
				require.EqualError(t, err, test.wantErr)
			case <-time.After(5 * time.Second):
				t.Fatal("the client still waits for a reply after its timeout")
			}
		})
	}
}

func newClientConfig(server *fakeServer, timeout time.Duration) Config {
	return Config{
		URL:      "ldap://" + server.address,
		Timeout:  confopt.Duration(timeout),
		Username: "cn=reader",
		Password: "secret",
	}
}

func connectAndSearch(t *testing.T, cfg Config) error {
	t.Helper()
	conn := newLDAPConn(cfg)
	defer conn.disconnect()
	if err := conn.connect(t.Context()); err != nil {
		return err
	}
	_, err := conn.search(counterSearch)
	return err
}

type fakeServer struct {
	address      string
	disconnected chan struct{} // closed when the client has closed its connection
}

// serveReplies answers each request on one connection with the next reply, and does not answer after the last one.
func serveReplies(t *testing.T, replies ...[]byte) *fakeServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	server := &fakeServer{
		address:      ln.Addr().String(),
		disconnected: make(chan struct{}),
	}

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer close(server.disconnected)
		defer func() { _ = conn.Close() }()
		request := make([]byte, 4096)
		for {
			if _, err := conn.Read(request); err != nil {
				return
			}
			if len(replies) > 0 {
				_, _ = conn.Write(replies[0])
				replies = replies[1:]
			}
		}
	}()
	return server
}

// go-ldap numbers its requests from 1: the bind, then the search.
func bindReply(code byte, diagnostic string) []byte { return resultReply(1, 0x61, code, diagnostic) }
func searchDoneReply(code byte, diagnostic string) []byte {
	return resultReply(2, 0x65, code, diagnostic)
}

// resultReply encodes an LDAPMessage with an LDAPResult (RFC 4511, section 4.1.9) shorter than 128 bytes.
func resultReply(messageID, operationTag, code byte, diagnostic string) []byte {
	element := func(tag byte, value ...byte) []byte {
		return append([]byte{tag, byte(len(value))}, value...)
	}
	const integer, octetString, enumerated, sequence = 0x02, 0x04, 0x0a, 0x30

	result := element(enumerated, code)
	result = append(result, element(octetString)...) // matchedDN
	result = append(result, element(octetString, []byte(diagnostic)...)...)
	message := append(element(integer, messageID), element(operationTag, result...)...)
	return element(sequence, message...)
}

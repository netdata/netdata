// SPDX-License-Identifier: GPL-3.0-or-later

package mssqldsn

import (
	"context"
	"database/sql/driver"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	mssqldb "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each bubble also proves that an attempt leaves no blocked goroutine: synctest fails the test otherwise.
func TestConnect_EndsWithContext(t *testing.T) {
	const timeout = 5 * time.Second

	stages := map[string]tdsServer{
		"no answer to the pre-login":       {},
		"no answer in the TLS handshake":   {answers: [][]byte{preloginAnswer(encryptOn)}},
		"no answer to the login":           {answers: [][]byte{preloginAnswer(encryptNotSupported)}},
		"token request does not end":       {answers: [][]byte{preloginAnswer(encryptNotSupported), tokenRequest()}},
		"dial ends later than the context": {dialTime: 2 * timeout},
	}
	ends := map[string]struct {
		context func(context.Context) (context.Context, context.CancelFunc)
		want    error
	}{
		"deadline": {
			context: func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, timeout)
			},
			want: context.DeadlineExceeded,
		},
		"cancellation": {
			context: func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				time.AfterFunc(timeout, cancel)
				return ctx, cancel
			},
			want: context.Canceled,
		},
	}

	for name, server := range stages {
		for endName, end := range ends {
			t.Run(name+", "+endName, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := end.context(t.Context())
					defer cancel()

					start := time.Now()
					_, err := connect(ctx, newTokenConnector(t), server)

					assert.ErrorIs(t, err, end.want)
					assert.Equal(t, max(timeout, server.dialTime), time.Since(start))
				})
			})
		}
	}
}

func TestConnect_ConnectionOutlivesContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		config, err := msdsn.Parse(testDSN)
		require.NoError(t, err)
		server := tdsServer{
			answers: [][]byte{preloginAnswer(encryptNotSupported), loginAnswer(), queryAnswer()},
		}
		ctx, cancel := context.WithCancel(t.Context())

		conn, err := connect(ctx, mssqldb.NewConnectorConfig(config), server)
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		cancel()
		synctest.Wait()

		assert.NoError(t, conn.(driver.Pinger).Ping(t.Context()))
	})
}

const testDSN = "sqlserver://netdata:password@127.0.0.1?encrypt=disable"

// newTokenConnector returns a connector that the server can ask for a token, which it never gets.
func newTokenConnector(t *testing.T) *mssqldb.Connector {
	t.Helper()
	config, err := msdsn.Parse(testDSN)
	require.NoError(t, err)
	connector, err := mssqldb.NewActiveDirectoryTokenConnector(config, mssqldb.FedAuthADALWorkflowMSI,
		func(ctx context.Context, _, _ string) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		})
	require.NoError(t, err)
	return connector
}

// tdsServer answers the first packets of a connection. Then it reads the rest and never answers.
type tdsServer struct {
	dialTime time.Duration
	answers  [][]byte
}

func (s tdsServer) DialContext(context.Context, string, string) (net.Conn, error) {
	time.Sleep(s.dialTime)
	client, server := net.Pipe()
	go s.serve(server)
	return client, nil
}

func (s tdsServer) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	for _, answer := range s.answers {
		header := make([]byte, 8)
		if _, err := io.ReadFull(conn, header); err != nil {
			return
		}
		bodySize := int64(binary.BigEndian.Uint16(header[2:])) - int64(len(header))
		if _, err := io.CopyN(io.Discard, conn, bodySize); err != nil {
			return
		}
		if _, err := conn.Write(answer); err != nil {
			return
		}
	}
	_, _ = io.Copy(io.Discard, conn)
}

// The answers follow the [MS-TDS] specification.

const (
	encryptOn           = 0x01
	encryptNotSupported = 0x02
)

func preloginAnswer(encryption byte) []byte {
	return tdsAnswer(
		0x01, 0, 11, 0, 1, // ENCRYPTION: offset and length of the value
		0x06, 0, 12, 0, 1, // FEDAUTHREQUIRED
		0xff, // end of the options
		encryption,
		0x01,
	)
}

func tokenRequest() []byte {
	return tdsAnswer(
		0xee,       // FEDAUTHINFO
		4, 0, 0, 0, // length
		0, 0, 0, 0, // number of options
	)
}

func loginAnswer() []byte {
	loginAck := []byte{
		0xad,  // LOGINACK
		10, 0, // length
		1, 0x74, 0, 0, 4, // interface and TDS version
		0,          // length of the program name
		0, 0, 0, 0, // program version
	}
	return tdsAnswer(append(loginAck, done()...)...)
}

func queryAnswer() []byte { return tdsAnswer(done()...) }

// done returns a DONE token without flags, command and row count.
func done() []byte { return append([]byte{0xfd}, make([]byte, 12)...) }

func tdsAnswer(body ...byte) []byte {
	header := []byte{0x04, 0x01, 0, byte(8 + len(body)), 0, 0, 0, 0} // type, last packet, size
	return append(header, body...)
}

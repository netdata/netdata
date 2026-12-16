// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	whoisparser "github.com/likexian/whois-parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errUnreachable = errors.New("server is unreachable")

const (
	testDomain = "example.test"

	rootServer      = "whois.iana.org"
	registryServer  = "whois.registry.test"
	registrarServer = "whois.registrar.test"

	recordWithoutDate = "Domain Name: EXAMPLE.TEST\nRegistrar: Example Registrar\n"
)

func TestWhoisClient_ExpirationDate(t *testing.T) {
	date := time.Date(2030, time.March, 4, 10, 20, 30, 0, time.UTC)

	tests := map[string]struct {
		replies     map[string]string
		unreachable string
		resets      string
		want        time.Time
		wantErr     string
	}{
		"registry publishes the date": {
			replies: map[string]string{
				registryServer + " example.test": recordWithDate("2030-03-04T10:20:30Z"),
			},
			want: date,
		},
		"only the registrar publishes the date": {
			replies: map[string]string{
				registryServer + " example.test":  recordWithoutDate + "Registrar WHOIS Server: " + registrarServer + "\n",
				registrarServer + " example.test": recordWithDate("2030-03-04T10:20:30Z"),
			},
			want: date,
		},
		"registry publishes the date, registrar is unreachable": {
			replies: map[string]string{
				registryServer + " example.test": recordWithDate("2030-03-04T10:20:30Z") +
					"Registrar WHOIS Server: " + registrarServer + "\n",
			},
			unreachable: registrarServer,
			want:        date,
		},
		"registry has no date, registrar is unreachable": {
			replies: map[string]string{
				registryServer + " example.test": recordWithoutDate + "Registrar WHOIS Server: " + registrarServer + "\n",
			},
			unreachable: registrarServer,
			wantErr:     errUnreachable.Error(),
		},
		"registry publishes the date, registrar breaks the connection": {
			replies: map[string]string{
				registryServer + " example.test": recordWithDate("2030-03-04T10:20:30Z") +
					"Registrar WHOIS Server: " + registrarServer + "\n",
				registrarServer + " example.test": recordWithoutDate + "Registrar Registration Expiration Date: 2030",
			},
			resets: registrarServer,
			want:   date,
		},
		"registry breaks the connection in the middle of the date": {
			replies: map[string]string{
				registryServer + " example.test": recordWithoutDate + "Registry Expiry Date: 2030-03",
			},
			resets:  registryServer,
			wantErr: syscall.ECONNRESET.Error(),
		},
		"only an extended query returns the date": {
			replies: map[string]string{
				registryServer + " example.test":   recordWithoutDate,
				registryServer + " = example.test": recordWithDate("2030-03-04T10:20:30Z"),
			},
			want: date,
		},
		"date separated by dots": {
			replies: map[string]string{
				registryServer + " example.test": recordWithDate("2030.03.04 10:20:30"),
			},
			want: date,
		},
		"date in a format the WHOIS parser does not know": {
			replies: map[string]string{
				registryServer + " example.test": recordWithDate("March 4, 2030 10:20:30"),
			},
			want: date,
		},
		"date in an unknown format": {
			replies: map[string]string{
				registryServer + " example.test": recordWithDate("next spring"),
			},
			wantErr: `Could not find format for "next spring"`,
		},
		"no date": {
			replies: map[string]string{
				registryServer + " example.test":   recordWithoutDate,
				registryServer + " = example.test": recordWithoutDate,
			},
			wantErr: errNoExpirationDate.Error(),
		},
		"domain is not registered": {
			replies: map[string]string{
				registryServer + " example.test": "No match for EXAMPLE.TEST\n",
			},
			wantErr: whoisparser.ErrNotFoundDomain.Error(),
		},
		"query is refused": {
			replies: map[string]string{
				registryServer + " example.test": "Number of allowed queries exceeded.\n",
			},
			wantErr: whoisparser.ErrDomainLimitExceed.Error(),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			client := newWhoisClient(testDomain, time.Second)
			client.client.SetDialer(&fakeWhoisNetwork{
				replies:     test.replies,
				unreachable: test.unreachable,
				resets:      test.resets,
			})

			got, err := client.expirationDate(t.Context())

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestWhoisClient_ExpirationDateRemembersExtendedQuery(t *testing.T) {
	network := &fakeWhoisNetwork{
		replies: map[string]string{
			registryServer + " example.test":   recordWithoutDate,
			registryServer + " = example.test": recordWithDate("2030-03-04T10:20:30Z"),
		},
	}
	client := newWhoisClient(testDomain, time.Second)
	client.client.SetDialer(network)

	for range 2 {
		_, err := client.expirationDate(t.Context())
		require.NoError(t, err)
	}

	assert.Equal(t, []string{
		registryServer + " example.test",
		registryServer + " = example.test",
		registryServer + " = example.test",
	}, network.queries)
}

func TestWhoisClient_ExpirationDateForgetsFailedExtendedQuery(t *testing.T) {
	network := &fakeWhoisNetwork{
		replies: map[string]string{
			registryServer + " example.test":   recordWithoutDate,
			registryServer + " = example.test": "Malformed request\n",
		},
	}
	client := newWhoisClient(testDomain, time.Second)
	client.client.SetDialer(network)

	_, err := client.expirationDate(t.Context())
	require.ErrorIs(t, err, errNoExpirationDate)
	require.ErrorIs(t, err, whoisparser.ErrDomainDataInvalid)

	network.replies[registryServer+" example.test"] = recordWithDate("2030-03-04T10:20:30Z")
	_, err = client.expirationDate(t.Context())
	require.NoError(t, err)
}

func TestWhoisClient_ExpirationDateCanceled(t *testing.T) {
	client := newWhoisClient(testDomain, time.Second)
	client.client.SetDialer(&fakeWhoisNetwork{
		replies: map[string]string{
			registryServer + " example.test": recordWithDate("2030-03-04T10:20:30Z"),
		},
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := client.expirationDate(ctx)

	require.ErrorIs(t, err, context.Canceled)
}

func recordWithDate(date string) string {
	return recordWithoutDate + "Registry Expiry Date: " + date + "\n"
}

// fakeWhoisNetwork connects the WHOIS client to scripted servers.
type fakeWhoisNetwork struct {
	// replies holds what each server answers, by "<server> <query>". The root server always names the registry server.
	replies map[string]string
	// unreachable names a server that does not accept connections.
	unreachable string
	// resets names a server that resets the connection after its reply instead of closing it.
	resets string
	// queries holds what the other servers were asked, in order.
	queries []string
}

func (n *fakeWhoisNetwork) Dial(_, address string) (net.Conn, error) {
	server, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if server == n.unreachable {
		return nil, errUnreachable
	}

	clientConn, serverConn := net.Pipe()
	go n.serve(server, serverConn)
	if server == n.resets {
		return resetConn{Conn: clientConn}, nil
	}
	return clientConn, nil
}

func (n *fakeWhoisNetwork) serve(server string, conn net.Conn) {
	defer func() { _ = conn.Close() }()

	query, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		return
	}
	if server == rootServer {
		_, _ = conn.Write([]byte("whois: " + registryServer + "\n"))
		return
	}
	request := server + " " + strings.TrimSpace(query)
	n.queries = append(n.queries, request)
	_, _ = conn.Write([]byte(n.replies[request]))
}

type resetConn struct {
	net.Conn
}

func (c resetConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.EOF) {
		err = syscall.ECONNRESET
	}
	return n, err
}

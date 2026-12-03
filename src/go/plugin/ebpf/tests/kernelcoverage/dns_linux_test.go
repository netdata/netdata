// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

func TestDNSLoopback(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_DNS") != "1" {
		t.Skip("requires a privileged, loopback-only development guest with UDP port 53 available")
	}
	interfaces, err := net.Interfaces()
	require.NoError(t, err)
	require.Len(t, interfaces, 1)
	require.NotZero(t, interfaces[0].Flags&net.FlagLoopback)
	reader, err := dns.Open()
	require.NoError(t, err)
	t.Cleanup(reader.Close)

	for _, host := range []string{"127.0.0.1", "::1"} {
		exchangeDNS(t, host)
	}
	var rows []dns.Flow
	deadline := time.Now().Add(3 * time.Second)
	for len(rows) < 2 && time.Now().Before(deadline) {
		require.NoError(t, reader.Pump())
		rows, err = reader.Snapshot()
		require.NoError(t, err)
	}
	require.Len(t, rows, 2)
	servers := make(map[uint8]string)
	for _, row := range rows {
		require.Equal(t, "native-dns.test", row.Domain)
		require.False(t, row.TimedOut)
		require.EqualValues(t, dnsmessage.RCodeNameError, row.RCode)
		require.EqualValues(t, dnsmessage.TypeAAAA, row.QueryType)
		require.EqualValues(t, 17, row.Protocol)
		ip := net.IP(row.ServerIP[:])
		if row.IPVersion == 4 {
			ip = ip[:4]
		}
		servers[row.IPVersion] = ip.String()
	}
	require.Equal(t, map[uint8]string{4: "127.0.0.1", 6: "::1"}, servers)
}

func exchangeDNS(t *testing.T, host string) {
	t.Helper()
	network := "udp4"
	if host == "::1" {
		network = "udp6"
	}
	server, err := net.ListenUDP(network, &net.UDPAddr{IP: net.ParseIP(host), Port: 53})
	require.NoError(t, err)
	defer server.Close()
	client, err := net.DialUDP(network, nil, server.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer client.Close()
	deadline := time.Now().Add(2 * time.Second)
	require.NoError(t, server.SetDeadline(deadline))
	require.NoError(t, client.SetDeadline(deadline))
	name, err := dnsmessage.NewName("native-dns.test.")
	require.NoError(t, err)
	msg := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: 1},
		Questions: []dnsmessage.Question{{Name: name, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET}},
	}
	query, err := msg.Pack()
	require.NoError(t, err)
	_, err = client.Write(query)
	require.NoError(t, err)
	var packet [512]byte
	n, peer, err := server.ReadFromUDP(packet[:])
	require.NoError(t, err)
	require.Equal(t, query, packet[:n])
	msg.Response, msg.RCode = true, dnsmessage.RCodeNameError
	reply, err := msg.Pack()
	require.NoError(t, err)
	_, err = server.WriteToUDP(reply, peer)
	require.NoError(t, err)
	n, err = client.Read(packet[:])
	require.NoError(t, err)
	require.Equal(t, reply, packet[:n])
}

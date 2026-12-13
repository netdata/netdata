// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"encoding/binary"
	"net"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

func requireIsolatedDNSGuest(t *testing.T) {
	t.Helper()
	if os.Getenv("NETDATA_EBPF_TEST_DNS") != "1" {
		t.Skip("requires a privileged, loopback-only development guest with UDP port 53 available")
	}
	interfaces, err := net.Interfaces()
	require.NoError(t, err)
	require.Len(t, interfaces, 1)
	require.NotZero(t, interfaces[0].Flags&net.FlagLoopback)
}

func TestDNSLoopback(t *testing.T) {
	requireIsolatedDNSGuest(t)
	reader, err := dns.Open()
	require.NoError(t, err)
	t.Cleanup(reader.Close)

	for _, host := range []string{"127.0.0.1", "::1"} {
		exchangeDNS(t, host)
	}
	var snapshot dns.Snapshot
	deadline := time.Now().Add(3 * time.Second)
	for len(snapshot.Flows) < 2 && time.Now().Before(deadline) {
		require.NoError(t, reader.Pump())
		snapshot, err = reader.Snapshot()
		require.NoError(t, err)
	}
	require.Len(t, snapshot.Flows, 2)
	require.EqualValues(t, 2, snapshot.Stats.Questions)
	require.EqualValues(t, 2, snapshot.Stats.Replies[dns.RCodeNameError])
	require.Zero(t, snapshot.Stats.SocketDrops)
	idle, err := reader.Snapshot()
	require.NoError(t, err)
	require.Equal(t, snapshot.Stats, idle.Stats)
	servers := make(map[uint8]string)
	for _, row := range snapshot.Flows {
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

// TestDNSCaptureAccounting holds the native reader idle while explicitly
// sending and receiving each datagram on the monitored loopback interface.
func TestDNSCaptureAccounting(t *testing.T) {
	requireIsolatedDNSGuest(t)
	server, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53})
	require.NoError(t, err)
	defer server.Close()
	client, err := net.DialUDP("udp4", nil, server.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer client.Close()
	reader, err := dns.Open()
	require.NoError(t, err)
	defer reader.Close()

	query := dnsmessage.Message{Questions: []dnsmessage.Question{{
		Name: dnsmessage.MustNewName("unanswered.test."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET,
	}}}
	wire, err := query.Pack()
	require.NoError(t, err)
	var buffer [512]byte
	send := func(id int) {
		t.Helper()
		binary.BigEndian.PutUint16(wire, uint16(id))
		_, err := client.Write(wire)
		require.NoError(t, err)
		n, _, err := server.ReadFromUDP(buffer[:])
		require.NoError(t, err)
		require.Equal(t, wire, buffer[:n])
	}

	require.NoError(t, server.SetReadDeadline(time.Now().Add(5*time.Second)))
	send(0)
	require.NoError(t, reader.Pump())
	first, err := reader.Snapshot()
	require.NoError(t, err)
	require.EqualValues(t, 1, first.Stats.Questions)
	require.Empty(t, first.Flows)

	// Delay both acquisition and collection beyond the five-second DNS
	// deadline and the following twenty-second live display window.
	time.Sleep(26 * time.Second)
	late, err := reader.Snapshot()
	require.NoError(t, err)
	require.EqualValues(t, 1, late.Stats.Expirations)
	require.Empty(t, late.Flows)

	// Fill the packet socket without pumping. Reading each datagram on the
	// server gives an independent count for the single captured loopback leg.
	require.NoError(t, server.SetReadDeadline(time.Now().Add(20*time.Second)))
	var sent int
	var snapshot dns.Snapshot
	for snapshot.Stats.SocketDrops == 0 && sent < 64*1024 {
		for range 256 {
			sent++
			send(sent)
		}
		snapshot, err = reader.Snapshot()
		require.NoError(t, err)
	}
	require.Positive(t, snapshot.Stats.SocketDrops, "private guest receive buffer must be small enough to exercise loss")
	want := first.Stats.Questions + uint64(sent)
	deadline := time.Now().Add(5 * time.Second)
	for snapshot.Stats.Questions+snapshot.Stats.SocketDrops < want && time.Now().Before(deadline) {
		require.NoError(t, reader.Pump())
		snapshot, err = reader.Snapshot()
		require.NoError(t, err)
	}
	require.Equal(t, want, snapshot.Stats.Questions+snapshot.Stats.SocketDrops)
	idle, err := reader.Snapshot()
	require.NoError(t, err)
	require.Equal(t, snapshot.Stats.SocketDrops, idle.Stats.SocketDrops)
	t.Logf("%d burst datagrams received by resolver, %d decoded, %d dropped at capture socket",
		sent, snapshot.Stats.Questions-first.Stats.Questions, snapshot.Stats.SocketDrops)
}

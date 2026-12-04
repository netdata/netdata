// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/dns/dnsmessage"
)

func TestPendingSaturationDoesNotFabricateTimeout(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	var flows tracker
	const start = 100
	query := func(id int) []byte {
		name := strconv.Itoa(id) + ".synthetic.example."
		return link.frame(dnsMessage(t, uint16(id), name, dnsmessage.TypeA, false, 0), false)
	}
	response := func(id int) []byte {
		name := strconv.Itoa(id) + ".synthetic.example."
		return link.frame(dnsMessage(t, uint16(id), name, dnsmessage.TypeA, true, 0), true)
	}
	for id := range pendingLimit + 1 {
		flows.observeFrame(query(id), start)
	}
	require.Empty(t, flows.snapshot(start+queryTimeoutUsec-2))
	flows.observeFrame(response(pendingLimit), start+queryTimeoutUsec-1)
	flows.observeFrame(response(0), start+queryTimeoutUsec-1)

	rows := flows.snapshot(start + queryTimeoutUsec - 1)
	require.Len(t, rows, 1)
	require.False(t, rows[0].TimedOut)
	require.Equal(t, "0.synthetic.example", rows[0].Domain)

	rows = flows.snapshot(start + queryTimeoutUsec)
	require.Len(t, rows, pendingLimit)
	for _, row := range rows[1:] {
		require.True(t, row.TimedOut)
		require.NotEqual(t, "512.synthetic.example", row.Domain)
		require.Zero(t, row.LatencyUsec)
	}

	flows.observeFrame(query(pendingLimit), start+queryTimeoutUsec+1)
	flows.observeFrame(response(pendingLimit), start+queryTimeoutUsec+2)
	rows = flows.snapshot(start + queryTimeoutUsec + 2)
	require.Len(t, rows, pendingLimit+1)
	require.Equal(t, "512.synthetic.example", rows[len(rows)-1].Domain)
	require.False(t, rows[len(rows)-1].TimedOut)
}

func TestSnapshotRetainsNewestLiveRowsAndOwnsItsStorage(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	var flows tracker
	const firstCompletion = uint64(1_000)
	for id := range flowLimit + 1 {
		query := link.frame(dnsMessage(t, uint16(id), "ring.example.", dnsmessage.TypeA, false, 0), false)
		response := link.frame(dnsMessage(t, uint16(id), "ring.example.", dnsmessage.TypeA, true, 0), true)
		completion := firstCompletion + uint64(id)*2
		flows.observeFrame(query, completion-1)
		flows.observeFrame(response, completion)
	}

	rows := flows.snapshot(firstCompletion + 2*flowLimit)
	require.Len(t, rows, flowLimit)
	require.Equal(t, firstCompletion+2, rows[0].TimestampUsec)
	require.Equal(t, firstCompletion+2*flowLimit, rows[flowLimit-1].TimestampUsec)

	rows[1].Domain = "caller-only"
	next := flows.snapshot(firstCompletion + 2 + flowTTLUsec + 1)
	require.Len(t, next, flowLimit-1)
	require.Equal(t, "ring.example", next[0].Domain)
	require.Empty(t, flows.snapshot(firstCompletion+2*flowLimit+flowTTLUsec+1))
	require.Equal(t, firstCompletion+2, rows[0].TimestampUsec)
}

func TestDelayedSnapshotUsesActualTimeoutDeadlines(t *testing.T) {
	link := testLink{client: clientIPv4, server: serverIPv4, ipVersion: 4, protocol: protocolUDP}
	var flows tracker
	const start = 1_000

	for i := range 3 {
		name := strconv.Itoa(i) + ".idle.example."
		query := link.frame(dnsMessage(t, uint16(i), name, dnsmessage.TypeA, false, 0), false)
		flows.observeFrame(query, start+uint64(i))
	}

	now := uint64(start + queryTimeoutUsec + flowTTLUsec + 1)
	rows := flows.snapshot(now)
	require.Len(t, rows, 2)
	require.Equal(t, "1.idle.example", rows[0].Domain)
	require.Equal(t, "2.idle.example", rows[1].Domain)
	require.EqualValues(t, start+queryTimeoutUsec+1, rows[0].TimestampUsec)
	require.EqualValues(t, start+queryTimeoutUsec+2, rows[1].TimestampUsec)
	require.True(t, rows[0].TimedOut)
	require.True(t, rows[1].TimedOut)

	rows = flows.snapshot(now + 1)
	require.Len(t, rows, 1)
	require.Equal(t, "2.idle.example", rows[0].Domain)
	require.Empty(t, flows.snapshot(now+2))
}

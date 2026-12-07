// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"net/netip"
	"strconv"
	"strings"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/latency"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	FieldStart       = "DNS_QUERY_START_USEC"
	FieldObserved    = "_SOURCE_REALTIME_TIMESTAMP"
	FieldClient      = "DNS_CLIENT_IP"
	FieldClientPort  = "DNS_CLIENT_PORT"
	FieldResolver    = "DNS_RESOLVER_IP"
	FieldFamily      = "DNS_IP_FAMILY"
	FieldTransport   = "DNS_TRANSPORT"
	FieldQueryName   = "DNS_QUERY_NAME"
	FieldQueryType   = "DNS_QUERY_TYPE"
	FieldOutcome     = "DNS_OUTCOME"
	FieldLatency     = "DNS_LATENCY_USEC"
	FieldLatencyBand = "DNS_LATENCY_BAND"
	FieldRCode       = "DNS_RCODE"
	FieldAnswerCount = "DNS_ANSWER_COUNT"
	FieldTruncated   = "DNS_TRUNCATED"
)

type encoder struct{}

func (encoder) Encode(e dns.Event, f *eventjournal.Fields) error {
	f.SetTimestamp(e.TimestampUsec, int64(e.MonotonicUsec))
	f.AddInt(FieldStart, e.StartUsec)
	f.AddInt(FieldObserved, e.TimestampUsec)
	f.AddString(FieldClient, address(e.ClientIP, e.IPVersion))
	f.AddInt(FieldClientPort, int64(e.ClientPort))
	f.AddString(FieldResolver, address(e.ServerIP, e.IPVersion))
	f.AddString(FieldFamily, "IPv"+strconv.Itoa(int(e.IPVersion)))
	f.AddString(FieldTransport, transport(e.Protocol))
	f.AddString(FieldQueryName, e.Domain)
	f.AddString(FieldQueryType, queryType(e.QueryType))
	if e.TimedOut {
		f.AddString(FieldOutcome, "unanswered")
		f.AddString("MESSAGE", "DNS query received no observed reply")
		return nil
	}

	f.AddString(FieldOutcome, "reply")
	f.AddString("MESSAGE", "DNS query received a reply")
	f.AddInt(FieldLatency, int64(e.LatencyUsec))
	f.AddString(FieldLatencyBand, latencyBand(e.LatencyBucket))
	f.AddString(FieldRCode, responseCode(e.RCode))
	f.AddInt(FieldAnswerCount, int64(e.AnswerCount))
	f.AddString(FieldTruncated, strconv.FormatBool(e.Truncated))
	return nil
}

func address(raw [16]byte, family uint8) string {
	if family == 4 {
		return netip.AddrFrom4([4]byte(raw[:4])).String()
	}
	return netip.AddrFrom16(raw).String()
}

func transport(protocol uint8) string {
	if protocol == 6 {
		return "TCP"
	}
	return "UDP"
}

func queryType(value uint16) string {
	if dnsmessage.Type(value) == dnsmessage.TypeALL {
		return "ANY"
	}
	t := dnsmessage.Type(value).String()
	// x/net returns a number for types outside its mnemonic table.
	if name, ok := strings.CutPrefix(t, "Type"); ok {
		return name
	}
	return "TYPE" + strconv.Itoa(int(value))
}

func responseCode(value uint16) string {
	switch value {
	case dns.UnknownResponseCode:
		return "unknown"
	case 0:
		return "NOERROR"
	case 1:
		return "FORMERR"
	case 2:
		return "SERVFAIL"
	case 3:
		return "NXDOMAIN"
	case 4:
		return "NOTIMP"
	case 5:
		return "REFUSED"
	case 6:
		return "YXDOMAIN"
	case 7:
		return "YXRRSET"
	case 8:
		return "NXRRSET"
	case 9:
		return "NOTAUTH"
	case 16:
		return "BADVERS"
	default:
		return strconv.Itoa(int(value))
	}
}

func latencyBand(bucket int) string {
	if bucket <= 0 {
		return "0–2 µs"
	}
	if bucket >= latency.BucketCount-1 {
		return ">" + strconv.Itoa(1<<(latency.BucketCount-1)) + " µs"
	}
	return strconv.Itoa((1<<bucket)+1) + "–" + strconv.Itoa(2<<bucket) + " µs"
}

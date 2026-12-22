// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package nsd

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// The fields the charts show. The first four lists have the names NSD uses: num.type.A is A. In serverFields the dots of
// the name are underscores: num.queries is num_queries.
// https://github.com/NLnetLabs/nsd/blob/NSD_4_15_4_REL/remote.c (print_stat_block, print_stats)
var (
	// NSD has no names for the types 252 (AXFR) and 255 (ANY). It does not print the types above 255, such as CAA.
	queryTypes = []string{
		"A", "NS", "MD", "MF", "CNAME", "SOA", "MB", "MG", "MR", "NULL", "WKS", "PTR", "HINFO", "MINFO", "MX", "TXT",
		"RP", "AFSDB", "X25", "ISDN", "RT", "NSAP", "SIG", "KEY", "PX", "AAAA", "LOC", "NXT", "SRV", "NAPTR", "KX",
		"CERT", "DNAME", "OPT", "APL", "DS", "SSHFP", "IPSECKEY", "RRSIG", "NSEC", "DNSKEY", "DHCID", "NSEC3",
		"NSEC3PARAM", "TLSA", "SMIMEA", "CDS", "CDNSKEY", "OPENPGPKEY", "CSYNC", "ZONEMD", "SVCB", "HTTPS", "SPF",
		"NID", "L32", "L64", "LP", "EUI48", "EUI64", "URI", "CAA", "AVC", "DLV", "TYPE252", "TYPE255",
	}
	// Since 4.1.7, NSD rejects every opcode other than QUERY and NOTIFY before it counts it.
	queryOpcodes = []string{"QUERY", "IQUERY", "STATUS", "NOTIFY", "UPDATE", "OTHER"}
	// NSD counts every class above CS as CH.
	queryClasses = []string{"IN", "CS", "CH", "HS"}
	// NSD counts BADVERS as NOERROR.
	answerRcodes = []string{
		"NOERROR", "FORMERR", "SERVFAIL", "NXDOMAIN", "NOTIMP", "REFUSED", "YXDOMAIN", "YXRRSET", "NXRRSET", "NOTAUTH",
		"NOTZONE", "RCODE11", "RCODE12", "RCODE13", "RCODE14", "RCODE15", "BADVERS",
	}
	serverFields = []string{
		"num_queries",
		"num_udp", "num_udp6", "num_tcp", "num_tcp6", "num_tls", "num_tls6",
		"num_rxerr", "num_txerr", "num_dropped",
		"num_raxfr", "num_rixfr",
		"zone_master", "zone_slave",
		"size_db_disk", "size_db_mem", "size_xfrd_mem",
		"time_boot",
	}
)

type nsdMetrics struct {
	queryTypes   metrix.SnapshotMeasureSetCounter
	queryOpcodes metrix.SnapshotMeasureSetCounter
	queryClasses metrix.SnapshotMeasureSetCounter
	answerRcodes metrix.SnapshotMeasureSetCounter
	// Only a gauge measure set keeps a missing field as a gap, also in the first reply. charts.yaml computes the rates of
	// the counters in it.
	server metrix.SnapshotMeasureSetGauge
}

func newNSDMetrics(store metrix.CollectorStore) nsdMetrics {
	meter := store.Write().SnapshotMeter("")

	return nsdMetrics{
		queryTypes:   meter.MeasureSetCounter("query_type", withFields(queryTypes)),
		queryOpcodes: meter.MeasureSetCounter("query_opcode", withFields(queryOpcodes)),
		queryClasses: meter.MeasureSetCounter("query_class", withFields(queryClasses)),
		answerRcodes: meter.MeasureSetCounter("answer_rcode", withFields(answerRcodes)),
		server:       meter.MeasureSetGauge("server", withFields(serverFields)),
	}
}

func withFields(fields []string) metrix.InstrumentOption {
	specs := make([]metrix.MeasureFieldSpec, len(fields))
	for i, field := range fields {
		specs[i].Name = field
	}
	return metrix.WithMeasureSetFields(specs...)
}

func (m *nsdMetrics) write(s *stats) {
	m.queryTypes.ObserveTotalFields(s.queryTypes)
	m.queryOpcodes.ObserveTotalFields(s.queryOpcodes)
	m.queryClasses.ObserveTotalFields(s.queryClasses)
	m.answerRcodes.ObserveTotalFields(s.answerRcodes)
	m.server.ObserveFields(s.server)
}

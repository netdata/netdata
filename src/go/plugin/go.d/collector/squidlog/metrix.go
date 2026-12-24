// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// collectorMetrics has the metrics of a job. A metric with a label has no chart until it counts something. The others
// would show zeros for a field that the log does not have, so they are nil until addFields finds the field.
type collectorMetrics struct {
	aggregateSet

	requests  *total
	unmatched *total

	cache     *cacheMetrics
	methods   *totalsByLabel
	hierarchy *totalsByLabel
	servers   *totalsByLabel
	mimeTypes *totalsByLabel

	responses    *responseMetrics
	clients      *uniqueCount
	bytesSent    *total
	responseTime *pollSummary // microseconds
}

func newCollectorMetrics(store metrix.CollectorStore) *collectorMetrics {
	m := &collectorMetrics{
		aggregateSet: aggregateSet{
			meter: store.Write().SnapshotMeter(""),
		},
	}
	m.requests = m.newTotal("requests")
	m.unmatched = m.newTotal("unmatched")
	m.cache = m.newCacheMetrics()
	m.methods = m.newTotalsByLabel("req_method", "method")
	m.hierarchy = m.newTotalsByLabel("hier_code", "code")
	m.servers = m.newTotalsByLabel("server_address", "address")
	m.mimeTypes = m.newTotalsByLabel("mime_type", "type")
	return m
}

// addFields creates the metrics that are still missing for the fields of line.
func (m *collectorMetrics) addFields(line *logLine) {
	if m.responses == nil && line.hasHTTPCode() {
		m.responses = m.newResponseMetrics()
	}
	if m.clients == nil && line.hasClientAddress() {
		m.clients = m.newUniqueCount("uniq_clients")
	}
	if m.bytesSent == nil && line.hasRespSize() {
		m.bytesSent = m.newTotal("bytes_sent")
	}
	if m.responseTime == nil && line.hasRespTime() {
		m.responseTime = m.newPollSummary("resp_time")
	}
}

// responseMetrics counts responses by type, by class (0xx to 6xx) and by status code.
type responseMetrics struct {
	types   *totalsByLabel
	classes [7]*total // by the first digit of the status code
	codes   *totalsByLabel

	codeNames map[int]string // strconv.Itoa allocates, and it would do so for every line
}

func (s *aggregateSet) newResponseMetrics() *responseMetrics {
	m := &responseMetrics{
		types:     s.newTotalsByLabel("req_type", "type", "success", "bad", "redirect", "error"),
		codes:     s.newTotalsByLabel("http_resp_code", "code"),
		codeNames: make(map[int]string),
	}
	for class := range m.classes {
		m.classes[class] = s.newTotal(fmt.Sprintf("http_resp_%dxx", class))
	}
	return m
}

func (m *responseMetrics) add(status int) {
	name, ok := m.codeNames[status]
	if !ok {
		name = strconv.Itoa(status)
		m.codeNames[status] = name
	}
	m.types.inc(responseType(status))
	m.classes[status/100].add(1)
	m.codes.inc(name)
}

func responseType(status int) string {
	switch {
	case status < 300, status == 304, status == 401, status == 429:
		return "success"
	case status < 400:
		return "redirect"
	case status < 500:
		return "bad"
	default:
		return "error"
	}
}

// cacheMetrics counts cache result codes, such as `TCP_MEM_HIT`, and the tags that they consist of.
type cacheMetrics struct {
	codes      *totalsByLabel
	transports *totalsByLabel
	handling   *totalsByLabel
	objects    *totalsByLabel
	sources    *totalsByLabel
	errors     *totalsByLabel
}

func (s *aggregateSet) newCacheMetrics() *cacheMetrics {
	return &cacheMetrics{
		codes:      s.newTotalsByLabel("cache_result_code", "code"),
		transports: s.newTotalsByLabel("cache_transport_tag", "tag"),
		handling:   s.newTotalsByLabel("cache_handling_tag", "tag"),
		objects:    s.newTotalsByLabel("cache_object_tag", "tag"),
		sources:    s.newTotalsByLabel("cache_load_source_tag", "tag"),
		errors:     s.newTotalsByLabel("cache_error_tag", "tag"),
	}
}

// Tags: https://wiki.squid-cache.org/SquidFaq/SquidLogs#squid-result-codes
func (m *cacheMetrics) add(code string) {
	m.codes.inc(code)

	transport, tags, _ := strings.Cut(code, "_")
	if transport == "TAG" {
		transport = "NONE" // Squid 3 logs `TAG_NONE`
	}
	m.transports.inc(transport)

	for tag := range strings.SplitSeq(tags, "_") {
		switch tag {
		case "CF", "CLIENT", "IMS", "INM", "ASYNC", "SWAPFAIL", "REFRESH", "SHARED", "REPLY":
			m.handling.inc(tag)
		case "NEGATIVE", "STALE", "OFFLINE", "INVALID", "FAIL", "MODIFIED", "UNMODIFIED", "REDIRECT":
			m.objects.inc(tag)
		case "HIT", "MEM", "MISS", "DENIED", "NOFETCH", "TUNNEL":
			m.sources.inc(tag)
		case "ABORTED", "TIMEDOUT", "IGNORED":
			m.errors.inc(tag)
		}
	}
}

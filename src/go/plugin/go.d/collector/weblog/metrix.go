// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// collectorMetrics has the metrics of the fields that the sampled log line has. The SSL fields are the exception: they
// are missing in the lines of plain HTTP requests, so their metrics always exist.
type collectorMetrics struct {
	aggregateSet

	requests  *total
	unmatched *total

	vhosts       *totalsByLabel
	ports        *totalsByLabel
	schemes      *totalsByLabel
	methods      *totalsByLabel
	versions     *totalsByLabel
	sslProtocols *totalsByLabel
	sslCiphers   *totalsByLabel

	clients      *clientMetrics
	responses    *responseMetrics
	traffic      trafficMetrics
	upstreamTime *durationMetrics

	urlPatterns         *totalsByLabel
	urlPatternDetails   []*urlPatternMetrics // in the order of the configured patterns
	customFields        map[string]*totalsByLabel
	customTimeFields    map[string]*durationMetrics
	customNumericFields map[string]*customNumericMetrics
}

func newCollectorMetrics(store metrix.CollectorStore, cfg Config, line *logLine) *collectorMetrics {
	m := &collectorMetrics{
		aggregateSet: aggregateSet{
			meter: store.Write().SnapshotMeter(""),
		},
	}
	m.requests = m.newTotal("requests")
	m.unmatched = m.newTotal("req_unmatched")
	m.sslProtocols = m.newTotalsByLabel("req_ssl_proto", "protocol")
	m.sslCiphers = m.newTotalsByLabel("req_ssl_cipher_suite", "cipher")

	if line.hasVhost() {
		m.vhosts = m.newTotalsByLabel("req_vhost", "vhost")
	}
	if line.hasPort() {
		m.ports = m.newTotalsByLabel("req_port", "port")
	}
	if line.hasReqScheme() {
		m.schemes = m.newTotalsByLabel("req_scheme", "scheme", "http", "https")
	}
	if line.hasReqMethod() {
		m.methods = m.newTotalsByLabel("req_method", "method")
	}
	if line.hasReqProto() {
		m.versions = m.newTotalsByLabel("req_version", "version")
	}
	if line.hasReqClient() {
		m.clients = m.newClientMetrics()
	}
	if line.hasRespCode() {
		m.responses = m.newResponseMetrics(cfg.GroupRespCodes)
	}
	m.traffic = m.newTrafficMetrics("", line, cfg.Histogram)
	if line.hasUpsRespTime() {
		m.upstreamTime = m.newDurationMetrics("upstream_resp_time", cfg.Histogram)
	}

	m.addURLPatterns(cfg.URLPatterns, line)
	m.addCustomFields(cfg)
	return m
}

func (m *collectorMetrics) addURLPatterns(patterns []userPattern, line *logLine) {
	if line.hasReqURL() && len(patterns) > 0 {
		m.urlPatterns = m.newTotalsByLabel("req_url_ptn", "pattern", patternNames(patterns)...)
	}
	for i := range patterns {
		m.urlPatternDetails = append(m.urlPatternDetails, m.newURLPatternMetrics(urlPatternMetricPrefix(i), line))
	}
}

func (m *collectorMetrics) addCustomFields(cfg Config) {
	m.customFields = make(map[string]*totalsByLabel)
	for i, f := range cfg.CustomFields {
		name := customFieldMetricPrefix(i) + "requests"
		m.customFields[f.Name] = m.newTotalsByLabel(name, "pattern", patternNames(f.Patterns)...)
	}
	m.customTimeFields = make(map[string]*durationMetrics)
	for i, f := range cfg.CustomTimeFields {
		m.customTimeFields[f.Name] = m.newDurationMetrics(customTimeFieldMetricPrefix(i)+"time", f.Histogram)
	}
	m.customNumericFields = make(map[string]*customNumericMetrics)
	for i, f := range cfg.CustomNumericFields {
		m.customNumericFields[f.Name] = &customNumericMetrics{
			summary:    m.newPollSummary(customNumericFieldMetricPrefix(i) + "value"),
			multiplier: float64(f.Multiplier),
		}
	}
}

func patternNames(patterns []userPattern) []string {
	names := make([]string, 0, len(patterns))
	for _, p := range patterns {
		names = append(names, p.Name)
	}
	return names
}

// clientMetrics counts requests and different clients by address family.
type clientMetrics struct {
	ipv4, ipv6 clientFamilyMetrics
}

type clientFamilyMetrics struct {
	requests *total
	unique   *uniqueCount
}

func (s *aggregateSet) newClientMetrics() *clientMetrics {
	newFamily := func(name string) clientFamilyMetrics {
		return clientFamilyMetrics{
			requests: s.newTotal("req_" + name),
			unique:   s.newUniqueCount("uniq_" + name),
		}
	}
	return &clientMetrics{
		ipv4: newFamily("ipv4"),
		ipv6: newFamily("ipv6"),
	}
}

func (m *clientMetrics) add(client string) {
	if m == nil {
		return
	}
	family := &m.ipv4 // host names count as IPv4
	if strings.Contains(client, ":") {
		family = &m.ipv6
	}
	family.requests.add(1)
	family.unique.add(client)
}

// responseMetrics counts responses by type, by class (1xx to 5xx) and by status code.
type responseMetrics struct {
	types   *totalsByLabel
	classes [7]*total         // by the first digit of the status code
	codes   [7]*totalsByLabel // by the first digit of the status code
}

func (s *aggregateSet) newResponseMetrics(groupCodes bool) *responseMetrics {
	m := &responseMetrics{
		types: s.newTotalsByLabel("req_type", "type", "success", "bad", "redirect", "error"),
	}
	for class := 1; class <= 5; class++ {
		m.classes[class] = s.newTotal(fmt.Sprintf("resp_%dxx", class))
	}
	if groupCodes {
		for class := 1; class <= 5; class++ {
			m.codes[class] = s.newTotalsByLabel(fmt.Sprintf("resp_code_%dxx", class), "code")
		}
	} else {
		codes := s.newTotalsByLabel("resp_code", "code")
		for class := range m.codes {
			m.codes[class] = codes
		}
	}
	return m
}

func (m *responseMetrics) add(status int, code string) {
	if m == nil {
		return
	}
	if typ := responseType(status); typ != "" {
		m.types.inc(typ)
	}
	class := status / 100
	m.classes[class].add(1)
	m.codes[class].inc(code)
}

func responseType(status int) string {
	switch {
	case status < 300, status == 304, status == 401, status == 429:
		return "success"
	case status < 400:
		return "redirect"
	case status < 500:
		return "bad"
	case status < 600:
		return "error"
	default:
		return ""
	}
}

// trafficMetrics has the sizes and the processing time of requests: of all requests or of those with one URL pattern.
type trafficMetrics struct {
	received    *total
	sent        *total
	requestTime *durationMetrics
}

func (s *aggregateSet) newTrafficMetrics(prefix string, line *logLine, bounds []float64) trafficMetrics {
	var m trafficMetrics
	if line.hasReqSize() || line.hasRespSize() {
		m.received = s.newTotal(prefix + "bytes_received")
		m.sent = s.newTotal(prefix + "bytes_sent")
	}
	if line.hasReqProcTime() {
		m.requestTime = s.newDurationMetrics(prefix+"req_proc_time", bounds)
	}
	return m
}

func (m *trafficMetrics) add(line *logLine) {
	if line.hasReqSize() {
		m.received.add(float64(line.reqSize))
	}
	if line.hasRespSize() {
		m.sent.add(float64(line.respSize))
	}
	if line.hasReqProcTime() {
		m.requestTime.add(line.reqProcTime)
	}
}

// urlPatternMetrics has the details of the requests that match one URL pattern.
type urlPatternMetrics struct {
	codes   *totalsByLabel
	methods *totalsByLabel
	traffic trafficMetrics
}

func (s *aggregateSet) newURLPatternMetrics(prefix string, line *logLine) *urlPatternMetrics {
	m := &urlPatternMetrics{
		traffic: s.newTrafficMetrics(prefix, line, nil),
	}
	if line.hasReqURL() {
		m.codes = s.newTotalsByLabel(prefix+"resp_code", "code")
	}
	if line.hasReqMethod() {
		m.methods = s.newTotalsByLabel(prefix+"req_method", "method")
	}
	return m
}

// durationMetrics has the summary of durations, in microseconds, and an optional histogram.
type durationMetrics struct {
	summary   *pollSummary
	histogram *durationHistogram
}

func (s *aggregateSet) newDurationMetrics(name string, bounds []float64) *durationMetrics {
	return &durationMetrics{
		summary:   s.newPollSummary(name),
		histogram: s.newDurationHistogram(name+"_hist", bounds),
	}
}

func (m *durationMetrics) add(microseconds float64) {
	if m == nil {
		return
	}
	m.summary.add(microseconds)
	m.histogram.add(microseconds / 1e6)
}

// customNumericMetrics has the summary of a custom numeric field.
type customNumericMetrics struct {
	summary    *pollSummary
	multiplier float64
}

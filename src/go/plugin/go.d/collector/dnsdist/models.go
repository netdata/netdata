// SPDX-License-Identifier: GPL-3.0-or-later

package dnsdist

// statistics has the fields of the /jsonstat?command=stats response that the charts use
// (https://dnsdist.org/statistics.html). A field missing from a successful response stays zero.
type statistics struct {
	Queries             float64 `json:"queries"`
	RDQueries           float64 `json:"rdqueries"`
	EmptyQueries        float64 `json:"empty-queries"`
	RuleDrop            float64 `json:"rule-drop"`
	DynBlocked          float64 `json:"dyn-blocked"`
	NoPolicy            float64 `json:"no-policy"`
	NoncompliantQueries float64 `json:"noncompliant-queries"`

	ACLDrops float64 `json:"acl-drops"`

	SelfAnswered  float64 `json:"self-answered"`
	RuleNXDomain  float64 `json:"rule-nxdomain"`
	RuleRefused   float64 `json:"rule-refused"`
	TruncFailures float64 `json:"trunc-failures"`

	Responses             float64 `json:"responses"`
	DownstreamSendErrors  float64 `json:"downstream-send-errors"`
	DownstreamTimeouts    float64 `json:"downstream-timeouts"`
	ServfailResponses     float64 `json:"servfail-responses"`
	NoncompliantResponses float64 `json:"noncompliant-responses"`

	CacheHits   float64 `json:"cache-hits"`
	CacheMisses float64 `json:"cache-misses"`

	CPUSysMsec      float64 `json:"cpu-sys-msec"`
	CPUUserMsec     float64 `json:"cpu-user-msec"`
	RealMemoryUsage float64 `json:"real-memory-usage"`

	// The latency fields count only the queries that DNSdist received over UDP.
	Latency0To1      float64 `json:"latency0-1"`
	Latency1To10     float64 `json:"latency1-10"`
	Latency10To50    float64 `json:"latency10-50"`
	Latency50To100   float64 `json:"latency50-100"`
	Latency100To1000 float64 `json:"latency100-1000"`
	LatencySlow      float64 `json:"latency-slow"`

	LatencyAvg100     float64 `json:"latency-avg100"`
	LatencyAvg1000    float64 `json:"latency-avg1000"`
	LatencyAvg10000   float64 `json:"latency-avg10000"`
	LatencyAvg1000000 float64 `json:"latency-avg1000000"`
}

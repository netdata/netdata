// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import "strings"

// operationMetric is the name of a metric that a server keeps for one operation: an RPC method or a type of statement.
// For example, handler_latency_yb_tserver_TabletServerService_Write_count is the count of the Write operation in the
// TabletServerService of the tserver component.
type operationMetric struct {
	component string
	service   string
	operation string
	reading   operationReading
}

type operationReading int

const (
	readingCount operationReading = iota
	readingTime
	readingRequestBytes
	readingResponseBytes
)

var operationMetricFormats = []struct {
	prefix, suffix string
	reading        operationReading
}{
	{"handler_latency_yb_", "_count", readingCount},
	{"handler_latency_yb_", "_sum", readingTime},
	{"service_request_bytes_yb_", "", readingRequestBytes},
	{"service_response_bytes_yb_", "", readingResponseBytes},
}

func parseOperationMetric(name string) (operationMetric, bool) {
	for _, format := range operationMetricFormats {
		rest, ok := strings.CutPrefix(name, format.prefix)
		if !ok {
			continue
		}
		rest, ok = strings.CutSuffix(rest, format.suffix)
		if !ok {
			continue
		}
		component, rest, _ := strings.Cut(rest, "_")
		service, operation, _ := strings.Cut(rest, "_")
		if service == "" || operation == "" {
			return operationMetric{}, false
		}
		return operationMetric{
			component: component,
			service:   service,
			operation: operation,
			reading:   format.reading,
		}, true
	}
	return operationMetric{}, false
}

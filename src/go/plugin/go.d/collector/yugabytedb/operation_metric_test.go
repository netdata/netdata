// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseOperationMetric(t *testing.T) {
	tests := map[string]struct {
		want operationMetric
		ok   bool
	}{
		"handler_latency_yb_tserver_TabletServerService_Write_count": {
			want: operationMetric{
				component: "tserver",
				service:   "TabletServerService",
				operation: "Write",
				reading:   readingCount,
			},
			ok: true,
		},
		"handler_latency_yb_ysqlserver_SQLProcessor_Single_Shard_Transactions_sum": {
			want: operationMetric{
				component: "ysqlserver",
				service:   "SQLProcessor",
				operation: "Single_Shard_Transactions",
				reading:   readingTime,
			},
			ok: true,
		},
		"service_request_bytes_yb_consensus_ConsensusService_UpdateConsensus": {
			want: operationMetric{
				component: "consensus",
				service:   "ConsensusService",
				operation: "UpdateConsensus",
				reading:   readingRequestBytes,
			},
			ok: true,
		},
		"service_response_bytes_yb_tserver_PgClientService_Perform": {
			want: operationMetric{
				component: "tserver",
				service:   "PgClientService",
				operation: "Perform",
				reading:   readingResponseBytes,
			},
			ok: true,
		},
		"handler_latency_yb_tserver_TabletServerService_Write": {}, // quantiles
		"handler_latency_yb_tserver_TabletServerService_count": {},
		"yb_ysqlserver_connection_total":                       {},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := parseOperationMetric(name)

			assert.Equal(t, test.ok, ok)
			assert.Equal(t, test.want, got)
		})
	}
}

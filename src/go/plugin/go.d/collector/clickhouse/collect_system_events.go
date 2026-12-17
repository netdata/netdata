// SPDX-License-Identifier: GPL-3.0-or-later

package clickhouse

import (
	"context"
	"errors"
	"strconv"
)

const querySystemEvents = `
SELECT
    event,
    value 
FROM
    system.events FORMAT CSVWithNames
`

func (c *Collector) collectSystemEvents(ctx context.Context, publish bool) error {
	// ClickHouse omits zero-valued events. Start each poll at zero, including after a restart.
	var totals [len(systemEvents)]int64
	found := false
	err := c.queryCSV(ctx, querySystemEvents, []string{"event", "value"}, func(row []string) {
		event, ok := c.metrics.events[row[0]]
		if !ok {
			// Preemption is charted from system.metrics, but is also a recognized event during detection.
			if row[0] == "QueryPreempted" {
				found = true
			}
			return
		}
		found = true
		if !publish {
			return
		}
		if v, err := strconv.ParseInt(row[1], 10, 64); err == nil {
			totals[event.index] = v
		}
	})
	if err != nil {
		return err
	}
	if !found {
		return errors.New("no system events data returned")
	}
	if !publish {
		return nil
	}

	events := c.metrics.events
	totals[events["Query"].index] -= totals[events["FailedQuery"].index]
	totals[events["SelectQuery"].index] -= totals[events["FailedSelectQuery"].index]
	totals[events["InsertQuery"].index] -= totals[events["FailedInsertQuery"].index]
	for _, event := range events {
		event.counter.ObserveTotal(float64(totals[event.index]))
	}
	return nil
}

var systemEvents = [...]string{
	"SlowRead",
	"ReadBackoff",
	"Query",
	"FailedQuery",
	"QueryTimeMicroseconds",
	"SelectQuery",
	"FailedSelectQuery",
	"SelectQueryTimeMicroseconds",
	"InsertQuery",
	"FailedInsertQuery",
	"InsertQueryTimeMicroseconds",
	"QueryMemoryLimitExceeded",
	"InsertedRows",
	"InsertedBytes",
	"DelayedInserts",
	"DelayedInsertsMilliseconds",
	"RejectedInserts",
	"SelectedRows",
	"SelectedBytes",
	"SelectedParts",
	"SelectedRanges",
	"SelectedMarks",
	"Merge",
	"MergedRows",
	"MergedUncompressedBytes",
	"MergesTimeMilliseconds",
	"MergeTreeDataWriterRows",
	"MergeTreeDataWriterUncompressedBytes",
	"MergeTreeDataWriterCompressedBytes",
	"UncompressedCacheHits",
	"UncompressedCacheMisses",
	"MarkCacheHits",
	"MarkCacheMisses",
	"Seek",
	"FileOpen",
	"ReadBufferFromFileDescriptorReadBytes",
	"WriteBufferFromFileDescriptorWriteBytes",
	"ReadBufferFromFileDescriptorRead",
	"WriteBufferFromFileDescriptorWrite",
	"ReadBufferFromFileDescriptorReadFailed",
	"WriteBufferFromFileDescriptorWriteFailed",
	"DistributedConnectionTries",
	"DistributedConnectionFailTry",
	"DistributedConnectionFailAtAll",
	"DistributedRejectedInserts",
	"DistributedDelayedInserts",
	"DistributedDelayedInsertsMilliseconds",
	"DistributedSyncInsertionTimeoutExceeded",
	"DistributedAsyncInsertionFailures",
	"ReplicatedDataLoss",
	"ReplicatedPartFetches",
	"ReplicatedPartFailedFetches",
	"ReplicatedPartMerges",
	"ReplicatedPartFetchesOfMerged",
}

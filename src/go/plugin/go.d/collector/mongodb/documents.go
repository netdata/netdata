// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import "time"

// https://www.mongodb.com/docs/manual/reference/command/serverStatus
type documentServerStatus struct {
	Process      string                `bson:"process"` // mongod|mongos
	OpCounters   documentOpCounters    `bson:"opcounters"`
	OpLatencies  *documentOpLatencies  `bson:"opLatencies"` // mongod only
	Connections  documentConnections   `bson:"connections"`
	Network      documentNetwork       `bson:"network"`
	Memory       documentMemory        `bson:"mem"`
	Metrics      documentMetrics       `bson:"metrics"`
	ExtraInfo    documentExtraInfo     `bson:"extra_info"`
	Asserts      documentAsserts       `bson:"asserts"`
	Transactions *documentTransactions `bson:"transactions"`
	GlobalLock   *documentGlobalLock   `bson:"globalLock"`
	TCMalloc     *documentTCMalloc     `bson:"tcmalloc"`
	Locks        *documentLocks        `bson:"locks"` // a lock is missing until the server takes it
	WiredTiger   *documentWiredTiger   `bson:"wiredTiger"`
	Queues       documentQueues        `bson:"queues"`
	Repl         *struct{}             `bson:"repl"` // replica set members only, the content is not used
}

func (s *documentServerStatus) isMongos() bool { return s.Process == "mongos" }

// tickets returns the limits on concurrent storage engine transactions, or nil for a mongos, which has none.
func (s *documentServerStatus) tickets() *documentTicketPools {
	if s.Queues.Execution != nil {
		return s.Queues.Execution
	}
	if s.WiredTiger != nil {
		return s.WiredTiger.ConcurrentTransactions
	}
	return nil
}

type (
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#opcounters
	documentOpCounters struct {
		Insert  int64 `bson:"insert"`
		Query   int64 `bson:"query"`
		Update  int64 `bson:"update"`
		Delete  int64 `bson:"delete"`
		GetMore int64 `bson:"getmore"`
		Command int64 `bson:"command"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#oplatencies
	documentOpLatencies struct {
		Reads    documentLatencyStats `bson:"reads"`
		Writes   documentLatencyStats `bson:"writes"`
		Commands documentLatencyStats `bson:"commands"`
	}
	// https://www.mongodb.com/docs/manual/reference/operator/aggregation/collStats/#latencystats-document
	documentLatencyStats struct {
		Latency int64 `bson:"latency"`
		Ops     int64 `bson:"ops"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#connections
	documentConnections struct {
		Current                 int64  `bson:"current"`
		Available               int64  `bson:"available"`
		TotalCreated            int64  `bson:"totalCreated"`
		Active                  *int64 `bson:"active"`
		Threaded                *int64 `bson:"threaded"`
		ExhaustIsMaster         *int64 `bson:"exhaustIsMaster"`
		ExhaustHello            *int64 `bson:"exhaustHello"`
		AwaitingTopologyChanges *int64 `bson:"awaitingTopologyChanges"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#network
	documentNetwork struct {
		BytesIn              int64  `bson:"bytesIn"`
		BytesOut             int64  `bson:"bytesOut"`
		NumRequests          int64  `bson:"numRequests"`
		NumSlowDNSOperations *int64 `bson:"numSlowDNSOperations"`
		NumSlowSSLOperations *int64 `bson:"numSlowSSLOperations"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#mem
	documentMemory struct {
		Resident int64 `bson:"resident"`
		Virtual  int64 `bson:"virtual"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#extra_info
	documentExtraInfo struct {
		PageFaults int64 `bson:"page_faults"`
	}
	// Values:
	//  - mongodb: https://github.com/mongodb/mongo/blob/54e1be7d98aa154e1676d6d652b4d2d1a1073b07/src/mongo/util/tcmalloc_server_status_section.cpp#L88
	//  - tcmalloc: https://github.com/google/tcmalloc/blob/927c1433141daa1f0bcf920e6d71bf64795cc2c2/tcmalloc/global_stats.cc#L582
	// formattedString:
	//  - https://github.com/google/tcmalloc/blob/master/docs/stats.md
	//  - https://github.com/google/tcmalloc/blob/927c1433141daa1f0bcf920e6d71bf64795cc2c2/tcmalloc/global_stats.cc#L208
	documentTCMalloc struct {
		Generic struct {
			CurrentAllocatedBytes *int64 `bson:"current_allocated_bytes"`
		} `bson:"generic"`
		TCMalloc struct {
			PageheapFreeBytes     *int64 `bson:"pageheap_free_bytes"`
			PageheapUnmappedBytes *int64 `bson:"pageheap_unmapped_bytes"`
			// MongoDB 8.0 and later on Linux x86_64 and arm64, which have a newer TCMalloc.
			CentralCacheFree  *int64 `bson:"central_cache_free"`
			TransferCacheFree *int64 `bson:"transfer_cache_free"`
			ThreadCacheFree   *int64 `bson:"thread_cache_free"`
			CPUFree           *int64 `bson:"cpu_free"`
			// Earlier versions and other platforms.
			CentralCacheFreeBytes  *int64 `bson:"central_cache_free_bytes"`
			TransferCacheFreeBytes *int64 `bson:"transfer_cache_free_bytes"`
			ThreadCacheFreeBytes   *int64 `bson:"thread_cache_free_bytes"`
		} `bson:"tcmalloc"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#metrics
	documentMetrics struct {
		Cursor struct {
			TotalOpened *int64 `bson:"totalOpened"`
			TimedOut    *int64 `bson:"timedOut"`
			Open        struct {
				NoTimeout *int64 `bson:"noTimeout"`
				Total     *int64 `bson:"total"`
			} `bson:"open"`
			Lifespan *documentCursorLifespan `bson:"lifespan"`
		} `bson:"cursor"`
		Document *struct {
			Deleted  int64 `bson:"deleted"`
			Inserted int64 `bson:"inserted"`
			Returned int64 `bson:"returned"`
			Updated  int64 `bson:"updated"`
		} `bson:"document"` // mongod only
		QueryExecutor struct {
			Scanned        *int64 `bson:"scanned"`        // mongod only
			ScannedObjects *int64 `bson:"scannedObjects"` // mongod only
		} `bson:"queryExecutor"`
	}
	documentCursorLifespan struct {
		LessThan1Second             int64 `bson:"lessThan1Second"`
		LessThan5Seconds            int64 `bson:"lessThan5Seconds"`
		LessThan15Seconds           int64 `bson:"lessThan15Seconds"`
		LessThan30Seconds           int64 `bson:"lessThan30Seconds"`
		LessThan1Minute             int64 `bson:"lessThan1Minute"`
		LessThan10Minutes           int64 `bson:"lessThan10Minutes"`
		GreaterThanOrEqual10Minutes int64 `bson:"greaterThanOrEqual10Minutes"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#asserts
	documentAsserts struct {
		Regular   int64 `bson:"regular"`
		Warning   int64 `bson:"warning"`
		Msg       int64 `bson:"msg"`
		User      int64 `bson:"user"`
		Tripwire  int64 `bson:"tripwire"`
		Rollovers int64 `bson:"rollovers"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#transactions
	documentTransactions struct {
		CurrentActive   *int64               `bson:"currentActive"`
		CurrentInactive *int64               `bson:"currentInactive"`
		CurrentOpen     *int64               `bson:"currentOpen"`
		CurrentPrepared *int64               `bson:"currentPrepared"` // mongod only
		TotalAborted    *int64               `bson:"totalAborted"`
		TotalCommitted  *int64               `bson:"totalCommitted"`
		TotalStarted    *int64               `bson:"totalStarted"`
		TotalPrepared   *int64               `bson:"totalPrepared"`
		CommitTypes     *documentCommitTypes `bson:"commitTypes"` // mongos only
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#mongodb-serverstatus-serverstatus.transactions.commitTypes
	documentCommitTypes struct {
		NoShards         documentCommitType `bson:"noShards"`
		SingleShard      documentCommitType `bson:"singleShard"`
		SingleWriteShard documentCommitType `bson:"singleWriteShard"`
		ReadOnly         documentCommitType `bson:"readOnly"`
		TwoPhaseCommit   documentCommitType `bson:"twoPhaseCommit"`
		RecoverWithToken documentCommitType `bson:"recoverWithToken"`
	}
	documentCommitType struct {
		Initiated                int64 `bson:"initiated"`
		Successful               int64 `bson:"successful"`
		SuccessfulDurationMicros int64 `bson:"successfulDurationMicros"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#globallock
	documentGlobalLock struct {
		CurrentQueue  *documentReadersWriters `bson:"currentQueue"`
		ActiveClients *documentReadersWriters `bson:"activeClients"`
	}
	documentReadersWriters struct {
		Readers int64 `bson:"readers"`
		Writers int64 `bson:"writers"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#mongodb-serverstatus-serverstatus.locks
	documentLocks struct {
		Global     *documentLockType `bson:"Global"`
		Database   *documentLockType `bson:"Database"`
		Collection *documentLockType `bson:"Collection"`
		Mutex      *documentLockType `bson:"Mutex"`
		Metadata   *documentLockType `bson:"Metadata"`
		Oplog      *documentLockType `bson:"oplog"`
	}
	documentLockType struct {
		AcquireCount documentLockModes `bson:"acquireCount"`
	}
	documentLockModes struct {
		Shared          int64 `bson:"R"`
		Exclusive       int64 `bson:"W"`
		IntentShared    int64 `bson:"r"`
		IntentExclusive int64 `bson:"w"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#wiredtiger
	documentWiredTiger struct {
		ConcurrentTransactions *documentTicketPools `bson:"concurrentTransactions"` // before MongoDB 8.0
		Cache                  struct {
			BytesCurrentlyInCache    int64 `bson:"bytes currently in the cache"`
			TrackedDirtyBytesInCache int64 `bson:"tracked dirty bytes in the cache"`
			UnmodifiedPagesEvicted   int64 `bson:"unmodified pages evicted"`
			ModifiedPagesEvicted     int64 `bson:"modified pages evicted"`
			PagesReadIntoCache       int64 `bson:"pages read into cache"`
			PagesWrittenFromCache    int64 `bson:"pages written from cache"`
		} `bson:"cache"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#queues
	documentQueues struct {
		Execution *documentTicketPools `bson:"execution"` // MongoDB 8.0 and later, mongod only
	}
	documentTicketPools struct {
		Read  documentTickets `bson:"read"`
		Write documentTickets `bson:"write"`
	}
	documentTickets struct {
		Out       *int64 `bson:"out"`
		Available *int64 `bson:"available"`
	}
)

// https://www.mongodb.com/docs/manual/reference/command/dbStats/
type documentDBStats struct {
	Collections int64 `bson:"collections"`
	Views       int64 `bson:"views"`
	Indexes     int64 `bson:"indexes"`
	Objects     int64 `bson:"objects"`
	DataSize    int64 `bson:"dataSize"`
	IndexSize   int64 `bson:"indexSize"`
	StorageSize int64 `bson:"storageSize"`
}

// https://www.mongodb.com/docs/manual/reference/command/replSetGetStatus/
type documentReplSetStatus struct {
	Date    time.Time               `bson:"date"`
	Members []documentReplSetMember `bson:"members"`
}

type documentReplSetMember struct {
	Name       string    `bson:"name"`
	Self       *bool     `bson:"self"` // only on the member that replies
	State      int       `bson:"state"`
	Health     int       `bson:"health"`
	OptimeDate time.Time `bson:"optimeDate"`
	Uptime     int64     `bson:"uptime"`
	// Only about the other members.
	LastHeartbeatRecv *time.Time `bson:"lastHeartbeatRecv"`
	PingMs            *int64     `bson:"pingMs"`
}

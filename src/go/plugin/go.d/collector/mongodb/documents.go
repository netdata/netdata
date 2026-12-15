// SPDX-License-Identifier: GPL-3.0-or-later

package mongo

import "time"

// https://www.mongodb.com/docs/manual/reference/command/serverStatus
type documentServerStatus struct {
	Process      string                  `bson:"process"` // mongod|mongos
	OpCounters   documentOpCounters      `bson:"opcounters"`
	OpLatencies  *documentOpLatencies    `bson:"opLatencies"` // mongod only
	Connections  documentConnections     `bson:"connections"`
	Network      documentNetwork         `bson:"network"`
	Memory       documentMemory          `bson:"mem"`
	Metrics      documentMetrics         `bson:"metrics"`
	ExtraInfo    documentExtraInfo       `bson:"extra_info"`
	Asserts      documentAsserts         `bson:"asserts"`
	Transactions *documentTransactions   `bson:"transactions"` // mongod in 3.6.3+ and on mongos in 4.2+
	GlobalLock   *documentGlobalLock     `bson:"globalLock"`
	Tcmalloc     *documentTCMallocStatus `bson:"tcmalloc"`
	Locks        *documentLocks          `bson:"locks"`
	WiredTiger   *documentWiredTiger     `bson:"wiredTiger"`
	Repl         any                     `bson:"repl"`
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
		NumSlowDNSOperations *int64 `bson:"numSlowDNSOperations"` // 4.4+
		NumSlowSSLOperations *int64 `bson:"numSlowSSLOperations"` // 4.4+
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
	documentTCMallocStatus struct {
		Generic *struct {
			CurrentAllocatedBytes int64 `bson:"current_allocated_bytes"`
		} `bson:"generic"`
		Tcmalloc *struct {
			PageheapFreeBytes      int64 `bson:"pageheap_free_bytes"`
			PageheapUnmappedBytes  int64 `bson:"pageheap_unmapped_bytes"`
			CentralCacheFreeBytes  int64 `bson:"central_cache_free_bytes"`
			TransferCacheFreeBytes int64 `bson:"transfer_cache_free_bytes"`
			ThreadCacheFreeBytes   int64 `bson:"thread_cache_free_bytes"`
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
			Lifespan *struct {
				GreaterThanOrEqual10Minutes int64 `bson:"greaterThanOrEqual10Minutes"`
				LessThan10Minutes           int64 `bson:"lessThan10Minutes"`
				LessThan15Seconds           int64 `bson:"lessThan15Seconds"`
				LessThan1Minute             int64 `bson:"lessThan1Minute"`
				LessThan1Second             int64 `bson:"lessThan1Second"`
				LessThan30Seconds           int64 `bson:"lessThan30Seconds"`
				LessThan5Seconds            int64 `bson:"lessThan5Seconds"`
			} `bson:"lifespan"`
		} `bson:"cursor"`
		Document struct {
			Deleted  int64 `bson:"deleted"`
			Inserted int64 `bson:"inserted"`
			Returned int64 `bson:"returned"`
			Updated  int64 `bson:"updated"`
		} `bson:"document"`
		QueryExecutor struct {
			Scanned        int64 `bson:"scanned"`
			ScannedObjects int64 `bson:"scannedObjects"`
		} `bson:"queryExecutor"`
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
		CurrentActive   *int64                           `bson:"currentActive"`   // mongod in 4.0.2+ and mongos in 4.2.1+
		CurrentInactive *int64                           `bson:"currentInactive"` // mongod in 4.0.2+ and mongos in 4.2.1+
		CurrentOpen     *int64                           `bson:"currentOpen"`     // mongod in 4.0.2+ and mongos in 4.2.1+
		CurrentPrepared *int64                           `bson:"currentPrepared"` // 4.2+ mongod only
		TotalAborted    *int64                           `bson:"totalAborted"`    // mongod in 4.0.2+ and mongos in 4.2+
		TotalCommitted  *int64                           `bson:"totalCommitted"`  // mongod in 4.0.2+ and mongos in 4.2+
		TotalStarted    *int64                           `bson:"totalStarted"`    // mongod in 4.0.2+ and mongos in 4.2+
		TotalPrepared   *int64                           `bson:"totalPrepared"`   // mongod in 4.0.2+ and mongos in 4.2+
		CommitTypes     *documentTransactionsCommitTypes `bson:"commitTypes"`     // mongos only
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#mongodb-serverstatus-serverstatus.transactions.commitTypes
	documentTransactionsCommitTypes struct {
		NoShards         documentTransactionsCommitType `bson:"noShards"`
		SingleShard      documentTransactionsCommitType `bson:"singleShard"`
		SingleWriteShard documentTransactionsCommitType `bson:"singleWriteShard"`
		ReadOnly         documentTransactionsCommitType `bson:"readOnly"`
		TwoPhaseCommit   documentTransactionsCommitType `bson:"twoPhaseCommit"`
		RecoverWithToken documentTransactionsCommitType `bson:"recoverWithToken"`
	}
	documentTransactionsCommitType struct {
		Initiated                int64 `bson:"initiated"`
		Successful               int64 `bson:"successful"`
		SuccessfulDurationMicros int64 `bson:"successfulDurationMicros"`
	}
	// https://www.mongodb.com/docs/manual/reference/command/serverStatus/#globallock
	documentGlobalLock struct {
		CurrentQueue *struct {
			Readers int64 `bson:"readers"`
			Writers int64 `bson:"writers"`
		} `bson:"currentQueue"`
		ActiveClients *struct {
			Readers int64 `bson:"readers"`
			Writers int64 `bson:"writers"`
		} `bson:"activeClients"`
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
		ConcurrentTransaction struct {
			Write struct {
				Out       int `bson:"out"`
				Available int `bson:"available"`
			} `bson:"write"`
			Read struct {
				Out       int `bson:"out"`
				Available int `bson:"available"`
			} `bson:"read"`
		} `bson:"concurrentTransactions"`
		Cache struct {
			BytesCurrentlyInCache int `bson:"bytes currently in the cache"`

			TrackedDirtyBytesInCache int `bson:"tracked dirty bytes in the cache"`
			UnmodifiedPagesEvicted   int `bson:"unmodified pages evicted"`
			ModifiedPagesEvicted     int `bson:"modified pages evicted"`
			PagesReadIntoCache       int `bson:"pages read into cache"`
			PagesWrittenFromCache    int `bson:"pages written from cache"`
		} `bson:"cache"`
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

type (
	documentReplSetMember struct {
		Name       string    `bson:"name"`
		Self       *bool     `bson:"self"`
		State      int       `bson:"state"`
		Health     int       `bson:"health"`
		OptimeDate time.Time `bson:"optimeDate"`

		LastHeartbeatRecv *time.Time `bson:"lastHeartbeatRecv"`
		PingMs            *int64     `bson:"pingMs"`
		Uptime            int64      `bson:"uptime"`
	}
)

type documentAggrResults struct {
	Bool  bool  `bson:"_id"`
	Count int64 `bson:"count"`
}

type (
	documentAggrResult struct {
		True  int64
		False int64
	}
)

type documentPartitionedResult struct {
	Partitioned   int64
	UnPartitioned int64
}

type documentShardNodesResult struct {
	ShardAware   int64
	ShardUnaware int64
}

type documentShardChunks struct {
	Shard  string
	Chunks int64
}

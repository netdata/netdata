// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"database/sql"
	"slices"
	"sort"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type collectedMetrics struct {
	serverMetrics
	// The running time histograms are cumulative, so they outlive each cycle's serverMetrics.
	xactTimeHist  *runningTimeHistogram
	queryTimeHist *runningTimeHistogram

	dbs       map[string]*dbMetrics
	tables    map[tableKey]*tableMetrics
	indexes   map[indexKey]*indexMetrics
	replApps  map[string]*replStandbyAppMetrics
	replSlots map[string]*replSlotMetrics
}

// serverMetrics are the server-wide observations of one collection cycle.
type serverMetrics struct {
	uptime int64

	// Indexed like catalogRelkinds.
	relkindCount [len(catalogRelkinds)]int64
	relkindSize  [len(catalogRelkinds)]int64

	connUsed                      int64
	connStateActive               int64
	connStateIdle                 int64
	connStateIdleInTrans          int64
	connStateIdleInTransAborted   int64
	connStateFastpathFunctionCall int64
	connStateDisabled             int64

	checkpointsTimed    int64
	checkpointsReq      int64
	checkpointWriteTime int64
	checkpointSyncTime  int64
	buffersCheckpoint   int64
	buffersClean        int64
	maxwrittenClean     int64
	buffersBackend      int64
	buffersBackendFsync int64
	buffersAlloc        int64

	oldestXID                         int64
	percentTowardsWraparound          int64
	percentTowardsEmergencyAutovacuum int64

	walWrites            sql.NullInt64 // NULL on a standby that does not stream
	walRecycledFiles     int64
	walWrittenFiles      int64
	walArchiveFilesReady int64
	walArchiveFilesDone  int64

	autovacuumWorkersAnalyze       int64
	autovacuumWorkersVacuumAnalyze int64
	autovacuumWorkersVacuum        int64
	autovacuumWorkersVacuumFreeze  int64
	autovacuumWorkersBrinSummarize int64

	activeSessions [waitClassCount]int64

	locksHeld int64 // granted locks of the collected modes in all databases
}

type dbMetrics struct {
	inst *dbInstruments
	name string

	// listed: the last successful statistics query listed the database. A database stays while that query fails.
	listed        bool
	statsRead     bool // this cycle read the database statistics
	conflictsRead bool // this cycle read the recovery conflicts
	ratioSent     bool // a transactions ratio was sent, so the next one is a share of the increase since then

	numBackends  int64
	datConnLimit int64
	xactCommit   incDelta
	xactRollback incDelta
	blksRead     incDelta
	blksHit      incDelta
	tupReturned  incDelta
	tupFetched   incDelta
	tupInserted  int64
	tupUpdated   int64
	tupDeleted   int64
	conflicts    int64
	tempFiles    int64
	tempBytes    int64
	deadlocks    int64

	size *int64 // need 'connect' privilege for pg_database_size()

	// Derived in deriveMetrics.
	xactCommitPerc   float64
	xactRollbackPerc float64
	blksReadPerc     int64
	tupFetchedPerc   int64

	conflTablespace int64
	conflLock       int64
	conflSnapshot   int64
	conflBufferpin  int64
	conflDeadlock   int64

	// Indexed like lockModes.
	locksHeld    [len(lockModes)]int64
	locksAwaited [len(lockModes)]int64

	activeSessions [waitClassCount]int64
}

// waitClass groups pg_stat_activity wait_event_type values into the active sessions dimensions, in chart order.
type waitClass int

const (
	waitCPU waitClass = iota // not waiting: on CPU or runnable
	waitIO
	waitLock
	waitLWLock
	waitBuffer
	waitIPC
	waitClient
	waitTimeout
	waitExtension
	waitOther // a wait event type this collector does not know
	waitClassCount
)

// catalogRelkinds are the pg_class relkind codes in chart dimension order.
// https://www.postgresql.org/docs/current/catalog-pg-class.html
var catalogRelkinds = [...]string{"r", "i", "S", "t", "v", "m", "c", "f", "p", "I"}

// lockModes are the pg_locks modes in chart dimension order. Other modes, such as SIReadLock, are not collected.
// https://github.com/postgres/postgres/blob/7c34555f8c39eeefcc45b3c3f027d7a063d738fc/src/include/storage/lockdefs.h#L36-L45
var lockModes = [...]string{
	"AccessShareLock",
	"RowShareLock",
	"RowExclusiveLock",
	"ShareUpdateExclusiveLock",
	"ShareLock",
	"ShareRowExclusiveLock",
	"ExclusiveLock",
	"AccessExclusiveLock",
}

// waitClassNames are the metric name suffixes and chart dimension names, indexed by waitClass.
var waitClassNames = [waitClassCount]string{
	"cpu", "io", "lock", "lwlock", "buffer", "ipc", "client", "timeout", "extension", "other",
}

// waitClassOf maps a wait_event_type ("" for NULL) to its class. PostgreSQL 19 renamed BufferPin to Buffer.
func waitClassOf(waitEventType string) waitClass {
	switch waitEventType {
	case "":
		return waitCPU
	case "IO":
		return waitIO
	case "Lock":
		return waitLock
	case "LWLock":
		return waitLWLock
	case "BufferPin", "Buffer":
		return waitBuffer
	case "IPC":
		return waitIPC
	case "Client":
		return waitClient
	case "Timeout":
		return waitTimeout
	case "Extension":
		return waitExtension
	default:
		return waitOther
	}
}

type replStandbyAppMetrics struct {
	inst *replAppInstruments
	name string

	deltaRead, lagRead bool // this cycle's delta and lag queries listed the application

	walSentDelta   int64
	walWriteDelta  int64
	walFlushDelta  int64
	walReplayDelta int64

	walWriteLag  int64
	walFlushLag  int64
	walReplayLag int64
}

// listed reports which of this cycle's queries listed the application. A query that failed partway does not count:
// its rows are incomplete.
func (m *replStandbyAppMetrics) listed(ok *[opCount]bool) (delta, lag bool) {
	return m.deltaRead && ok[opStandbyWALDelta], m.lagRead && ok[opStandbyWALLag]
}

type replSlotMetrics struct {
	inst *replSlotInstruments
	name string

	updated bool

	walKeep int64
	files   int64
}

type tableMetrics struct {
	inst                  *tableInstruments
	owner                 *sql.DB
	oid                   uint32
	updated, ioUpdated    bool
	sampled, ioSampled    bool
	bloatValid, nullValid bool
	name                  string
	parentName            string
	db                    string
	schema                string

	// pg_stat_user_tables
	seqScan            int64
	seqTupRead         int64
	idxScan            int64
	idxTupFetch        int64
	nTupIns            int64
	nTupUpd            incDelta
	nTupDel            int64
	nTupHotUpd         incDelta
	nLiveTup           int64
	nDeadTup           int64
	lastVacuumAgo      int64
	lastAutoVacuumAgo  int64
	lastAnalyzeAgo     int64
	lastAutoAnalyzeAgo int64
	vacuumCount        int64
	autovacuumCount    int64
	analyzeCount       int64
	autoAnalyzeCount   int64

	// pg_statio_user_tables
	heapBlksRead  incDelta
	heapBlksHit   incDelta
	idxBlksRead   incDelta
	idxBlksHit    incDelta
	toastBlksRead incDelta
	toastBlksHit  incDelta
	tidxBlksRead  incDelta
	tidxBlksHit   incDelta

	totalSize int64

	bloatSize     *int64 // need 'SELECT' access to the table
	bloatSizePerc *int64 // need 'SELECT' access to the table
	nullColumns   *int64 // need 'SELECT' access to the table

	// Derived in deriveMetrics.
	nTupHotUpdPerc    derivedPerc
	heapBlksReadPerc  derivedPerc
	idxBlksReadPerc   derivedPerc
	toastBlksReadPerc derivedPerc
	tidxBlksReadPerc  derivedPerc
}

// derivedPerc is a percentage of two deltas; ok is false unless both observations behind each delta are known.
type derivedPerc struct {
	value int64
	ok    bool
}

type indexMetrics struct {
	inst        *indexInstruments
	owner       *sql.DB
	oid         uint32
	bloatValid  bool
	name        string
	relname     string // PostgreSQL name; name is its chart-safe form
	db          string
	schema      string
	table       string
	parentTable string

	updated bool

	idxScan     int64
	idxTupRead  int64
	idxTupFetch int64

	size int64

	bloatSize     *int64 // need 'SELECT' access to the table
	bloatSizePerc *int64 // need 'SELECT' access to the table
}

// Map keys hold the chart identity fields separately; joined strings are ambiguous
// ("pk"+"order_items" vs "pk_order"+"items").
type tableKey struct{ db, schema, name string }

type indexKey struct{ db, schema, table, name string }

func (m *tableMetrics) key() tableKey { return tableKey{db: m.db, schema: m.schema, name: m.name} }

func (m *indexMetrics) key() indexKey {
	return indexKey{db: m.db, schema: m.schema, table: m.table, name: m.name}
}

type incDelta struct{ prev, last int64 }

func (pc *incDelta) delta() int64 { return pc.last - pc.prev }

// Unknown I/O pairs stay unavailable until a complete source observation.
func newTableMetrics(owner *sql.DB, oid uint32, name, db, schema string) *tableMetrics {
	return &tableMetrics{
		owner:         owner,
		oid:           oid,
		name:          name,
		db:            db,
		schema:        schema,
		heapBlksRead:  incDelta{last: -1},
		heapBlksHit:   incDelta{last: -1},
		idxBlksRead:   incDelta{last: -1},
		idxBlksHit:    incDelta{last: -1},
		toastBlksRead: incDelta{last: -1},
		toastBlksHit:  incDelta{last: -1},
		tidxBlksRead:  incDelta{last: -1},
		tidxBlksHit:   incDelta{last: -1},
	}
}

// Each scrape counts observations in disjoint ranges. Only successful collections advance the cumulative point.
type runningTimeHistogram struct {
	point  metrix.HistogramPoint
	counts []uint64 // includes the implicit +Inf range
	sum    float64
}

func newRunningTimeHistogram(bounds []float64) *runningTimeHistogram {
	bounds = slices.Clone(bounds)
	slices.Sort(bounds)
	bounds = slices.Compact(bounds)
	h := &runningTimeHistogram{counts: make([]uint64, len(bounds)+1)}
	for _, upper := range bounds {
		h.point.Buckets = append(h.point.Buckets, metrix.BucketPoint{UpperBound: upper})
	}
	return h
}

func (h *runningTimeHistogram) resetSample() {
	clear(h.counts)
	h.sum = 0
}

func (h *runningTimeHistogram) observe(v float64) {
	i := sort.Search(len(h.point.Buckets), func(i int) bool { return h.point.Buckets[i].UpperBound >= v })
	h.counts[i]++
	h.sum += v
}

func (h *runningTimeHistogram) commitSample() {
	var count uint64
	for i := range h.point.Buckets {
		count += h.counts[i]
		h.point.Buckets[i].CumulativeCount += float64(count)
	}
	h.point.Count += float64(count + h.counts[len(h.point.Buckets)])
	h.point.Sum += h.sum
}

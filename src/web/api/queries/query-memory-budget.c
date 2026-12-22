// SPDX-License-Identifier: GPL-3.0-or-later

#include "query-internal.h"
#include "query-memory-budget.h"
#include "daemon/pulse/pulse-daemon-memory.h"

// ----------------------------------------------------------------------------
// Why this exists
//
// A query's memory demand is driven by untrusted external input: RRDR is
// points x dimensions, points is capped at 86400 but dimensions are not. Every
// allocator on the query path (mallocz, ONEWAYALLOC, ARAL) is NEVERNULL and calls
// fatal() when it cannot allocate, so a single wide request could kill the agent -
// either directly or by inviting the OOM killer.
//
// So we reserve before we allocate: the QUERY_TARGET arrays as they grow, the starting
// result when the query is admitted, each grouping result and the cardinality fold once
// their size is known, and the response once the result exists. The reservations are
// judged under one lock against the per-query cap, the total cap and the free-RAM
// headroom, so concurrent queries cannot all pass the same check, and they are released
// when the target is freed and when the response is written. Measured usage
// (ONEWAYALLOC's byte counter plus the target arrays) backs this up while a query runs.

static struct {
    uint64_t reserve_bytes;     // keep this much system RAM free (0 = system-aware check disabled)
    uint64_t max_total_bytes;   // ceiling on all concurrent query memory (0 = no ceiling)
    uint64_t max_query_bytes;   // ceiling on a single query (0 = no ceiling)
    bool enabled;

    // Reservations are guarded by a lock rather than by atomics on individual counters.
    // The admission predicate spans two quantities at once, and a compare-exchange can
    // only make ONE of them atomic: whichever quantity was left outside the CAS could move
    // between the check and the update, letting two callers both pass.
    //
    // This is not a hot path (once per query, plus O(log n) array growths), so a lock
    // costs nothing measurable and makes the predicate obviously correct.
    SPINLOCK spinlock;

    // everything reserved: QUERY_TARGET arrays + admitted RRDR and response estimates,
    // held until released. Enforced against the total cap and the free-RAM headroom.
    uint64_t reserved_bytes;

    // the free-RAM headroom, sampled and cached UNDER THE LOCK. It lives here rather
    // than being passed in by the caller so that the value a reservation is judged
    // against cannot change between the sample and the commit, and so that concurrent
    // reservations are all judged against the same reading.
    uint64_t headroom_bytes;
    usec_t headroom_ut;

    // The memory total the limits above were sized against, plus which of them we are
    // allowed to resize. A container or systemd unit can have its limit changed while we
    // run, and limits computed once at startup then describe a machine that no longer
    // exists - too small to be useful if the limit grew, or larger than the whole cgroup
    // if it shrank, which refuses every query until a restart.
    uint64_t sized_for_ram_bytes;
    usec_t applied_sample_ut;   // the memory sample the limits and the headroom come from
    bool reserve_auto;
    bool max_total_auto;
    bool max_query_auto;

    uint64_t rejections;        // atomic, deliberately outside the lock
} qmb = { .spinlock = SPINLOCK_INITIALIZER };

// The limits can be rewritten while queries run (query_memory_headroom_refresh()), so every
// access to them is atomic: a reader may see the value before or after a resize, never a torn one.
#define QMB_GET(field)          __atomic_load_n(&qmb.field, __ATOMIC_RELAXED)
#define QMB_SET(field, value)   __atomic_store_n(&qmb.field, (value), __ATOMIC_RELAXED)

void query_memory_budget_defaults(uint64_t ram_total_bytes,
                                  uint64_t *reserve_bytes,
                                  uint64_t *max_total_bytes,
                                  uint64_t *max_query_bytes) {
    if(!ram_total_bytes) {
        // we cannot see how much memory we may use, so the system-aware check is
        // impossible; keep fixed caps so a single absurd query is still refused
        *reserve_bytes = 0;
        *max_total_bytes = 128ULL * 1024 * 1024;
        *max_query_bytes = 64ULL * 1024 * 1024;
        return;
    }

    // Deliberately HALF of the DBENGINE out-of-memory protection, which is
    // min(RAM/10, 5GiB), so the two fire in order: DBENGINE hands back its reclaimable
    // caches first, and only if that was not enough do we start refusing queries.
    *reserve_bytes = ram_total_bytes / 20;
    if(*reserve_bytes > 5ULL * 1024 * 1024 * 1024 / 2)
        *reserve_bytes = 5ULL * 1024 * 1024 * 1024 / 2;

    *max_total_bytes = ram_total_bytes / 4;
    if(*max_total_bytes < 128ULL * 1024 * 1024)
        *max_total_bytes = 128ULL * 1024 * 1024;

    *max_query_bytes = ram_total_bytes / 10;
    if(*max_query_bytes < 64ULL * 1024 * 1024)
        *max_query_bytes = 64ULL * 1024 * 1024;
}

void query_memory_budget_init(uint64_t ram_total_bytes,
                              uint64_t reserve_bytes, bool reserve_auto,
                              uint64_t max_total_bytes, bool max_total_auto,
                              uint64_t max_query_bytes, bool max_query_auto) {
    qmb.sized_for_ram_bytes = ram_total_bytes;
    qmb.reserve_auto = reserve_auto;
    qmb.max_total_auto = max_total_auto;
    qmb.max_query_auto = max_query_auto;

    // start unrestricted: a read that lands before the first refresh must not behave
    // as if there were no memory left
    qmb.headroom_bytes = UINT64_MAX;
    qmb.headroom_ut = 0;

    QMB_SET(reserve_bytes, reserve_bytes);
    QMB_SET(max_total_bytes, max_total_bytes);
    QMB_SET(max_query_bytes, max_query_bytes);
    QMB_SET(enabled, (reserve_bytes || max_total_bytes || max_query_bytes));
}

bool query_memory_budget_enabled(void) {
    return QMB_GET(enabled);
}

// ----------------------------------------------------------------------------
// saturating arithmetic - an absurd request must be refused, never fatal()

static inline uint64_t sat_mul(uint64_t a, uint64_t b) {
    uint64_t r;
    if(unlikely(__builtin_mul_overflow(a, b, &r)))
        return UINT64_MAX;
    return r;
}

static inline uint64_t sat_add(uint64_t a, uint64_t b) {
    uint64_t r;
    if(unlikely(__builtin_add_overflow(a, b, &r)))
        return UINT64_MAX;
    return r;
}

// ----------------------------------------------------------------------------
// estimation

// rrdr_create() allocates 3 arrays of points x dimensions: v, o and ar.
#define RRDR_BYTES_PER_CELL \
    (sizeof(NETDATA_DOUBLE) + sizeof(RRDR_VALUE_FLAGS) + sizeof(NETDATA_DOUBLE))

// rrdr_create() also allocates these per dimension: od, di, dn, du.
#define RRDR_BYTES_PER_DIMENSION \
    (sizeof(RRDR_DIMENSION_FLAGS) + 3 * sizeof(STRING *))

// Each group-by pass chains ANOTHER RRDR, sized by the groups it produces, which carries
// these n x d arrays on top of v + o + ar: gbc always, arc on a final pass that needs raw
// anomaly contributors, vh and hgbc when hidden dimensions feed a percentage. All are
// counted - see rrd2rrdr_group_by_initialize().
#define RRDR_MEMBER_SIZE(member) sizeof(((RRDR *)0)->member[0])
#define RRDR_GROUP_BY_BYTES_PER_CELL                                             \
    (RRDR_BYTES_PER_CELL + RRDR_MEMBER_SIZE(gbc) + RRDR_MEMBER_SIZE(arc) +       \
     RRDR_MEMBER_SIZE(vh) + RRDR_MEMBER_SIZE(hgbc))

// Each group-by RRDR also carries these per (grouped) dimension. Taken from the RRDR
// members themselves so the estimate follows the struct. They dominate the cost of a
// wide query with few points. Finalization adds two uint32_t counters per group
// (expected_gbc, expected_hgbc in query-group-by-finalize.c).
#define RRDR_BYTES_PER_GROUP_BY_DIMENSION                                         \
    (RRDR_MEMBER_SIZE(dp) + RRDR_MEMBER_SIZE(dview) + RRDR_MEMBER_SIZE(dqp) +     \
     RRDR_MEMBER_SIZE(dgbc) + RRDR_MEMBER_SIZE(dgbs) + RRDR_MEMBER_SIZE(dl) +     \
     RRDR_MEMBER_SIZE(result_units) + 2 * sizeof(uint32_t))

// rrd2rrdr_group_by_initialize() builds one `struct rrdr_group_by_entry` per queried
// dimension. That struct is private to query-group-by-init.c, so we cannot sizeof()
// it here - this mirrors its layout (2 size_t, 4 STRING pointers, a flags byte padded
// to a pointer, a DICTIONARY pointer).
#define RRDR_BYTES_PER_GROUP_BY_ENTRY (2 * sizeof(size_t) + 5 * sizeof(void *) + sizeof(uint64_t))

// What admission reserves: the RRDR the query starts with, before any grouping is known.
//   - v1 queries keep every queried metric: one RRDR of points x queried metrics.
//   - v2+ queries pass each metric through a one-column scratch RRDR and group it as it
//     goes, so they start with that RRDR and the group-by entries table. The group-by
//     RRDRs are sized by the groups they produce, which is only known once the groups
//     are built: rrd2rrdr_group_by_initialize() reserves each one at its real size
//     (query_memory_group_by_rrdr_bytes()) right before allocating it, and the
//     cardinality fold does the same (query_memory_cardinality_fold_bytes()).
// Both also hold the per-metric query pipeline array (rrd2rrdr's `ops`).
uint64_t query_memory_estimate(QUERY_TARGET *qt) {
    if(unlikely(!qt))
        return 0;

    const uint64_t points = qt->window.points;
    const uint64_t dimensions = qt->query.used;

    if(!points || !dimensions)
        return 0;

    const uint64_t columns = (qt->request.version < 2) ? dimensions : 1;

    uint64_t bytes = sat_mul(sat_mul(points, columns), RRDR_BYTES_PER_CELL);
    bytes = sat_add(bytes, sat_mul(columns, RRDR_BYTES_PER_DIMENSION));
    bytes = sat_add(bytes, sat_mul(points, sizeof(time_t)));
    bytes = sat_add(bytes, sat_mul(dimensions, sizeof(void *)));

    if(qt->request.version >= 2)
        bytes = sat_add(bytes, sat_mul(dimensions, RRDR_BYTES_PER_GROUP_BY_ENTRY));

    return bytes;
}

uint64_t query_memory_group_by_rrdr_bytes(uint64_t dimensions, uint64_t points) {
    uint64_t bytes = sat_mul(sat_mul(points, dimensions), RRDR_GROUP_BY_BYTES_PER_CELL);
    bytes = sat_add(bytes, sat_mul(dimensions, RRDR_BYTES_PER_DIMENSION + RRDR_BYTES_PER_GROUP_BY_DIMENSION));
    return sat_add(bytes, sat_mul(points, sizeof(time_t)));
}

// rrd2rrdr_cardinality_limit() folds a too-wide result by building a SECOND, narrower
// RRDR next to the first one - both exist at the same time - plus three temporaries per
// source dimension: a contribution, a sortable {index, contribution, id} and a new slot.
uint64_t query_memory_cardinality_fold_bytes(uint64_t source_dimensions, uint64_t folded_dimensions, uint64_t points) {
    // the folded RRDR mirrors the group-by arrays of its source, and records where each
    // folded dimension came from
    uint64_t bytes = query_memory_group_by_rrdr_bytes(folded_dimensions, points);
    bytes = sat_add(bytes, sat_mul(folded_dimensions, sizeof(size_t)));

    return sat_add(bytes, sat_mul(source_dimensions, sizeof(NETDATA_DOUBLE) +
                                                     sizeof(size_t) + sizeof(NETDATA_DOUBLE) + sizeof(void *) +
                                                     sizeof(uint32_t)));
}

// ----------------------------------------------------------------------------
// output estimation
//
// The formatted response is written into a BUFFER after the RRDR is complete and
// while it still exists, so the two coexist. Measured on a real agent, json2 with
// minify and mostly-zero anomaly rates printed ~12 bytes per value cell; csv/json
// print one number per cell. The figures below are a typical-case allowance, not a
// worst case (a number may print up to NETDATA_DOUBLE_MAX_PRINTED_LENGTH): the formatters reserve
// each row before writing it and grow this reservation when the estimate falls short
// (rrdr_output_reserve()), so for the rows and the json2 tail under-estimating costs a late
// refusal, not a crash. The headers before the first row (dimension names, labels) are
// covered by QUERY_OUTPUT_BYTES_PER_DIMENSION only: an allowance, not a bound.

#define QUERY_OUTPUT_BYTES_PER_CELL_JSON2   32  // value, anomaly rate, annotations per dimension
#define QUERY_OUTPUT_BYTES_PER_CELL         16  // one number and its separator
#define QUERY_OUTPUT_BYTES_PER_ROW          64  // timestamp and row punctuation
#define QUERY_OUTPUT_BYTES_PER_DIMENSION    256 // names, labels and summaries in the wrapper
#define QUERY_OUTPUT_BYTES_FIXED            (16 * 1024) // the rest of the wrapper

// the wrapper and the headers: dimension names, labels and summaries, plus a fixed part
uint64_t query_memory_output_metadata_bytes(QUERY_TARGET *qt) {
    if(unlikely(!qt))
        return 0;

    return sat_add(sat_mul(qt->query.used, QUERY_OUTPUT_BYTES_PER_DIMENSION), QUERY_OUTPUT_BYTES_FIXED);
}

// rows, columns: the size of the result being formatted (after grouping, folding and trimming)
uint64_t query_memory_output_estimate(QUERY_TARGET *qt, uint64_t rows, uint64_t columns) {
    if(unlikely(!qt))
        return 0;

    // a response without rows still carries its metadata
    uint64_t bytes = query_memory_output_metadata_bytes(qt);
    if(!rows || !columns)
        return sat_add(bytes, bytes / 2);

    uint64_t per_cell = QUERY_OUTPUT_BYTES_PER_CELL;
    switch(qt->request.format) {
        case DATASOURCE_JSON2:
            per_cell = QUERY_OUTPUT_BYTES_PER_CELL_JSON2;
            break;

        case DATASOURCE_SSV:
        case DATASOURCE_SSV_COMMA:
        case DATASOURCE_JS_ARRAY:
            // one aggregated value per row
            columns = 1;
            break;

        case DATASOURCE_JSON:
            // wrapped json writes the rows a second time for the anomaly rates
            if((qt->window.options & RRDR_OPTION_JSON_WRAP) && (qt->window.options & RRDR_OPTION_RETURN_JWAR))
                rows = sat_mul(rows, 2);
            break;

        default:
            break;
    }

    bytes = sat_add(bytes, sat_mul(sat_mul(rows, columns), per_cell));
    bytes = sat_add(bytes, sat_mul(rows, QUERY_OUTPUT_BYTES_PER_ROW));

    // buffer_increase() grows by half its size: the buffer can hold 1.5x what it contains
    return sat_add(bytes, bytes / 2);
}

// ----------------------------------------------------------------------------
// budget
//
// Three independent checks, each disabled by setting its limit to 0:
//   - max_query_bytes : one query cannot be larger than this
//   - max_total_bytes : all query memory together cannot exceed this
//   - reserve_bytes   : running the query must not eat into the RAM we keep free
//
// They are kept separate rather than folded into a single "budget" number so that
// each rejection can say which limit was hit, and so the reserve check compares
// against live system memory instead of a figure derived from it.

uint64_t query_memory_used_bytes(void) {
    return (uint64_t)onewayalloc_allocated_memory() +
           (uint64_t)__atomic_load_n(&netdata_buffers_statistics.query_targets_size, __ATOMIC_RELAXED);
}

uint64_t query_memory_in_flight_bytes(void) {
    spinlock_lock(&qmb.spinlock);
    const uint64_t reserved = qmb.reserved_bytes;
    spinlock_unlock(&qmb.spinlock);
    return reserved;
}

uint64_t query_memory_rejections(void) {
    return __atomic_load_n(&qmb.rejections, __ATOMIC_RELAXED);
}

void query_memory_count_rejection(void) {
    __atomic_add_fetch(&qmb.rejections, 1, __ATOMIC_RELAXED);
}

bool query_memory_is_essential(QUERY_TARGET *qt) {
    return qt && qt->request.query_source == QUERY_SOURCE_HEALTH;
}

// ----------------------------------------------------------------------------
// the one reservation primitive
//
// The QUERY_TARGET arrays, the results and the response all reserve through here,
// so every limit is evaluated and committed under the same lock and no two callers can
// pass on the same view of the state.
//
// Conservatism, stated plainly: a reservation stays against the free-RAM headroom for
// the query's whole run, even as it allocates and that memory starts showing up in
// ram_available_bytes. So the reserve check double-counts a query in flight and can
// refuse a query that would in fact have fit. That is the safe direction for an
// out-of-memory guard - discharging early would let the next reservation spend the
// same headroom before the once-a-second memory sample shows the allocation - and it
// clears as soon as the running queries finish (a pooled target keeps its modest arrays
// reserved until it is reused or freed).

// size_snprintf() renders 0 as "off", which reads wrong inside a sentence: a limit of 0 is
// disabled, so say that instead.
void query_memory_budget_describe(char *dst, size_t dst_size, uint64_t max_query, uint64_t max_total, uint64_t reserve) {
    char b_q[64], b_t[64], floor[192];

    if(max_query) size_snprintf(b_q, sizeof(b_q), max_query, "B", false);
    else strncpyz(b_q, "any amount (no limit)", sizeof(b_q) - 1);

    if(max_total) size_snprintf(b_t, sizeof(b_t), max_total, "B", false);
    else strncpyz(b_t, "any amount (no limit)", sizeof(b_t) - 1);

    if(reserve) {
        char b_r[64];
        size_snprintf(b_r, sizeof(b_r), reserve, "B", false);
        snprintfz(floor, sizeof(floor), "queries are refused when less than %s of system RAM would remain available", b_r);
    }
    else
        strncpyz(floor, "no free-RAM floor is enforced", sizeof(floor) - 1);

    snprintfz(dst, dst_size, "A single query may use up to %s, all concurrent queries up to %s, and %s.",
              b_q, b_t, floor);
}

// Apply one memory sample: resize the limits we derived from the memory total, and
// recompute the free-RAM headroom.
//
// The sample and its timestamp come from the system memory sampler (no I/O). A sample is
// applied only if it is newer than the last one applied, and the limits and the headroom
// change together under the lock: a thread that read an older sample and was delayed
// cannot put back the limits of a memory size that no longer exists.
//
// Only auto-derived limits move; anything the operator configured is left as they set it.
// This also runs when the free-RAM floor is off (queries memory protection = 0, or memory
// could not be read at startup): it is what resizes the derived caps.
static void query_memory_headroom_refresh(usec_t now_ut) {
    nd_log_limit_static_global_var(erl, 60, 0);

    const usec_t last_ut = __atomic_load_n(&qmb.headroom_ut, __ATOMIC_RELAXED);
    if(last_ut && now_ut - last_ut < 100 * USEC_PER_MS)
        return;

    // A sample older than OS_SYSTEM_MEMORY_MAX_AGE_UT (the sampler is stuck in a read)
    // comes back empty, and then only the fixed caps apply - as for dbengine's protection.
    usec_t sampled_ut = 0;
    OS_SYSTEM_MEMORY sm = os_system_memory_cached_at(OS_SYSTEM_MEMORY_MAX_AGE_UT, &sampled_ut);
    const bool ok = OS_SYSTEM_MEMORY_OK(sm);

    // pure arithmetic, outside the lock
    uint64_t reserve = 0, max_total = 0, max_query = 0;
    if(ok)
        query_memory_budget_defaults(sm.ram_total_bytes, &reserve, &max_total, &max_query);

    bool resized = false;
    uint64_t was = 0, new_query = 0, new_total = 0, new_reserve = 0;

    spinlock_lock(&qmb.spinlock);

    // Ages are judged by the clock now, under the lock: this thread may have been delayed
    // between reading its sample and getting here, while others applied newer ones.
    const usec_t locked_now_ut = now_monotonic_usec();

    // a sample that expired while this thread waited counts as a failed read
    const bool fresh = ok && locked_now_ut <= sampled_ut + OS_SYSTEM_MEMORY_MAX_AGE_UT;

    if(!fresh) {
        // The system cannot tell us; fixed caps only. But only once the sample we applied
        // has itself gone stale - a fresher reading applied meanwhile must stand.
        if(!qmb.applied_sample_ut || locked_now_ut > qmb.applied_sample_ut + OS_SYSTEM_MEMORY_MAX_AGE_UT)
            qmb.headroom_bytes = UINT64_MAX;
    }
    else if(sampled_ut > qmb.applied_sample_ut) {
        // newer than what is applied, and still fresh
        qmb.applied_sample_ut = sampled_ut;

        // The sampler re-reads the limit on every sample, so this is where a changed
        // container/unit limit shows up. Resize before computing the headroom, or we would
        // measure the new memory against limits sized for the old.
        was = QMB_GET(sized_for_ram_bytes);
        if(sm.ram_total_bytes != was) {
            QMB_SET(sized_for_ram_bytes, sm.ram_total_bytes);
            if(qmb.reserve_auto)   QMB_SET(reserve_bytes, reserve);
            if(qmb.max_total_auto) QMB_SET(max_total_bytes, max_total);
            if(qmb.max_query_auto) QMB_SET(max_query_bytes, max_query);
            QMB_SET(enabled, (QMB_GET(reserve_bytes) || QMB_GET(max_total_bytes) || QMB_GET(max_query_bytes)));
            resized = (qmb.reserve_auto || qmb.max_total_auto || qmb.max_query_auto);

            // for the notice, which is written outside the lock
            new_query = QMB_GET(max_query_bytes);
            new_total = QMB_GET(max_total_bytes);
            new_reserve = QMB_GET(reserve_bytes);
        }

        const uint64_t floor = QMB_GET(reserve_bytes);
        if(!floor)
            qmb.headroom_bytes = UINT64_MAX;
        else if(sm.ram_available_bytes <= floor)
            qmb.headroom_bytes = 0;
        else
            qmb.headroom_bytes = sm.ram_available_bytes - floor;
    }

    // the rate limit only moves forward
    if(now_ut > qmb.headroom_ut)
        __atomic_store_n(&qmb.headroom_ut, now_ut, __ATOMIC_RELAXED);

    spinlock_unlock(&qmb.spinlock);

    if(resized) {
        char b_was[64], b_now[64], limits[512];
        if(was)
            size_snprintf(b_was, sizeof(b_was), was, "B", false);
        else
            strncpyz(b_was, "unknown", sizeof(b_was) - 1);
        size_snprintf(b_now, sizeof(b_now), sm.ram_total_bytes, "B", false);
        query_memory_budget_describe(limits, sizeof(limits), new_query, new_total, new_reserve);

        nd_log_limit(&erl, NDLS_DAEMON, NDLP_NOTICE,
                     "QUERIES memory budget resized: the memory available to this agent changed from "
                     "%s to %s. %s",
                     b_was, b_now, limits);
    }
}

// must be called with qmb.spinlock held
static inline uint64_t query_memory_headroom_locked(void) {
    return QMB_GET(reserve_bytes) ? qmb.headroom_bytes : UINT64_MAX;
}

// Reserve `delta` bytes of query memory.
//
// Admitted estimates and target-array growth stay in reserved_bytes until released, and
// are judged against both the total cap and the free-RAM headroom.
// Reports WHICH limit refused the reservation. The caller turns this into the operator
// message, so it must name the knob that actually blocked the query - telling someone to
// raise the total cap when the free-RAM floor was breached sends them to a setting that
// cannot help. reason/limit may be NULL when the caller does not report.
// query_bytes is what the whole query will hold once this reservation is made, checked
// against the per-query cap (0 skips that check). It is checked here, under the lock and
// after the refresh, so it is always judged against the limits of the current sample.
// Essential reservations (query_memory_is_essential()) are counted but never refused by
// the shared limits.
static bool query_memory_reserve(uint64_t delta, uint64_t query_bytes, bool essential,
                                 const char **reason, uint64_t *limit) {
    if(!delta)
        return true;

    query_memory_headroom_refresh(now_monotonic_usec());

    bool ok = false;

    spinlock_lock(&qmb.spinlock);

    const uint64_t headroom = query_memory_headroom_locked();
    const uint64_t wanted_reserved = sat_add(qmb.reserved_bytes, delta);

    // saturated: unsatisfiable no matter how the limits are set
    if(unlikely(wanted_reserved == UINT64_MAX)) {
        if(reason) *reason = "is more memory than can be represented";
        if(limit)  *limit  = 0;
        goto done;
    }

    if(query_bytes && QMB_GET(max_query_bytes) && query_bytes > QMB_GET(max_query_bytes)) {
        if(reason) *reason = "is more than a single query may use ([db].max query memory)";
        if(limit)  *limit  = QMB_GET(max_query_bytes);
        goto done;
    }

    if(!essential && QMB_GET(max_total_bytes) && wanted_reserved > QMB_GET(max_total_bytes)) {
        if(reason) *reason = "does not fit in the memory allowed for all concurrent queries "
                             "([db].max total queries memory)";
        if(limit)  *limit  = QMB_GET(max_total_bytes);
        goto done;
    }

    if(!essential && headroom != UINT64_MAX && wanted_reserved > headroom) {
        if(reason) *reason = "would leave the system with less free memory than is kept in reserve "
                             "([db].queries memory protection)";
        if(limit)  *limit  = headroom;
        goto done;
    }

    qmb.reserved_bytes = wanted_reserved;
    ok = true;

done:
    spinlock_unlock(&qmb.spinlock);
    return ok;
}

// Give a reservation back.
static void query_memory_unreserve(uint64_t delta) {
    if(!delta)
        return;

    spinlock_lock(&qmb.spinlock);
    qmb.reserved_bytes = (qmb.reserved_bytes > delta) ? qmb.reserved_bytes - delta : 0;
    spinlock_unlock(&qmb.spinlock);
}

// The effective ceiling on total query memory, for reporting only. Admission compares all
// reservations, existing and new, with both the total cap and the free-RAM headroom, so the
// ceiling is the smaller of the two (UINT64_MAX when neither applies).
uint64_t query_memory_budget_bytes(void) {
    query_memory_headroom_refresh(now_monotonic_usec());

    spinlock_lock(&qmb.spinlock);
    const uint64_t total = QMB_GET(max_total_bytes);
    const uint64_t headroom = query_memory_headroom_locked();
    spinlock_unlock(&qmb.spinlock);

    return (total && total < headroom) ? total : headroom;
}

// ----------------------------------------------------------------------------
// admission

bool query_memory_admit(QUERY_TARGET *qt, QUERY_MEMORY_ADMISSION *adm) {
    nd_log_limit_static_global_var(erl, 10, 0);

    if(adm)
        *adm = QUERY_MEMORY_ADMISSION_EMPTY;

    if(!QMB_GET(enabled) || !qt || !adm)
        return true;

    const uint64_t estimate = query_memory_estimate(qt);
    if(!estimate)
        return true;

    const char *reason = NULL;
    uint64_t limit = 0;
    const bool essential = query_memory_is_essential(qt);

    // the per-query cap covers the whole query: the target it was built from (already
    // reserved while it grew) plus the starting result reserved here
    const uint64_t target = query_target_memory_bytes(qt);
    const uint64_t query_bytes = sat_add(estimate, target);

    if(!query_memory_reserve(estimate, query_bytes, essential, &reason, &limit) && !reason)
        reason = "was refused by the query memory budget";

    if(reason) {
        query_memory_count_rejection();

        char buf_needed[64], buf_limit[64], buf_used[64];
        size_snprintf(buf_needed, sizeof(buf_needed), query_bytes, "B", false);
        size_snprintf(buf_limit, sizeof(buf_limit), limit, "B", false);
        size_snprintf(buf_used, sizeof(buf_used), query_memory_used_bytes(), "B", false);

        if(limit)
            nd_log_limit(&erl, NDLS_DAEMON, NDLP_WARNING,
                         "QUERY '%s' REJECTED: it needs %s, which %s - the limit is %s and queries "
                         "are currently using %s. Reduce the time-frame or the number of dimensions "
                         "requested, or raise that setting.",
                         qt->id, buf_needed, reason, buf_limit, buf_used);
        else
            nd_log_limit(&erl, NDLS_DAEMON, NDLP_WARNING,
                         "QUERY '%s' REJECTED: it needs %s, which %s. Queries are currently using "
                         "%s. Reduce the time-frame or the number of dimensions requested, or raise "
                         "that setting.",
                         qt->id, buf_needed, reason, buf_used);

        return false;
    }

    adm->reserved_bytes = estimate;
    adm->output_bytes = 0;
    adm->admitted = true;
    adm->essential = essential;
    adm->target_bytes = target;

    return true;
}

void query_memory_admission_done(QUERY_MEMORY_ADMISSION *adm) {
    if(!adm || !adm->admitted)
        return;

    query_memory_unreserve(adm->reserved_bytes);

    adm->admitted = false;
    adm->reserved_bytes = 0;
    adm->output_bytes = 0;
}

static bool query_memory_admission_reserve_more(QUERY_MEMORY_ADMISSION *adm, uint64_t bytes,
                                                const char **reason, uint64_t *limit) {
    const uint64_t projected = sat_add(adm->reserved_bytes, bytes);
    if(!query_memory_reserve(bytes, sat_add(projected, adm->target_bytes), adm->essential, reason, limit)) {
        query_memory_count_rejection();
        return false;
    }

    adm->reserved_bytes = projected;
    return true;
}

static void query_memory_admission_log_refusal(QUERY_MEMORY_ADMISSION *adm, uint64_t bytes, const char *query_id,
                                               const char *what, const char *reason, uint64_t limit) {
    nd_log_limit_static_global_var(erl, 10, 0);
    char buf_needed[64], buf_limit[64];
    size_snprintf(buf_needed, sizeof(buf_needed), sat_add(sat_add(adm->reserved_bytes, bytes), adm->target_bytes), "B", false);
    size_snprintf(buf_limit, sizeof(buf_limit), limit, "B", false);
    nd_log_limit(&erl, NDLS_DAEMON, NDLP_WARNING,
                 "QUERY '%s' REJECTED: with its %s it needs %s, which %s%s%s. Reduce the time-frame, "
                 "the number of dimensions or the groups requested, or raise that setting.",
                 query_id ? query_id : "unknown", what ? what : "result", buf_needed,
                 reason ? reason : "was refused by the query memory budget",
                 limit ? " - the limit is " : "", limit ? buf_limit : "");
}

bool query_memory_admission_grow(QUERY_MEMORY_ADMISSION *adm, uint64_t bytes, const char *query_id, const char *what) {
    if(!adm || !adm->admitted || !bytes)
        return true;

    const char *reason = NULL;
    uint64_t limit = 0;
    if(query_memory_admission_reserve_more(adm, bytes, &reason, &limit))
        return true;

    query_memory_admission_log_refusal(adm, bytes, query_id, what, reason, limit);
    return false;
}

bool query_memory_admission_grow_output(QUERY_MEMORY_ADMISSION *adm, uint64_t bytes, const char *query_id) {
    if(!adm || !adm->admitted || !bytes)
        return true;

    const char *reason = NULL;
    uint64_t limit = 0;
    if(!query_memory_admission_reserve_more(adm, bytes, &reason, &limit)) {
        if(query_id)
            query_memory_admission_log_refusal(adm, bytes, query_id, "response", reason, limit);
        return false;
    }

    adm->output_bytes = sat_add(adm->output_bytes, bytes);
    return true;
}

// ----------------------------------------------------------------------------
// hard-floor checks
//
// These answer "have we ALREADY overrun a limit?", which is a different question from
// admission ("can we afford one more query?"). They are used while a query is running,
// so they must never abort work that admission correctly accepted.
//
// Two deliberate properties:
//
//   - The total cap is measured against the memory queries actually use ONLY, never
//     used + reserved. A query's bytes appear in `used` while its reservation is still
//     held; adding the two would count that query twice and abort it at roughly half
//     its admitted size.
//
//   - The measured total is never cached; the free-RAM side reads the headroom cached
//     from the memory sampler (no I/O), and the whole check is rate-limited per thread.

// ----------------------------------------------------------------------------
// pre-admission: bounding the QUERY_TARGET itself
//
// query_memory_admit() cannot run until the QUERY_TARGET exists, because the estimate
// needs the dimension count - but building the target already grows five arrays with
// fatal-on-failure reallocz(). A request matching millions of metrics could therefore
// exhaust memory before admission was ever reached.
//
// All three limits apply to the target as it is built, inside query_memory_reserve(),
// under the lock (for health evaluations only the first - query_memory_is_essential()):
//
//   - max_query_bytes : the target's own arrays cannot exceed the per-query ceiling.
//     If the bookkeeping alone reaches what an entire query may use, the result set it
//     describes would be far larger still.
//   - max_total_bytes : all query memory together.
//   - reserve_bytes   : the system must not be pushed below its free floor.
//
// The caller passes the POST-growth figures, so a growth that would cross a limit is
// refused before it happens rather than detected after the fact.

bool query_memory_target_reserve(uint64_t projected_target_bytes, uint64_t additional_bytes, bool essential,
                                 const char **reason, uint64_t *limit) {
    // Always account, even when the budget is disabled, so that the release in
    // query_target_free_arrays() always has a matching reservation to give back.
    // With every limit off this only fails on a saturating value, which is a refusal
    // worth honouring anyway.
    if(!QMB_GET(enabled))
        return query_memory_reserve(additional_bytes, 0, essential, NULL, NULL);

    // the per-query cap is evaluated against the state AFTER the growth, so a limit is
    // never exceeded - not even by a single growth increment.
    // The growth stays charged against the free-RAM headroom until the target is released:
    // the memory sample is refreshed once a second, so the allocation may not show in it
    // yet, and discharging it early would let the next growth spend the same headroom.
    return query_memory_reserve(additional_bytes, projected_target_bytes, essential, reason, limit);
}

void query_memory_target_released(uint64_t target_bytes) {
    query_memory_unreserve(target_bytes);
}

// ----------------------------------------------------------------------------
// mid-query pressure
//
// This is a hard-floor check, not a re-run of admission. A query that was admitted
// right at the edge will, by allocating what it was admitted for, push available
// memory down to the reserve - re-running the admission test here would abort it
// immediately and waste the work. So we abort only once a limit has actually been
// breached.

bool query_memory_under_pressure(void) {
    // Called once per dimension, so a thread-local rate limit keeps it off the lock:
    // at most one acquisition per thread per 100ms, which is also the freshness the
    // cached headroom gives us anyway.
    static __thread usec_t last_check_ut = 0;
    static __thread bool last_answer = false;

    if(!QMB_GET(enabled))
        return false;

    const usec_t now_ut = now_monotonic_usec();
    if(last_check_ut && now_ut - last_check_ut < 100 * USEC_PER_MS)
        return last_answer;

    last_check_ut = now_ut;

    // Hard floor 1: actual query memory has overrun the total cap. This is MEASURED,
    // not reserved - the estimate can undershoot what an RRDR really costs, and the
    // reservations would not show that. This is the check that catches it.
    if(QMB_GET(max_total_bytes) && query_memory_used_bytes() > QMB_GET(max_total_bytes)) {
        last_answer = true;
        return true;
    }

    // Hard floor 2: the machine itself dropped below the free-RAM reserve, for reasons
    // that may have nothing to do with us.
    query_memory_headroom_refresh(now_ut);

    spinlock_lock(&qmb.spinlock);
    last_answer = (query_memory_headroom_locked() == 0);
    spinlock_unlock(&qmb.spinlock);

    return last_answer;
}

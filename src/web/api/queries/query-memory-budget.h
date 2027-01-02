// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_QUERY_MEMORY_BUDGET_H
#define NETDATA_QUERY_MEMORY_BUDGET_H

#include "libnetdata/libnetdata.h"

#ifdef __cplusplus
extern "C" {
#endif

struct query_target;

// The memory a query reserved for itself.
// Inside rrd2rrdr() it covers the RRDR and lives until rrd2rrdr() returns. When the
// query also formats a response (data_query_execute()), it covers the RRDR and the
// response together and lives until the response is written.
typedef struct query_memory_admission {
    uint64_t reserved_bytes;    // everything reserved, released by query_memory_admission_done()
    uint64_t output_bytes;      // the part of it that is the formatted response
    uint64_t output_base_bytes; // the response buffer's capacity before this query wrote to it
    bool admitted;
    uint64_t target_bytes;      // the query target's arrays, counted against the per-query cap too
    bool essential;             // query_memory_is_essential(): only the per-query cap applies
} QUERY_MEMORY_ADMISSION;

#define QUERY_MEMORY_ADMISSION_EMPTY (QUERY_MEMORY_ADMISSION){ .reserved_bytes = 0, .output_bytes = 0, .output_base_bytes = 0, .target_bytes = 0, .admitted = false, .essential = false }

// Health evaluations are the agent's own small queries, and they must keep running when
// memory is short - that is when the RAM alerts have to fire. They are still counted and
// still bounded by the per-query cap, but the shared limits (the total cap and the free-RAM
// floor) never refuse or cancel them.
bool query_memory_is_essential(struct query_target *qt);

// The limits netdata derives from the memory it can actually use. Single source of
// truth: the startup defaults and the recomputation that follows a memory-limit change
// both come from here, so they cannot drift apart.
void query_memory_budget_defaults(uint64_t ram_total_bytes,
                                  uint64_t *reserve_bytes,
                                  uint64_t *max_total_bytes,
                                  uint64_t *max_query_bytes);

// The limits in one sentence, for the startup and resize notices (0 = that limit is off).
void query_memory_budget_describe(char *dst, size_t dst_size, uint64_t max_query, uint64_t max_total, uint64_t reserve);

// Resolve the caps and the reserve. Called once at startup.
//
// The *_auto flags say whether each value was derived from RAM rather than set by the
// operator. Auto values are recomputed whenever the memory available to the agent
// changes (a container or systemd unit whose limit is raised or lowered while we run);
// values the operator configured are never touched.
void query_memory_budget_init(uint64_t ram_total_bytes,
                              uint64_t reserve_bytes, bool reserve_auto,
                              uint64_t max_total_bytes, bool max_total_auto,
                              uint64_t max_query_bytes, bool max_query_auto);

// Estimate the bytes the RRDR a query starts with will need: all its metrics for v1, the
// one-column scratch RRDR for v2+. Group-by RRDRs and the cardinality fold are sized once
// their dimensions are known, and reserved then with query_memory_admission_grow().
// Saturates at UINT64_MAX instead of overflowing, so an absurd request is refused
// rather than reaching the fatal overflow guards in onewayalloc.
uint64_t query_memory_estimate(struct query_target *qt);

// The bytes of a group-by RRDR with this many (grouped) dimensions.
uint64_t query_memory_group_by_rrdr_bytes(uint64_t dimensions, uint64_t points);

// The bytes the cardinality fold of a source_dimensions-wide result allocates.
uint64_t query_memory_cardinality_fold_bytes(uint64_t source_dimensions, uint64_t folded_dimensions, uint64_t points);

// Estimate the bytes the formatted response of this query will occupy, for its
// requested format, including the response buffer's growth slack. Saturates too.
// rows and columns are the size of the result being formatted.
uint64_t query_memory_output_estimate(struct query_target *qt, uint64_t rows, uint64_t columns);

// The part of it written before the first row: the wrapper and the headers.
uint64_t query_memory_output_metadata_bytes(struct query_target *qt);

// Pre-flight admission: reserves the target and the RRDR the query starts with. Returns
// false when the query must be refused. On success the caller MUST call
// query_memory_admission_done() on every exit path.
bool query_memory_admit(struct query_target *qt, QUERY_MEMORY_ADMISSION *adm);

// The query is about to allocate more for its result (a group-by RRDR, the cardinality
// fold): reserve it first. Returns false, reserving nothing and logging which limit
// refused it, when the budget cannot cover it. `what` names the allocation in the log.
bool query_memory_admission_grow(QUERY_MEMORY_ADMISSION *adm, uint64_t bytes, const char *query_id, const char *what);

// Reserve (more) for the formatted response. Returns false, reserving nothing, when the
// budget cannot cover the extra bytes; with a query_id it also logs which limit refused it.
bool query_memory_admission_grow_output(QUERY_MEMORY_ADMISSION *adm, uint64_t bytes, const char *query_id);

// Release the in-flight reservation. Idempotent; safe with a NULL or empty admission.
void query_memory_admission_done(QUERY_MEMORY_ADMISSION *adm);

// Mid-query check: true when memory got tight while the query was running.
// Internally rate-limited, so it is cheap to call once per dimension.
bool query_memory_under_pressure(void);

// Pre-admission reservation, for the QUERY_TARGET arrays that are built BEFORE the
// query's size is known (and therefore before query_memory_admit() can run).
//
// Both arguments describe the state AFTER the growth being considered:
//   projected_target_bytes - what this target's own arrays will occupy
//   additional_bytes       - how much more memory the growth will consume
//
// Returns false when the growth must not happen. On success the growth has ALREADY
// been accounted, atomically with the check - the caller must not account it again.
// reason/limit (optional) receive which limit refused the growth, so the caller can
// point the operator at the setting that actually blocked it.
bool query_memory_target_reserve(uint64_t projected_target_bytes, uint64_t additional_bytes, bool essential,
                                 const char **reason, uint64_t *limit);

// Give back what a QUERY_TARGET's arrays reserved. Called when the arrays are freed.
// target_bytes must be the total the target's five arrays occupied.
void query_memory_target_released(uint64_t target_bytes);

// Observability
uint64_t query_memory_budget_bytes(void);
uint64_t query_memory_in_flight_bytes(void);
uint64_t query_memory_used_bytes(void);
uint64_t query_memory_rejections(void);

// Count a query refused or cancelled for memory. Admission and output growth count their
// own; this is for the other places (target build, mid-query pressure, a failed response
// allocation), so the rejections chart shows every query the budget stopped. It counts queries, not API requests: a request that runs
// several queries (weights, for example) can count more than once for one 503.
void query_memory_count_rejection(void);
bool query_memory_budget_enabled(void);

#ifdef __cplusplus
}
#endif

#endif //NETDATA_QUERY_MEMORY_BUDGET_H

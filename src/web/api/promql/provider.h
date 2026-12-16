// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_PROVIDER_H
#define NETDATA_PROMQL_PROVIDER_H

#include "memory.h"

typedef enum { PROMQL_FLEET, PROMQL_HOST_GUID, PROMQL_HOST_NODE, PROMQL_HOST_NAME } PROMQL_HOST_SCOPE;

typedef struct promql_selection_stats {
    uint64_t contexts_visited, contexts_admitted, contexts_selected;
    uint64_t instances_visited, instances_selected;
    uint64_t metrics_visited, metrics_selected, aliases_emitted;
    uint64_t cursors_opened, readers_opened;
    uint64_t cache_lookups, acquired_pages, replay_points, codec_prefix, counter_prefix;
} PROMQL_SELECTION_STATS;

typedef struct {
    PROMQL_HOST_SCOPE scope;
    const char *host;
    const char *backing_directory;
    bool absolute;
    bool tier_forced, anchor_pins;
    uint32_t forced_tier;
    // Only metric-name discovery with exclusively name predicates may project metadata.
    bool names_only;
    PROMQL_SELECTION_STATS *selection_stats;
#ifdef NETDATA_PROMQL_QUALIFICATION
    char trace_transaction[UUID_COMPACT_STR_LEN];
    uint64_t trace_basis_events, trace_streams;
#endif
    uint64_t storage_pages[RRD_STORAGE_TIERS];
    // Cursor reads and provider folds exclude native page-prefix decoding work.
    uint64_t storage_points[RRD_STORAGE_TIERS];
    uint64_t reconstruction_points;
    bool counters_overflowed;
    char error[192];
} PROMQL_PROVIDER_CONTEXT;

netdata_promql_provider_t promql_provider(PROMQL_PROVIDER_CONTEXT *context);

// Private HTTP delivery. Only the point timestamp and float payload vary in Netdata.
typedef struct {
    int64_t time_ms;
    uint64_t bits;
} PROMQL_SCALAR;

typedef uint32_t PROMQL_NEXT_SCALAR(void *handle, int64_t until_ms, const netdata_promql_callback_control_t *control,
                                    int64_t *released, PROMQL_SCALAR *out, netdata_promql_bytes_t *error);
PROMQL_NEXT_SCALAR promql_cursor_next_scalar;

typedef struct {
    netdata_promql_bytes_t name, type, help, unit;
} PROMQL_DESCRIPTION;

typedef uint32_t (*PROMQL_DESCRIPTION_VISITOR)(void *, const PROMQL_DESCRIPTION *, PROMQL_READ_FRAME *,
                                              netdata_promql_bytes_t *);
uint32_t promql_metadata_describe(PROMQL_PROVIDER_CONTEXT *context, netdata_promql_bytes_t metric,
                                  PROMQL_READ_FRAME *frame, PROMQL_DESCRIPTION_VISITOR visit, void *data,
                                  netdata_promql_bytes_t *error);

#endif

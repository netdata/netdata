// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_PROVIDER_H
#define NETDATA_PROMQL_PROVIDER_H

#include "memory.h"

typedef enum { PROMQL_FLEET, PROMQL_HOST_GUID, PROMQL_HOST_NODE, PROMQL_HOST_NAME } PROMQL_HOST_SCOPE;

typedef struct promql_selection_stats {
    uint64_t contexts_visited, contexts_admitted, contexts_selected;
    uint64_t instances_visited, instances_selected;
    uint64_t metrics_visited, metrics_selected, aliases_emitted;
    uint64_t cursors_opened, readers_opened, forward_selectors;
    uint64_t fold_updates, max_open_windows, max_reset_events;
    uint64_t cache_lookups, acquired_pages, replay_points, codec_prefix, counter_prefix;
} PROMQL_SELECTION_STATS;

typedef struct {
    PROMQL_HOST_SCOPE scope;
    const char *host;
    const char *backing_directory;
    bool absolute;
    bool tier_forced;
#ifdef NETDATA_PROMQL_QUALIFICATION
    bool compact_cursor_batches;
#endif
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

// Private handshake with the float-only native provider and label-sorted range sink.
typedef struct {
    int64_t first_ms, widest_ms;
} PROMQL_SELECTOR_SPAN;
typedef struct {
    const void *series;
    netdata_promql_bounds_t bounds;
} PROMQL_GROUP_MEMBER;

typedef struct {
    uint32_t (*open)(void *, const PROMQL_GROUP_MEMBER *, size_t, const netdata_promql_callback_control_t *,
                     netdata_promql_cursor_open_t *, netdata_promql_bytes_t *);
    uint32_t (*next)(void *, const netdata_promql_callback_control_t *, size_t *, uint32_t *, int64_t *,
                     netdata_promql_page_t *, netdata_promql_bytes_t *);
    void (*close)(void *, void *, const netdata_promql_accounting_context_t *);
} PROMQL_GROUP_CALLBACKS;
typedef struct {
    uint32_t (*open)(void *, const PROMQL_GROUP_MEMBER *, const netdata_promql_callback_control_t *,
                     netdata_promql_cursor_open_t *, netdata_promql_bytes_t *);
    uint32_t (*next)(void *, netdata_promql_bounds_t, int64_t, int64_t, bool, const netdata_promql_callback_control_t *,
                     netdata_promql_page_t *, netdata_promql_bytes_t *);
    uint32_t (*release)(void *, int64_t, const netdata_promql_callback_control_t *, netdata_promql_bytes_t *);
} PROMQL_WINDOW_CALLBACKS;
typedef struct {
    void (*select)(void *, int64_t, int64_t, int64_t);
    void (*work)(void *, uint64_t, uint64_t, uint64_t);
    void (*resolution)(void *, int64_t, int64_t, bool, bool, int64_t);
    PROMQL_SELECTOR_SPAN (*selector_span)(void *);
    uint32_t (*page_interval)(void *);
    const PROMQL_GROUP_CALLBACKS *group;
    const PROMQL_WINDOW_CALLBACKS *window;
} PROMQL_NATIVE_RANGE;
uint32_t netdata_promql_execute_native_range(const netdata_promql_query_t *, const netdata_promql_provider_t *,
    const netdata_promql_precise_request_t *, PROMQL_NATIVE_RANGE, const netdata_promql_control_t *,
    const netdata_promql_output_t *, netdata_promql_report_t **);
#ifdef NETDATA_PROMQL_QUALIFICATION
uint32_t netdata_promql_execute_streaming_precise(const netdata_promql_query_t *, const netdata_promql_provider_t *,
    const netdata_promql_precise_request_t *, PROMQL_NATIVE_RANGE, const netdata_promql_control_t *,
    const netdata_promql_output_t *, netdata_promql_report_t **);
#endif
extern const PROMQL_NATIVE_RANGE promql_native_range;
netdata_promql_provider_t promql_provider(PROMQL_PROVIDER_CONTEXT *context);

typedef struct {
    netdata_promql_bytes_t name, type, help, unit;
} PROMQL_DESCRIPTION;

typedef uint32_t (*PROMQL_DESCRIPTION_VISITOR)(void *, const PROMQL_DESCRIPTION *, PROMQL_READ_FRAME *,
                                              netdata_promql_bytes_t *);
uint32_t promql_metadata_describe(PROMQL_PROVIDER_CONTEXT *context, netdata_promql_bytes_t metric,
                                  PROMQL_READ_FRAME *frame, PROMQL_DESCRIPTION_VISITOR visit, void *data,
                                  netdata_promql_bytes_t *error);

#endif

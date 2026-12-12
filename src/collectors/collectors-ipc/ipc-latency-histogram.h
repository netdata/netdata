// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_IPC_LATENCY_HISTOGRAM_H
#define NETDATA_IPC_LATENCY_HISTOGRAM_H 1

#include "libnetdata/libnetdata.h"

// Request-duration histogram shared by the collectors' IPC self-telemetry
// (netdata.collector.ipc.*). Buckets are disjoint and compare exact microseconds:
// le_Xms counts durations in (previous bound, X ms], gt_1000ms the rest.
// Observed by worker threads, read by the chart thread, hence relaxed atomics.

#define IPC_LATENCY_HISTOGRAM_BUCKETS 8

typedef struct {
    uint64_t count[IPC_LATENCY_HISTOGRAM_BUCKETS];
} IPC_LATENCY_HISTOGRAM;

static const usec_t ipc_latency_histogram_le_ut[IPC_LATENCY_HISTOGRAM_BUCKETS - 1] = {
    1 * USEC_PER_MS, 5 * USEC_PER_MS, 10 * USEC_PER_MS, 50 * USEC_PER_MS,
    100 * USEC_PER_MS, 500 * USEC_PER_MS, 1000 * USEC_PER_MS,
};

static const char *const ipc_latency_histogram_dims[IPC_LATENCY_HISTOGRAM_BUCKETS] = {
    "le_1ms", "le_5ms", "le_10ms", "le_50ms", "le_100ms", "le_500ms", "le_1000ms", "gt_1000ms",
};

static inline size_t ipc_latency_histogram_bucket(usec_t duration_ut)
{
    size_t i = 0;
    while (i < IPC_LATENCY_HISTOGRAM_BUCKETS - 1 && duration_ut > ipc_latency_histogram_le_ut[i])
        i++;
    return i;
}

static inline void ipc_latency_histogram_observe(IPC_LATENCY_HISTOGRAM *h, usec_t duration_ut)
{
    __atomic_add_fetch(&h->count[ipc_latency_histogram_bucket(duration_ut)], 1, __ATOMIC_RELAXED);
}

static inline uint64_t ipc_latency_histogram_get(IPC_LATENCY_HISTOGRAM *h, size_t bucket)
{
    return __atomic_load_n(&h->count[bucket], __ATOMIC_RELAXED);
}

// External plugins: write the CHART and DIMENSION lines to stdout.
// The caller holds the plugin's stdout mutex.
static inline void ipc_latency_histogram_chart_definition(
    const char *id, const char *title, const char *units, const char *family,
    const char *context, long priority, int chart_update_every)
{
    fprintf(stdout, "CHART %s '' '%s' '%s' %s %s stacked %ld %d\n",
            id, title, units, family, context, priority, chart_update_every);
    for (size_t i = 0; i < IPC_LATENCY_HISTOGRAM_BUCKETS; i++)
        fprintf(stdout, "DIMENSION %s '' incremental 1 1\n", ipc_latency_histogram_dims[i]);
}

// External plugins: write the BEGIN/SET/END block to stdout.
// The caller holds the plugin's stdout mutex.
static inline void ipc_latency_histogram_chart_values(const char *id, usec_t dt, IPC_LATENCY_HISTOGRAM *h)
{
    fprintf(stdout, "BEGIN %s %" PRIu64 "\n", id, (uint64_t)dt);
    for (size_t i = 0; i < IPC_LATENCY_HISTOGRAM_BUCKETS; i++)
        fprintf(stdout, "SET %s = %" PRIu64 "\n", ipc_latency_histogram_dims[i], ipc_latency_histogram_get(h, i));
    fprintf(stdout, "END\n");
}

#endif // NETDATA_IPC_LATENCY_HISTOGRAM_H

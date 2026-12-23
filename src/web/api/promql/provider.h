// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_PROVIDER_H
#define NETDATA_PROMQL_PROVIDER_H

#include "read-frame.h"
#include "database/engine/demand.h"

// Reads the Agent's data for one request.
typedef struct {
    // The caller sets these two and the stop flag of the frame. Everything else starts as zeros.
    // The machine GUID of the only host to read, or NULL for all hosts.
    const char *host;
    bool anchor_pins;
    PROMQL_READ_FRAME frame;

    netdata_promql_read_t read;
    time_t first, last;
    bool empty;
    struct promql_host *hosts;
    struct promql_cursor *cursors;
    struct promql_physical **physical;
    size_t capacity, used, tombstones;
    RRDENG_READ_RESOLUTION resolution;
    bool resolution_counter, resolution_average;
    // The points of cursor reads and folds exclude the work to decode the start of a native page.
    netdata_promql_usage_t usage;
    char error[192];
} PROMQL_PROVIDER;

netdata_promql_reader_t promql_provider(PROMQL_PROVIDER *provider);

#endif

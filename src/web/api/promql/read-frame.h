// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_READ_FRAME_H
#define NETDATA_PROMQL_READ_FRAME_H

#include "libnetdata/libnetdata.h"
#include "netdata-promql.h"
#include "database/engine/read-types.h"

static inline netdata_promql_bytes_t promql_bytes(const char *text) {
    return (netdata_promql_bytes_t){.data = (const uint8_t *)text, .len = text ? strlen(text) : 0};
}

// What a read of one request polls. The first interruption stays.
typedef struct {
    const bool *stop;
    // On the monotonic clock, 0 for none.
    usec_t deadline;
    netdata_promql_status_t interrupted;
    // The cursor that reads now. Its neighbours follow it in the read-ahead.
    const struct promql_cursor *cursor;
} PROMQL_READ_FRAME;

static inline void promql_read_limit(PROMQL_READ_FRAME *frame, uint64_t timeout_us) {
    if(timeout_us == UINT64_MAX) return;
    usec_t now = now_monotonic_high_precision_usec();
    frame->deadline = timeout_us > UINT64_MAX - now ? UINT64_MAX : now + timeout_us;
}

static inline netdata_promql_status_t promql_read_status(PROMQL_READ_FRAME *frame) {
    if(frame->interrupted == NETDATA_PROMQL_STATUS_OK) {
        if(__atomic_load_n(frame->stop, __ATOMIC_RELAXED))
            frame->interrupted = NETDATA_PROMQL_STATUS_CANCELLED;
        else if(frame->deadline && now_monotonic_high_precision_usec() >= frame->deadline)
            frame->interrupted = NETDATA_PROMQL_STATUS_DEADLINE;
    }
    return frame->interrupted;
}

static inline bool promql_read_poll(void *context) {
    return promql_read_status(context) == NETDATA_PROMQL_STATUS_OK;
}

static inline RRDENG_READ_OPERATION promql_read_operation(PROMQL_READ_FRAME *frame) {
    return (RRDENG_READ_OPERATION){.context = frame, .poll = promql_read_poll};
}

#endif

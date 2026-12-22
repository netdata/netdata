// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_READ_FRAME_H
#define NETDATA_PROMQL_READ_FRAME_H

#include "libnetdata/libnetdata.h"
#include "netdata-promql.h"
#include "database/engine/read-types.h"

static inline netdata_promql_bytes_t promql_bytes(const char *text) {
    return (netdata_promql_bytes_t){.data = (const uint8_t *)text, .len = text ? strlen(text) : 0};
}

typedef struct {
    const netdata_promql_callback_control_t *control;
    const netdata_promql_control_t *call_control;
    const struct promql_cursor *cursor;
    uint32_t interrupted;
} PROMQL_READ_FRAME;

// A frame without a control cannot be interrupted.
static inline uint32_t promql_read_status(PROMQL_READ_FRAME *frame) {
    if(frame->interrupted != NETDATA_PROMQL_OK || (!frame->control && !frame->call_control)) return frame->interrupted;
    netdata_promql_control_state_t state;
    uint32_t status = frame->control ? netdata_promql_callback_control_state(frame->control, &state) :
        netdata_promql_control_state(frame->call_control, &state);
    if(status == NETDATA_PROMQL_OK) status = state.status;
    if(status != NETDATA_PROMQL_OK) frame->interrupted = status;
    return status;
}

static inline bool promql_read_poll(void *context) {
    return promql_read_status(context) == NETDATA_PROMQL_OK;
}

static inline RRDENG_READ_OPERATION promql_read_operation(PROMQL_READ_FRAME *frame,
                                                         const netdata_promql_callback_control_t *control) {
    *frame = (PROMQL_READ_FRAME){.control = control};
    return (RRDENG_READ_OPERATION){.context = frame, .poll = promql_read_poll};
}

#endif

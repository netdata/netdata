// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROC_NET_PROTOCOLS_H
#define NETDATA_PROC_NET_PROTOCOLS_H

#include "libnetdata/libnetdata.h"

typedef enum {
    PROTOCOL_TCP,
    PROTOCOL_UDP,
    PROTOCOL_ROWS,
} PROTOCOL_ROW;

typedef enum {
    PROTOCOL_RECEIVED,
    PROTOCOL_SENT,
    PROTOCOL_ERRORS,
    PROTOCOL_ACTIVE,
    PROTOCOL_ESTABLISHED,
    PROTOCOL_PASSIVE,
    PROTOCOL_RESET,
    PROTOCOL_SEGMENTS,
    PROTOCOL_RETRANSMITTED,
    PROTOCOL_NO_PORT,
    PROTOCOL_COLUMNS,
} PROTOCOL_COLUMN;

typedef struct {
    bool available;
    const char *family;
    char namespace_id[64];
    double values[PROTOCOL_ROWS][PROTOCOL_COLUMNS]; // NAN indicates an unavailable or inapplicable value.
} PROTOCOL_SAMPLE;

// These functions run on the proc collection thread.
void proc_net_protocols_init(int update_every);
procfile *proc_net_protocols_read_chart_mib(procfile *ff, bool ipv6);
void proc_net_protocols_sample(int update_every);
void proc_net_protocols_cleanup(void);

// The Function renderer owns the shared copy used by concurrent requests.
void proc_net_protocols_publish(const PROTOCOL_SAMPLE *s, int update_every);
void proc_net_protocols_register(int update_every);
void proc_net_protocols_unregister(void);

int proc_net_protocols_unittest(void);

#endif

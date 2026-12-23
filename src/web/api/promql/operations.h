// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_OPERATIONS_H
#define NETDATA_PROMQL_OPERATIONS_H

#include "libnetdata/libnetdata.h"

// One running request, owned by its thread. Other threads only set `stop`.
typedef struct promql_operation {
    struct promql_operation *next;
    uint64_t id;
    int fd;
    bool stop;
} PROMQL_OPERATION;

// Returns false during shutdown, and then there is nothing to end. Without a socket to watch, fd is -1.
bool promql_operation_begin(PROMQL_OPERATION *operation, int fd);
void promql_operation_end(PROMQL_OPERATION *operation);
void promql_operations_cancel_id(uint64_t id);
void promql_operations_tick(void);
void promql_operations_shutdown(void);
bool promql_operations_active(void);

#endif

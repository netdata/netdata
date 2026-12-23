// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_BODY_H
#define NETDATA_PROMQL_BODY_H

#include "libnetdata/libnetdata.h"

// The complete body of a response. It never changes, so several threads may read it.
typedef struct promql_body PROMQL_BODY;

// Both copy the text, and return NULL without memory.
PROMQL_BODY *promql_body_create(const void *text, size_t length);
PROMQL_BODY *promql_body_create_gzip(const void *text, size_t length, int level, int strategy);
bool promql_body_acquire(PROMQL_BODY *body);
void promql_body_release(PROMQL_BODY *body);

const uint8_t *promql_body_bytes(const PROMQL_BODY *body);
size_t promql_body_length(const PROMQL_BODY *body);
// The length before the compression.
size_t promql_body_plain_length(const PROMQL_BODY *body);
bool promql_body_is_gzip(const PROMQL_BODY *body);

#endif

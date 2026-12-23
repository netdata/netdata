// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_BODY_H
#define NETDATA_PROMQL_BODY_H

#include "libnetdata/libnetdata.h"

#define PROMQL_BODY_WINDOW 8192U

typedef struct promql_body PROMQL_BODY;

// Both return NULL without memory. A gzip body compresses what is appended.
PROMQL_BODY *promql_body_create(void);
PROMQL_BODY *promql_body_create_gzip(int level, int strategy);
bool promql_body_acquire(PROMQL_BODY *body);
void promql_body_release(PROMQL_BODY *body);

// After a failure of these two, the body can only be released.
bool promql_body_append(PROMQL_BODY *body, const void *bytes, size_t length);
// Completes the body. Only then may others read it.
bool promql_body_seal(PROMQL_BODY *body);

uint64_t promql_body_length(const PROMQL_BODY *body);
// The length before the compression.
uint64_t promql_body_plain_length(const PROMQL_BODY *body);
bool promql_body_is_sealed(const PROMQL_BODY *body);
bool promql_body_is_gzip(const PROMQL_BODY *body);
const uint8_t *promql_body_span(const PROMQL_BODY *body, uint64_t offset, size_t *length);
bool promql_body_read(const PROMQL_BODY *body, uint64_t offset, void *bytes, size_t length);

#endif

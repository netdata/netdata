// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_BODY_H
#define NETDATA_PROMQL_BODY_H

#include "memory.h"

#define PROMQL_BODY_WINDOW 8192U

typedef struct promql_body PROMQL_BODY;

PROMQL_BODY *promql_body_create(const netdata_promql_accounting_context_t *account, uint32_t kind, int *error);
bool promql_body_acquire(PROMQL_BODY *body);
void promql_body_release(PROMQL_BODY *body);
uint64_t promql_body_length(const PROMQL_BODY *body);
uint64_t promql_body_plain_length(const PROMQL_BODY *body);
bool promql_body_append(PROMQL_BODY *body, const void *bytes, size_t length, PROMQL_READ_FRAME *frame, int *error);
const uint8_t *promql_body_span(const PROMQL_BODY *body, uint64_t offset, size_t *length);
bool promql_body_read(const PROMQL_BODY *body, uint64_t offset, void *bytes, size_t length,
                      PROMQL_READ_FRAME *frame, int *error);
bool promql_body_copy(const PROMQL_BODY *source, uint64_t offset, uint64_t length, PROMQL_BODY *target,
                      PROMQL_READ_FRAME *frame, int *error);
bool promql_body_compare(const PROMQL_BODY *a, uint64_t left, uint64_t left_length,
                         const PROMQL_BODY *b, uint64_t right, uint64_t right_length,
                         PROMQL_READ_FRAME *frame, int *error, int32_t *ordering);
bool promql_body_seal(PROMQL_BODY *body, PROMQL_READ_FRAME *frame, int *error);
bool promql_body_is_sealed(const PROMQL_BODY *body);
bool promql_body_is_gzip(const PROMQL_BODY *body);
bool promql_body_attach_report(PROMQL_BODY *body, netdata_promql_report_t *report);
uint32_t promql_body_accounted(PROMQL_BODY *body, netdata_promql_close_t callback, void *context, void *handle);
// The caller owns the unpublished plain body and releases it after this call, including on failure.
PROMQL_BODY *promql_body_gzip(PROMQL_BODY *plain, PROMQL_READ_FRAME *frame, int level, int strategy, int *error);

#endif

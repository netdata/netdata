// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef NETDATA_PROMQL_QUALIFICATION_H
#define NETDATA_PROMQL_QUALIFICATION_H

#include "netdata-promql.h"

#ifdef NETDATA_PROMQL_QUALIFICATION
typedef uint32_t (*promql_qualification_series_cb)(uint64_t site, const void *series);
uint32_t netdata_promql_qualification_request(const netdata_promql_engine_t *engine, const uint8_t transaction[16],
                                            promql_qualification_series_cb series_trace,
                                            netdata_promql_engine_t **out);
uint32_t promql_qualification_series(uint64_t site, const void *series);
bool promql_qualification_record(const char *format, ...) PRINTFLIKE(1, 2);
uint32_t netdata_promql_qualification_phase(const netdata_promql_engine_t *engine, uint32_t phase);
uint32_t netdata_promql_qualification_page(const netdata_promql_allocation_handle_t *lease,
                                         uintptr_t identity, uint64_t bytes, uint32_t acquire);
static inline void promql_qualification_phase(const netdata_promql_engine_t *engine, uint32_t phase) {
    if(engine) netdata_promql_qualification_phase(engine, phase);
}
#else
#define promql_qualification_phase(engine, phase) ((void)0)
#endif

#endif

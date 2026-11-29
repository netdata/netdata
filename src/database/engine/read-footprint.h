// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef NETDATA_DBENGINE_READ_FOOTPRINT_H
#define NETDATA_DBENGINE_READ_FOOTPRINT_H

#include "cache.h"
#include "read-types.h"

#ifdef NETDATA_PROMQL_QUALIFICATION
static inline void rrdeng_observe_page(const RRDENG_READ_LEASE *lease, PGC *cache, PGC_PAGE *page, bool acquire) {
    if(lease && lease->page && page)
        lease->page(lease->allocation, (uintptr_t)page, pgc_page_referenced_size(cache, page), acquire);
}
static inline void rrdeng_release_observed_page(const RRDENG_READ_LEASE *lease, PGC *cache, PGC_PAGE *page) {
    rrdeng_observe_page(lease, cache, page, false);
    pgc_page_release(cache, page);
}
#else
#define rrdeng_observe_page(lease, cache, page, acquire) ((void)0)
#define rrdeng_release_observed_page(lease, cache, page) pgc_page_release(cache, page)
#endif

#endif

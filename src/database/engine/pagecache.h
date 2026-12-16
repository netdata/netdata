// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PAGECACHE_H
#define NETDATA_PAGECACHE_H

#include "rrdengine.h"

extern struct mrg *main_mrg;
extern struct pgc *main_cache;
extern struct pgc *open_cache;
extern struct pgc *extent_cache;

/* Forward declarations */
struct rrdengine_instance;
struct pgc_page;

#define INVALID_TIME (0)

extern struct rrdeng_cache_efficiency_stats rrdeng_cache_efficiency_stats;

struct page_descr_with_data {
    UUIDMAP_ID uuid_id;
    Word_t metric_id;
    usec_t start_time_ut;
    usec_t end_time_ut;
    uint8_t type;
    uint32_t update_every_s;
    uint32_t page_length;
    uint32_t slots;             // stored slots of the page, set when its extent is written
    struct pgd *pgd;
    RRDENG_PAGE_PROVENANCE *provenance;

    struct {
        struct page_descr_with_data *prev;
        struct page_descr_with_data *next;
    } link;
};

// The page owns one reference. A suspended reader may own another without pinning its backing.
RRDENG_PAGE_TICKET *rrdeng_page_ticket_acquire(RRDENG_PAGE_PROVENANCE *provenance);
size_t rrdeng_page_ticket_bytes(void);
void rrdeng_page_ticket_release(RRDENG_PAGE_TICKET *ticket);
RRDENG_PAGE_LOCATION rrdeng_page_ticket_location(RRDENG_PAGE_TICKET *ticket);
void rrdeng_page_publish_location(RRDENG_PAGE_PROVENANCE *provenance, RRDENG_PAGE_LOCATION location);

struct pg_alignment {
    uint32_t refcount;
    uint64_t seed;      // the chart's identity hash: picks the slot of absolute time its pages close at
};

struct rrdeng_query_handle;
struct page_details_control;

void rrdeng_prep_wait(struct page_details_control *pdc);
void rrdeng_prep_query(struct page_details_control *pdc, bool worker);
void pg_cache_preload(struct rrdeng_query_handle *handle);
struct pgc_page *pg_cache_lookup_next(struct rrdengine_instance *ctx, struct page_details_control *pdc, time_t now_s, uint32_t last_update_every_s, size_t *entries);
void pgc_and_mrg_initialize(void);

void pgc_open_add_hot_page(
    Word_t section,
    Word_t metric_id,
    UUIDMAP_ID uuid_id,
    time_t start_time_s,
    time_t end_time_s,
    uint32_t update_every_s,
    struct rrdengine_datafile *datafile,
    uint64_t extent_offset,
    unsigned extent_size);

int pagecache_flush_drop_unittest(void);

#endif /* NETDATA_PAGECACHE_H */

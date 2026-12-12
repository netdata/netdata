// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef DBENGINE_PDC_H
#define DBENGINE_PDC_H

#include "../engine/rrdengine.h"

struct rrdeng_cmd;
struct rrdeng_group_work;
struct page_details_control;
struct metric;

#define PDCJudyLIns             JudyLIns
#define PDCJudyLGet             JudyLGet
#define PDCJudyLFirst           JudyLFirst
#define PDCJudyLNext            JudyLNext
#define PDCJudyLLast            JudyLLast
#define PDCJudyLPrev            JudyLPrev
#define PDCJudyLFirstThenNext   JudyLFirstThenNext
#define PDCJudyLLastThenPrev    JudyLLastThenPrev
#define PDCJudyLFreeArray       JudyLFreeArray

typedef struct extent_page_details_list EPDL;
typedef void (*execute_extent_page_details_list_t)(struct rrdengine_instance *ctx, EPDL *epdl, enum storage_priority priority);
void pdc_to_epdl_router(struct rrdengine_instance *ctx, struct page_details_control *pdc, execute_extent_page_details_list_t exec_first_extent_list, execute_extent_page_details_list_t exec_rest_extent_list);
bool pdc_demand_extent_add(EPDL **list, struct page_details_control *pdc, const RRDENG_READ_OPERATION *group_operation, struct rrdeng_group_work *work);
typedef struct {
    struct metric *metric;
    time_t first, last;
    uint32_t cadence;
} RRDENG_EXTENT_WANT;

typedef struct {
    RRDENG_EXTENT_WANT *pages;
    size_t count, capacity;
    RRDENG_READ_LEASE allocation;
} RRDENG_EXTENT_WANTS;
void pdc_demand_extent_submit(EPDL *head, const RRDENG_EXTENT_WANTS *wants);
void epdl_populate_pages_asynchronously(struct rrdengine_instance *ctx, EPDL *epdl, enum storage_priority priority);
void epdl_find_extent_and_populate_pages(struct rrdengine_instance *ctx, EPDL *epdl, bool worker);

struct aral_statistics *pdc_aral_stats(void);
struct aral_statistics *pd_aral_stats(void);
struct aral_statistics *epdl_aral_stats(void);
struct aral_statistics *deol_aral_stats(void);
struct aral_statistics *epdl_extent_aral_stats(void);

size_t extent_buffer_cache_size(void);

void pdc_init(void);
struct page_details_control *pdc_create(struct metric *metric, time_t start, time_t end, STORAGE_PRIORITY priority,
                const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
struct page_details;
struct metric *pdc_query_metric_acquire(struct metric *metric);
void pdc_query_metric_release(struct metric *metric);
struct page_details_control *pdc_create_demand(struct metric *metric, time_t start, time_t end, struct page_details *page,
                                             const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
void pdc_release_page_details(struct page_details *pd);
bool pdc_demand_drained(struct page_details_control *pdc);
struct page_details *pdc_demand_page(const RRDENG_READ_OPERATION *operation, bool reserve_worker);
void page_details_init(void);
void epdl_init(void);
void deol_init(void);
void epdl_extent_init(void);
void extent_buffer_cleanup1(void);

void epdl_cmd_dequeued(void *epdl_ptr);
void epdl_cmd_queued(void *epdl_ptr, struct rrdeng_cmd *cmd);
RRDENG_READ_LEASE *epdl_dispatch_allocation(EPDL *epdl);
void epdl_dispatch_failed(EPDL *epdl, RRDENG_READ_ERROR_CODE code);

struct extent_buffer {
    size_t bytes;

    struct {
        struct extent_buffer *prev;
        struct extent_buffer *next;
    } cache;

    uint8_t data[];
};

void extent_buffer_init(void);
struct extent_buffer *extent_buffer_get(size_t size);
void extent_buffer_release(struct extent_buffer *eb);

#endif // DBENGINE_PDC_H

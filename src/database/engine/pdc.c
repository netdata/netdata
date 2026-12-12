// SPDX-License-Identifier: GPL-3.0-or-later

#include "pdc.h"
#include "demand.h"
#include "read-footprint.h"
#include "dbengine-compression.h"

struct extent_page_details_list {
    uint32_t extent_block;
    uint32_t extent_size;
    Pvoid_t page_details_by_metric_id_JudyL;
    struct page_details_control *pdc;
    struct rrdengine_datafile *datafile;
    struct page_details *demand_page;
    RRDENG_GROUP_WORK *group_work;
    const RRDENG_EXTENT_WANTS *successors;
    size_t scratch_bytes;
    size_t borrowed_bytes;

    EPDL_EXTENT *extent_base; // the extent this epdl is merged onto - resolved once by epdl_pending_add()
    bool head_to_datafile_extent_queries_pending_for_extent;

    struct {
        struct extent_page_details_list *prev;
        struct extent_page_details_list *next;
    } query;
};

static void epdl_read_error(EPDL *epdl, RRDENG_READ_ERROR_CODE code, int system_errno);

typedef struct datafile_extent_offset_list {
    uv_file file;
    unsigned fileno;
    Pvoid_t extent_pd_list_by_extent_offset_JudyL;
} DEOL;

// ----------------------------------------------------------------------------
// PDC cache

static struct {
    struct {
        ARAL *ar;
    } pdc;

    struct {
        ARAL *ar;
    } pd;

    struct {
        ARAL *ar;
    } epdl;

    struct {
        ARAL *ar;
    } deol;

    struct {
        ARAL *ar;
    } epdl_extent;
} pdc_globals = {};

void pdc_init(void) {
    pdc_globals.pdc.ar = aral_create(
            "dbengine-pdc",
            sizeof(PDC),
            0,
            0,
            NULL,
            NULL, NULL, false, false, true
            );

    pulse_aral_register(pdc_globals.pdc.ar, "pdc");
}

ALWAYS_INLINE PDC *pdc_get(void) {
    PDC *pdc = aral_mallocz(pdc_globals.pdc.ar);
    memset(pdc, 0, sizeof(PDC));
    return pdc;
}

static ALWAYS_INLINE void pdc_release(PDC *pdc) {
    RRDENG_READ_LEASE allocation = pdc->allocation;
    aral_freez(pdc_globals.pdc.ar, pdc);
    rrdeng_read_lease_release(&allocation);
}

struct aral_statistics *pdc_aral_stats(void) {
    return aral_get_statistics(pdc_globals.pdc.ar);
}

// ----------------------------------------------------------------------------
// PD cache

void page_details_init(void) {
    pdc_globals.pd.ar = aral_create(
            "dbengine-pd",
            sizeof(struct page_details),
            0,
            0,
            NULL,
            NULL, NULL, false, false, true
    );
    pulse_aral_register(pdc_globals.pd.ar, "pd");
}

ALWAYS_INLINE struct page_details *page_details_get(void) {
    struct page_details *pd = aral_mallocz(pdc_globals.pd.ar);
    memset(pd, 0, sizeof(struct page_details));
    return pd;
}

static ALWAYS_INLINE void page_details_release(struct page_details *pd) {
    RRDENG_READ_LEASE allocation = pd->allocation;
    if(pd->private_page)
        pgd_free(pd->private_page);
    rrdeng_read_lease_release(&pd->private_allocation);
    rrdeng_read_lease_release(&pd->scratch_allocation);
    rrdeng_read_lease_release(&pd->borrowed_allocation);
    rrdeng_read_lease_release(&pd->router_allocation);
    rrdeng_read_lease_release(&pd->extent_allocation);
    aral_freez(pdc_globals.pd.ar, pd);
    rrdeng_read_lease_release(&allocation);
}

struct aral_statistics *pd_aral_stats(void) {
    return aral_get_statistics(pdc_globals.pd.ar);
}

// ----------------------------------------------------------------------------
// epdl cache

void epdl_init(void) {
    pdc_globals.epdl.ar = aral_create(
            "dbengine-epdl",
            sizeof(EPDL),
            0,
            0,
            NULL,
            NULL, NULL, false, false, true
    );
    pulse_aral_register(pdc_globals.epdl.ar, "epdl");
}

static ALWAYS_INLINE EPDL *epdl_get(void) {
    EPDL *epdl = aral_mallocz(pdc_globals.epdl.ar);
    memset(epdl, 0, sizeof(EPDL));
    return epdl;
}

static ALWAYS_INLINE void epdl_release(EPDL *epdl) {
    aral_freez(pdc_globals.epdl.ar, epdl);
}

struct aral_statistics *epdl_aral_stats(void) {
    return aral_get_statistics(pdc_globals.epdl.ar);
}

// ----------------------------------------------------------------------------
// deol cache

void deol_init(void) {
    pdc_globals.deol.ar = aral_create(
            "dbengine-deol",
            sizeof(DEOL),
            0,
            0,
            NULL,
            NULL, NULL, false, false, true
    );

    pulse_aral_register(pdc_globals.deol.ar, "deol");
}

static ALWAYS_INLINE DEOL *deol_get(void) {
    DEOL *deol = aral_mallocz(pdc_globals.deol.ar);
    memset(deol, 0, sizeof(DEOL));
    return deol;
}

static ALWAYS_INLINE void deol_release(DEOL *deol) {
    aral_freez(pdc_globals.deol.ar, deol);
}

struct aral_statistics *deol_aral_stats(void) {
    return aral_get_statistics(pdc_globals.deol.ar);
}

// ----------------------------------------------------------------------------
// epdl_extent cache

void epdl_extent_init(void) {
    pdc_globals.epdl_extent.ar = aral_create(
            "dbengine-epdl-extent",
            sizeof(EPDL_EXTENT),
            0,
            0,
            NULL,
            NULL, NULL, false, false, true
    );

    pulse_aral_register(pdc_globals.epdl_extent.ar, "epdl_extent");
}

static ALWAYS_INLINE EPDL_EXTENT *epdl_extent_get(void) {
    EPDL_EXTENT *e = aral_mallocz(pdc_globals.epdl_extent.ar);
    memset(e, 0, sizeof(EPDL_EXTENT));
    return e;
}

ALWAYS_INLINE void epdl_extent_release(EPDL_EXTENT *e) {
    aral_freez(pdc_globals.epdl_extent.ar, e);
}

struct aral_statistics *epdl_extent_aral_stats(void) {
    return aral_get_statistics(pdc_globals.epdl_extent.ar);
}

// ----------------------------------------------------------------------------
// extent with buffer cache

static struct {
    struct {
        SPINLOCK spinlock;
        struct extent_buffer *available_items;
        size_t available;
    } protected;

    struct {
        size_t allocated;
        size_t allocated_bytes;
    } atomics;

    size_t max_size;

} extent_buffer_globals = {
        .protected = {
                .spinlock = SPINLOCK_INITIALIZER,
                .available_items = NULL,
                .available = 0,
        },
        .atomics = {
                .allocated = 0,
                .allocated_bytes = 0,
        },
        .max_size = MAX_EXTENT_UNCOMPRESSED_SIZE
};

void extent_buffer_init(void) {
    size_t max_extent_uncompressed = MAX_EXTENT_UNCOMPRESSED_SIZE;
    size_t max_size = (size_t)LZ4_compressBound(MAX_EXTENT_UNCOMPRESSED_SIZE);
    if(max_size < max_extent_uncompressed)
        max_size = max_extent_uncompressed;

    extent_buffer_globals.max_size = max_size;
}

void extent_buffer_cleanup1(void) {
    struct extent_buffer *item = NULL;

    if(!spinlock_trylock(&extent_buffer_globals.protected.spinlock))
        return;

    if(extent_buffer_globals.protected.available_items && extent_buffer_globals.protected.available > 1) {
        item = extent_buffer_globals.protected.available_items;
        DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(extent_buffer_globals.protected.available_items, item, cache.prev, cache.next);
        extent_buffer_globals.protected.available--;
    }

    spinlock_unlock(&extent_buffer_globals.protected.spinlock);

    if(item) {
        size_t bytes = sizeof(struct extent_buffer) + item->bytes;
        freez(item);
        __atomic_sub_fetch(&extent_buffer_globals.atomics.allocated, 1, __ATOMIC_RELAXED);
        __atomic_sub_fetch(&extent_buffer_globals.atomics.allocated_bytes, bytes, __ATOMIC_RELAXED);
    }
}

static struct extent_buffer *extent_buffer_get_accounted(size_t size, RRDENG_READ_LEASE *borrowed,
                                                        size_t other_bytes) {
    internal_fatal(size > extent_buffer_globals.max_size, "DBENGINE: extent size is too big");

    struct extent_buffer *eb = NULL;

    if(size < extent_buffer_globals.max_size)
        size = extent_buffer_globals.max_size;

    spinlock_lock(&extent_buffer_globals.protected.spinlock);
    if(likely(extent_buffer_globals.protected.available_items)) {
        eb = extent_buffer_globals.protected.available_items;
        DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(extent_buffer_globals.protected.available_items, eb, cache.prev, cache.next);
        extent_buffer_globals.protected.available--;
    }
    spinlock_unlock(&extent_buffer_globals.protected.spinlock);

    if(unlikely(eb && eb->bytes < size)) {
        size_t bytes = sizeof(struct extent_buffer) + eb->bytes;
        freez(eb);
        eb = NULL;
        __atomic_sub_fetch(&extent_buffer_globals.atomics.allocated, 1, __ATOMIC_RELAXED);
        __atomic_sub_fetch(&extent_buffer_globals.atomics.allocated_bytes, bytes, __ATOMIC_RELAXED);
    }

    if(unlikely(!eb)) {
        size_t bytes = sizeof(struct extent_buffer) + size;
        if(borrowed && !rrdeng_read_lease_resize(borrowed, other_bytes + bytes))
            return NULL;
        eb = mallocz(bytes);
        eb->bytes = size;
        __atomic_add_fetch(&extent_buffer_globals.atomics.allocated, 1, __ATOMIC_RELAXED);
        __atomic_add_fetch(&extent_buffer_globals.atomics.allocated_bytes, bytes, __ATOMIC_RELAXED);
    }
    else if(borrowed && !rrdeng_read_lease_resize(borrowed, other_bytes + sizeof(*eb) + eb->bytes)) {
        extent_buffer_release(eb);
        return NULL;
    }

    return eb;
}

ALWAYS_INLINE struct extent_buffer *extent_buffer_get(size_t size) {
    return extent_buffer_get_accounted(size, NULL, 0);
}

ALWAYS_INLINE void extent_buffer_release(struct extent_buffer *eb) {
    if(unlikely(!eb)) return;

    spinlock_lock(&extent_buffer_globals.protected.spinlock);
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(extent_buffer_globals.protected.available_items, eb, cache.prev, cache.next);
    extent_buffer_globals.protected.available++;
    spinlock_unlock(&extent_buffer_globals.protected.spinlock);
}

size_t extent_buffer_cache_size(void) {
    return __atomic_load_n(&extent_buffer_globals.atomics.allocated_bytes, __ATOMIC_RELAXED);
}

// ----------------------------------------------------------------------------
// epdl logic

static ALWAYS_INLINE void epdl_destroy(EPDL *epdl)
{
    struct page_details *demand_page = epdl->demand_page;
    Pvoid_t *pd_by_start_time_s_JudyL;
    Word_t metric_id_index = 0;
    bool metric_id_first = true;
    while ((pd_by_start_time_s_JudyL = PDCJudyLFirstThenNext(
            epdl->page_details_by_metric_id_JudyL,
            &metric_id_index, &metric_id_first)))
        PDCJudyLFreeArray(pd_by_start_time_s_JudyL, PJE0);

    PDCJudyLFreeArray(&epdl->page_details_by_metric_id_JudyL, PJE0);
    epdl_release(epdl);
    if(demand_page) {
        rrdeng_read_lease_resize(&demand_page->scratch_allocation, 0);
        rrdeng_read_lease_resize(&demand_page->borrowed_allocation, 0);
    }
}

static ALWAYS_INLINE void epdl_mark_all_not_loaded_pages_as_failed(EPDL *epdl, PDC_PAGE_STATUS tags, size_t *statistics_counter)
{
    size_t pages_matched = 0;

    if(epdl->demand_page) {
        struct page_details *pd = epdl->demand_page;
        if(!pdc_page_status_check(pd, PDC_PAGE_READY | PDC_PAGE_FAILED)) {
            if(!pd->error.code)
                pd->error = (RRDENG_READ_ERROR){
                    .code = (tags & PDC_PAGE_CANCELLED) ? RRDENG_READ_CANCELLED :
                            (tags & PDC_PAGE_FAILED_TO_MAP_EXTENT) ? RRDENG_READ_IO : RRDENG_READ_EXTENT,
                    .system_errno = (tags & PDC_PAGE_FAILED_TO_MAP_EXTENT) ? errno : 0,
                    .file = epdl->datafile->fileno, .block = epdl->extent_block,
                };
            pdc_page_status_set(pd, PDC_PAGE_FAILED | tags);
            if(statistics_counter)
                __atomic_add_fetch(statistics_counter, 1, __ATOMIC_RELAXED);
        }
        return;
    }

    Word_t metric_id_index = 0;
    bool metric_id_first = true;
    Pvoid_t *pd_by_start_time_s_JudyL;
    while((pd_by_start_time_s_JudyL = PDCJudyLFirstThenNext(epdl->page_details_by_metric_id_JudyL, &metric_id_index, &metric_id_first))) {

        Word_t start_time_index = 0;
        bool start_time_first = true;
        Pvoid_t *PValue;
        while ((PValue = PDCJudyLFirstThenNext(*pd_by_start_time_s_JudyL, &start_time_index, &start_time_first))) {
            struct page_details *pd = *PValue;

            if(!pd->page && !pdc_page_status_check(pd, PDC_PAGE_FAILED|PDC_PAGE_READY)) {
                pdc_page_status_set(pd, PDC_PAGE_FAILED | tags);
                pages_matched++;
            }
        }
    }

    if(pages_matched && statistics_counter)
        __atomic_add_fetch(statistics_counter, pages_matched, __ATOMIC_RELAXED);
}

// ----------------------------------------------------------------------------
// PDC logic

void pdc_release_page_details(struct page_details *pd) {
    if(pd->status & PDC_PAGE_DATAFILE_ACQUIRED)
        datafile_release(pd->datafile.ptr, DATAFILE_ACQUIRE_PAGE_DETAILS);
    if(pd->page && !(pd->status & PDC_PAGE_RELEASED))
        rrdeng_release_observed_page(&pd->allocation, main_cache, pd->page);
    page_details_release(pd);
}

bool pdc_demand_drained(PDC *pdc) {
    spinlock_lock(&pdc->refcount_spinlock);
    bool drained = pdc->refcount == 1;
    spinlock_unlock(&pdc->refcount_spinlock);
    return drained;
}

static void query_finished(struct rrdengine_instance *ctx) {
    __atomic_sub_fetch(&rrdeng_cache_efficiency_stats.currently_running_queries, 1, __ATOMIC_RELAXED);
    __atomic_sub_fetch(&ctx->atomic.inflight_queries, 1, __ATOMIC_RELAXED);
}

METRIC *pdc_query_metric_acquire(METRIC *metric) {
    struct rrdengine_instance *ctx = (struct rrdengine_instance *)mrg_metric_section(main_mrg, metric);
    // Shutdown waits for the logical query, including when every page is cached.
    __atomic_add_fetch(&ctx->atomic.inflight_queries, 1, __ATOMIC_RELAXED);
    __atomic_add_fetch(&rrdeng_cache_efficiency_stats.currently_running_queries, 1, __ATOMIC_RELAXED);
    METRIC *acquired = mrg_metric_dup(main_mrg, metric);
    if(!acquired) query_finished(ctx);
    return acquired;
}

void pdc_query_metric_release(METRIC *metric) {
    struct rrdengine_instance *ctx = (struct rrdengine_instance *)mrg_metric_section(main_mrg, metric);
    mrg_metric_release(main_mrg, metric);
    query_finished(ctx);
}

static ALWAYS_INLINE void pdc_destroy(PDC *pdc) {
    completion_destroy(&pdc->prep_completion);
    completion_destroy(&pdc->page_completion);
    if(pdc->demand_page) {
        // The reader owns the metric and page across this disk request.
        pdc_release(pdc);
        return;
    }

    Pvoid_t *PValue;
    struct page_details *pd;
    Word_t time_index = 0;
    bool first_then_next = true;
    size_t unroutable = 0, cancelled = 0;
    while((PValue = PDCJudyLFirstThenNext(pdc->page_list_JudyL, &time_index, &first_then_next))) {
        pd = *PValue;

        // no need for atomics here - we are done...
        PDC_PAGE_STATUS status = pd->status;

        if(status & PDC_PAGE_DATAFILE_ACQUIRED) {
            datafile_release(pd->datafile.ptr, DATAFILE_ACQUIRE_PAGE_DETAILS);
            pd->datafile.ptr = NULL;
        }

        internal_fatal(pd->datafile.ptr, "DBENGINE: page details has a datafile.ptr that is not released.");

        if(!pd->page && !(status & (PDC_PAGE_READY | PDC_PAGE_FAILED | PDC_PAGE_RELEASED | PDC_PAGE_SKIP | PDC_PAGE_INVALID | PDC_PAGE_CANCELLED))) {
            // pdc_page_status_set(pd, PDC_PAGE_FAILED);
            unroutable++;
        }
        else if(!pd->page && (status & PDC_PAGE_CANCELLED))
            cancelled++;

        if(pd->page && !(status & PDC_PAGE_RELEASED)) {
            rrdeng_release_observed_page(&pd->allocation, main_cache, pd->page);
            // pdc_page_status_set(pd, PDC_PAGE_RELEASED);
        }

        page_details_release(pd);
    }

    PDCJudyLFreeArray(&pdc->page_list_JudyL, PJE0);

    if(pdc->metric) pdc_query_metric_release(pdc->metric);
    pdc_release(pdc);

    if(unroutable)
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_load_fail_unroutable, unroutable, __ATOMIC_RELAXED);

    if(cancelled)
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_load_fail_cancelled, cancelled, __ATOMIC_RELAXED);
}

static PDC *create_control(METRIC *metric, time_t start, time_t end, STORAGE_PRIORITY priority,
                           struct page_details *demand_page, const RRDENG_READ_OPERATION *operation,
                           RRDENG_READ_ERROR *error) {
    RRDENG_READ_LEASE allocation;
    if(!rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_WORKSPACE,
                                 aral_actual_element_size(pdc_globals.pdc.ar), &allocation)) {
        if(error) error->code = RRDENG_READ_ACCOUNTING;
        return NULL;
    }
    PDC *pdc = pdc_get();
    pdc->allocation = allocation;
    pdc->ctx = (struct rrdengine_instance *)mrg_metric_section(main_mrg, metric);
    pdc->refcount = 1;
    spinlock_init(&pdc->refcount_spinlock);
    completion_init(&pdc->prep_completion);
    completion_init(&pdc->page_completion);
    pdc->start_time_s = start;
    pdc->end_time_s = end;
    pdc->optimal_end_time_s = end;
    pdc->priority = priority;
    pdc->demand_page = demand_page;
    pdc->metric = demand_page ? metric : pdc_query_metric_acquire(metric);
    if(!pdc->metric) {
        if(error) error->code = RRDENG_READ_EXPIRED;
        pdc_destroy(pdc);
        return NULL;
    }
    return pdc;
}

PDC *pdc_create(METRIC *metric, time_t start, time_t end, STORAGE_PRIORITY priority,
                const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    return create_control(metric, start, end, priority, NULL, operation, error);
}

PDC *pdc_create_demand(METRIC *metric, time_t start, time_t end, struct page_details *page,
                       const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    return create_control(metric, start, end, STORAGE_PRIORITY_NORMAL, page, operation, error);
}

struct page_details *pdc_demand_page(const RRDENG_READ_OPERATION *operation, bool reserve_worker) {
    RRDENG_READ_LEASE allocation;
    if(!rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_WORKSPACE,
                                 aral_actual_element_size(pdc_globals.pd.ar), &allocation))
        return NULL;
    struct page_details *pd = page_details_get();
    pd->allocation = allocation;
    pd->demand = true;
    // A cache hit needs only its page pin. Grouped disk dispatch owns its worker leases.
    if(reserve_worker &&
       (!rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_WORKSPACE, 0, &pd->scratch_allocation) ||
        !rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_PAGE, 0, &pd->private_allocation) ||
        !rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_BORROWED, 0, &pd->borrowed_allocation) ||
        !rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_WORKSPACE, 0, &pd->router_allocation) ||
        !rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_WORKSPACE, 0, &pd->extent_allocation))) {
        page_details_release(pd);
        return NULL;
    }
    return pd;
}

ALWAYS_INLINE void pdc_acquire(PDC *pdc) {
    spinlock_lock(&pdc->refcount_spinlock);

    if(pdc->refcount < 1)
        fatal("DBENGINE: pdc is not referenced and cannot be acquired");

    pdc->refcount++;
    spinlock_unlock(&pdc->refcount_spinlock);
}

ALWAYS_INLINE bool pdc_release_and_destroy_if_unreferenced(PDC *pdc, bool worker, bool router __maybe_unused) {
    if(unlikely(!pdc))
        return true;

    spinlock_lock(&pdc->refcount_spinlock);

    if(pdc->refcount <= 0)
        fatal("DBENGINE: pdc is not referenced and cannot be released");

    pdc->refcount--;

    if (pdc->refcount <= 1 && worker) {
        // when 1 refcount is remaining, and we are a worker,
        // we can mark the job completed:
        // - if the remaining refcount is from the query caller, we will wake it up
        // - if the remaining refcount is from another worker, the query thread is already away
        completion_mark_complete(&pdc->page_completion);
    }

    if (pdc->refcount == 0) {
        spinlock_unlock(&pdc->refcount_spinlock);
        pdc_destroy(pdc);
        return true;
    }

    spinlock_unlock(&pdc->refcount_spinlock);
    return false;
}

RRDENG_READ_LEASE *epdl_dispatch_allocation(EPDL *epdl) {
    return epdl->demand_page ? &epdl->demand_page->extent_allocation : NULL;
}

void epdl_dispatch_failed(EPDL *epdl, RRDENG_READ_ERROR_CODE code) {
    epdl_read_error(epdl, code, 0);
    for(EPDL *ep = epdl; ep; ep = ep->query.next)
        __atomic_store_n(&ep->pdc->workers_should_stop, true, __ATOMIC_RELAXED);
    epdl_find_extent_and_populate_pages(epdl->pdc->ctx, epdl, false);
}

static ALWAYS_INLINE EPDL_EXTENT *epdl_find_extent_base(EPDL *epdl) {
    EPDL_EXTENT *e = NULL;
    rw_spinlock_read_lock(&epdl->datafile->extent_epdl.spinlock);
    Pvoid_t *PValue = JudyLGet(epdl->datafile->extent_epdl.epdl_per_extent, epdl->extent_block, PJE0);
    internal_fatal(PValue == PJERR, "DBENGINE: corrupted pending extent judy");
    if(PValue)
        e = *PValue;
    rw_spinlock_read_unlock(&epdl->datafile->extent_epdl.spinlock);

    if(!e) {
        EPDL_EXTENT *e_to_free = NULL;
        e = epdl_extent_get();

        rw_spinlock_write_lock(&epdl->datafile->extent_epdl.spinlock);
        PValue = JudyLIns(&epdl->datafile->extent_epdl.epdl_per_extent, epdl->extent_block, PJE0);
        internal_fatal(!PValue || PValue == PJERR, "DBENGINE: corrupted pending extent judy");
        if(!*PValue) {
            *PValue = e;
            spinlock_init(&e->spinlock);
        }
        else {
            e_to_free = e;
            e = *PValue;
        }
        rw_spinlock_write_unlock(&epdl->datafile->extent_epdl.spinlock);

        epdl_extent_release(e_to_free);
    }

    return e;
}

// The epdls merged onto an extent are linked together via query.next, with e->base being the head.
// The list keeps growing (other queries merging onto the same extent load) until it is detached
// from the extent, by setting e->base to NULL. So, the list may only be traversed either while
// holding e->spinlock, or after it has been detached.
static ALWAYS_INLINE bool epdl_pending_add(EPDL *epdl) {
    EPDL_EXTENT *e = epdl_find_extent_base(epdl);
    epdl->extent_base = e;
    spinlock_lock(&e->spinlock);

    bool added_new;
    if(unlikely(e->base)) {
        added_new = false;
        epdl->head_to_datafile_extent_queries_pending_for_extent = false;

        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_load_extent_merged, 1, __ATOMIC_RELAXED);
    }
    else {
        added_new = true;
        epdl->head_to_datafile_extent_queries_pending_for_extent = true;
    }

    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(e->base, epdl, query.prev, query.next);
    spinlock_unlock(&e->spinlock);

    return added_new;
}

// Detach the list of epdls from the extent, so that no more queries can merge onto it.
// Must be called with e->spinlock locked.
static ALWAYS_INLINE void epdl_detach_unsafe(EPDL_EXTENT *e, EPDL *epdl) {
    internal_fatal(e->base != epdl, "DBENGINE: detaching an epdl list that is not attached");
    e->base = NULL;
    epdl->head_to_datafile_extent_queries_pending_for_extent = false;
}

// Safe to call multiple times: only the head detaches, and only once - otherwise a later
// call would detach the list of another query that started loading the same extent.
static ALWAYS_INLINE void epdl_pending_del(EPDL *epdl) {
    if(!epdl->head_to_datafile_extent_queries_pending_for_extent)
        // not the head, or already detached
        return;

    EPDL_EXTENT *e = epdl->extent_base;
    spinlock_lock(&e->spinlock);
    epdl_detach_unsafe(e, epdl);
    spinlock_unlock(&e->spinlock);
}

// Check if all the queries merged onto this extent have been cancelled and, if so, detach the
// list in the same critical section. The check and the detach have to be atomic: a query merging
// onto the extent after the check would have its pages marked as cancelled by the cleanup of
// epdl_find_extent_and_populate_pages(), although its pdc is still alive.
static bool epdl_pending_del_if_all_should_stop(EPDL *epdl) {
    if(epdl->demand_page) {
        // A demand batch is private and its membership is fixed before dispatch.
        for(EPDL *ep = epdl; ep; ep = ep->query.next)
            if(!__atomic_load_n(&ep->pdc->workers_should_stop, __ATOMIC_RELAXED))
                return false;
        return true;
    }
    EPDL_EXTENT *e = epdl->extent_base;

    spinlock_lock(&e->spinlock);

    bool should_stop = __atomic_load_n(&epdl->pdc->workers_should_stop, __ATOMIC_RELAXED);
    for(EPDL *ep = epdl->query.next; ep ;ep = ep->query.next) {
        internal_fatal(ep->datafile != epdl->datafile, "DBENGINE: datafiles do not match");
        internal_fatal(ep->extent_block != epdl->extent_block, "DBENGINE: extent blocks do not match");
        internal_fatal(ep->extent_size != epdl->extent_size, "DBENGINE: extent sizes do not match");

        if(!__atomic_load_n(&ep->pdc->workers_should_stop, __ATOMIC_RELAXED)) {
            should_stop = false;
            break;
        }
    }

    if(should_stop)
        epdl_detach_unsafe(e, epdl);

    spinlock_unlock(&e->spinlock);

    return should_stop;
}

static void epdl_read_error(EPDL *epdl, RRDENG_READ_ERROR_CODE code, int system_errno) {
    for(EPDL *ep = epdl; ep; ep = ep->query.next) {
        struct page_details *pd = ep->demand_page;
        if(pd && !pd->error.code)
            pd->error = (RRDENG_READ_ERROR){
                .code = code, .system_errno = system_errno,
                .file = ep->datafile->fileno, .block = ep->extent_block,
            };
    }
}

static bool epdl_scratch_resize(EPDL *epdl, size_t bytes) {
    epdl->scratch_bytes = bytes;
    struct page_details *pd = epdl->demand_page;
    if(!pd) return true;
    // The members own their EPDLs. Only the head owns the shared read and decode workspace.
    if(rrdeng_read_lease_resize(&pd->scratch_allocation, aral_actual_element_size(pdc_globals.epdl.ar) + bytes))
        return true;
    epdl_read_error(epdl, RRDENG_READ_ACCOUNTING, 0);
    return false;
}

static bool epdl_borrowed_resize(EPDL *epdl, size_t bytes) {
    struct page_details *pd = epdl->demand_page;
    epdl->borrowed_bytes = bytes;
    if(!pd)
        return true;
    if(rrdeng_read_lease_resize(&pd->borrowed_allocation, bytes))
        return true;
    epdl_read_error(epdl, RRDENG_READ_ACCOUNTING, 0);
    pdc_page_status_set(pd, PDC_PAGE_FAILED);
    return false;
}

static void epdl_page_read_error(struct page_details *pd_list, RRDENG_READ_ERROR error) {
    for(struct page_details *pd = pd_list; pd; pd = pd->load.next)
        if(!pd->error.code) pd->error = error;
}

// A query constructs the complete list before submitting its single extent command.
bool pdc_demand_extent_add(EPDL **list, PDC *pdc, const RRDENG_READ_OPERATION *group_operation, RRDENG_GROUP_WORK *work) {
    struct page_details *pd = pdc->demand_page;
    EPDL *head = *list;
    if(head && (head->pdc->ctx != pdc->ctx || head->datafile != pd->datafile.ptr ||
                head->extent_block != pd->datafile.block || head->extent_size != pd->datafile.bytes))
        return false;
    if(group_operation &&
       (!rrdeng_read_lease_acquire(group_operation, RRDENG_READ_MEMORY_WORKSPACE, 0, &pd->scratch_allocation) ||
        !rrdeng_read_lease_acquire(group_operation, RRDENG_READ_MEMORY_PAGE, 0, &pd->private_allocation) ||
        (!head && (!rrdeng_read_lease_acquire(group_operation, RRDENG_READ_MEMORY_BORROWED, 0, &pd->borrowed_allocation) ||
                   !rrdeng_read_lease_acquire(group_operation, RRDENG_READ_MEMORY_WORKSPACE, 0, &pd->extent_allocation))))) {
        pd->error.code = RRDENG_READ_ACCOUNTING;
        return false;
    }
    if(!rrdeng_read_lease_resize(&pd->scratch_allocation, aral_actual_element_size(pdc_globals.epdl.ar))) {
        pd->error.code = RRDENG_READ_ACCOUNTING;
        pdc_page_status_set(pd, PDC_PAGE_FAILED);
        return false;
    }
    EPDL *ep = epdl_get();
    ep->pdc = pdc;
    ep->group_work = work;
    ep->demand_page = pd;
    ep->extent_block = pd->datafile.block;
    ep->extent_size = pd->datafile.bytes;
    ep->datafile = pd->datafile.ptr;
    pdc_acquire(pdc);
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(*list, ep, query.prev, query.next);
    return true;
}

void pdc_demand_extent_submit(EPDL *head, const RRDENG_EXTENT_WANTS *wants) {
    head->successors = wants;
    epdl_populate_pages_asynchronously(head->pdc->ctx, head, head->pdc->priority);
}

ALWAYS_INLINE_HOT void pdc_to_epdl_router(struct rrdengine_instance *ctx, PDC *pdc, execute_extent_page_details_list_t exec_first_extent_list, execute_extent_page_details_list_t exec_rest_extent_list)
{
    if(pdc->demand_page) {
        EPDL *single = NULL;
        if(pdc_demand_extent_add(&single, pdc, NULL, NULL))
            exec_first_extent_list(ctx, single, pdc->priority);
        pdc_release_and_destroy_if_unreferenced(pdc, true, true);
        return;
    }
    Pvoid_t *PValue;
    Pvoid_t *PValue1;
    Pvoid_t *PValue2;
    Word_t time_index = 0;
    struct page_details *pd = NULL;

    // this is the entire page list
    // Lets do some deduplication
    // 1. Per datafile
    // 2. Per extent
    // 3. Pages per extent will be added to the cache either as acquired or not

    Pvoid_t JudyL_datafile_list = NULL;

    DEOL *deol;
    EPDL *epdl;

    if (pdc->page_list_JudyL) {
        bool first_then_next = true;
        while((PValue = PDCJudyLFirstThenNext(pdc->page_list_JudyL, &time_index, &first_then_next))) {
            pd = *PValue;

            internal_fatal(!pd,
                           "DBENGINE: pdc page list has an empty page details entry");

            if (!(pd->status & PDC_PAGE_DISK_PENDING))
                continue;

            internal_fatal(!(pd->status & PDC_PAGE_DATAFILE_ACQUIRED),
                           "DBENGINE: page details has not acquired the datafile");

            internal_fatal((pd->status & (PDC_PAGE_READY | PDC_PAGE_FAILED)),
                           "DBENGINE: page details has disk pending flag but it is ready/failed");

            internal_fatal(pd->page,
                           "DBENGINE: page details has a page linked to it, but it is marked for loading");

            PValue1 = PDCJudyLIns(&JudyL_datafile_list, pd->datafile.ptr->fileno, PJE0);
            if (PValue1 && !*PValue1) {
                *PValue1 = deol = deol_get();
                deol->extent_pd_list_by_extent_offset_JudyL = NULL;
                deol->fileno = pd->datafile.ptr->fileno;
            }
            else
                deol = *PValue1;

            PValue2 = PDCJudyLIns(&deol->extent_pd_list_by_extent_offset_JudyL, pd->datafile.block, PJE0);
            if (PValue2 && !*PValue2) {
                *PValue2 = epdl = epdl_get();
                epdl->page_details_by_metric_id_JudyL = NULL;
                epdl->extent_block = pd->datafile.block;
                epdl->extent_size = pd->datafile.bytes;
                epdl->datafile = pd->datafile.ptr;
            }
            else
                epdl = *PValue2;

            Pvoid_t *pd_by_first_time_s_judyL = PDCJudyLIns(&epdl->page_details_by_metric_id_JudyL, pd->metric_id, PJE0);
            Pvoid_t *pd_pptr = PDCJudyLIns(pd_by_first_time_s_judyL, pd->first_time_s, PJE0);
            *pd_pptr = pd;
        }

        size_t extent_list_no = 0;
        Word_t datafile_no = 0;
        first_then_next = true;
        while((PValue = PDCJudyLFirstThenNext(JudyL_datafile_list, &datafile_no, &first_then_next))) {
            deol = *PValue;

            bool first_then_next_extent = true;
            Word_t pos = 0;
            while ((PValue = PDCJudyLFirstThenNext(deol->extent_pd_list_by_extent_offset_JudyL, &pos, &first_then_next_extent))) {
                epdl = *PValue;
                internal_fatal(!epdl, "DBENGINE: extent_list is not populated properly");

                // The extent page list can be dispatched to a worker
                // It will need to populate the cache with "acquired" pages that are in the list (pd) only
                // the rest of the extent pages will be added to the cache butnot acquired

                pdc_acquire(pdc); // we do this for the next worker: do_read_extent_work()
                epdl->pdc = pdc;

                if(epdl_pending_add(epdl)) {
                    if (extent_list_no++ == 0)
                        exec_first_extent_list(ctx, epdl, pdc->priority);
                    else
                        exec_rest_extent_list(ctx, epdl, pdc->priority);
                }
            }
            PDCJudyLFreeArray(&deol->extent_pd_list_by_extent_offset_JudyL, PJE0);
            deol_release(deol);
        }
        PDCJudyLFreeArray(&JudyL_datafile_list, PJE0);
    }

    pdc_release_and_destroy_if_unreferenced(pdc, true, true);
}

void collect_page_flags_to_buffer(BUFFER *wb, RRDENG_COLLECT_PAGE_FLAGS flags) {
    if(flags & RRDENG_PAGE_PAST_COLLECTION)
        buffer_strcat(wb, "PAST_COLLECTION ");
    if(flags & RRDENG_PAGE_REPEATED_COLLECTION)
        buffer_strcat(wb, "REPEATED_COLLECTION ");
    if(flags & RRDENG_PAGE_BIG_GAP)
        buffer_strcat(wb, "BIG_GAP ");
    if(flags & RRDENG_PAGE_GAP)
        buffer_strcat(wb, "GAP ");
    if(flags & RRDENG_PAGE_FUTURE_POINT)
        buffer_strcat(wb, "FUTURE_POINT ");
    if(flags & RRDENG_PAGE_CREATED_IN_FUTURE)
        buffer_strcat(wb, "CREATED_IN_FUTURE ");
    if(flags & RRDENG_PAGE_COMPLETED_IN_FUTURE)
        buffer_strcat(wb, "COMPLETED_IN_FUTURE ");
    if(flags & RRDENG_PAGE_UNALIGNED)
        buffer_strcat(wb, "UNALIGNED ");
    if(flags & RRDENG_PAGE_CONFLICT)
        buffer_strcat(wb, "CONFLICT ");
    if(flags & RRDENG_PAGE_FULL)
        buffer_strcat(wb, "PAGE_FULL ");
    if(flags & RRDENG_PAGE_COLLECT_FINALIZE)
        buffer_strcat(wb, "COLLECT_FINALIZE ");
    if(flags & RRDENG_PAGE_UPDATE_EVERY_CHANGE)
        buffer_strcat(wb, "UPDATE_EVERY_CHANGE ");
    if(flags & RRDENG_PAGE_STEP_TOO_SMALL)
        buffer_strcat(wb, "STEP_TOO_SMALL ");
    if(flags & RRDENG_PAGE_STEP_UNALIGNED)
        buffer_strcat(wb, "STEP_UNALIGNED ");
    if(flags & RRDENG_PAGE_RETENTION_RECORDED)
        buffer_strcat(wb, "RETENTION_RECORDED ");
}

ALWAYS_INLINE VALIDATED_PAGE_DESCRIPTOR validate_extent_page_descr(const struct rrdeng_extent_page_descr *descr, time_t now_s, uint32_t overwrite_zero_update_every_s, bool have_read_error) {
    if(rrdeng_page_type_is_counter(descr->type)) {
        uint64_t last;
        uint64_t first = descr->start_time_ut / USEC_PER_SEC;
        size_t header = rrdeng_page_header_size(descr->type);
        size_t stride = page_type_size[descr->type];
        bool array = rrdeng_page_type_base(descr->type) != RRDENG_PAGE_TYPE_GORILLA_32BIT;
        if(!rrdeng_extent_page_end_time_s(descr, &last) || (time_t)first < 0 ||
           (uint64_t)(time_t)first != first || (time_t)last < 0 || (uint64_t)(time_t)last != last ||
           descr->page_length < header ||
           (array && ((descr->page_length - header) % stride ||
                      (descr->page_length - header) / stride != descr->counter.entries)))
            return (VALIDATED_PAGE_DESCRIPTOR){ .type = descr->type, .is_valid = false };
        VALIDATED_PAGE_DESCRIPTOR vd = validate_page((nd_uuid_t *)descr->uuid, first, last,
            descr->counter.update_every_s, descr->page_length, descr->type, descr->counter.entries,
            now_s, descr->counter.update_every_s, have_read_error, "loaded", 0);
        vd.is_valid &= vd.start_time_s == (time_t)first && vd.end_time_s == (time_t)last &&
                       vd.update_every_s == descr->counter.update_every_s && vd.entries == descr->counter.entries;
        return vd;
    }
    time_t start_time_s = (time_t) (descr->start_time_ut / USEC_PER_SEC);

    time_t end_time_s = 0;
    size_t entries = 0;

    switch (rrdeng_page_type_base(descr->type)) {
        case RRDENG_PAGE_TYPE_ARRAY_32BIT:
        case RRDENG_PAGE_TYPE_ARRAY_TIER1:
            end_time_s = descr->end_time_ut / USEC_PER_SEC;
            entries = 0;
            break;
        case RRDENG_PAGE_TYPE_GORILLA_32BIT:
            end_time_s = start_time_s + descr->gorilla.delta_time_s;
            entries = descr->gorilla.entries;
            break;
        default:
            // Nothing to do. Validate page will notify the user.
            break;
    }

    return validate_page(
            (nd_uuid_t *)descr->uuid,
            start_time_s,
            end_time_s,
            0,
            descr->page_length,
            descr->type,
            entries,
            now_s,
            overwrite_zero_update_every_s,
            have_read_error,
            "loaded", 0);
}

static void validate_page_log(nd_uuid_t *uuid,
                              time_t start_time_s,
                              time_t end_time_s,
                              uint32_t update_every_s,
                              size_t page_length,
                              size_t entries,
                              time_t now_s,
                              const char *msg,
                              RRDENG_COLLECT_PAGE_FLAGS flags,
                              VALIDATED_PAGE_DESCRIPTOR vd) {
#ifndef NETDATA_INTERNAL_CHECKS
    nd_log_limit_static_global_var(erl, 1, 0);
#endif
    char uuid_str[UUID_STR_LEN + 1];
    uuid_unparse(*uuid, uuid_str);

    CLEAN_BUFFER *wb = NULL; // will be automatically freed on function exit

    if(flags) {
        wb = buffer_create(0, NULL);
        collect_page_flags_to_buffer(wb, flags);
    }

    if(!vd.is_valid) {
#ifdef NETDATA_INTERNAL_CHECKS
        internal_error(true,
#else
        nd_log_limit(&erl, NDLS_DAEMON, NDLP_ERR,
#endif
                       "DBENGINE: metric '%s' %s invalid page of type %u "
                       "from %ld to %ld (now %ld), update every %u, page length %zu, entries %zu (flags: %s)",
                       uuid_str, msg, (unsigned)vd.type,
                       (long)vd.start_time_s, (long)vd.end_time_s, (long)now_s, (unsigned)vd.update_every_s, (size_t)vd.page_length, (size_t)vd.entries, wb?buffer_tostring(wb):""
        );
    }
    else {
        CLEAN_BUFFER *log = buffer_create(0, NULL);

        buffer_strcat(log, "DBENGINE: metric '");
        buffer_strcat(log, uuid_str);
        buffer_strcat(log, "' ");
        buffer_strcat(log, msg ? msg : "");
        buffer_strcat(log, " page of type ");
        buffer_print_uint64(log, vd.type);
        buffer_strcat(log, " from ");
        buffer_print_int64(log, vd.start_time_s);
        buffer_strcat(log, " to ");
        buffer_print_int64(log, vd.end_time_s);
        buffer_strcat(log, " (now ");
        buffer_print_int64(log, now_s);
        buffer_strcat(log, "), update every ");
        buffer_print_uint64(log, vd.update_every_s);
        buffer_strcat(log, ", page length ");
        buffer_print_uint64(log, vd.page_length);
        buffer_strcat(log, ", entries ");
        buffer_print_uint64(log, vd.entries);
        buffer_strcat(log, " (flags: ");
        buffer_strcat(log, wb ? buffer_tostring(wb) : "");
        buffer_strcat(log, ")");
        buffer_strcat(log, "found inconsistent - the right is ");
        buffer_print_int64(log, vd.start_time_s);
        buffer_strcat(log, " to ");
        buffer_print_int64(log, vd.end_time_s);
        buffer_strcat(log, ", update every ");
        buffer_print_uint64(log, vd.update_every_s);
        buffer_strcat(log, ", page length ");
        buffer_print_uint64(log, vd.page_length);
        buffer_strcat(log, ", entries ");
        buffer_print_uint64(log, vd.entries);
        buffer_strcat(log, (vd.start_time_s == start_time_s) ? "" : "start time updated, ");
        buffer_strcat(log, (vd.end_time_s == end_time_s) ? "" : "end time updated, ");
        buffer_strcat(log, (vd.update_every_s == update_every_s) ? "" : "update every updated, ");
        buffer_strcat(log, (vd.page_length == page_length) ? "" : "page length updated, ");
        buffer_strcat(log, (vd.entries == entries) ? "" : "entries updated, ");
        buffer_strcat(log, (now_s && vd.end_time_s <= now_s) ? "" : "future end time, ");

#ifdef NETDATA_INTERNAL_CHECKS
        internal_error(true, "%s", buffer_tostring(log));
#else
        nd_log_limit(&erl, NDLS_DAEMON, NDLP_ERR, "%s", buffer_tostring(log));
#endif
    }
}

ALWAYS_INLINE
VALIDATED_PAGE_DESCRIPTOR validate_page(
        nd_uuid_t *uuid,
        time_t start_time_s,
        time_t end_time_s,
        uint32_t update_every_s,                // can be zero, if unknown
        size_t page_length,
        uint8_t page_type,
        size_t entries,                         // can be zero, if unknown
        time_t now_s,                           // can be zero, to disable future timestamp check
        uint32_t overwrite_zero_update_every_s,   // can be zero, if unknown
        bool have_read_error,
        const char *msg,
        RRDENG_COLLECT_PAGE_FLAGS flags)
{
    VALIDATED_PAGE_DESCRIPTOR vd = {
            .start_time_s = start_time_s,
            .end_time_s = end_time_s,
            .update_every_s = update_every_s,
            .page_length = page_length,
            .point_size = page_type <= RRDENG_PAGE_TYPE_MAX ? page_type_size[page_type] : 0,
            .type = page_type,
            .is_valid = true,
    };

    bool known_page_type = page_type <= RRDENG_PAGE_TYPE_MAX;
    size_t header = rrdeng_page_header_size(page_type);
    bool invalid_layout = !known_page_type || page_length < header;
    size_t payload = invalid_layout ? 0 : page_length - header;
    switch (rrdeng_page_type_base(page_type)) {
        case RRDENG_PAGE_TYPE_ARRAY_32BIT:
        case RRDENG_PAGE_TYPE_ARRAY_TIER1:
            // always calculate entries by size
            vd.entries = page_entries_by_size(payload, vd.point_size);
            if(rrdeng_page_type_is_counter(page_type))
                invalid_layout |= !vd.entries || payload % vd.point_size;

            // allow to be called without entries (when loading pages from disk)
            if(!entries)
                entries = vd.entries;
            break;
        case RRDENG_PAGE_TYPE_GORILLA_32BIT:
            invalid_layout |= !entries || payload % RRDENG_GORILLA_32BIT_BUFFER_SIZE;
            vd.entries = entries;
            break;
        default:
            known_page_type = false;
            break;
    }

    // allow to be called without update every (when loading pages from disk)
    if(!update_every_s) {
        vd.update_every_s = (vd.entries > 1) ? ((uint32_t)(vd.end_time_s - vd.start_time_s) / (vd.entries - 1))
                                             : overwrite_zero_update_every_s;

        update_every_s = vd.update_every_s;
    }

    // another such set of checks exists in
    // update_metric_retention_and_granularity_by_uuid()

    bool updated = false;

    size_t max_page_length = RRDENG_BLOCK_SIZE;

    // If gorilla can not compress the data we might end up needing slightly more
    // than 4KiB. However, gorilla pages extend the page length by increments of
    // 512 bytes.
    max_page_length += ((rrdeng_page_type_base(page_type) == RRDENG_PAGE_TYPE_GORILLA_32BIT) *
                        (2 * RRDENG_GORILLA_32BIT_BUFFER_SIZE + header));

    if (!known_page_type || invalid_layout                      ||
        have_read_error                                         ||
        vd.page_length == 0                                     ||
        vd.page_length > max_page_length                        ||
        vd.start_time_s > vd.end_time_s                         ||
        (now_s && vd.end_time_s > now_s)                        ||
        vd.start_time_s <= 0                                    ||
        vd.end_time_s <= 0                                      ||
        (vd.start_time_s == vd.end_time_s && vd.entries > 1)    ||
        (vd.update_every_s == 0 && vd.entries > 1))
    {
        vd.is_valid = false;
    }
    else {
        if(unlikely(vd.entries != entries || vd.update_every_s != update_every_s))
            updated = true;

        if (likely(vd.update_every_s)) {
            size_t entries_by_time = page_entries_by_time(vd.start_time_s, vd.end_time_s, vd.update_every_s);

            if (vd.entries != entries_by_time) {
                if (overwrite_zero_update_every_s < vd.update_every_s)
                    vd.update_every_s = overwrite_zero_update_every_s;

                time_t new_end_time_s = (time_t)(vd.start_time_s + (vd.entries - 1) * vd.update_every_s);

                if(new_end_time_s <= vd.end_time_s) {
                    // end time is wrong
                    vd.end_time_s = new_end_time_s;
                }
                else {
                    // update every is wrong
                    vd.update_every_s = overwrite_zero_update_every_s;
                    vd.end_time_s = (time_t)(vd.start_time_s + (vd.entries - 1) * vd.update_every_s);
                }

                updated = true;
            }
        }
        else if(overwrite_zero_update_every_s) {
            vd.update_every_s = overwrite_zero_update_every_s;
            updated = true;
        }
    }

    if(unlikely(!vd.is_valid || updated))
        validate_page_log(uuid, start_time_s, end_time_s, update_every_s, page_length, entries, now_s, msg, flags, vd);

    return vd;
}

static ALWAYS_INLINE struct page_details *epdl_get_pd_load_link_list_from_metric_start_time(EPDL *epdl, Word_t metric_id, time_t start_time_s, uint32_t slot) {
    struct page_details *pd_list = NULL;

    // the caller has detached the list (epdl_pending_del()), so it is safe to traverse it without e->spinlock
    internal_fatal(epdl->head_to_datafile_extent_queries_pending_for_extent,
                   "DBENGINE: traversing an epdl list that is not detached");

    for(EPDL *ep = epdl; ep ;ep = ep->query.next) {
        if(ep->demand_page) {
            struct page_details *pd = ep->demand_page;
            if(pd->metric_id == metric_id && pd->first_time_s == start_time_s &&
               (!pd->exact_replay || slot == pd->extent_slot) &&
               !pdc_page_status_check(pd, PDC_PAGE_READY | PDC_PAGE_FAILED)) {
                if(__atomic_load_n(&ep->pdc->workers_should_stop, __ATOMIC_RELAXED)) {
                    if(!pd->error.code) pd->error.code = RRDENG_READ_CANCELLED;
                    pdc_page_status_set(pd, PDC_PAGE_FAILED | PDC_PAGE_CANCELLED);
                }
                else
                    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(pd_list, pd, load.prev, load.next);
            }
            continue;
        }
        Pvoid_t *pd_by_start_time_s_judyL = PDCJudyLGet(ep->page_details_by_metric_id_JudyL, metric_id, PJE0);
        internal_fatal(pd_by_start_time_s_judyL == PJERR, "DBENGINE: corrupted extent metrics JudyL");

        if (unlikely(pd_by_start_time_s_judyL && *pd_by_start_time_s_judyL)) {
            Pvoid_t *pd_pptr = PDCJudyLGet(*pd_by_start_time_s_judyL, start_time_s, PJE0);
            internal_fatal(pd_pptr == PJERR, "DBENGINE: corrupted metric page details JudyHS");

            if(likely(pd_pptr && *pd_pptr)) {
                struct page_details *pd = *pd_pptr;
                internal_fatal(metric_id != pd->metric_id, "DBENGINE: metric ids do not match");

                if(likely(!pd->page)) {
                    if (unlikely(__atomic_load_n(&ep->pdc->workers_should_stop, __ATOMIC_RELAXED)))
                        pdc_page_status_set(pd, PDC_PAGE_FAILED | PDC_PAGE_CANCELLED);
                    else
                        DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(pd_list, pd, load.prev, load.next);
                }
            }
        }
    }

    return pd_list;
}

// The metrics the queries merged onto an extent want. Every EPDL belongs to one PDC and
// every PDC queries one metric, which it holds acquired for its lifetime, so matching the
// extent descriptors against this set needs no MRG lookup.
#define EPDL_WANTED_METRICS_ON_STACK 16

struct epdl_wanted_metric {
    nd_uuid_t uuid;
    Word_t metric_id;
};

static size_t epdl_queries_count(EPDL *epdl) {
    size_t count = 0;
    for(EPDL *ep = epdl; ep ;ep = ep->query.next)
        count++;

    return count;
}

// the list must be detached (epdl_pending_del()) and wanted must have room for one entry per query
static size_t epdl_wanted_metrics_get(EPDL *epdl, struct epdl_wanted_metric *wanted) {
    internal_fatal(epdl->head_to_datafile_extent_queries_pending_for_extent,
                   "DBENGINE: traversing an epdl list that is not detached");

    size_t count = 0;

    for(EPDL *ep = epdl; ep ;ep = ep->query.next) {
        Word_t metric_id = mrg_metric_id(main_mrg, ep->pdc->metric);

        size_t i;
        for(i = 0; i < count && wanted[i].metric_id != metric_id; i++) ;
        if(i < count)
            continue;

        nd_uuid_t *uuid = mrg_metric_uuid(main_mrg, ep->pdc->metric);
        internal_fatal(!uuid, "DBENGINE: acquired metric has no uuid");
        if(unlikely(!uuid))
            continue;

        nd_uuid_copy(wanted[count].uuid, *uuid);
        wanted[count].metric_id = metric_id;
        count++;
    }

    return count;
}

static ALWAYS_INLINE Word_t epdl_wanted_metric_id(struct epdl_wanted_metric *wanted, size_t count, const uint8_t *uuid) {
    for(size_t i = 0; i < count; i++)
        if(nd_uuid_eq(wanted[i].uuid, uuid))
            return wanted[i].metric_id;

    return 0;
}

static void epdl_extent_loading_error_log(struct rrdengine_instance *ctx, EPDL *epdl, struct rrdeng_extent_page_descr *descr, const char *msg, ND_LOG_FIELD_PRIORITY priority) {
    char uuid[UUID_STR_LEN] = "";
    time_t start_time_s = 0;
    time_t end_time_s = 0;
    bool used_epdl = false;
    bool used_descr = false;

    if (descr) {
        start_time_s = (time_t)(descr->start_time_ut / USEC_PER_SEC);
        uint64_t decoded_end;
        if(rrdeng_extent_page_end_time_s(descr, &decoded_end)) {
            end_time_s = decoded_end;
        }
        else switch (rrdeng_page_type_base(descr->type)) {
            case RRDENG_PAGE_TYPE_ARRAY_32BIT:
            case RRDENG_PAGE_TYPE_ARRAY_TIER1:
                end_time_s = (time_t)(descr->end_time_ut / USEC_PER_SEC);
                break;
            case RRDENG_PAGE_TYPE_GORILLA_32BIT:
                end_time_s = (time_t) start_time_s + (descr->gorilla.delta_time_s);
                break;
        }
        uuid_unparse_lower(descr->uuid, uuid);
        used_descr = true;
    }
    else {
        struct page_details *pd = NULL;

        Word_t start = 0;
        Pvoid_t *pd_by_start_time_s_judyL = PDCJudyLFirst(epdl->page_details_by_metric_id_JudyL, &start, PJE0);
        if(pd_by_start_time_s_judyL) {
            start = 0;
            Pvoid_t *pd_pptr = PDCJudyLFirst(*pd_by_start_time_s_judyL, &start, PJE0);
            if(pd_pptr) {
                pd = *pd_pptr;
                start_time_s = pd->first_time_s;
                end_time_s = pd->last_time_s;

                // pd->metric_id is the metric's UUIDMAP_ID (mrg_metric_id()) and nothing here holds a
                // reference to it: uuidmap_uuid() copies under the map lock and only misses on a dead id
                nd_uuid_t u;
                if(uuidmap_uuid((UUIDMAP_ID)pd->metric_id, u))
                    uuid_unparse_lower(u, uuid);
                else
                    snprintfz(uuid, sizeof(uuid), "id:%u", (unsigned)pd->metric_id);
                used_epdl = true;
            }
        }
    }

    if(!used_epdl && !used_descr && epdl->pdc) {
        start_time_s = epdl->pdc->start_time_s;
        end_time_s = epdl->pdc->end_time_s;
    }

    char start_time_str[LOG_DATE_LENGTH + 1] = "";
    if(start_time_s)
        log_date(start_time_str, LOG_DATE_LENGTH, start_time_s);

    char end_time_str[LOG_DATE_LENGTH + 1] = "";
    if(end_time_s)
        log_date(end_time_str, LOG_DATE_LENGTH, end_time_s);

    nd_log_limit_static_global_var(erl, 1, 0);
    nd_log_limit(&erl, NDLS_DAEMON, priority,
                "DBENGINE: error while reading extent from datafile %u of tier %d, at offset %" PRIu64 " (%u bytes) "
                "%s from %" PRId64 " (%s) to %" PRId64 " (%s) %s%s: "
                "%s",
                epdl->datafile->fileno, ctx->config.tier,
                BLOCK_TO_OFFSET(epdl->extent_block), epdl->extent_size,
                used_epdl ? "to extract page (PD)" : used_descr ? "expected page (DESCR)" : "part of a query (PDC)",
                (int64_t)start_time_s, start_time_str, (int64_t)end_time_s, end_time_str,
                used_epdl || used_descr ? " of metric " : "",
                used_epdl || used_descr ? uuid : "",
                msg);
}

static PGC_PAGE *cache_extent_page(struct rrdengine_instance *ctx, Word_t metric_id,
                                  const VALIDATED_PAGE_DESCRIPTOR *vd, PGD *pgd,
                                  RRDENG_READ_ERROR error, uint32_t extent_bytes, bool *added) {
    RRDENG_PAGE_PROVENANCE provenance = {
        .origin = error.code ? RRDENG_PAGE_FAILED : RRDENG_PAGE_LOADED,
        .error = error, .first = vd->start_time_s, .last = vd->end_time_s,
        .cadence = vd->update_every_s, .entries = vd->entries,
        .extent_bytes = error.code ? 0 : extent_bytes,
    };
    PGC_ENTRY entry = {
        .section = (Word_t)ctx, .metric_id = metric_id,
        .start_time_s = vd->start_time_s, .end_time_s = vd->end_time_s, .update_every_s = vd->update_every_s,
        .size = pgd_memory_footprint(pgd), .data = pgd, .custom_data = (uint8_t *)&provenance,
    };
    return pgc_page_add_and_acquire(main_cache, entry, added);
}

// Successors have already won normal descriptor selection. A failed lookahead simply
// leaves the later demand read to load the page and report its own result.
static void cache_extent_successors(EPDL *epdl, const struct rrdeng_df_extent_header *header,
                                    const uint8_t *payload, size_t bytes, time_t now,
                                    size_t *materialized, size_t *inserted) {
    const RRDENG_EXTENT_WANTS *wants = epdl->successors;
    if(!wants || !wants->count) return;
    struct page_details *owner = epdl->demand_page;
    size_t scratch = aral_actual_element_size(pdc_globals.epdl.ar) + epdl->scratch_bytes;
    size_t offset = 0;
    for(size_t i = 0; i < header->number_of_pages; i++) {
        const struct rrdeng_extent_page_descr *descr = &header->descr[i];
        size_t length = descr->page_length;
        if(!length || length > bytes - offset || __atomic_load_n(&epdl->pdc->workers_should_stop, __ATOMIC_ACQUIRE)) break;
        const uint8_t *source = payload + offset;
        offset += length;
        time_t first = (time_t)(descr->start_time_ut / USEC_PER_SEC);
        for(size_t j = 0; j < wants->count; j++) {
            const RRDENG_EXTENT_WANT *want = &wants->pages[j];
            if(want->first != first || !nd_uuid_eq(*mrg_metric_uuid(main_mrg, want->metric), descr->uuid)) continue;
            VALIDATED_PAGE_DESCRIPTOR vd = validate_extent_page_descr(descr, now, want->cadence, false);
            if(!vd.is_valid || vd.page_length != length || vd.start_time_s != want->first ||
               vd.end_time_s != want->last || vd.update_every_s != want->cadence) break;
            size_t footprint = pgd_disk_memory_footprint(descr->type, length);
            if(!rrdeng_read_lease_resize(&owner->scratch_allocation, scratch + footprint)) return;
            PGD *pgd = pgd_create_from_disk_data(descr->type, (void *)source, length);
            if(pgd != PGD_EMPTY && pgd_slots_used(pgd) == vd.entries) {
                bool added = false;
                Word_t metric = mrg_metric_id(main_mrg, want->metric);
                RRDENG_READ_ERROR descriptor = {
                    .file = epdl->datafile->fileno, .block = epdl->extent_block, .slot = i,
                };
                PGC_PAGE *page = cache_extent_page(epdl->pdc->ctx, metric, &vd, pgd, descriptor,
                                                  epdl->extent_size, &added);
                rrdeng_observe_page(&owner->allocation, main_cache, page, true);
                if(added) {
                    (*inserted)++;
                    epdl->group_work->ahead_inserted++;
                    epdl->group_work->ahead_cache_bytes += pgd_memory_footprint(pgd);
                }
                rrdeng_release_observed_page(&owner->allocation, main_cache, page);
                if(!added) pgd_free(pgd);
                (*materialized)++;
            }
            else pgd_free(pgd);
            rrdeng_read_lease_resize(&owner->scratch_allocation, scratch);
            break;
        }
    }
}

static bool epdl_populate_pages_from_extent_data(
        struct rrdengine_instance *ctx,
        uint8_t *data,
        size_t data_length,
        EPDL *epdl,
        bool worker,
        PDC_PAGE_STATUS tags,
        bool cached_extent)
{
    unsigned i, count;
    uint8_t *uncompressed_buf = NULL;
    uint64_t payload_length, payload_offset, trailer_offset;
    uint32_t uncompressed_payload_length = 0;
    bool have_read_error = false;
    /* persistent structures */
    struct rrdeng_df_extent_header *header;
    struct extent_buffer *eb = NULL;

    bool can_use_data = true;
    if(!rrdeng_valid_extent_disk_size(data_length)) {
        can_use_data = false;

        // added to satisfy the requirements of older compilers (prevent warnings)
        payload_length = 0;
        payload_offset = 0;
        trailer_offset = 0;
        count = 0;
        header = NULL;
    }
    else {
        header = (struct rrdeng_df_extent_header *)data;
        payload_length = header->payload_length;
        count = header->number_of_pages;
        payload_offset = sizeof(*header) + sizeof(header->descr[0]) * count;
        trailer_offset = data_length - sizeof(struct rrdeng_df_extent_trailer);
    }

    if( !can_use_data ||
        count < 1 ||
        count > MAX_PAGES_PER_EXTENT ||
        !dbengine_valid_compression_algorithm(header->compression_algorithm) ||
        (payload_length != trailer_offset - payload_offset) ||
        (data_length != payload_offset + payload_length + sizeof(struct rrdeng_df_extent_trailer))
        ) {
        epdl_extent_loading_error_log(ctx, epdl, NULL, "header is INVALID", NDLP_ERR);
        epdl_read_error(epdl, RRDENG_READ_EXTENT, 0);
        return false;
    }

    if(worker)
        worker_is_busy(UV_EVENT_DBENGINE_EXTENT_DECOMPRESSION);

    if (likely(!have_read_error && RRDENG_COMPRESSION_NONE != header->compression_algorithm)) {
        // find the uncompressed extent size
        uncompressed_payload_length = 0;
        for (i = 0; i < count; ++i) {
            size_t page_length = header->descr[i].page_length;
            uint8_t type = header->descr[i].type;
            size_t page_header = rrdeng_page_header_size(type);
            if (type > RRDENG_PAGE_TYPE_MAX || page_length < page_header ||
                (page_length > RRDENG_BLOCK_SIZE &&
                 (rrdeng_page_type_base(type) != RRDENG_PAGE_TYPE_GORILLA_32BIT ||
                  (page_length - page_header) % RRDENG_GORILLA_32BIT_BUFFER_SIZE))) {
                have_read_error = true;
                epdl_read_error(epdl, RRDENG_READ_DESCRIPTOR, 0);
                break;
            }

            uncompressed_payload_length += header->descr[i].page_length;
        }

        if(unlikely(uncompressed_payload_length > MAX_EXTENT_UNCOMPRESSED_SIZE)) {
            have_read_error = true;
            epdl_read_error(epdl, RRDENG_READ_DESCRIPTOR, 0);
        }

        if(likely(!have_read_error)) {
            if(epdl->demand_page) {
                eb = extent_buffer_get_accounted(uncompressed_payload_length,
                        &epdl->demand_page->borrowed_allocation, epdl->borrowed_bytes);
                if(!eb) {
                    epdl_read_error(epdl, RRDENG_READ_ACCOUNTING, 0);
                    return false;
                }
                epdl->borrowed_bytes += sizeof(*eb) + eb->bytes;
            }
            else
                eb = extent_buffer_get(uncompressed_payload_length);
            uncompressed_buf = eb->data;

            bool accounting_failed;
            size_t bytes = dbengine_decompress_accounted(uncompressed_buf, data + payload_offset,
                                               uncompressed_payload_length, payload_length,
                                               header->compression_algorithm,
                                               epdl->demand_page ? &epdl->demand_page->scratch_allocation : NULL,
                                               aral_actual_element_size(pdc_globals.epdl.ar) + epdl->scratch_bytes,
                                               &accounting_failed);

            if(bytes != uncompressed_payload_length) {
                have_read_error = true;
                epdl_read_error(epdl, accounting_failed ? RRDENG_READ_ACCOUNTING : RRDENG_READ_DECOMPRESSION, 0);
            }
            else {
                if(epdl->group_work) {
                    epdl->group_work->decompressions++;
                    epdl->group_work->compressed_bytes += payload_length;
                }
                __atomic_add_fetch(&ctx->stats.before_decompress_bytes, payload_length, __ATOMIC_RELAXED);
                __atomic_add_fetch(&ctx->stats.after_decompress_bytes, bytes, __ATOMIC_RELAXED);
            }
        }
    }

    if(worker)
        worker_is_busy(UV_EVENT_DBENGINE_EXTENT_PAGE_LOOKUP);

    size_t stats_data_from_main_cache = 0;
    size_t stats_data_from_extent = 0;
    size_t stats_load_compressed = 0;
    size_t stats_load_uncompressed = 0;
    size_t stats_load_invalid_page = 0;
    size_t stats_cache_hit_while_inserting = 0;

    // stop appending more queries to this epdl, so that the list is stable while we collect its metrics
    epdl_pending_del(epdl);

    struct epdl_wanted_metric wanted_on_stack[EPDL_WANTED_METRICS_ON_STACK];
    size_t queries = epdl_queries_count(epdl);
    size_t wanted_bytes = queries <= EPDL_WANTED_METRICS_ON_STACK ? 0 : queries * sizeof(struct epdl_wanted_metric);
    size_t scratch_bytes = wanted_bytes;
    if(!epdl_scratch_resize(epdl, scratch_bytes)) {
        extent_buffer_release(eb);
        epdl_borrowed_resize(epdl, dbengine_extent_memory_footprint(data_length));
        return false;
    }
    struct epdl_wanted_metric *wanted = (queries <= EPDL_WANTED_METRICS_ON_STACK) ?
        wanted_on_stack : mallocz(queries * sizeof(*wanted));
    size_t wanted_count = epdl_wanted_metrics_get(epdl, wanted);

    uint32_t page_offset = 0, page_length;
    time_t now_s = max_acceptable_collected_time();
    for (i = 0; i < count; i++, page_offset += page_length) {
        page_length = header->descr[i].page_length;
        time_t start_time_s = (time_t) (header->descr[i].start_time_ut / USEC_PER_SEC);

        if(!page_length || !start_time_s) {
            char log[200 + 1];
            snprintfz(log, sizeof(log) - 1, "page %u (out of %u) is EMPTY", i, count);
            epdl_extent_loading_error_log(ctx, epdl, &header->descr[i], log, NDLP_ERR);
            continue;
        }

        Word_t metric_id = epdl_wanted_metric_id(wanted, wanted_count, header->descr[i].uuid);
        if(!metric_id)
            continue;

        struct page_details *pd_list = epdl_get_pd_load_link_list_from_metric_start_time(epdl, metric_id, start_time_s, i);
        if(likely(!pd_list))
            continue;

        VALIDATED_PAGE_DESCRIPTOR vd = validate_extent_page_descr(
                &header->descr[i], now_s,
                (pd_list) ? pd_list->update_every_s : 0,
                have_read_error);

        RRDENG_READ_ERROR page_error = {
            .file = epdl->datafile->fileno, .block = epdl->extent_block, .slot = i,
        };
        if(!vd.is_valid) page_error.code = RRDENG_READ_DESCRIPTOR;

        if(worker)
            worker_is_busy(UV_EVENT_DBENGINE_EXTENT_PAGE_ALLOCATION);

        PGD *pgd;

        if (unlikely(!vd.is_valid)) {
            pgd = PGD_EMPTY;
            stats_load_invalid_page++;
        }
        else {
            size_t footprint = pgd_disk_memory_footprint(header->descr[i].type, vd.page_length);
            if(!epdl_scratch_resize(epdl, scratch_bytes + footprint)) {
                page_error.code = RRDENG_READ_ACCOUNTING;
                epdl_page_read_error(pd_list, page_error);
                continue;
            }
            if (RRDENG_COMPRESSION_NONE == header->compression_algorithm) {
                if (unlikely(vd.page_length > payload_length ||
                             page_offset > payload_length - vd.page_length)) {
                    char log[200 + 1];
                    snprintfz(log, sizeof(log) - 1, "page %u (out of %u) offset %u + page length %zu, "
                                        "exceeds the payload size %" PRIu64,
                                        i, count, page_offset, vd.page_length, payload_length);
                    epdl_extent_loading_error_log(ctx, epdl, &header->descr[i], log, NDLP_ERR);

                    pgd = PGD_EMPTY;
                    page_error.code = RRDENG_READ_PAYLOAD;
                    stats_load_invalid_page++;
                }
                else {
                    pgd = pgd_create_from_disk_data(header->descr[i].type,
                                                    data + payload_offset + page_offset,
                                                    vd.page_length);
                    stats_load_uncompressed++;
                }
            }
            else {
                if (unlikely(vd.page_length > uncompressed_payload_length ||
                             page_offset > uncompressed_payload_length - vd.page_length)) {
                    char log[200 + 1];
                    snprintfz(log, sizeof(log) - 1, "page %u (out of %u) offset %u + page length %zu, "
                                        "exceeds the uncompressed buffer size %u",
                                        i, count, page_offset, vd.page_length, uncompressed_payload_length);
                    epdl_extent_loading_error_log(ctx, epdl, &header->descr[i], log, NDLP_ERR);

                    pgd = PGD_EMPTY;
                    page_error.code = RRDENG_READ_PAYLOAD;
                    stats_load_invalid_page++;
                }
                else {
                    pgd = pgd_create_from_disk_data(header->descr[i].type,
                                                    uncompressed_buf + page_offset,
                                                    vd.page_length);
                    stats_load_compressed++;
                }
            }
        }

        if(pgd == PGD_EMPTY && !page_error.code) page_error.code = RRDENG_READ_PAYLOAD;
        if(pgd != PGD_EMPTY && pgd_slots_used(pgd) != vd.entries && !page_error.code)
            page_error.code = RRDENG_READ_DESCRIPTOR;
        if(page_error.code) epdl_page_read_error(pd_list, page_error);

        if(worker)
            worker_is_busy(UV_EVENT_DBENGINE_EXTENT_PAGE_POPULATION);

        bool added = true;
        PGC_PAGE *page = cache_extent_page(ctx, metric_id, &vd, pgd, page_error, epdl->extent_size, &added);
        rrdeng_observe_page(&pd_list->allocation, main_cache, page, true);
        if (false == added) {
            PGD *fresh = pgd;
            RRDENG_PAGE_PROVENANCE *existing = pgc_page_custom_data(main_cache, page);
            rrdeng_page_provenance_lock(existing);
            PGD *cached = pgc_page_data(page);
            bool failed_cache = existing->error.code != RRDENG_READ_OK || cached == PGD_EMPTY ||
                existing->origin == RRDENG_PAGE_UNVERIFIED || existing->origin == RRDENG_PAGE_FAILED ||
                existing->first != vd.start_time_s || existing->last < vd.end_time_s ||
                existing->cadence != vd.update_every_s || existing->entries < vd.entries ||
                (cached != PGD_EMPTY && pgd_type(cached) != header->descr[i].type);
            RRDENG_PAGE_LOCATION cached_location = rrdeng_page_provenance_location(existing);
            rrdeng_page_provenance_unlock(existing);
            if(fresh != PGD_EMPTY) {
                RRDENG_PAGE_LOCATION selected_location = {
                    .file = page_error.file, .block = page_error.block, .slot = i,
                    .bytes = epdl->extent_size,
                };
                for(struct page_details *pd = pd_list; pd; pd = pd->load.next) {
                    bool replaced = pd->exact_replay &&
                                    !rrdeng_page_location_equal(cached_location, selected_location);
                    if(!pd->demand || pd->error.code || (!failed_cache && !replaced)) continue;
                    if(!rrdeng_read_lease_resize(&pd->private_allocation, pgd_memory_footprint(fresh))) {
                        pd->error.code = RRDENG_READ_ACCOUNTING;
                        continue;
                    }
                    void *source = header->compression_algorithm == RRDENG_COMPRESSION_NONE ?
                        data + payload_offset + page_offset : uncompressed_buf + page_offset;
                    pd->private_page = pgd_create_from_disk_data(header->descr[i].type, source, vd.page_length);
                    if(pd->private_page == PGD_EMPTY) pd->error.code = RRDENG_READ_PAYLOAD;
                }
            }
            pgd_free(fresh);
            pgd = pgc_page_data(page);
            stats_cache_hit_while_inserting++;
            stats_data_from_main_cache++;
        }
        else
            stats_data_from_extent++;
        // The cache owns an inserted PGD; a rejected fresh copy has already been freed.
        epdl_scratch_resize(epdl, scratch_bytes);

        // One reference per pd. pgc_page_add_and_acquire() above returned the page with a
        // single reference held; take the remaining ones here, BEFORE publishing any pd.
        //
        // Publishing a pd (assigning pd->page and setting PDC_PAGE_READY) makes the page
        // consumable by that pd's own query, and the pds in this list belong to DIFFERENT
        // queries - epdl_get_pd_load_link_list_from_metric_start_time() walks ep->query.next
        // and collects one pd per EPDL, each with its own pdc.
        //
        // The consumer does not wait for us: pg_cache_lookup_next() reads pd->page directly
        // (pagecache.c, "page = pd->page" before any completion check) and only falls back to
        // completion_wait_for_a_job() when it is still NULL. Having taken it, it sets
        // PDC_PAGE_RELEASED to take ownership of our reference (pdc_destroy() then skips it),
        // and releases it from rrdeng_load_page_next() when it moves to the next page.
        //
        // That release is NOT gated by the pdc refcount this worker holds - that only blocks
        // pdc_destroy().
        //
        // The dip to refcount 0 is not itself the problem: refcount_acquire_advanced() only
        // rejects negative values, so 0 -> 1 is a valid acquire. The problem is that 0 is
        // exactly the state an evictor claims from - refcount_acquire_for_deletion() CASes
        // 0 -> REFCOUNT_DELETED.
        //
        // Which evictor: main_cache is created with PGC_OPTIONS_EVICT_PAGES_NO_INLINE
        // (pagecache.c), so the releasing thread does NOT turn into an evictor here. It is
        // pgc_evict_thread that has to win the window, and it only runs while usage is above
        // healthy_size_per1000 - which is why this is rare rather than impossible, and why it
        // needs cache pressure to reproduce.
        //
        // If it does win, our later pgc_page_dup() sees a negative refcount and fatals. That is
        // the lucky outcome: if eviction gets as far as free() first, we touch freed memory and
        // every pd we already published is left with a dangling pd->page for its own consumer.
        //
        // Taking all the references first keeps the count above 0 for the whole loop, so the
        // page never becomes evictable while we still need it.
        for(struct page_details *pd = pd_list->load.next; pd ; pd = pd->load.next) {
            pgc_page_dup(main_cache, page);
            rrdeng_observe_page(&pd->allocation, main_cache, page, true);
        }

        PDC_PAGE_STATUS status = PDC_PAGE_READY | tags | (pgd_is_empty(pgd) ? PDC_PAGE_EMPTY : 0);
        for(struct page_details *pd = pd_list; pd ; pd = pd->load.next) {
            PGD *selected = pd->private_page ? pd->private_page : pgd;
            if(pd->demand && !pd->error.code &&
               (selected == PGD_EMPTY || pgd_slots_used(selected) < vd.entries ||
                !pdc_page_matches_descriptor(pd, &vd)))
                pd->error = (RRDENG_READ_ERROR){ .code = RRDENG_READ_DESCRIPTOR,
                    .file = epdl->datafile->fileno, .block = epdl->extent_block, .slot = i };
            pd->extent_slot = i;
            pd->page = page;
            pdc_page_status_set(pd, status);
        }

        if(worker)
            worker_is_busy(UV_EVENT_DBENGINE_EXTENT_PAGE_LOOKUP);
    }

    if(!have_read_error && epdl->successors) {
        bool compressed = header->compression_algorithm != RRDENG_COMPRESSION_NONE;
        cache_extent_successors(epdl, header, compressed ? uncompressed_buf : data + payload_offset,
                                compressed ? uncompressed_payload_length : payload_length, now_s,
                                compressed ? &stats_load_compressed : &stats_load_uncompressed, &stats_data_from_extent);
    }

    if(stats_data_from_main_cache)
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_data_source_main_cache, stats_data_from_main_cache, __ATOMIC_RELAXED);

    if(cached_extent)
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_data_source_extent_cache, stats_data_from_extent, __ATOMIC_RELAXED);
    else {
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_data_source_disk, stats_data_from_extent, __ATOMIC_RELAXED);
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.extents_loaded_from_disk, 1, __ATOMIC_RELAXED);
    }

    if(stats_cache_hit_while_inserting)
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_load_ok_loaded_but_cache_hit_while_inserting, stats_cache_hit_while_inserting, __ATOMIC_RELAXED);

    if(stats_load_compressed)
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_load_ok_compressed, stats_load_compressed, __ATOMIC_RELAXED);

    if(stats_load_uncompressed)
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_load_ok_uncompressed, stats_load_uncompressed, __ATOMIC_RELAXED);

    if(stats_load_invalid_page)
        __atomic_add_fetch(&rrdeng_cache_efficiency_stats.pages_load_fail_invalid_page_in_extent, stats_load_invalid_page, __ATOMIC_RELAXED);

    if(worker)
        worker_is_idle();

    if(wanted != wanted_on_stack)
        freez(wanted);

    extent_buffer_release(eb);
    epdl_borrowed_resize(epdl, dbengine_extent_memory_footprint(data_length));
    epdl_scratch_resize(epdl, 0);

    return true;
}

static inline void *datafile_extent_read(struct rrdengine_instance *ctx, uv_file file, uint32_t block,
                                        unsigned size_bytes, int *read_error)
{
    *read_error = 0;
    if (unlikely(!rrdeng_valid_extent_disk_size(size_bytes))) {
        nd_log_limit_static_global_var(erl, 1, 0);
        nd_log_limit(&erl, NDLS_DAEMON, NDLP_ERR,
                     "DBENGINE: refusing to read extent at offset %" PRIu64 " with invalid size %u",
                     BLOCK_TO_OFFSET(block), size_bytes);
        ctx_io_error(ctx);
        *read_error = UV_EINVAL;
        return NULL;
    }

    void *buffer = NULL;
    uv_fs_t request;

    unsigned real_io_size = ALIGN_BYTES_CEILING(size_bytes);
    (void)posix_memalignz(&buffer, RRDFILE_ALIGNMENT, real_io_size);

    uv_buf_t iov = uv_buf_init(buffer, real_io_size);
    int ret = uv_fs_read(NULL, &request, file, &iov, 1, (int64_t) BLOCK_TO_OFFSET(block), NULL);
    if (unlikely(ret < 0 || (unsigned)ret != real_io_size)) {
        *read_error = ret < 0 ? ret : UV_EIO;
        ctx_io_error(ctx);
        posix_memalign_freez(buffer);
        buffer = NULL;
    }
    else
        ctx_io_read_op_bytes(ctx, real_io_size);

    uv_fs_req_cleanup(&request);

    return buffer;
}

static inline void datafile_extent_read_free(void *buffer) {
    posix_memalign_freez(buffer);
}

// data_length has passed rrdeng_valid_extent_disk_size(), so it is larger than the trailer
static bool extent_checksum_is_valid(void *data, size_t data_length) {
    struct rrdeng_df_extent_trailer *trailer = (struct rrdeng_df_extent_trailer *)((uint8_t *)data + data_length - sizeof(*trailer));

    uLong crc = crc32(0L, Z_NULL, 0);
    crc = crc32(crc, data, data_length - sizeof(*trailer));
    return !crc32cmp(trailer->checksum, crc);
}

// epdl is always the head of the list of the epdls merged onto this extent (only the head is
// dispatched for loading). More epdls keep being appended to it until the list is detached, so
// see epdl_pending_add() for the rules of traversing it.
NOT_INLINE_HOT void epdl_find_extent_and_populate_pages(struct rrdengine_instance *ctx, EPDL *epdl, bool worker) {
    if(worker)
        worker_is_busy(UV_EVENT_DBENGINE_EXTENT_CACHE_LOOKUP);

    size_t *statistics_counter = NULL;
    PDC_PAGE_STATUS not_loaded_pages_tag = 0, loaded_pages_tag = 0;

    if(unlikely(epdl_pending_del_if_all_should_stop(epdl))) {
        statistics_counter = &rrdeng_cache_efficiency_stats.pages_load_fail_cancelled;
        not_loaded_pages_tag = PDC_PAGE_CANCELLED;
        goto cleanup;
    }
    epdl_pending_del(epdl);
    bool extent_found_in_cache = false;

    void *extent_compressed_data = NULL;
    PGC_PAGE *extent_cache_page = pgc_page_get_and_acquire(
            extent_cache, (Word_t)ctx,
            (Word_t)epdl->datafile->fileno, (time_t)epdl->extent_block,
            PGC_SEARCH_EXACT);

#ifdef NETDATA_PROMQL_QUALIFICATION
    RRDENG_READ_LEASE *extent_owner = epdl->demand_page ? &epdl->demand_page->allocation : NULL;
#endif
    if(extent_cache_page) {
        rrdeng_observe_page(extent_owner, extent_cache, extent_cache_page, true);
        if(epdl->extent_size != pgc_page_data_size(extent_cache, extent_cache_page)) {
            epdl_read_error(epdl, RRDENG_READ_EXTENT, 0);
            rrdeng_release_observed_page(extent_owner, extent_cache, extent_cache_page);
            not_loaded_pages_tag = PDC_PAGE_FAILED_INVALID_EXTENT;
            statistics_counter = &rrdeng_cache_efficiency_stats.pages_load_fail_invalid_extent;
            goto cleanup;
        }
        extent_compressed_data = pgc_page_data(extent_cache_page);

        loaded_pages_tag |= PDC_PAGE_EXTENT_FROM_CACHE;
        not_loaded_pages_tag |= PDC_PAGE_EXTENT_FROM_CACHE;
        extent_found_in_cache = true;
        if(!epdl_borrowed_resize(epdl, dbengine_extent_memory_footprint(epdl->extent_size))) {
            rrdeng_release_observed_page(extent_owner, extent_cache, extent_cache_page);
            goto cleanup;
        }
    }
    else {
        if(worker)
            worker_is_busy(UV_EVENT_DBENGINE_EXTENT_MMAP);

        size_t io_workspace = ALIGN_BYTES_CEILING(epdl->extent_size) +
                              dbengine_extent_memory_footprint(epdl->extent_size);
        if(!epdl_scratch_resize(epdl, io_workspace)) goto cleanup;
        int read_error;
        void *extent_data = datafile_extent_read(ctx, epdl->datafile->file,
                                               epdl->extent_block, epdl->extent_size, &read_error);

        // The checksum is verified once, here, so the extent cache holds only verified extents and its hits skip it.
        // A failing extent is not cached: the next query reads it from disk again, so a transient bad read recovers.
        if(extent_data != NULL && unlikely(!extent_checksum_is_valid(extent_data, epdl->extent_size))) {
            ctx_io_error(ctx);
            epdl_read_error(epdl, RRDENG_READ_CHECKSUM, 0);
            epdl_extent_loading_error_log(ctx, epdl, NULL, "CRC32 checksum FAILED", NDLP_ERR);
            datafile_extent_read_free(extent_data);

            __atomic_add_fetch(&rrdeng_cache_efficiency_stats.extents_loaded_from_disk, 1, __ATOMIC_RELAXED);
            not_loaded_pages_tag |= PDC_PAGE_EXTENT_FROM_DISK | PDC_PAGE_FAILED_INVALID_EXTENT;
            statistics_counter = &rrdeng_cache_efficiency_stats.pages_load_fail_invalid_extent;
            goto cleanup;
        }

        if(extent_data != NULL) {
            if(epdl->group_work) {
                epdl->group_work->file_reads++;
                epdl->group_work->read_bytes += ALIGN_BYTES_CEILING(epdl->extent_size);
            }

            void *tmp = dbengine_extent_alloc(epdl->extent_size);
            memcpy(tmp, extent_data, epdl->extent_size);
            datafile_extent_read_free(extent_data);
            epdl_scratch_resize(epdl, dbengine_extent_memory_footprint(epdl->extent_size));
            extent_data = tmp;

            if(worker)
                worker_is_busy(UV_EVENT_DBENGINE_EXTENT_CACHE_LOOKUP);

            bool added = false;
            extent_cache_page = pgc_page_add_and_acquire(extent_cache, (PGC_ENTRY) {
                    .hot = false,
                    .section = (Word_t) ctx,
                    .metric_id = (Word_t) epdl->datafile->fileno,
                    .start_time_s = (time_t) epdl->extent_block,
                    .size = epdl->extent_size,
                    .end_time_s = 0,
                    .update_every_s = 0,
                    .data = extent_data,
            }, &added);
            rrdeng_observe_page(extent_owner, extent_cache, extent_cache_page, true);

            if (!added) {
                dbengine_extent_free(extent_data, epdl->extent_size);
                if(epdl->extent_size != pgc_page_data_size(extent_cache, extent_cache_page)) {
                    epdl_read_error(epdl, RRDENG_READ_EXTENT, 0);
                    rrdeng_release_observed_page(extent_owner, extent_cache, extent_cache_page);
                    not_loaded_pages_tag = PDC_PAGE_FAILED_INVALID_EXTENT;
                    statistics_counter = &rrdeng_cache_efficiency_stats.pages_load_fail_invalid_extent;
                    goto cleanup;
                }
            }

            extent_compressed_data = pgc_page_data(extent_cache_page);

            epdl_scratch_resize(epdl, 0);
            if(!epdl_borrowed_resize(epdl, dbengine_extent_memory_footprint(epdl->extent_size))) {
                rrdeng_release_observed_page(extent_owner, extent_cache, extent_cache_page);
                goto cleanup;
            }

            loaded_pages_tag |= PDC_PAGE_EXTENT_FROM_DISK;
            not_loaded_pages_tag |= PDC_PAGE_EXTENT_FROM_DISK;
        }
        else epdl_read_error(epdl, RRDENG_READ_IO, read_error);
    }

    if(extent_compressed_data) {
        // Need to decompress and then process the pagelist
        bool extent_used = epdl_populate_pages_from_extent_data(
                ctx, extent_compressed_data, epdl->extent_size,
                epdl, worker, loaded_pages_tag, extent_found_in_cache);

        if(extent_used) {
            // since the extent was used, all the pages that are not
            // loaded from this extent, were not found in the extent
            not_loaded_pages_tag |= PDC_PAGE_FAILED_NOT_IN_EXTENT;
            statistics_counter = &rrdeng_cache_efficiency_stats.pages_load_fail_not_found;
        }
        else {
            not_loaded_pages_tag |= PDC_PAGE_FAILED_INVALID_EXTENT;
            statistics_counter = &rrdeng_cache_efficiency_stats.pages_load_fail_invalid_extent;
        }
    }
    else {
        not_loaded_pages_tag |= PDC_PAGE_FAILED_TO_MAP_EXTENT;
        statistics_counter = &rrdeng_cache_efficiency_stats.pages_load_fail_cant_mmap_extent;
    }

    if(extent_cache_page)
        rrdeng_release_observed_page(extent_owner, extent_cache, extent_cache_page);
    epdl_borrowed_resize(epdl, 0);

cleanup:
    // remove it from the datafile extent_queries
    // this can be called multiple times safely
    // it also makes the list below safe to traverse without e->spinlock
    epdl_pending_del(epdl);

    // mark all pending pages as failed
    for(EPDL *ep = epdl; ep ;ep = ep->query.next) {
        epdl_mark_all_not_loaded_pages_as_failed(
                ep, not_loaded_pages_tag, statistics_counter);
    }

    for(EPDL *ep = epdl, *next = NULL; ep ; ep = next) {
        next = ep->query.next;

        // Free the Judy that holds the requested pagelist and the extents
        PDC *pdc = ep->pdc;
        epdl_destroy(ep);
        completion_mark_complete_a_job(&pdc->page_completion);
        pdc_release_and_destroy_if_unreferenced(pdc, true, false);
    }

    if(worker)
        worker_is_idle();
}

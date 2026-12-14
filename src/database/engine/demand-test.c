// SPDX-License-Identifier: GPL-3.0-or-later

#include "demand.h"
#include "rrdengineapi.h"
#include "pagecache.h"
#include "database/rrd.h"
#include "daemon/config/netdata-conf-directories.h"
#include <stdarg.h>

// One atomic write per JSON record keeps concurrent raw writers from interleaving receipts.
// Flush and lock stdio before bypassing it so buffered printf records cannot overtake a receipt.
static void fixture_json(const char *format, ...) {
    char record[4096];
    va_list args;
    va_start(args, format);
    int length = vsnprintf(record, sizeof(record), format, args);
    va_end(args);
    fatal_assert(length >= 0 && length < (int)sizeof(record));
    flockfile(stdout);
    fatal_assert(fflush(stdout) == 0);
    ssize_t written;
    do {
        written = write(STDOUT_FILENO, record, (size_t)length);
    } while(written < 0 && errno == EINTR);
    fatal_assert(written == length);
    funlockfile(stdout);
}

#define FIXTURE_POINTS 257U
#define FIXTURE_METRICS 7U
#define FIXTURE_START ((time_t)1700000000)

int promql_dbengine_collection_fixture(void);

typedef enum {
    READ_TEST_ACCEPT,
    READ_TEST_REFUSE_ACQUIRE,
    READ_TEST_REFUSE_GROWTH,
    READ_TEST_CANCEL_GROWTH,
    READ_TEST_REFUSE_AND_CANCEL_GROWTH,
} READ_TEST_MODE;

typedef struct {
    netdata_mutex_t lock;
    netdata_cond_t drained;
    uint64_t current[3], peak[3], case_peak[3], handles, acquisitions;
    uint64_t disk_control_bytes, disk_controls, live_disk_controls;
    RRDENG_GROUP_RANGE peer;
    unsigned offers;
    READ_TEST_MODE mode;
    RRDENG_READ_MEMORY_KIND fault_kind;
    uint64_t fault_hits;
    bool cancelled, armed, positive_acquisition;
} READ_TEST_ACCOUNT;

typedef struct {
    READ_TEST_ACCOUNT *account;
    uint64_t bytes;
    RRDENG_READ_MEMORY_KIND kind;
    bool disk_control;
} READ_TEST_LEASE;

static bool read_test_resize(void *allocation, uint64_t bytes) {
    READ_TEST_LEASE *lease = allocation;
    READ_TEST_ACCOUNT *account = lease->account;
    netdata_mutex_lock(&account->lock);
    if(bytes > lease->bytes && account->armed && lease->kind == account->fault_kind &&
       account->mode >= READ_TEST_REFUSE_GROWTH) {
        account->fault_hits++;
        if(account->mode == READ_TEST_CANCEL_GROWTH || account->mode == READ_TEST_REFUSE_AND_CANCEL_GROWTH)
            __atomic_store_n(&account->cancelled, true, __ATOMIC_RELEASE);
        if(account->mode != READ_TEST_CANCEL_GROWTH) {
            netdata_mutex_unlock(&account->lock);
            return false;
        }
    }
    account->current[lease->kind] -= lease->bytes;
    account->current[lease->kind] += bytes;
    account->peak[lease->kind] = MAX(account->peak[lease->kind], account->current[lease->kind]);
    account->case_peak[lease->kind] = MAX(account->case_peak[lease->kind], account->current[lease->kind]);
    lease->bytes = bytes;
    netdata_mutex_unlock(&account->lock);
    return true;
}

static void read_test_release(void *allocation) {
    READ_TEST_LEASE *lease = allocation;
    READ_TEST_ACCOUNT *account = lease->account;
    bool disk_control = lease->disk_control;
    read_test_resize(allocation, 0);
    freez(lease);
    netdata_mutex_lock(&account->lock);
    account->live_disk_controls -= disk_control;
    account->handles--;
    if(!account->handles)
        netdata_cond_broadcast(&account->drained);
    netdata_mutex_unlock(&account->lock);
}

static bool read_test_acquire(void *context, RRDENG_READ_MEMORY_KIND kind, uint64_t bytes,
                              RRDENG_READ_LEASE *out) {
    READ_TEST_ACCOUNT *account = context;
    *out = (RRDENG_READ_LEASE){0};
    netdata_mutex_lock(&account->lock);
    if(account->armed && account->mode == READ_TEST_REFUSE_ACQUIRE && kind == account->fault_kind &&
       (!account->positive_acquisition || bytes)) {
        account->fault_hits++;
        netdata_mutex_unlock(&account->lock);
        return false;
    }
    netdata_mutex_unlock(&account->lock);
    READ_TEST_LEASE *lease = callocz(1, sizeof(*lease));
    lease->account = account;
    lease->kind = kind;
    lease->bytes = bytes;
    netdata_mutex_lock(&account->lock);
    lease->disk_control = kind == RRDENG_READ_MEMORY_WORKSPACE && bytes && bytes == account->disk_control_bytes;
    account->disk_controls += lease->disk_control;
    account->live_disk_controls += lease->disk_control;
    account->handles++;
    account->acquisitions++;
    account->current[kind] += bytes;
    account->peak[kind] = MAX(account->peak[kind], account->current[kind]);
    account->case_peak[kind] = MAX(account->case_peak[kind], account->current[kind]);
    netdata_mutex_unlock(&account->lock);
    *out = (RRDENG_READ_LEASE){.allocation = lease, .resize = read_test_resize, .release = read_test_release};
    return true;
}

static bool read_test_poll(void *context) {
    return !__atomic_load_n(&((READ_TEST_ACCOUNT *)context)->cancelled, __ATOMIC_ACQUIRE);
}

static void read_test_drain(READ_TEST_ACCOUNT *account) {
    netdata_mutex_lock(&account->lock);
    // Work leases can survive page completion until libuv retires the callback.
    while(account->handles)
        netdata_cond_wait(&account->drained, &account->lock);
    fatal_assert(!account->current[0] && !account->current[1] && !account->current[2]);
    netdata_mutex_unlock(&account->lock);
}

static unsigned fixture_cadence(unsigned tier, unsigned metric, unsigned index) {
    const unsigned cadence[] = {1, 10, 60, 600, 3600};
    return cadence[tier] * (metric == 6 && index > 128 ? 2 : 1);
}

static time_t fixture_time(unsigned tier, unsigned metric, unsigned index) {
    unsigned base = fixture_cadence(tier, metric, 1);
    uint64_t elapsed = metric == 6 && index > 128 ? 128 + 2 * (uint64_t)(index - 128) : index;
    return FIXTURE_START + (time_t)(elapsed * base);
}

static bool fixture_counter(unsigned metric, unsigned index) {
    return metric != 1 || (index > 64 && index <= 128) || index > 192;
}

static bool fixture_gap(unsigned metric, unsigned index) {
    return metric == 3 || (metric == 2 && (index == 100 || index == 101));
}

static bool fixture_reset(unsigned metric, unsigned index) {
    return (metric == 2 && index == 100) || (metric == 3 && index == 70);
}

static double fixture_mean(unsigned metric, unsigned index) {
    return fixture_counter(metric, index) ? (metric == 4 ? -2.0 : 2.0) : 5.0;
}

static uint32_t fixture_count(unsigned tier, unsigned metric, unsigned index) {
    if(fixture_gap(metric, index)) return 0;
    return !tier ? 1 : metric == 1 ? 10 : 100000;
}

static void fixture_uuid(unsigned metric, nd_uuid_t *uuid) {
    char value[UUID_STR_LEN + 1];
    snprintfz(value, sizeof(value) - 1, "92d6da9f-4a6c-43c5-9dd5-%012u", metric + 1);
    fatal_assert(uuid_parse(value, *uuid) == 0);
}

static int fixture_singleton_cadence(METRIC *metric, const RRDENG_READ_OPERATION *operation,
                                    uint32_t expected, bool eligible) {
    RRDENG_READ_PROMISE promise = {0};
    RRDENG_READ_ERROR error = {0};
    bool matches = false;
    int failed = !rrdeng_read_freeze_metric(metric, &promise, FIXTURE_START, FIXTURE_START);
    promise.cadence = expected;
    promise.check_cadence = true;
    if(!failed) {
        failed = !rrdeng_read_check_cadence(&promise, FIXTURE_START, FIXTURE_START, false, operation, &matches, &error)
                 || matches != eligible;
        if(!failed)
            failed = !rrdeng_read_check_cadence(&promise, FIXTURE_START, FIXTURE_START, true, operation, &matches, &error)
                     || matches != eligible;
    }
    if(!failed && matches) {
        RRDENG_READER *reader = NULL;
        RRDENG_DEMAND_PAGE page;
        failed = !rrdeng_reader_open(metric, &promise, FIXTURE_START, FIXTURE_START, operation, &reader, &error) ||
                 rrdeng_reader_acquire(reader, FIXTURE_START, operation, &page, &error) != RRDENG_DEMAND_READY ||
                 page.entries != 1 || page.cadence != expected;
        rrdeng_reader_close(reader, operation);
    }
    rrdeng_read_unfreeze_metric(&promise);
    if(failed)
        fprintf(stderr, "singleton interval %u: expected eligible=%d, got %d, storage error %u\n",
                expected, (int)eligible, (int)matches, error.code);
    return failed;
}

static int fixture_singletons_write(struct rrdengine_instance *ctx, const RRDENG_READ_OPERATION *operation) {
    int errors = 0;
    for(unsigned metric = 100; metric <= 102; metric++) {
        nd_uuid_t uuid;
        fixture_uuid(metric, &uuid);
        bool added;
        METRIC *handle = mrg_metric_add_and_acquire(main_mrg, (MRG_ENTRY){
            .uuid = &uuid, .section = (Word_t)ctx,
        }, &added);
        if(!handle) { errors++; continue; }
        STORAGE_COLLECT_HANDLE *collector = rrdeng_store_metric_init((STORAGE_METRIC_HANDLE *)handle, 7, NULL);
        if(collector) {
            SN_FLAGS source = metric == 102 ? SP_FLAG_COUNTER_SOURCE : SP_FLAG_ORDINARY_SOURCE;
            rrdeng_store_metric_next(collector, (usec_t)FIXTURE_START * USEC_PER_SEC,
                                    42, 42, 42, 1, 0, SN_FLAG_NOT_ANOMALOUS | source);
            errors += fixture_singleton_cadence(handle, operation, 7, true);
            errors += fixture_singleton_cadence(handle, operation, 5, false);
            rrdeng_store_metric_finalize(collector);
        }
        else errors++;
        mrg_metric_release(main_mrg, handle);
    }
    return errors;
}

static int fixture_evict_clean(PGC *cache, Word_t section, Word_t metric, time_t first);

static int fixture_singleton_unknown_cache(struct rrdengine_instance *ctx, METRIC *metric) {
    Word_t id = mrg_metric_id(main_mrg, metric);
    PGC_PAGE *page = pgc_page_get_and_acquire(main_cache, (Word_t)ctx, id, FIXTURE_START, PGC_SEARCH_EXACT);
    if(!page) return 1;
    PGD *data = pgc_page_data(page);
    uint32_t type = pgd_type(data);
    bool singleton = pgd_slots_used(data) == 1;
    pgc_page_release(main_cache, page);
    if(!singleton || fixture_evict_clean(main_cache, (Word_t)ctx, id, FIXTURE_START)) return 1;
    // Recreate the same fixture value with unknown cached cadence, as an older reader can publish it.
    PGD *writer = pgd_create(type, 2);
    pgd_append_point(writer, (usec_t)FIXTURE_START * USEC_PER_SEC, 42, 42, 42, 1, 0,
                     SN_FLAG_NOT_ANOMALOUS, 0);
    uint8_t buffer[RRDENG_BLOCK_SIZE];
    uint32_t size = pgd_disk_footprint(writer);
    fatal_assert(size <= sizeof(buffer));
    pgd_copy_to_extent(writer, buffer, size);
    PGD *copy = pgd_create_from_disk_data(type, buffer, size);
    pgd_free(writer);
    RRDENG_PAGE_PROVENANCE provenance = {
        .origin = RRDENG_PAGE_LOADED, .first = FIXTURE_START, .last = FIXTURE_START, .entries = 1,
    };
    bool added;
    page = pgc_page_add_and_acquire(main_cache, (PGC_ENTRY){
        .section = (Word_t)ctx, .metric_id = id, .start_time_s = FIXTURE_START, .end_time_s = FIXTURE_START,
        .data = copy, .size = pgd_memory_footprint(copy), .custom_data = (uint8_t *)&provenance,
    }, &added);
    if(!added) pgd_free(copy);
    pgc_page_release(main_cache, page);
    return !added;
}

static int fixture_singleton_geometry(void) {
    int errors = 0;
    unsigned checks = 0;
    for(uint8_t type = 0; type <= RRDENG_PAGE_TYPE_MAX; type++) {
        bool counter = rrdeng_page_type_is_counter(type);
        struct rrdeng_extent_page_descr descriptor = {
            .type = type, .start_time_ut = (usec_t)FIXTURE_START * USEC_PER_SEC,
            .page_length = rrdeng_page_header_size(type) +
                (rrdeng_page_type_base(type) == RRDENG_PAGE_TYPE_GORILLA_32BIT ?
                 RRDENG_GORILLA_32BIT_BUFFER_SIZE : page_type_size[type]),
        };
        if(counter) {
            descriptor.counter.entries = 1;
            descriptor.counter.update_every_s = 7;
        }
        else if(type == RRDENG_PAGE_TYPE_GORILLA_32BIT) descriptor.gorilla.entries = 1;
        else descriptor.end_time_ut = descriptor.start_time_ut;
        VALIDATED_PAGE_DESCRIPTOR vd = validate_extent_page_descr(&descriptor, 0, 7, false);
        struct page_details readers[2] = {
            {.first_time_s = FIXTURE_START, .last_time_s = FIXTURE_START, .update_every_s = 7},
            {.first_time_s = FIXTURE_START, .last_time_s = FIXTURE_START, .update_every_s = 5},
        };
        errors += !vd.is_valid || vd.entries != 1 || !pdc_page_matches_descriptor(&readers[0], &vd);
        errors += pdc_page_matches_descriptor(&readers[1], &vd) != !counter;
        readers[1].update_every_s = 0;
        errors += pdc_page_matches_descriptor(&readers[1], &vd);
        readers[1].update_every_s = 5;
        readers[1].last_time_s++;
        errors += pdc_page_matches_descriptor(&readers[1], &vd);
        readers[1].last_time_s--;
        readers[1].first_time_s--;
        errors += pdc_page_matches_descriptor(&readers[1], &vd);
        readers[1].first_time_s++;
        vd.entries = 2;
        vd.end_time_s += 7;
        readers[1].last_time_s += 7;
        errors += pdc_page_matches_descriptor(&readers[1], &vd);
        if(counter) descriptor.counter.update_every_s = 0;
        vd = validate_extent_page_descr(&descriptor, 0, 0, false);
        errors += vd.is_valid == counter;
        checks += 7;
    }
    fixture_json("{\"storage_geometry\":\"singleton-intervals\",\"checks\":%u,\"errors\":%d}\n", checks, errors);
    return errors;
}

static int fixture_singletons_read(struct rrdengine_instance *ctx, unsigned tier, READ_TEST_ACCOUNT *account) {
    int errors = 0;
    RRDENG_READ_OPERATION operation = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    for(unsigned metric = 100; metric <= 102; metric++) {
        nd_uuid_t uuid;
        fixture_uuid(metric, &uuid);
        METRIC *handle = mrg_metric_get_and_acquire_by_uuid(main_mrg, &uuid, (Word_t)ctx);
        if(!handle) { errors++; continue; }
        if(metric == 102) {
            // Counter extent headers preserve the collected interval across a cold open-cache or journal read.
            errors += fixture_singleton_cadence(handle, &operation, 7, true);
            errors += fixture_singleton_cadence(handle, &operation, 5, false);
            if(tier == 0) {
                Word_t id = mrg_metric_id(main_mrg, handle);
                errors += fixture_evict_clean(main_cache, (Word_t)ctx, id, FIXTURE_START);
                errors += fixture_evict_clean(open_cache, (Word_t)ctx, id, FIXTURE_START);
                errors += fixture_singleton_cadence(handle, &operation, 7, true);
            }
            read_test_drain(account);
            mrg_metric_release(main_mrg, handle);
            continue;
        }
        int setup_errors = mrg_metric_get_update_every_s(main_mrg, handle) != 0;
        PGC_PAGE *descriptor = pgc_page_get_and_acquire(open_cache, (Word_t)ctx,
                mrg_metric_id(main_mrg, handle), FIXTURE_START, PGC_SEARCH_EXACT);
        bool open = descriptor != NULL;
        if(descriptor) {
            setup_errors += pgc_page_update_every_s(descriptor) != 0;
            pgc_page_release(open_cache, descriptor);
        }
        setup_errors += !open;
        uint32_t cadence = metric == 100 ? 5 : nd_profile.update_every;
        if(metric == 100) mrg_metric_set_update_every(main_mrg, handle, cadence);
        for(unsigned warm = 0; warm < (tier ? 2U : 4U); warm++) {
            if(warm == 1) setup_errors += fixture_singleton_unknown_cache(ctx, handle);
            // Tier0 has a migrated v2 index; evict its catalogue entry to exercise that route.
            if(warm == 2) {
                setup_errors += fixture_evict_clean(main_cache, (Word_t)ctx, mrg_metric_id(main_mrg, handle), FIXTURE_START);
                setup_errors += fixture_evict_clean(open_cache, (Word_t)ctx, mrg_metric_id(main_mrg, handle), FIXTURE_START);
            }
            RRDENG_READER *reader = NULL;
            RRDENG_READ_ERROR error = {0};
            RRDENG_DEMAND_PAGE page = {0};
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            int failed = setup_errors;
            if(!rrdeng_reader_open(handle, NULL, FIXTURE_START, FIXTURE_START, &operation, &reader, &error))
                failed++;
            else if(rrdeng_reader_acquire(reader, FIXTURE_START, &operation, &page, &error) != RRDENG_DEMAND_READY)
                failed++;
            else {
                failed += page.entries != 1 || page.first != FIXTURE_START || page.last != FIXTURE_START ||
                          page.cadence != cadence;
                if(!rrdeng_reader_point(reader, 0, &point, &operation, &error)) failed++;
                else failed += point.end_time_s != FIXTURE_START || point.start_time_s != FIXTURE_START - cadence ||
                               point.sum != 42 || point.count != 1;
            }
            rrdeng_reader_close(reader, &operation);
            failed += fixture_singleton_cadence(handle, &operation, cadence, false);
            read_test_drain(account);
            fixture_json("{\"storage_singleton\":\"%s-%s\",\"tier\":%u,\"source\":\"%s\","
                   "\"error_code\":%u,\"cadence\":%u,\"errors\":%d}\n",
                   metric == 100 ? "known" : "default",
                   warm == 3 ? "journal-warm" : warm == 2 ? "journal" : warm ? "warm" : "cold", tier,
                   warm == 2 ? "journal" : warm ? "main" : "open", error.code, page.cadence, failed);
            errors += failed;
        }
        mrg_metric_release(main_mrg, handle);
    }
    return errors;
}

// These small pages become dirty together and share an extent after restart.
#define GROUP_FIXTURE_METRICS 20
// The native 24-bit mantissa stores integers in this band without decimal scaling.
#define GROUP_FIXTURE_BASE (1U << 22)
static int fixture_group_fault(const RRDENG_GROUP_RANGE *ranges, const RRDENG_READ_OPERATION *op,
                               READ_TEST_ACCOUNT *account, RRDENG_READ_MEMORY_KIND kind) {
    RRDENG_READ_GROUP *group = NULL;
    RRDENG_READ_ERROR err;
    if(!rrdeng_read_group_open(ranges, GROUP_FIXTURE_METRICS, op, &group, &err)) return 1;
    netdata_mutex_lock(&account->lock);
    account->fault_hits = 0;
    account->armed = true;
    account->fault_kind = kind;
    account->mode = READ_TEST_REFUSE_GROWTH;
    netdata_mutex_unlock(&account->lock);
    RRDENG_GROUP_PAGE item;
    RRDENG_DEMAND_STATUS status = rrdeng_read_group_next(group, op, &item, &err);
    RRDENG_GROUP_WORK work = rrdeng_read_group_work(group);
    rrdeng_read_group_close(group, op);
    read_test_drain(account);
    netdata_mutex_lock(&account->lock);
    int failed = status != RRDENG_DEMAND_ERROR || err.code != RRDENG_READ_ACCOUNTING ||
                 !account->fault_hits || work.decompressions ||
                 work.extents_submitted != (kind == RRDENG_READ_MEMORY_BORROWED);
    account->armed = false;
    account->mode = READ_TEST_ACCEPT;
    netdata_mutex_unlock(&account->lock);
    return failed;
}

static int fixture_group_successor_collisions(struct rrdengine_instance *ctx, const RRDENG_GROUP_RANGE *ranges,
                                              const RRDENG_READ_OPERATION *op) {
    PGC_PAGE *collisions[2] = {0};
    int errors = 0;
    for(size_t i = 0; i < _countof(collisions); i++) {
        Word_t id = mrg_metric_id(main_mrg, ranges[i].metric);
        time_t second = FIXTURE_START + 6;
        errors += fixture_evict_clean(main_cache, (Word_t)ctx, id, FIXTURE_START);
        errors += fixture_evict_clean(main_cache, (Word_t)ctx, id, second);
        RRDENG_PAGE_PROVENANCE provenance = {.origin = RRDENG_PAGE_FAILED, .error = {.code = RRDENG_READ_PAYLOAD}};
        bool added = false;
        collisions[i] = pgc_page_add_and_acquire(main_cache, (PGC_ENTRY){
            .section = (Word_t)ctx, .metric_id = id, .start_time_s = second, .end_time_s = FIXTURE_START + 11,
            .update_every_s = 1, .data = PGD_EMPTY, .custom_data = (uint8_t *)&provenance,
        }, &added);
        errors += !added;
    }

    RRDENG_READ_GROUP *group = NULL;
    RRDENG_READ_ERROR err;
    if(!rrdeng_read_group_open(ranges, _countof(collisions), op, &group, &err)) errors++;
    time_t next[] = {ranges[0].first, ranges[1].first};
    while(!errors) {
        RRDENG_GROUP_PAGE item;
        RRDENG_DEMAND_STATUS status = rrdeng_read_group_next(group, op, &item, &err);
        if(status == RRDENG_DEMAND_END) break;
        if(status != RRDENG_DEMAND_READY || item.member >= _countof(next) || item.first != next[item.member]) {
            errors++;
            break;
        }
        for(time_t t = item.first; t <= item.last; t++) {
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            if(!rrdeng_reader_point(item.reader, (uint32_t)(t - item.page.first), &point, op, &err) ||
               point.end_time_s != t || point.sum != GROUP_FIXTURE_BASE + 32 * item.member + (t - FIXTURE_START))
                errors++;
        }
        next[item.member] = item.last + 1;
    }
    if(group) {
        RRDENG_GROUP_WORK work = rrdeng_read_group_work(group);
        // Optional insertion must leave both colliding pages alone. The real demand gets a private copy.
        errors += work.ahead_selected < 2 || work.ahead_inserted || work.pages_submitted != 4;
        rrdeng_read_group_close(group, op);
    }
    for(size_t i = 0; i < _countof(collisions); i++) {
        errors += next[i] != ranges[i].last + 1;
        if(collisions[i]) errors += !pgc_page_to_clean_evict_or_release(main_cache, collisions[i]);
    }
    return errors;
}

static void fixture_offer_peer(void *context, struct rrdeng_read_ahead *ahead) {
    READ_TEST_ACCOUNT *account = context;
    account->offers++;
    rrdeng_read_ahead_offer(ahead, account->peer, NULL, FIXTURE_START + 5);
}

static int fixture_peer_demand(struct rrdengine_instance *ctx, const RRDENG_GROUP_RANGE *ranges,
                               READ_TEST_ACCOUNT *account, RRDENG_READ_OPERATION op, bool anchors) {
    // Both pages of each metric are in the same extent. Only the first peer page is in range.
    int errors = 0;
    Word_t section = (Word_t)ctx;
    for(size_t i = 0; i < 3; i++)
        for(time_t t = FIXTURE_START; t <= FIXTURE_START + 6; t += 6)
            errors += fixture_evict_clean(main_cache, section, mrg_metric_id(main_mrg, ranges[i].metric), t);
    RRDENG_READ_PROMISE promise = {0};
    account->peer = ranges[1];
    errors += !rrdeng_read_freeze_metric(account->peer.metric, &promise, FIXTURE_START, FIXTURE_START + 11);
    account->peer.promise = &promise;
    op.read_ahead = fixture_offer_peer;
    RRDENG_READER *reader = NULL;
    RRDENG_READ_ERROR err;
    RRDENG_DEMAND_PAGE page;
    unsigned before = account->offers;
    if(rrdeng_reader_open(ranges[0].metric, NULL, ranges[0].first, ranges[0].last, &op, &reader, &err)) {
        if(anchors) rrdeng_reader_window_anchor_pins(reader);
        errors += account->offers != before;
        errors += rrdeng_reader_window_next(reader, ranges[0].first, &op, &page, &err) != RRDENG_DEMAND_READY;
        errors += account->offers != before + 1;
        for(size_t i = 1; i <= 2; i++) {
            Word_t id = mrg_metric_id(main_mrg, ranges[i].metric);
            for(time_t t = FIXTURE_START; t <= FIXTURE_START + 6; t += 6) {
                PGC_PAGE *cached = pgc_page_get_and_acquire(main_cache, section, id, t, PGC_SEARCH_EXACT);
                errors += (cached != NULL) != (i == 1 && t == FIXTURE_START);
                if(cached) pgc_page_release(main_cache, cached);
            }
        }
        // The peer starts one second into the page. It must still be a cache hit and freely evictable.
        RRDENG_READER *peer = NULL;
        if(rrdeng_reader_open(account->peer.metric, &promise, account->peer.first, account->peer.last, &op, &peer, &err)) {
            if(anchors) rrdeng_reader_window_anchor_pins(peer);
            errors += rrdeng_reader_window_next(peer, account->peer.first, &op, &page, &err) != RRDENG_DEMAND_READY;
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            errors += !rrdeng_reader_point(peer, 1, &point, &op, &err) || point.sum != GROUP_FIXTURE_BASE + 33;
            errors += account->offers != before + 1;
            rrdeng_reader_close(peer, &op);
        }
        else errors++;
        errors += fixture_evict_clean(main_cache, section, mrg_metric_id(main_mrg, ranges[1].metric), FIXTURE_START);
        rrdeng_reader_close(reader, &op);
    }
    else errors++;
    rrdeng_read_unfreeze_metric(&promise);
    account->peer = (RRDENG_GROUP_RANGE){0};
    read_test_drain(account);
    return errors;
}

static int fixture_metric_group(struct rrdengine_instance *ctx, bool write, READ_TEST_ACCOUNT *account) {
    RRDENG_GROUP_RANGE ranges[GROUP_FIXTURE_METRICS] = {0};
    RRDENG_READ_OPERATION op = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    int errors = 0;
    for(unsigned i = 0; i < GROUP_FIXTURE_METRICS; i++) {
        nd_uuid_t uuid;
        fixture_uuid(300 + i, &uuid);
        bool added;
        METRIC *metric = write ? mrg_metric_add_and_acquire(main_mrg,
            (MRG_ENTRY){.uuid = &uuid, .section = (Word_t)ctx}, &added) :
            mrg_metric_get_and_acquire_by_uuid(main_mrg, &uuid, (Word_t)ctx);
        if(!metric) { errors++; break; }
        ranges[i] = (RRDENG_GROUP_RANGE){.metric = metric, .first = FIXTURE_START + i % 3,
                                         .last = FIXTURE_START + 11 - i % 4};
        if(write) {
            STORAGE_COLLECT_HANDLE *collector = rrdeng_store_metric_init((STORAGE_METRIC_HANDLE *)metric, 1, NULL);
            if(!collector) { errors++; break; }
            for(unsigned k = 0; k < 12; k++) {
                double value = GROUP_FIXTURE_BASE + 32 * i + k;
                rrdeng_store_metric_next(collector, (usec_t)(FIXTURE_START + k) * USEC_PER_SEC,
                    value, value, value, 1, 0, SN_FLAG_NOT_ANOMALOUS | SP_FLAG_ORDINARY_SOURCE);
                if(k == 5) rrdeng_store_metric_flush_current_page(collector);
            }
            rrdeng_store_metric_finalize(collector);
        }
    }
    if(!write && !errors) {
        RRDENG_READ_GROUP *group = NULL;
        RRDENG_READ_ERROR err;
        errors += fixture_group_fault(ranges, &op, account, RRDENG_READ_MEMORY_WORKSPACE);
        errors += fixture_group_fault(ranges, &op, account, RRDENG_READ_MEMORY_BORROWED);
        time_t next[GROUP_FIXTURE_METRICS];
        for(unsigned i = 0; i < GROUP_FIXTURE_METRICS; i++) next[i] = ranges[i].first;
        size_t initial_queries = __atomic_load_n(&ctx->atomic.inflight_queries, __ATOMIC_RELAXED);
        if(!rrdeng_read_group_open(ranges, GROUP_FIXTURE_METRICS, &op, &group, &err)) errors++;
        while(!errors) {
            RRDENG_GROUP_PAGE item;
            RRDENG_DEMAND_STATUS status = rrdeng_read_group_next(group, &op, &item, &err);
            errors += __atomic_load_n(&ctx->atomic.inflight_queries, __ATOMIC_RELAXED) != initial_queries + GROUP_FIXTURE_METRICS;
            if(status == RRDENG_DEMAND_END) break;
            if(status != RRDENG_DEMAND_READY || item.member >= GROUP_FIXTURE_METRICS ||
               item.first != next[item.member] || item.last > ranges[item.member].last ||
               item.member_end != (item.last == ranges[item.member].last)) { errors++; break; }
            for(time_t t = item.first; t <= item.last; t++) {
                STORAGE_POINT point = STORAGE_POINT_UNSET;
                double expected = GROUP_FIXTURE_BASE + 32 * item.member + (t - FIXTURE_START);
                if(!rrdeng_reader_point(item.reader, (uint32_t)(t - item.page.first), &point, &op, &err) ||
                   point.end_time_s != t || point.sum != expected) {
                    fprintf(stderr, "group member %zu at %" PRId64 ": got %.17g at %" PRId64
                            ", expected %.17g, storage error %u\n", item.member, (int64_t)t,
                            (double)point.sum, (int64_t)point.end_time_s, expected, err.code);
                    errors++;
                }
            }
            next[item.member] = item.last + 1;
        }
        for(unsigned i = 0; i < GROUP_FIXTURE_METRICS; i++) errors += next[i] != ranges[i].last + 1;
        if(group) {
            RRDENG_GROUP_WORK work = rrdeng_read_group_work(group);
            errors += work.pages_submitted + work.ahead_inserted != GROUP_FIXTURE_METRICS * 2 ||
                      !work.ahead_inserted || work.largest_batch <= 2 || work.decompressions != work.extents_submitted;
            fixture_json("{\"group_metrics\":%u,\"pages\":%" PRIu64 ",\"extents\":%" PRIu64
                   ",\"largest_batch\":%" PRIu64 ",\"decompressions\":%" PRIu64 ",\"successors\":%" PRIu64
                   ",\"errors\":%d}\n", GROUP_FIXTURE_METRICS, work.pages_submitted, work.extents_submitted,
                   work.largest_batch, work.decompressions, work.ahead_inserted, errors);
            rrdeng_read_group_close(group, &op);
        }
        read_test_drain(account);
        errors += __atomic_load_n(&ctx->atomic.inflight_queries, __ATOMIC_RELAXED) != initial_queries;

        // The other hot pages stay evictable while the caller owns the first.
        if(rrdeng_read_group_open(ranges, GROUP_FIXTURE_METRICS, &op, &group, &err)) {
            RRDENG_GROUP_PAGE item;
            errors += rrdeng_read_group_next(group, &op, &item, &err) != RRDENG_DEMAND_READY;
            errors += item.member != 0;
            errors += fixture_evict_clean(main_cache, (Word_t)ctx, mrg_metric_id(main_mrg, ranges[1].metric), FIXTURE_START);
            __atomic_store_n(&account->cancelled, true, __ATOMIC_RELEASE);
            errors += rrdeng_read_group_next(group, &op, &item, &err) != RRDENG_DEMAND_ERROR ||
                      err.code != RRDENG_READ_CANCELLED;
            rrdeng_read_group_close(group, &op);
            __atomic_store_n(&account->cancelled, false, __ATOMIC_RELEASE);
        }
        else errors++;
        read_test_drain(account);
        // A retired member outside the requested range completes without inventing a gap or sample.
        RRDENG_GROUP_RANGE empty = {.metric = ranges[0].metric, .first = FIXTURE_START + 20, .last = FIXTURE_START + 30};
        if(rrdeng_read_group_open(&empty, 1, &op, &group, &err)) {
            RRDENG_GROUP_PAGE item;
            errors += rrdeng_read_group_next(group, &op, &item, &err) != RRDENG_DEMAND_GAP ||
                      !item.member_end || item.page.data || item.first || item.last;
            errors += rrdeng_read_group_next(group, &op, &item, &err) != RRDENG_DEMAND_END;
            rrdeng_read_group_close(group, &op);
        }
        else errors++;
        read_test_drain(account);
        errors += fixture_group_successor_collisions(ctx, ranges, &op);
        read_test_drain(account);
        errors += fixture_peer_demand(ctx, ranges, account, op, false);
        errors += fixture_peer_demand(ctx, ranges, account, op, true);
    }
    for(unsigned i = 0; i < GROUP_FIXTURE_METRICS; i++)
        if(ranges[i].metric) mrg_metric_release(main_mrg, ranges[i].metric);
    return errors;
}

static int fixture_write(struct rrdengine_instance *ctx, unsigned tier, unsigned first, unsigned last) {
    int errors = 0;
    for(unsigned metric = 0; metric < FIXTURE_METRICS; metric++) {
        nd_uuid_t uuid;
        fixture_uuid(metric, &uuid);
        bool added;
        METRIC *handle = mrg_metric_add_and_acquire(main_mrg, (MRG_ENTRY){
            .uuid = &uuid, .section = (Word_t)ctx,
        }, &added);
        if(!handle) { errors++; continue; }
        STORAGE_COLLECT_HANDLE *collector = rrdeng_store_metric_init((STORAGE_METRIC_HANDLE *)handle,
                                           fixture_cadence(tier, metric, first), NULL);
        if(!collector) {
            mrg_metric_release(main_mrg, handle);
            errors++;
            continue;
        }
        for(unsigned index = first; index <= last; index++) {
            if(metric == 6 && index == 129)
                rrdeng_store_metric_change_collection_frequency(collector, fixture_cadence(tier, metric, index));
            SN_FLAGS flags = SN_FLAG_NOT_ANOMALOUS |
                (fixture_counter(metric, index) ? SP_FLAG_COUNTER_SOURCE : SP_FLAG_ORDINARY_SOURCE);
            if(fixture_reset(metric, index)) flags |= SN_FLAG_RESET;
            if(fixture_gap(metric, index)) flags |= SP_FLAG_HAS_GAP;
            if(metric == 4) flags |= SP_FLAG_NEGATIVE_PRESENTATION;
            uint32_t count = fixture_count(tier, metric, index);
            double mean = fixture_mean(metric, index);
            double sum = fixture_gap(metric, index) ? NAN : mean * (count ? count : 1);
            rrdeng_store_metric_next(collector, (usec_t)fixture_time(tier, metric, index) * USEC_PER_SEC,
                                    sum, mean, mean, count, 0, flags);
            if(index == 64 || index == 170)
                rrdeng_store_metric_flush_current_page(collector);
        }
        // Rejected chronology must not select a different format or alter the next counter anchor.
        rrdeng_store_metric_next(collector, (usec_t)fixture_time(tier, metric, last) * USEC_PER_SEC,
                                999, 999, 999, 1, 0, SP_FLAG_ORDINARY_SOURCE);
        rrdeng_store_metric_finalize(collector);
        mrg_metric_release(main_mrg, handle);
    }
    return errors;
}

static int fixture_read_metric(struct rrdengine_instance *ctx, unsigned tier, unsigned metric,
                               unsigned last, READ_TEST_ACCOUNT *account) {
    nd_uuid_t uuid;
    fixture_uuid(metric, &uuid);
    METRIC *handle = mrg_metric_get_and_acquire_by_uuid(main_mrg, &uuid, (Word_t)ctx);
    if(!handle) return 1;
    RRDENG_READ_OPERATION operation = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    RRDENG_READER *reader = NULL;
    RRDENG_READ_ERROR error;
    time_t minimum = fixture_time(tier, metric, 1), end = fixture_time(tier, metric, last);
    int errors = 0;
    if(!rrdeng_reader_open(handle, NULL, minimum, end, &operation, &reader, &error)) {
        fprintf(stderr, "fixture open error: tier%u metric%u code%u\n", tier, metric, error.code);
        errors++;
        goto finished;
    }
    unsigned index = 1, pages = 0, gaps = 0;
    double expected_counter = 0;
    bool initialized = false;
    while(minimum <= end) {
        RRDENG_DEMAND_PAGE page;
        RRDENG_DEMAND_STATUS status = rrdeng_reader_acquire(reader, minimum, &operation, &page, &error);
        if(status == RRDENG_DEMAND_GAP && page.first == minimum && page.last >= minimum &&
           page.last < fixture_time(tier, metric, index)) {
            minimum = page.last + 1;
            gaps++;
            continue;
        }
        if(status != RRDENG_DEMAND_READY) {
            fprintf(stderr, "fixture read error: tier%u metric%u index%u status%u code%u file%u block%u slot%u\n",
                    tier, metric, index, status, error.code, error.file, error.block, error.slot);
            errors++;
            break;
        }
        pages++;
        for(uint32_t position = 0; position < page.entries && index <= last; position++, index++) {
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            if(!rrdeng_reader_point(reader, position, &point, &operation, &error)) {
                fprintf(stderr, "fixture point error: tier%u metric%u index%u code%u\n", tier, metric, index, error.code);
                errors++;
                goto finished;
            }
            bool counter = fixture_counter(metric, index);
            if(counter && !initialized) {
                initialized = true;
                expected_counter = 0;
            }
            if(initialized) {
                if(fixture_reset(metric, index)) expected_counter = 0;
                if(!fixture_gap(metric, index))
                    expected_counter += fabs(fixture_mean(metric, index)) * fixture_cadence(tier, metric, index);
            }
            bool valid = point.end_time_s == fixture_time(tier, metric, index) &&
                point.end_time_s - point.start_time_s == fixture_cadence(tier, metric, index) &&
                rrdeng_page_type_is_counter(pgd_type(page.data)) == counter &&
                !!(point.flags & SN_FLAG_RESET) == fixture_reset(metric, index);
            if(fixture_gap(metric, index)) valid &= isnan(point.sum);
            else {
                uint32_t expected_count = fixture_count(tier, metric, index);
                valid &= point.count == expected_count && point.sum == fixture_mean(metric, index) * expected_count;
                if(tier) valid &= point.min == fixture_mean(metric, index) && point.max == fixture_mean(metric, index);
            }
            if(counter && !fixture_gap(metric, index))
                valid &= (point.flags & SP_FLAG_COUNTER_VALUE_VALID) && point.counter == expected_counter;
            else valid &= !(point.flags & SP_FLAG_COUNTER_VALUE_VALID) && isnan(point.counter);
            if(!valid) {
                fprintf(stderr, "fixture mismatch: tier%u metric%u index%u type%u sum%.17g count%u counter%.17g expected%.17g flags%x\n",
                        tier, metric, index, pgd_type(page.data), (double)point.sum, point.count,
                        point.counter, expected_counter, point.flags);
                errors++;
                goto finished;
            }
        }
        minimum = page.last + 1;
    }
    if(index != last + 1) errors++;
    fixture_json("{\"storage_metric\":%u,\"tier\":%u,\"points\":%u,\"pages\":%u,\"gaps\":%u,\"errors\":%d}\n",
           metric, tier, index - 1, pages, gaps, errors);
finished:
    rrdeng_reader_close(reader, &operation);
    mrg_metric_release(main_mrg, handle);
    return errors;
}

static int fixture_evict_clean(PGC *cache, Word_t section, Word_t metric, time_t first) {
    PGC_PAGE *page = pgc_page_get_and_acquire(cache, section, metric, first, PGC_SEARCH_EXACT);
    if(!page) return 0;
    if(!pgc_is_page_clean(page)) {
        pgc_page_release(cache, page);
        return 1;
    }
    // This API consumes the reference even when it cannot evict the page.
    bool evicted = pgc_page_to_clean_evict_or_release(cache, page);
    page = pgc_page_get_and_acquire(cache, section, metric, first, PGC_SEARCH_EXACT);
    if(page) pgc_page_release(cache, page);
    return !evicted || page != NULL;
}

typedef struct {
    const char *name;
    READ_TEST_MODE mode;
    RRDENG_READ_MEMORY_KIND kind;
    RRDENG_READ_ERROR_CODE expected;
    bool cold, collision, before_open, positive_acquisition, cancel_point, first_replay;
} READ_TEST_CASE;

static int fixture_failure_case(struct rrdengine_instance *ctx, METRIC *metric,
                                RRDENG_DEMAND_PAGE geometry, struct extent_io_data extent,
                                const READ_TEST_CASE *test, READ_TEST_ACCOUNT *account) {
    Word_t section = (Word_t)ctx, id = mrg_metric_id(main_mrg, metric);
    read_test_drain(account);
    int errors = 0;
    if(test->cold || test->collision) {
        errors += fixture_evict_clean(main_cache, section, id, geometry.first);
        errors += fixture_evict_clean(extent_cache, section, extent.fileno, extent.block);
    }
    PGC_PAGE *collision = NULL;
    if(test->collision && !errors) {
        RRDENG_PAGE_PROVENANCE provenance = {
            .origin = RRDENG_PAGE_FAILED, .error = {.code = RRDENG_READ_PAYLOAD},
            .first = geometry.first, .last = geometry.last,
            .cadence = geometry.cadence, .entries = geometry.entries,
        };
        bool added = false;
        collision = pgc_page_add_and_acquire(main_cache, (PGC_ENTRY){
            .section = section, .metric_id = id, .start_time_s = geometry.first,
            .end_time_s = geometry.last, .update_every_s = geometry.cadence,
            .data = PGD_EMPTY, .size = 0, .custom_data = (uint8_t *)&provenance,
        }, &added);
        errors += !collision || !added;
    }
    netdata_mutex_lock(&account->lock);
    account->mode = test->mode;
    account->fault_kind = test->kind;
    account->fault_hits = 0;
    account->disk_controls = 0;
    account->armed = test->before_open;
    account->positive_acquisition = test->positive_acquisition;
    account->case_peak[0] = account->case_peak[1] = account->case_peak[2] = 0;
    __atomic_store_n(&account->cancelled, test->before_open && test->expected == RRDENG_READ_CANCELLED,
                     __ATOMIC_RELEASE);
    netdata_mutex_unlock(&account->lock);
    RRDENG_READ_OPERATION operation = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    RRDENG_READER *reader = NULL;
    RRDENG_READ_ERROR error = {0};
    RRDENG_DEMAND_PAGE page;
    uint64_t at_open = 0, after_read = 0;
    usec_t read_us = 0;
    size_t initial_queries = __atomic_load_n(&ctx->atomic.inflight_queries, __ATOMIC_RELAXED);
    if(!errors && rrdeng_reader_open(metric, NULL, geometry.first, geometry.last, &operation, &reader, &error)) {
        netdata_mutex_lock(&account->lock);
        at_open = account->live_disk_controls;
        account->armed = !test->first_replay;
        netdata_mutex_unlock(&account->lock);
        errors += at_open != 0 || __atomic_load_n(&ctx->atomic.inflight_queries, __ATOMIC_RELAXED) != initial_queries + 1;
        usec_t start = now_monotonic_usec();
        RRDENG_DEMAND_STATUS status = test->first_replay ?
            rrdeng_reader_window_next(reader, geometry.first, &operation, &page, &error) :
            rrdeng_reader_acquire(reader, geometry.first, &operation, &page, &error);
        read_us = now_monotonic_usec() - start;
        netdata_mutex_lock(&account->lock);
        after_read = account->live_disk_controls;
        if(test->expected == RRDENG_READ_OK) errors += account->disk_controls != (uint64_t)test->cold;
        netdata_mutex_unlock(&account->lock);
        if(status == RRDENG_DEMAND_READY) errors += after_read != 0;
        errors += __atomic_load_n(&ctx->atomic.inflight_queries, __ATOMIC_RELAXED) != initial_queries + 1;
        if(status == RRDENG_DEMAND_READY && test->first_replay) {
            netdata_mutex_lock(&account->lock);
            account->armed = true;
            netdata_mutex_unlock(&account->lock);
            time_t lower = geometry.first + geometry.cadence;
            errors += !rrdeng_reader_window_release(reader, lower, &operation, &error);
            errors += rrdeng_reader_window_begin(reader, lower, geometry.last, &operation, &error);
        }
        else if(status == RRDENG_DEMAND_READY) {
            if(test->cancel_point)
                __atomic_store_n(&account->cancelled, true, __ATOMIC_RELEASE);
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            bool valid = rrdeng_reader_point(reader, 0, &point, &operation, &error);
            if(test->expected == RRDENG_READ_OK) {
                errors += !valid || point.end_time_s != geometry.first || point.sum != 2 || point.counter != 2;
                // Invalid positions must fully initialize the first failure. A later valid
                // position on the same handle still reports that failure.
                RRDENG_READ_ERROR expired;
                memset(&expired, 0x5a, sizeof(expired));
                errors += rrdeng_reader_point_with_origin(reader, page.entries, &point, NULL, &expired) ||
                    expired.code != RRDENG_READ_EXPIRED || expired.system_errno || expired.file || expired.block || expired.slot;
                memset(&expired, 0x5a, sizeof(expired));
                errors += rrdeng_reader_gauge(reader, 0, &point.sum, &expired) ||
                    expired.code != RRDENG_READ_EXPIRED || expired.system_errno || expired.file || expired.block || expired.slot;
            }
            else errors += valid;
        }
        else errors += status != RRDENG_DEMAND_ERROR;
        if(test->expected != RRDENG_READ_OK) {
            RRDENG_READ_ERROR first = error, repeated;
            __atomic_store_n(&account->cancelled, false, __ATOMIC_RELEASE);
            status = rrdeng_reader_acquire(reader, geometry.first, &operation, &page, &repeated);
            errors += status != RRDENG_DEMAND_ERROR || repeated.code != first.code ||
                repeated.system_errno != first.system_errno || repeated.file != first.file ||
                repeated.block != first.block || repeated.slot != first.slot;
        }
    }
    errors += error.code != test->expected;
    rrdeng_reader_close(reader, &operation);
    read_test_drain(account);
    errors += __atomic_load_n(&ctx->atomic.inflight_queries, __ATOMIC_RELAXED) != initial_queries;
    if(collision) {
        bool clean = pgc_is_page_clean(collision);
        if(clean) errors += !pgc_page_to_clean_evict_or_release(main_cache, collision);
        else { pgc_page_release(main_cache, collision); errors++; }
    }
    netdata_mutex_lock(&account->lock);
    errors += test->mode != READ_TEST_ACCEPT && !account->fault_hits;
    errors += test->collision && test->expected == RRDENG_READ_OK && !account->case_peak[RRDENG_READ_MEMORY_PAGE];
    fixture_json("{\"storage_fault\":\"%s\",\"errors\":%d,\"code\":%u,\"file\":%u,\"block\":%u,\"slot\":%u,"
           "\"fault_hits\":%" PRIu64 ",\"workspace_peak\":%" PRIu64 ",\"private_peak\":%" PRIu64
           ",\"borrowed_peak\":%" PRIu64 ",\"remaining_handles\":%" PRIu64 ",\"disk_controls\":%" PRIu64
           ",\"controls_at_open\":%" PRIu64 ",\"controls_after_read\":%" PRIu64 ",\"read_us\":%" PRIu64 "}\n",
           test->name, errors, error.code, error.file, error.block, error.slot, account->fault_hits,
           account->case_peak[0], account->case_peak[1], account->case_peak[2], account->handles,
           account->disk_controls, at_open, after_read, read_us);
    account->mode = READ_TEST_ACCEPT;
    account->armed = false;
    __atomic_store_n(&account->cancelled, false, __ATOMIC_RELEASE);
    netdata_mutex_unlock(&account->lock);
    return errors;
}

static bool fixture_window_point(void *data, const STORAGE_POINT *point) {
    time_t *expected = data;
    if(point->end_time_s != *expected || point->sum != 2 ||
       point->counter != 2.0 * (*expected - FIXTURE_START)) return false;
    ++*expected;
    return true;
}

typedef struct {
    size_t points, polls, cancel_at, stop_at;
} WINDOW_POLL_TEST;

static bool fixture_window_poll(void *data) {
    WINDOW_POLL_TEST *test = data;
    test->polls++;
    return !test->cancel_at || test->points < test->cancel_at;
}

static bool fixture_window_count(void *data, const STORAGE_POINT *point __maybe_unused) {
    WINDOW_POLL_TEST *test = data;
    return ++test->points != test->stop_at;
}

static bool fixture_pin_state(Word_t section, Word_t metric, time_t first, bool pinned) {
    PGC_PAGE *page = pgc_page_get_and_acquire(main_cache, section, metric, first, PGC_SEARCH_EXACT);
    if(!page) return !pinned;
    if(!pgc_is_page_clean(page)) {
        pgc_page_release(main_cache, page);
        return false;
    }
    bool evicted = pgc_page_to_clean_evict_or_release(main_cache, page);
    return evicted != pinned;
}

static int fixture_reader_window(struct rrdengine_instance *ctx, READ_TEST_ACCOUNT *account) {
    nd_uuid_t uuid;
    fixture_uuid(0, &uuid);
    METRIC *metric = mrg_metric_get_and_acquire_by_uuid(main_mrg, &uuid, (Word_t)ctx);
    if(!metric) return 1;
    Word_t section = (Word_t)ctx, id = mrg_metric_id(main_mrg, metric);
    time_t first = fixture_time(0, 0, 1), last = fixture_time(0, 0, FIXTURE_POINTS);
    RRDENG_READ_OPERATION operation = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    int errors = 0;
    const RRDENG_READ_ERROR_CODE exits[] = {RRDENG_READ_OK, RRDENG_READ_CANCELLED,
                                            RRDENG_READ_EXPIRED, RRDENG_READ_ACCOUNTING, RRDENG_READ_OK};
    for(size_t n = 0; n < _countof(exits); n++) {
        RRDENG_READ_PROMISE promise = {0};
        RRDENG_READ_ERROR error;
        RRDENG_READER *reader = NULL;
        RRDENG_DEMAND_PAGE pages[3] = {0};
        size_t acquired = 0;
        bool collision_case = n == 4;
        PGC_PAGE *collision = NULL;
        if(collision_case) {
            time_t middle = fixture_time(0, 0, 65);
            errors += fixture_evict_clean(main_cache, section, id, middle);
            bool added;
            RRDENG_PAGE_PROVENANCE provenance = {.origin = RRDENG_PAGE_FAILED, .error = {.code = RRDENG_READ_PAYLOAD}};
            collision = pgc_page_add_and_acquire(main_cache, (PGC_ENTRY){
                .section = section, .metric_id = id, .start_time_s = middle,
                .end_time_s = fixture_time(0, 0, 170), .update_every_s = 1,
                .data = PGD_EMPTY, .custom_data = (uint8_t *)&provenance,
            }, &added);
            errors += !collision || !added;
        }
        if(!rrdeng_read_freeze_metric(metric, &promise, first, last) ||
           !rrdeng_reader_open(metric, &promise, first, last, &operation, &reader, &error)) errors++;
        while(reader && acquired < _countof(pages)) {
            bool refuse = exits[n] == RRDENG_READ_ACCOUNTING && acquired == 2;
            if(refuse) {
                account->armed = true;
                account->fault_kind = RRDENG_READ_MEMORY_WORKSPACE;
                account->mode = READ_TEST_REFUSE_ACQUIRE;
            }
            RRDENG_DEMAND_STATUS status = rrdeng_reader_window_next(reader, first, &operation, &pages[acquired], &error);
            account->armed = false;
            account->mode = READ_TEST_ACCEPT;
            if(refuse) {
                errors += status != RRDENG_DEMAND_ERROR || error.code != exits[n];
                break;
            }
            if(status != RRDENG_DEMAND_READY) { errors++; break; }
            acquired++;
        }
        if(acquired == _countof(pages)) {
            if(collision_case && collision) {
                errors += !pgc_page_to_clean_evict_or_release(main_cache, collision);
                collision = NULL;
                errors += account->current[RRDENG_READ_MEMORY_PAGE] != pgd_memory_footprint(pages[1].data);
                errors += account->current[RRDENG_READ_MEMORY_BORROWED] !=
                    (uint64_t)pgd_memory_footprint(pages[0].data) + pgd_memory_footprint(pages[2].data);
            }
            for(size_t i = 0; i < acquired; i++)
                errors += !fixture_pin_state(section, id, pages[i].first, !collision_case || i != 1);
            time_t from = first + 2, until = pages[2].first + 1, expected = from;
            errors += !rrdeng_reader_window_visit(reader, from, until, fixture_window_point, &expected, &operation, &error);
            errors += expected != until + 1;
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            errors += !rrdeng_reader_point(reader, 0, &point, &operation, &error) || point.end_time_s != pages[2].first;
            if(exits[n] == RRDENG_READ_OK) {
                WINDOW_POLL_TEST probe = {0};
                RRDENG_READ_OPERATION counting = {.context = &probe, .poll = fixture_window_poll};
                errors += !rrdeng_reader_window_visit(reader, from, until, fixture_window_count, &probe, &counting, &error);
                errors += probe.points != (size_t)(until - from + 1) || probe.polls > acquired + 1;
                // Every consumed position drops out of replay immediately. The pin
                // survives through the last eligible slot and no further.
                for(time_t t = from; t <= pages[0].last; t++) {
                    rrdeng_reader_window_trim(reader, t);
                    errors += rrdeng_reader_window_reached(reader, t - 1);
                    errors += !rrdeng_reader_window_reached(reader, t);
                    errors += !fixture_pin_state(section, id, pages[0].first, true);
                }
                rrdeng_reader_window_trim(reader, pages[0].last + 1);
                errors += !fixture_pin_state(section, id, pages[0].first, false);
                rrdeng_reader_window_trim(reader, pages[1].first);
                errors += !fixture_pin_state(section, id, pages[1].first, !collision_case);
                expected = pages[1].first;
                errors += !rrdeng_reader_window_visit(reader, expected, until, fixture_window_point, &expected, &operation, &error);
                errors += expected != until + 1;
                // Cancellation during the final page must discard even a visitor-limited batch.
                probe = (WINDOW_POLL_TEST){.cancel_at = 3, .stop_at = collision_case ? 0 : 5};
                time_t end = pages[1].first + 7;
                errors += rrdeng_reader_window_visit(reader, pages[1].first, end, fixture_window_count, &probe, &counting, &error);
                errors += error.code != RRDENG_READ_CANCELLED || probe.points != (probe.stop_at ? probe.stop_at : 8);
                rrdeng_reader_window_trim(reader, pages[2].last + 1);
                errors += !fixture_pin_state(section, id, pages[2].first, false);
            }
            else {
                if(exits[n] == RRDENG_READ_CANCELLED)
                    __atomic_store_n(&account->cancelled, true, __ATOMIC_RELEASE);
                else
                    __atomic_store_n(&promise.expired, true, __ATOMIC_RELEASE);
                errors += rrdeng_reader_window_visit(reader, from, until, fixture_window_point, &expected, &operation, &error);
                errors += error.code != exits[n];
            }
        }
        rrdeng_reader_close(reader, &operation);
        rrdeng_read_unfreeze_metric(&promise);
        if(collision) pgc_page_release(main_cache, collision);
        read_test_drain(account);
        __atomic_store_n(&account->cancelled, false, __ATOMIC_RELEASE);
        for(size_t i = 0; i < acquired; i++)
            errors += !fixture_pin_state(section, id, pages[i].first, false);
    }
    mrg_metric_release(main_mrg, metric);
    fixture_json("{\"retained_window\":true,\"exit_cases\":%zu,\"errors\":%d}\n", _countof(exits), errors);
    return errors;
}

static uint64_t fixture_memory(READ_TEST_ACCOUNT *account, RRDENG_READ_MEMORY_KIND kind) {
    netdata_mutex_lock(&account->lock);
    uint64_t bytes = account->current[kind];
    netdata_mutex_unlock(&account->lock);
    return bytes;
}

static int fixture_reader_anchor_window(struct rrdengine_instance *ctx, READ_TEST_ACCOUNT *account) {
    nd_uuid_t uuid;
    fixture_uuid(0, &uuid);
    Word_t section = (Word_t)ctx;
    METRIC *metric = mrg_metric_get_and_acquire_by_uuid(main_mrg, &uuid, section);
    if(!metric) return 1;
    Word_t id = mrg_metric_id(main_mrg, metric);
    time_t first = fixture_time(0, 0, 1), last = fixture_time(0, 0, FIXTURE_POINTS);
    RRDENG_READ_OPERATION operation = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    RRDENG_READ_ERROR error = {0};
    RRDENG_READER *reader = NULL;
    int errors = 0;
    for(unsigned replacement = 0; replacement < 2; replacement++) {
        RRDENG_DEMAND_PAGE pages[3] = {0};
        size_t acquired = 0;
        if(!rrdeng_reader_open(metric, NULL, first, last, &operation, &reader, &error)) {
            errors++;
            break;
        }
        rrdeng_reader_window_anchor_pins(reader);
        while(acquired < _countof(pages) &&
              rrdeng_reader_window_next(reader, first, &operation, &pages[acquired], &error) == RRDENG_DEMAND_READY)
            acquired++;
        PGC_PAGE *collision = NULL;
        if(acquired == _countof(pages)) {
            errors += !fixture_pin_state(section, id, pages[0].first, true);
            errors += !fixture_pin_state(section, id, pages[2].first, true);
            PGC_PAGE *middle = pgc_page_get_and_acquire(main_cache, section, id, pages[1].first, PGC_SEARCH_EXACT);
            uint8_t type = 0;
            if(middle) {
                RRDENG_PAGE_PROVENANCE *provenance = pgc_page_custom_data(main_cache, middle);
                rrdeng_page_provenance_lock(provenance);
                RRDENG_PAGE_LOCATION location = rrdeng_page_provenance_location(provenance);
                type = pgd_type(pgc_page_data(middle));
                rrdeng_page_provenance_unlock(provenance);
                errors += !location.bytes || !pgc_page_to_clean_evict_or_release(main_cache, middle);
                if(location.bytes)
                    errors += fixture_evict_clean(extent_cache, section, location.file, location.block);
            }
            else
                errors++;
            if(replacement && middle) {
                size_t entries = pages[1].entries;
                PGD *writer = pgd_create(type, (uint32_t)entries);
                for(size_t i = 0; i < entries; i++) {
                    usec_t time = (usec_t)(pages[1].first + (time_t)i) * USEC_PER_SEC;
                    pgd_append_point(writer, time, 19, 19, 19, 1, 0, SN_FLAG_NOT_ANOMALOUS, i);
                }
                PGD *backing = writer;
                if(pgd_type(writer) != type || !pgd_slots_used(writer)) errors++;
                RRDENG_PAGE_PROVENANCE provenance = {
                    .origin = RRDENG_PAGE_LOADED, .first = pages[1].first, .last = pages[1].last,
                    .cadence = pages[1].cadence, .entries = (uint32_t)entries,
                };
                bool added = false;
                collision = pgc_page_add_and_acquire(main_cache, (PGC_ENTRY){
                    .section = section, .metric_id = id, .start_time_s = pages[1].first,
                    .end_time_s = pages[1].last, .update_every_s = pages[1].cadence,
                    .size = pgd_memory_footprint(backing), .data = backing,
                    .custom_data = (uint8_t *)&provenance,
                }, &added);
                if(!added) pgd_free(backing);
                errors += !collision || !added;
            }
            time_t expected = first + 2, until = pages[2].first + 1;
            time_t clipped = pages[1].first + 1;
            errors += !rrdeng_reader_window_begin(reader, expected, clipped, &operation, &error);
            while(expected <= until) {
                STORAGE_POINT point = STORAGE_POINT_UNSET;
                if(expected == clipped + 1) {
                    errors += rrdeng_reader_window_read(reader, &point, &operation, &error) != RRDENG_DEMAND_END;
                    if(!collision) errors += !fixture_pin_state(section, id, pages[1].first, false);
                    errors += !rrdeng_reader_window_extend(reader, until, &error);
                }
                if(rrdeng_reader_window_read(reader, &point, &operation, &error) != RRDENG_DEMAND_READY ||
                   !fixture_window_point(&expected, &point)) {
                    errors++;
                    break;
                }
            }
            rrdeng_reader_window_reset(reader);
            if(!collision) errors += !fixture_pin_state(section, id, pages[1].first, false);
            if(!replacement) {
                rrdeng_reader_window_trim(reader, pages[0].last);
                errors += rrdeng_reader_window_reached(reader, pages[0].last - 1);
                errors += !rrdeng_reader_window_reached(reader, pages[0].last);
                errors += !fixture_pin_state(section, id, pages[0].first, true);
                rrdeng_reader_window_trim(reader, pages[0].last + 1);
                errors += !fixture_pin_state(section, id, pages[0].first, false);
            }
            time_t lower = pages[1].first + 2;
            errors += !rrdeng_reader_window_release(reader, lower, &operation, &error);
            errors += !fixture_pin_state(section, id, pages[0].first, false);
            __atomic_store_n(&account->cancelled, true, __ATOMIC_RELEASE);
            errors += rrdeng_reader_window_begin(reader, lower, until, &operation, &error) ||
                      error.code != RRDENG_READ_CANCELLED;
            __atomic_store_n(&account->cancelled, false, __ATOMIC_RELEASE);
        }
        else
            errors++;
        rrdeng_reader_close(reader, &operation);
        reader = NULL;
        read_test_drain(account);
        if(collision) errors += !pgc_page_to_clean_evict_or_release(main_cache, collision);
        errors += fixture_memory(account, RRDENG_READ_MEMORY_BORROWED) != 0 ||
                  fixture_memory(account, RRDENG_READ_MEMORY_PAGE) != 0;
    }
    mrg_metric_release(main_mrg, metric);
    fixture_json("{\"anchor_window\":true,\"errors\":%d}\n", errors);
    return errors;
}

static int fixture_shared_pin(struct rrdengine_instance *ctx, METRIC *metric, bool private,
                              const RRDENG_READ_OPERATION *op, READ_TEST_ACCOUNT *account) {
    time_t first = fixture_time(0, 0, 65), last = fixture_time(0, 0, 170);
    Word_t id = mrg_metric_id(main_mrg, metric);
    int errors = 0;
    PGC_PAGE *collision = NULL;
    if(private) {
        errors += fixture_evict_clean(main_cache, (Word_t)ctx, id, first);
        RRDENG_PAGE_PROVENANCE provenance = {.origin = RRDENG_PAGE_FAILED, .error = {.code = RRDENG_READ_PAYLOAD}};
        bool added = false;
        collision = pgc_page_add_and_acquire(main_cache, (PGC_ENTRY){
            .section = (Word_t)ctx, .metric_id = id, .start_time_s = first, .end_time_s = last,
            .update_every_s = 1, .data = PGD_EMPTY, .custom_data = (uint8_t *)&provenance,
        }, &added);
        errors += !collision || !added;
    }
    RRDENG_READER *readers[2] = {0};
    RRDENG_DEMAND_PAGE pages[2] = {0};
    RRDENG_READ_ERROR err;
    for(size_t i = 0; i < _countof(readers); i++)
        errors += !rrdeng_reader_open(metric, NULL, first, last, op, &readers[i], &err) ||
            rrdeng_reader_window_next(readers[i], first, op, &pages[i], &err) != RRDENG_DEMAND_READY;
    RRDENG_READ_MEMORY_KIND kind = private ? RRDENG_READ_MEMORY_PAGE : RRDENG_READ_MEMORY_BORROWED;
    uint64_t both = fixture_memory(account, kind);
    if(pages[0].data && pages[1].data) {
        errors += (pages[0].data == pages[1].data) == private;
        errors += both != (uint64_t)pgd_memory_footprint(pages[0].data) + pgd_memory_footprint(pages[1].data);
    }
    rrdeng_reader_close(readers[0], op);
    uint64_t one = fixture_memory(account, kind);
    if(pages[1].data) {
        STORAGE_POINT point = STORAGE_POINT_UNSET;
        errors += one != pgd_memory_footprint(pages[1].data) ||
            !rrdeng_reader_window_begin(readers[1], first + 1, last, op, &err) ||
            rrdeng_reader_window_read(readers[1], &point, op, &err) != RRDENG_DEMAND_READY ||
            point.end_time_s != first + 1 || point.sum != 2 || point.counter != 132;
    }
    rrdeng_reader_close(readers[1], op);
    read_test_drain(account);
    if(collision) errors += !pgc_page_to_clean_evict_or_release(main_cache, collision);
    fixture_json("{\"same_page_readers\":\"%s\",\"both\":%" PRIu64 ",\"one\":%" PRIu64
                 ",\"after_close\":%" PRIu64 ",\"errors\":%d}\n",
                 private ? "private" : "shared", both, one, fixture_memory(account, kind), errors);
    return errors;
}

static int fixture_compact_pages(struct rrdengine_instance *ctx, READ_TEST_ACCOUNT *account) {
    nd_uuid_t uuid;
    fixture_uuid(0, &uuid);
    METRIC *metric = mrg_metric_get_and_acquire_by_uuid(main_mrg, &uuid, (Word_t)ctx);
    if(!metric) return 1;
    time_t first = fixture_time(0, 0, 1), last = fixture_time(0, 0, FIXTURE_POINTS);
    RRDENG_READ_OPERATION op = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    read_test_drain(account);
    struct page_details *worker = pdc_demand_page(&op, false);
    if(!worker) { mrg_metric_release(main_mrg, metric); return 1; }
    uint64_t full = fixture_memory(account, RRDENG_READ_MEMORY_WORKSPACE);
    pdc_release_page_details(worker);
    uint64_t bytes[4] = {0};
    int errors = 0;
    for(unsigned pass = 0; pass < 2; pass++) {
        // Warm the actual codec's three pages before measuring metadata alone.
        RRDENG_READER *reader = NULL;
        RRDENG_READ_ERROR err;
        if(!rrdeng_reader_open(metric, NULL, first, last, &op, &reader, &err)) { errors++; break; }
        bytes[0] = fixture_memory(account, RRDENG_READ_MEMORY_WORKSPACE);
        for(size_t n = 1; n < _countof(bytes); n++) {
            RRDENG_DEMAND_PAGE page;
            if(rrdeng_reader_window_next(reader, first, &op, &page, &err) != RRDENG_DEMAND_READY) { errors++; break; }
            bytes[n] = fixture_memory(account, RRDENG_READ_MEMORY_WORKSPACE);
            if(n == 3) errors += page.last != last;
        }
        rrdeng_reader_close(reader, &op);
        read_test_drain(account);
    }
    uint64_t record = bytes[1] - bytes[0];
    errors += !record || record >= full;
    for(size_t n = 2; n < _countof(bytes); n++) errors += bytes[n] != bytes[0] + n * record;
    fixture_json("{\"retained_page_workspace\":true,\"worker\":%" PRIu64 ",\"reader\":%" PRIu64
                 ",\"one\":%" PRIu64 ",\"two\":%" PRIu64 ",\"three\":%" PRIu64 ",\"errors\":%d}\n",
                 full, bytes[0], bytes[1], bytes[2], bytes[3], errors);
    errors += fixture_shared_pin(ctx, metric, false, &op, account);
    errors += fixture_shared_pin(ctx, metric, true, &op, account);
    mrg_metric_release(main_mrg, metric);
    return errors;
}

static bool fixture_overlap_point(void *data, const STORAGE_POINT *point) {
    time_t *expected = data;
    if(point->end_time_s != *expected || point->sum != (point->end_time_s <= FIXTURE_START + 8 ? 4 : 9))
        return false;
    ++*expected;
    return true;
}

static int fixture_window_overlap(struct rrdengine_instance *ctx, READ_TEST_ACCOUNT *account) {
    nd_uuid_t uuid;
    fixture_uuid(901, &uuid);
    bool added;
    const time_t first = FIXTURE_START + 1, last = FIXTURE_START + 12;
    METRIC *metric = mrg_metric_add_and_acquire(main_mrg, (MRG_ENTRY){
        .uuid = &uuid, .section = (Word_t)ctx, .first_time_s = first, .last_time_s = last, .latest_update_every_s = 1,
    }, &added);
    if(!metric) return 1;
    int errors = 0;
    Word_t id = mrg_metric_id(main_mrg, metric);
    for(unsigned n = 0; n < 2; n++) {
        time_t start = first + n * 4;
        PGD *pg = pgd_create(RRDENG_PAGE_TYPE_ARRAY_32BIT, 8);
        double value = n ? 9 : 4;
        for(unsigned i = 0; i < 8; i++)
            pgd_append_point(pg, (usec_t)(start + i) * USEC_PER_SEC, value, value, value, 1, 0, SN_FLAG_NOT_ANOMALOUS, i);
        RRDENG_PAGE_PROVENANCE provenance = {.origin = RRDENG_PAGE_COLLECTED};
        PGC_PAGE *entry = pgc_page_add_and_acquire(main_cache, (PGC_ENTRY){
            .section = (Word_t)ctx, .metric_id = id, .start_time_s = start, .end_time_s = start + 7,
            .update_every_s = 1, .data = pg, .size = pgd_memory_footprint(pg), .custom_data = (uint8_t *)&provenance,
        }, &added);
        if(!added) { pgd_free(pg); errors++; }
        if(entry) pgc_page_release(main_cache, entry);
        else errors++;
    }
    RRDENG_READ_OPERATION op = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    RRDENG_READ_ERROR error;
    RRDENG_READER *reader = NULL;
    if(!rrdeng_reader_open(metric, NULL, first, last, &op, &reader, &error)) errors++;
    if(reader) {
        RRDENG_DEMAND_PAGE page;
        errors += rrdeng_reader_window_next(reader, first, &op, &page, &error) != RRDENG_DEMAND_READY || page.first != first;
        errors += rrdeng_reader_work(reader).main_lookups != 1;
        errors += rrdeng_reader_window_next(reader, first, &op, &page, &error) != RRDENG_DEMAND_READY || page.first != first + 4;
        time_t expected = first;
        errors += !rrdeng_reader_window_visit(reader, first, last, fixture_overlap_point, &expected, &op, &error) || expected != last + 1;
        // A replay over overlapping retained pages never re-delivers an already delivered time.
        errors += !rrdeng_reader_window_begin(reader, first, last, &op, &error);
        time_t previous = first - 1;
        unsigned replayed = 0;
        for(;;) {
            STORAGE_POINT replayed_point = STORAGE_POINT_UNSET;
            RRDENG_DEMAND_STATUS replay_status = rrdeng_reader_window_read(reader, &replayed_point, &op, &error);
            if(replay_status == RRDENG_DEMAND_END) break;
            if(replay_status != RRDENG_DEMAND_READY) { errors++; break; }
            errors += replayed_point.end_time_s <= previous;
            previous = replayed_point.end_time_s;
            replayed++;
        }
        errors += replayed != (unsigned)(last - first + 1);
        rrdeng_reader_window_trim(reader, first + 8);
        expected = first + 8;
        errors += !rrdeng_reader_window_visit(reader, expected, last, fixture_overlap_point, &expected, &op, &error) || expected != last + 1;
        errors += !rrdeng_reader_window_release(reader, first + 4, &op, &error);
        errors += rrdeng_reader_window_begin(reader, first + 4, last, &op, &error) || error.code != RRDENG_READ_DESCRIPTOR;
        rrdeng_reader_close(reader, &op);
    }
    read_test_drain(account);
    for(unsigned n = 0; n < 2; n++) errors += fixture_evict_clean(main_cache, (Word_t)ctx, id, first + n * 4);
    mrg_metric_release(main_mrg, metric);

    // A gap whose stale marker lies beyond the first replay bound stays retained until a larger bound reaches it.
    nd_uuid_t gap_uuid;
    fixture_uuid(902, &gap_uuid);
    METRIC *gap_metric = mrg_metric_add_and_acquire(main_mrg, (MRG_ENTRY){
        .uuid = &gap_uuid, .section = (Word_t)ctx, .first_time_s = first, .last_time_s = last,
        .latest_update_every_s = 1,
    }, &added);
    if(!gap_metric) return errors + 1;
    Word_t gap_id = mrg_metric_id(main_mrg, gap_metric);
    const time_t starts[] = {first, first + 8};
    for(unsigned n = 0; n < 2; n++) {
        time_t start = starts[n];
        PGD *pg = pgd_create(RRDENG_PAGE_TYPE_ARRAY_32BIT, 4);
        for(unsigned i = 0; i < 4; i++)
            pgd_append_point(pg, (usec_t)(start + i) * USEC_PER_SEC, 4, 4, 4, 1, 0, SN_FLAG_NOT_ANOMALOUS, i);
        RRDENG_PAGE_PROVENANCE provenance = {.origin = RRDENG_PAGE_COLLECTED};
        PGC_PAGE *entry = pgc_page_add_and_acquire(main_cache, (PGC_ENTRY){
            .section = (Word_t)ctx, .metric_id = gap_id, .start_time_s = start, .end_time_s = start + 3,
            .update_every_s = 1, .data = pg, .size = pgd_memory_footprint(pg), .custom_data = (uint8_t *)&provenance,
        }, &added);
        if(!added) { pgd_free(pg); errors++; }
        if(entry) pgc_page_release(main_cache, entry);
        else errors++;
    }
    RRDENG_READER *boundary_reader = NULL;
    RRDENG_READ_ERROR boundary_error = {0};
    if(!rrdeng_reader_open(gap_metric, NULL, first, last, &op, &boundary_reader, &boundary_error)) errors++;
    if(boundary_reader) {
        RRDENG_DEMAND_PAGE boundary_page;
        errors += rrdeng_reader_window_next(boundary_reader, first, &op, &boundary_page, &boundary_error) != RRDENG_DEMAND_READY;
        time_t from = first + 4;
        errors += !rrdeng_reader_window_release(boundary_reader, from, &op, &boundary_error);
        errors += !rrdeng_reader_window_begin(boundary_reader, from, from, &op, &boundary_error);
        STORAGE_POINT boundary_point = STORAGE_POINT_UNSET;
        errors += rrdeng_reader_window_read(boundary_reader, &boundary_point, &op, &boundary_error) != RRDENG_DEMAND_READY ||
            !isnan(boundary_point.sum) || boundary_point.end_time_s != from;
        errors += rrdeng_reader_window_read(boundary_reader, &boundary_point, &op, &boundary_error) != RRDENG_DEMAND_END;
        rrdeng_reader_close(boundary_reader, &op);
    }
    RRDENG_READER *gap_reader = NULL;
    if(!rrdeng_reader_open(gap_metric, NULL, first, last, &op, &gap_reader, &error)) errors++;
    if(gap_reader) {
        RRDENG_DEMAND_PAGE page;
        while(rrdeng_reader_window_next(gap_reader, first, &op, &page, &error) == RRDENG_DEMAND_READY ||
              rrdeng_reader_window_next(gap_reader, first, &op, &page, &error) == RRDENG_DEMAND_GAP) {
            if(page.last >= last) break;
        }
        errors += !rrdeng_reader_window_begin(gap_reader, first, first + 3, &op, &error);
        unsigned bounded = 0;
        for(;;) {
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            RRDENG_DEMAND_STATUS status = rrdeng_reader_window_read(gap_reader, &point, &op, &error);
            if(status == RRDENG_DEMAND_END) break;
            if(status != RRDENG_DEMAND_READY) { errors++; break; }
            bounded++;
        }
        errors += bounded != 4;
        errors += !rrdeng_reader_window_extend(gap_reader, last, &error);
        bool marker_seen = false;
        time_t last_delivered = first + 3;
        for(;;) {
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            RRDENG_DEMAND_STATUS status = rrdeng_reader_window_read(gap_reader, &point, &op, &error);
            if(status == RRDENG_DEMAND_END) break;
            if(status != RRDENG_DEMAND_READY) { errors++; break; }
            if(isnan(point.sum)) marker_seen = true;
            errors += point.end_time_s <= last_delivered;
            last_delivered = point.end_time_s;
        }
        errors += !marker_seen;
        rrdeng_reader_close(gap_reader, &op);
    }
    read_test_drain(account);
    for(unsigned n = 0; n < 2; n++) errors += fixture_evict_clean(main_cache, (Word_t)ctx, gap_id, starts[n]);
    mrg_metric_release(main_mrg, gap_metric);
    fixture_json("{\"window_overlap\":true,\"errors\":%d}\n", errors);
    return errors;
}

static int fixture_reader_failures(struct rrdengine_instance *ctx, READ_TEST_ACCOUNT *account) {
    nd_uuid_t uuid;
    fixture_uuid(0, &uuid);
    METRIC *metric = mrg_metric_get_and_acquire_by_uuid(main_mrg, &uuid, (Word_t)ctx);
    if(!metric) return 1;
    RRDENG_READ_OPERATION operation = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    RRDENG_READER *reader = NULL;
    RRDENG_READ_ERROR error;
    RRDENG_DEMAND_PAGE geometry;
    int errors = 0;
    if(!rrdeng_reader_open(metric, NULL, fixture_time(0, 0, 1), fixture_time(0, 0, 64),
                          &operation, &reader, &error) ||
       rrdeng_reader_acquire(reader, fixture_time(0, 0, 1), &operation, &geometry, &error) != RRDENG_DEMAND_READY)
        errors++;
    rrdeng_reader_close(reader, &operation);
    read_test_drain(account);
    struct extent_io_data extent = {0};
    PGC_PAGE *descriptor = !errors ? pgc_page_get_and_acquire(open_cache, (Word_t)ctx,
        mrg_metric_id(main_mrg, metric), geometry.first, PGC_SEARCH_EXACT) : NULL;
    if(descriptor) {
        extent = *(struct extent_io_data *)pgc_page_custom_data(open_cache, descriptor);
        pgc_page_release(open_cache, descriptor);
    }
    else errors++;
    const READ_TEST_CASE cases[] = {
        {.name = "warm-success"},
        {.name = "cancel-before-open", .before_open = true, .expected = RRDENG_READ_CANCELLED},
        {.name = "refuse-open", .before_open = true, .mode = READ_TEST_REFUSE_ACQUIRE,
         .kind = RRDENG_READ_MEMORY_WORKSPACE, .expected = RRDENG_READ_ACCOUNTING},
        {.name = "refuse-partial-page", .cold = true, .mode = READ_TEST_REFUSE_ACQUIRE,
         .kind = RRDENG_READ_MEMORY_PAGE, .expected = RRDENG_READ_ACCOUNTING},
        {.name = "refuse-warm-view", .mode = READ_TEST_REFUSE_ACQUIRE, .positive_acquisition = true,
         .kind = RRDENG_READ_MEMORY_BORROWED, .expected = RRDENG_READ_ACCOUNTING},
        {.name = "cancel-point", .cancel_point = true, .expected = RRDENG_READ_CANCELLED},
        {.name = "cold-success", .cold = true},
        {.name = "refuse-cold-routing", .cold = true, .mode = READ_TEST_REFUSE_GROWTH,
         .kind = RRDENG_READ_MEMORY_WORKSPACE, .expected = RRDENG_READ_ACCOUNTING},
        {.name = "refuse-worker-view", .cold = true, .mode = READ_TEST_REFUSE_GROWTH,
         .kind = RRDENG_READ_MEMORY_BORROWED, .expected = RRDENG_READ_ACCOUNTING},
        {.name = "cancel-worker-view", .cold = true, .mode = READ_TEST_CANCEL_GROWTH,
         .kind = RRDENG_READ_MEMORY_BORROWED, .expected = RRDENG_READ_CANCELLED},
        {.name = "private-collision-success", .cold = true, .collision = true},
        {.name = "private-refusal-precedes-cancel", .cold = true, .collision = true,
         .mode = READ_TEST_REFUSE_AND_CANCEL_GROWTH, .kind = RRDENG_READ_MEMORY_PAGE,
         .expected = RRDENG_READ_ACCOUNTING},
        {.name = "refuse-first-replay", .first_replay = true, .mode = READ_TEST_REFUSE_GROWTH,
         .kind = RRDENG_READ_MEMORY_WORKSPACE, .expected = RRDENG_READ_ACCOUNTING},
    };
    // Measure the allocator's real worker-control size in this build.
    if(!errors) {
        PDC *control = pdc_create(metric, geometry.first, geometry.last, STORAGE_PRIORITY_NORMAL, &operation, &error);
        if(control) {
            account->disk_control_bytes = account->current[RRDENG_READ_MEMORY_WORKSPACE];
            pdc_release_and_destroy_if_unreferenced(control, false, false);
            read_test_drain(account);
        }
        errors += !account->disk_control_bytes;
    }
    if(!errors)
        for(size_t i = 0; i < _countof(cases); i++)
            errors += fixture_failure_case(ctx, metric, geometry, extent, &cases[i], account);
    account->disk_control_bytes = 0;
    mrg_metric_release(main_mrg, metric);
    return errors;
}

static struct rrdengine_datafile *fixture_index_last(struct rrdengine_instance *ctx) {
    pgc_flush_all_hot_and_dirty_pages(main_cache, (Word_t)ctx);
    netdata_rwlock_rdlock(&ctx->datafiles.rwlock);
    struct rrdengine_datafile *file = get_last_ctx_datafile(ctx, true);
    bool acquired = file && datafile_acquire(file, DATAFILE_ACQUIRE_PAGE_DETAILS);
    netdata_rwlock_rdunlock(&ctx->datafiles.rwlock);
    if(!acquired) return NULL;
    bool ready;
    usec_t until = now_monotonic_usec() + 5 * USEC_PER_SEC;
    do {
        spinlock_lock(&file->writers.spinlock);
        ready = !file->writers.running && !file->writers.flushed_to_open_running;
        spinlock_unlock(&file->writers.spinlock);
        if(!ready) sleep_usec(USEC_PER_MS);
    } while(!ready && now_monotonic_usec() < until);
    if(ready) {
        pgc_open_cache_to_journal_v2(open_cache, (Word_t)ctx, file->fileno, ctx->config.page_type,
                                   journalfile_migrate_to_v2_callback, file->journalfile, true);
        if(journalfile_v2_data_available(file->journalfile)) return file;
    }
    datafile_release(file, DATAFILE_ACQUIRE_PAGE_DETAILS);
    return NULL;
}

static int fixture_hot_anchor_window(struct rrdengine_instance *ctx, READ_TEST_ACCOUNT *account) {
    nd_uuid_t uuid;
    fixture_uuid(253, &uuid);
    Word_t section = (Word_t)ctx;
    METRIC *metric = mrg_metric_add_and_acquire(main_mrg, (MRG_ENTRY){.uuid = &uuid, .section = section}, NULL);
    if(!metric) return 1;
    STORAGE_COLLECT_HANDLE *collector = rrdeng_store_metric_init((STORAGE_METRIC_HANDLE *)metric, 1, NULL);
    if(!collector) {
        mrg_metric_release(main_mrg, metric);
        return 1;
    }

    time_t first = FIXTURE_START + 1000, last = first + 6;
    for(unsigned i = 0; i < 4; i++) {
        rrdeng_store_metric_next(collector, (usec_t)(first + i) * USEC_PER_SEC, 2, 2, 2, 1, 0,
                                SN_FLAG_NOT_ANOMALOUS | SP_FLAG_COUNTER_SOURCE);
        if(i == 1) rrdeng_store_metric_flush_current_page(collector);
    }
    RRDENG_READ_PROMISE promise;
    rrdeng_read_freeze_metric(metric, &promise, first, last);
    // Let this fixture move the upper bound as the collection appends the following page.
    promise.last = last;
    RRDENG_READ_ERROR error = {0};
    RRDENG_READ_OPERATION operation = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
    RRDENG_READER *reader = NULL;
    RRDENG_DEMAND_PAGE page = {0};
    int errors = !rrdeng_reader_open(metric, &promise, first, last, &operation, &reader, &error);
    if(reader) {
        rrdeng_reader_window_anchor_pins(reader);
        errors += rrdeng_reader_window_next(reader, first, &operation, &page, &error) != RRDENG_DEMAND_READY ||
                  page.first != first || page.last != first + 1;
        errors += rrdeng_reader_window_next(reader, first, &operation, &page, &error) != RRDENG_DEMAND_READY ||
                  page.first != first + 2 || page.last != first + 3;
    }
    Word_t id = mrg_metric_id(main_mrg, metric);
    PGC_PAGE *middle = pgc_page_get_and_acquire(main_cache, section, id, first + 2, PGC_SEARCH_EXACT);
    if(middle) {
        RRDENG_PAGE_PROVENANCE *provenance = pgc_page_custom_data(main_cache, middle);
        rrdeng_page_provenance_lock(provenance);
        errors += provenance->origin != RRDENG_PAGE_COLLECTED || !provenance->ticket || provenance->extent_bytes;
        rrdeng_page_provenance_unlock(provenance);
        pgc_page_release(main_cache, middle);
    }
    else errors++;

    rrdeng_store_metric_flush_current_page(collector);
    for(unsigned i = 5; i <= 6; i++)
        rrdeng_store_metric_next(collector, (usec_t)(first + i) * USEC_PER_SEC, 2, 2, 2, 1, 0,
                                SN_FLAG_NOT_ANOMALOUS | SP_FLAG_COUNTER_SOURCE);
    rrdeng_store_metric_finalize(collector);
    struct rrdengine_datafile *file = fixture_index_last(ctx);
    if(file) datafile_release(file, DATAFILE_ACQUIRE_PAGE_DETAILS);
    else errors++;

    if(reader && !errors) {
        errors += rrdeng_reader_window_next(reader, first, &operation, &page, &error) != RRDENG_DEMAND_GAP ||
                  page.first != first + 4 || page.last != first + 4;
        errors += rrdeng_reader_window_next(reader, first, &operation, &page, &error) != RRDENG_DEMAND_READY ||
                  page.first != first + 5 || page.last != last;
        middle = pgc_page_get_and_acquire(main_cache, section, id, first + 2, PGC_SEARCH_EXACT);
        if(middle) {
            RRDENG_PAGE_PROVENANCE *provenance = pgc_page_custom_data(main_cache, middle);
            rrdeng_page_provenance_lock(provenance);
            RRDENG_PAGE_LOCATION location = rrdeng_page_provenance_location(provenance);
            rrdeng_page_provenance_unlock(provenance);
            errors += !location.bytes || !pgc_page_to_clean_evict_or_release(main_cache, middle);
            if(location.bytes) errors += fixture_evict_clean(extent_cache, section, location.file, location.block);
        }
        else errors++;
        errors += !rrdeng_reader_window_begin(reader, first + 2, last, &operation, &error);
        for(time_t expected = first + 2; !errors && expected <= last; expected++) {
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            errors += rrdeng_reader_window_read(reader, &point, &operation, &error) != RRDENG_DEMAND_READY ||
                      point.end_time_s != expected || (expected == first + 4 ? !isnan(point.sum) : point.sum != 2);
        }
        rrdeng_reader_window_reset(reader);
        errors += !rrdeng_reader_window_release(reader, last, &operation, &error);
        errors += !rrdeng_reader_window_begin(reader, last, last, &operation, &error);
        STORAGE_POINT point = STORAGE_POINT_UNSET;
        errors += rrdeng_reader_window_read(reader, &point, &operation, &error) != RRDENG_DEMAND_READY ||
                  point.end_time_s != last || point.sum != 2;
    }
    if(reader) rrdeng_reader_close(reader, &operation);
    rrdeng_read_unfreeze_metric(&promise);
    mrg_metric_release(main_mrg, metric);
    read_test_drain(account);
    fixture_json("{\"anchor_hot_window\":true,\"errors\":%d}\n", errors);
    return errors;
}

static int fixture_journal_order(struct rrdengine_instance *ctx, READ_TEST_ACCOUNT *account) {
    const time_t first[] = {FIXTURE_START + 200, FIXTURE_START + 100};
    const time_t last[] = {FIXTURE_START + 250, FIXTURE_START + 300};
    METRIC *target = NULL;
    unsigned expected_file = 0;
    int errors = 0;
    for(unsigned i = 0; !errors && i < 2; i++) {
        if(i && create_new_datafile_pair(ctx)) { errors++; break; }
        nd_uuid_t uuid;
        fixture_uuid(200 + i, &uuid);
        bool added;
        METRIC *metric = mrg_metric_add_and_acquire(main_mrg, (MRG_ENTRY){.uuid = &uuid, .section = (Word_t)ctx}, &added);
        if(!metric) { errors++; break; }
        STORAGE_COLLECT_HANDLE *collector = rrdeng_store_metric_init((STORAGE_METRIC_HANDLE *)metric, last[i] - first[i], NULL);
        if(!collector) { mrg_metric_release(main_mrg, metric); errors++; break; }
        rrdeng_store_metric_next(collector, (usec_t)first[i] * USEC_PER_SEC, 42, 42, 42, 1, 0,
                                SN_FLAG_NOT_ANOMALOUS | SP_FLAG_ORDINARY_SOURCE);
        rrdeng_store_metric_next(collector, (usec_t)last[i] * USEC_PER_SEC, 84, 84, 84, 1, 0,
                                SN_FLAG_NOT_ANOMALOUS | SP_FLAG_ORDINARY_SOURCE);
        rrdeng_store_metric_finalize(collector);
        if(i) target = metric;
        else mrg_metric_release(main_mrg, metric);
        struct rrdengine_datafile *file = fixture_index_last(ctx);
        if(!file) { errors++; break; }
        expected_file = file->fileno;
        datafile_release(file, DATAFILE_ACQUIRE_PAGE_DETAILS);
    }
    if(!errors) {
        for(unsigned checked = 0; checked < 2; checked++) {
            NJFV2IDX_FIND_STATE state = {
                .ctx = ctx, .wanted_start_time_s = first[1], .wanted_end_time_s = first[1], .checked = checked,
            };
            unsigned found = 0;
            int failed = 0;
            struct rrdengine_datafile *file;
            while((file = njfv2idx_find_and_acquire_j2_header(&state))) {
                found++;
                failed += file->fileno != expected_file;
                journalfile_v2_data_release(file->journalfile);
                datafile_release(file, DATAFILE_ACQUIRE_PAGE_DETAILS);
            }
            failed += state.failed || found != 1;
            errors += failed;
            fixture_json("{\"journal_order_case\":\"%s\",\"found\":%u,\"errors\":%d}\n",
                   checked ? "checked" : "unchecked", found, failed);
        }
        Word_t id = mrg_metric_id(main_mrg, target);
        int failed = fixture_evict_clean(main_cache, (Word_t)ctx, id, first[1]) +
                     fixture_evict_clean(open_cache, (Word_t)ctx, id, first[1]);
        RRDENG_READ_OPERATION operation = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
        RRDENG_READER *reader = NULL;
        RRDENG_READ_ERROR error;
        RRDENG_DEMAND_PAGE page;
        STORAGE_POINT point = STORAGE_POINT_UNSET;
        if(!failed) failed += !rrdeng_reader_open(target, NULL, first[1], first[1], &operation, &reader, &error);
        if(!failed) failed += rrdeng_reader_acquire(reader, first[1], &operation, &page, &error) != RRDENG_DEMAND_READY;
        if(!failed) failed += !rrdeng_reader_point(reader, 0, &point, &operation, &error);
        if(!failed) failed += point.end_time_s != first[1] || point.sum != 42;
        rrdeng_reader_close(reader, &operation);
        errors += failed;
        fixture_json("{\"journal_order_case\":\"demand\",\"errors\":%d}\n", failed);
    }
    if(target) mrg_metric_release(main_mrg, target);
    return errors;
}

static int fixture_journal_pages(struct rrdengine_instance *ctx, READ_TEST_ACCOUNT *account) {
    int errors = create_new_datafile_pair(ctx) != 0;
    unsigned checks = 0;
    nd_uuid_t uuid;
    fixture_uuid(202, &uuid);
    bool added;
    METRIC *metric = errors ? NULL : mrg_metric_add_and_acquire(main_mrg,
        (MRG_ENTRY){.uuid = &uuid, .section = (Word_t)ctx}, &added);
    if(!metric) errors++;
    for(unsigned i = 0; !errors && i < 4; i++) {
        STORAGE_COLLECT_HANDLE *collector = rrdeng_store_metric_init((STORAGE_METRIC_HANDLE *)metric, 10, NULL);
        if(!collector) { errors++; break; }
        rrdeng_store_metric_next(collector, (usec_t)(FIXTURE_START + 10 * (i + 1)) * USEC_PER_SEC,
                                100 + i, 100 + i, 100 + i, 1, 0, SN_FLAG_NOT_ANOMALOUS | SP_FLAG_ORDINARY_SOURCE);
        rrdeng_store_metric_finalize(collector);
    }
    struct rrdengine_datafile *file = errors ? NULL : fixture_index_last(ctx);
    if(!file) errors++;
    if(!errors) {
        struct journal_v2_header *header = journalfile_v2_data_acquire_checked(file->journalfile);
        if(!header) errors++;
        else {
            struct journal_metric_list entry = {0};
            bool bounded = header->metric_offset <= file->journalfile->mmap.size &&
                sizeof(entry) <= file->journalfile->mmap.size - header->metric_offset;
            if(bounded) memcpy(&entry, (uint8_t *)header + header->metric_offset, sizeof(entry));
            errors += !bounded || header->metric_count != 1 || entry.entries != 4 || !nd_uuid_eq(entry.uuid, uuid);
            journalfile_v2_data_release(file->journalfile);
        }
    }
    const unsigned requests[] = {5, 10, 15, 20, 25, 30, 35, 40, 45};
    for(unsigned n = 0; !errors && n < sizeof(requests) / sizeof(*requests); n++) {
        Word_t id = mrg_metric_id(main_mrg, metric);
        for(unsigned i = 1; i <= 4; i++) {
            errors += fixture_evict_clean(main_cache, (Word_t)ctx, id, FIXTURE_START + 10 * i);
            errors += fixture_evict_clean(open_cache, (Word_t)ctx, id, FIXTURE_START + 10 * i);
        }
        RRDENG_READ_OPERATION operation = {.context = account, .poll = read_test_poll, .acquire = read_test_acquire};
        RRDENG_READER *reader = NULL;
        RRDENG_READ_ERROR error;
        RRDENG_DEMAND_PAGE page;
        if(!errors) errors += !rrdeng_reader_open(metric, NULL, FIXTURE_START + requests[n], FIXTURE_START + 50,
                                                 &operation, &reader, &error);
        if(!errors) {
            RRDENG_DEMAND_STATUS status = rrdeng_reader_acquire(reader, FIXTURE_START + requests[n], &operation, &page, &error);
            unsigned selected = (requests[n] + 9) / 10;
            STORAGE_POINT point = STORAGE_POINT_UNSET;
            if(requests[n] > 40) errors += status != RRDENG_DEMAND_END;
            else {
                if(status == RRDENG_DEMAND_GAP) {
                    errors += page.first != FIXTURE_START + requests[n] || page.last != FIXTURE_START + 10 * selected - 1;
                    status = rrdeng_reader_acquire(reader, page.last + 1, &operation, &page, &error);
                }
                errors += status != RRDENG_DEMAND_READY;
                if(status == RRDENG_DEMAND_READY) {
                    errors += page.entries != 1 || page.first != FIXTURE_START + 10 * selected || page.last != page.first;
                    errors += !rrdeng_reader_point(reader, 0, &point, &operation, &error);
                    double expected = unpack_storage_number(pack_storage_number(99 + selected, SN_FLAG_NOT_ANOMALOUS));
                    errors += point.end_time_s != FIXTURE_START + 10 * selected || point.sum != expected;
                }
            }
            if(errors)
                fprintf(stderr, "journal page request %u: status %u, page [%lld,%lld]/%u, point %lld/%.17g, errors %d\n",
                        requests[n], status, (long long)page.first, (long long)page.last, page.entries,
                        (long long)point.end_time_s, point.sum, errors);
            checks++;
        }
        rrdeng_reader_close(reader, &operation);
    }
    if(!errors) {
        RRDENG_READ_PROMISE gap = {0}, hit = {0};
        errors += !rrdeng_read_freeze_metric(metric, &gap, FIXTURE_START + 25, FIXTURE_START + 29);
        errors += !rrdeng_read_freeze_metric(metric, &hit, FIXTURE_START + 25, FIXTURE_START + 30);
        // Expiration also records a file failure, so it must follow the successful reads.
        if(!errors) {
            rrdeng_read_expire_file(file);
            errors += !rrdeng_read_promise_valid(&gap) || rrdeng_read_promise_valid(&hit);
            RRDENG_READ_ERROR failure = {0};
            bool matches;
            // An empty interval in the damaged file cannot certify a promoted span.
            errors += rrdeng_read_check_cadence(&gap, FIXTURE_START + 25, FIXTURE_START + 29,
                                                false, NULL, &matches, &failure) ||
                      failure.code != RRDENG_READ_DESCRIPTOR || failure.file != file->fileno;
            checks += 3;
        }
        rrdeng_read_unfreeze_metric(&gap);
        rrdeng_read_unfreeze_metric(&hit);
    }
    if(file) datafile_release(file, DATAFILE_ACQUIRE_PAGE_DETAILS);
    if(metric) mrg_metric_release(main_mrg, metric);
    fixture_json("{\"journal_page_case\":\"selection-expiry\",\"checks\":%u,\"errors\":%d}\n", checks, errors);
    return errors;
}

static void census_interval(size_t request, const char *kind, time_t first, time_t last) {
    if(first <= last)
        fixture_json("{\"census\":%zu,\"kind\":\"%s\",\"first\":%" PRId64 ",\"last\":%" PRId64 "}\n",
               request, kind, (int64_t)first, (int64_t)last);
}

static int census_metric(size_t request, unsigned tier, struct rrdengine_instance *ctx,
                         nd_uuid_t *uuid, time_t first, time_t last) {
    METRIC *metric = ctx ? mrg_metric_get_and_acquire_by_uuid(main_mrg, uuid, (Word_t)ctx) : NULL;
    RRDENG_READER *reader = NULL;
    RRDENG_READ_ERROR error = {0};
    time_t retained_first = 0, retained_last = 0;
    uint64_t bytes = ctx ? __atomic_load_n(&ctx->stats.io_read_bytes, __ATOMIC_RELAXED) : 0;
    uint64_t reads = ctx ? __atomic_load_n(&ctx->stats.io_read_requests, __ATOMIC_RELAXED) : 0;
    if(metric) mrg_metric_get_retention(main_mrg, metric, &retained_first, &retained_last, NULL);
    if(!metric || retained_first <= 0 || retained_last < retained_first)
        census_interval(request, "unknown-retention", first, last);
    else {
        time_t minimum = MAX(first, retained_first), end = MIN(last, retained_last), no_endpoint = 0;
        census_interval(request, "outside-retention", first, MIN(last, retained_first - 1));
        if(minimum <= end && rrdeng_reader_open(metric, NULL, minimum, end, NULL, &reader, &error)) {
            while(minimum <= end) {
                RRDENG_DEMAND_PAGE page;
                RRDENG_DEMAND_STATUS status = rrdeng_reader_acquire(reader, minimum, NULL, &page, &error);
                if(status == RRDENG_DEMAND_ERROR || status == RRDENG_DEMAND_END) break;
                time_t until = MIN(page.last, end);
                if(until < minimum) {
                    error.code = RRDENG_READ_DESCRIPTOR;
                    break;
                }
                if(status == RRDENG_DEMAND_GAP) {
                    if(!no_endpoint) no_endpoint = minimum;
                }
                else {
                    time_t covered = minimum;
                    if(no_endpoint) {
                        // A coarse point at E covers (E - cadence, E], including across page boundaries.
                        covered = MAX(no_endpoint, page.first - (time_t)page.cadence + 1);
                        census_interval(request, "gap", no_endpoint, covered - 1);
                        no_endpoint = 0;
                    }
                    fixture_json("{\"census\":%zu,\"kind\":\"page\",\"first\":%" PRId64 ",\"last\":%" PRId64
                           ",\"page_first\":%" PRId64 ",\"page_last\":%" PRId64
                           ",\"cadence\":%u,\"format\":%u}\n", request, (int64_t)covered, (int64_t)until,
                           (int64_t)page.first, (int64_t)page.last, page.cadence, (unsigned)pgd_type(page.data));
                }
                minimum = until + 1;
            }
        }
        if(no_endpoint) census_interval(request, "no-page-endpoint", no_endpoint, minimum - 1);
        census_interval(request, error.code ? "read-failure" : "unknown-tail", minimum, end);
        if(last > retained_last) census_interval(request, "outside-retention", MAX(first, retained_last + 1), last);
    }
    rrdeng_reader_close(reader, NULL);
    if(metric) mrg_metric_release(main_mrg, metric);
    if(ctx) {
        bytes = __atomic_load_n(&ctx->stats.io_read_bytes, __ATOMIC_RELAXED) - bytes;
        reads = __atomic_load_n(&ctx->stats.io_read_requests, __ATOMIC_RELAXED) - reads;
    }
    fixture_json("{\"census\":%zu,\"kind\":\"summary\",\"tier\":%u,\"retained_first\":%" PRId64
           ",\"retained_last\":%" PRId64 ",\"tier_io_reads\":%" PRIu64 ",\"tier_io_bytes\":%" PRIu64
           ",\"error\":%u}\n", request, tier, (int64_t)retained_first, (int64_t)retained_last,
           reads, bytes, (unsigned)error.code);
    return error.code != 0;
}

static bool census_time(const char *token, time_t *out) {
    if(!token || *token < '0' || *token > '9') return false;
    errno = 0;
    char *end;
    uintmax_t value = strtoumax(token, &end, 10);
    if(errno || *end || !value || value >= (uintmax_t)nd_time_t_max()) return false;
    *out = (time_t)value;
    return true;
}

static int census_inputs(struct rrdengine_instance **contexts) {
    char line[160];
    size_t request = 0;
    int errors = 0;
    while(fgets(line, sizeof(line), stdin)) {
        ++request;
        if(!strchr(line, '\n') && !feof(stdin)) {
            fprintf(stderr, "Census request too long at line %zu.\n", request);
            return 1;
        }
        char *save = NULL;
        const char *sep = " \t\r\n";
        char *id = strtok_r(line, sep, &save), *tier = strtok_r(NULL, sep, &save);
        time_t first, last;
        nd_uuid_t uuid;
        if(!id || uuid_parse(id, uuid) || !tier || tier[0] < '0' || tier[0] >= '0' + RRD_STORAGE_TIERS ||
           tier[1] || !census_time(strtok_r(NULL, sep, &save), &first) ||
           !census_time(strtok_r(NULL, sep, &save), &last) || first > last || strtok_r(NULL, sep, &save)) {
            fprintf(stderr, "Invalid census request at line %zu (expected UUID tier first last).\n", request);
            return 1;
        }
        unsigned slot = (unsigned)(tier[0] - '0');
        errors += census_metric(request, slot, contexts[slot], &uuid, first, last);
    }
    return !request || errors || ferror(stdin) || fflush(stdout) != 0;
}

int promql_dbengine_storage_fixture(void) {
    const char *phase = getenv("PROMQL_STORAGE_FIXTURE_PHASE");
    const char *codec = getenv("PROMQL_STORAGE_FIXTURE_CODEC");
    bool journal_order = phase && !strcmp(phase, "journal-order");
    bool census = phase && !strcmp(phase, "census");
    if(!phase || (!journal_order && !census && strcmp(phase, "write") && strcmp(phase, "read") && strcmp(phase, "append")) ||
       !codec || (strcmp(codec, "array") && strcmp(codec, "gorilla"))) return 1;
    tier_page_type[0] = !strcmp(codec, "array") ? RRDENG_PAGE_TYPE_ARRAY_32BIT : RRDENG_PAGE_TYPE_GORILLA_32BIT;
    nd_profile.storage_tiers = RRD_STORAGE_TIERS;
    struct rrdengine_instance *contexts[RRD_STORAGE_TIERS] = {0};
    READ_TEST_ACCOUNT account = {0};
    netdata_mutex_init(&account.lock);
    fatal_assert(netdata_cond_init(&account.drained) == 0);
    int errors = 0;
    unsigned initialized = 0;
    for(unsigned tier = 0; tier < (journal_order ? 1 : RRD_STORAGE_TIERS); tier++) {
        char path[PATH_MAX];
        snprintfz(path, sizeof(path) - 1, "%s/storage-tier%u", netdata_configured_cache_dir, tier);
        if(census) {
            // Only open existing tier directories inside the private working copy.
            char resolved[PATH_MAX], cache[PATH_MAX];
            if(!realpath(path, resolved)) {
                if(errno == ENOENT && tier) break;
                errors++;
                break;
            }
            if(!realpath(netdata_configured_cache_dir, cache) ||
               strncmp(resolved, cache, strlen(cache)) || resolved[strlen(cache)] != '/') { errors++; break; }
        }
        if(rrdeng_init(NULL, path, census ? 0 : 128, tier, 0)) { errors++; break; }
        contexts[tier] = multidb_ctx[tier];
        initialized++;
        rrdeng_readiness_wait(contexts[tier]);
    }
    bool writing = !strcmp(phase, "write") || !strcmp(phase, "append");
    bool reading_fixture = !strcmp(phase, "read");
    unsigned last = !strcmp(phase, "append") ? FIXTURE_POINTS + 1 : FIXTURE_POINTS;
    if(!errors && journal_order) errors += fixture_journal_order(contexts[0], &account);
    if(!errors && journal_order) errors += fixture_journal_pages(contexts[0], &account);
    if(!errors && census) errors += census_inputs(contexts);
    if(!errors && (!strcmp(phase, "write") || reading_fixture))
        errors += fixture_metric_group(contexts[0], !reading_fixture, &account);
    for(unsigned tier = 0; !errors && !journal_order && !census && tier < initialized; tier++) {
        if(writing && !strcmp(phase, "write")) {
            RRDENG_READ_OPERATION operation = {.context = &account, .poll = read_test_poll, .acquire = read_test_acquire};
            errors += fixture_singletons_write(contexts[tier], &operation);
            read_test_drain(&account);
        }
        if(writing) errors += fixture_write(contexts[tier], tier, !strcmp(phase, "append") ? last : 1, last);
        for(unsigned metric = 0; !errors && metric < FIXTURE_METRICS; metric++)
            errors += fixture_read_metric(contexts[tier], tier, metric, last, &account);
    }
    if(!errors && reading_fixture)
        errors += fixture_singleton_geometry();
    if(!errors && reading_fixture)
        for(unsigned tier = 0; tier < initialized; tier++)
            errors += fixture_singletons_read(contexts[tier], tier, &account);
    if(!errors && reading_fixture)
        errors += fixture_reader_window(contexts[0], &account);
    if(!errors && reading_fixture)
        errors += fixture_reader_anchor_window(contexts[0], &account);
    if(!errors && reading_fixture)
        errors += fixture_window_overlap(contexts[0], &account);
    if(!errors && reading_fixture) {
        errors += fixture_reader_failures(contexts[0], &account);
        errors += promql_dbengine_collection_fixture();
        errors += fixture_compact_pages(contexts[0], &account);
        errors += fixture_hot_anchor_window(contexts[0], &account);
    }
    // Keep the static tier contexts live until their caches and retained file references are destroyed.
    bool saved_unittest = unittest_running;
    unittest_running = false;
    for(unsigned tier = 0; tier < initialized; tier++) {
        rrdeng_quiesce(contexts[tier]);
        errors += rrdeng_exit(contexts[tier]);
    }
    unittest_running = saved_unittest;
    if(initialized) {
        dbengine_shutdown();
        pgc_destroy(extent_cache, false);
        pgc_destroy(open_cache, false);
        pgc_destroy(main_cache, false);
        errors += !!mrg_destroy(main_mrg);
        for(unsigned tier = 0; tier < initialized; tier++) finalize_rrd_files(contexts[tier]);
    }
    netdata_mutex_lock(&account.lock);
    errors += !!(account.handles || account.current[0] || account.current[1] || account.current[2]);
    fixture_json("{\"storage_phase\":\"%s\",\"codec\":\"%s\",\"errors\":%d,\"lease_acquisitions\":%" PRIu64
           ",\"workspace_peak\":%" PRIu64 ",\"private_peak\":%" PRIu64 ",\"borrowed_peak\":%" PRIu64 "}\n",
           phase, codec, errors, account.acquisitions, account.peak[0], account.peak[1], account.peak[2]);
    netdata_mutex_unlock(&account.lock);
    netdata_cond_destroy(&account.drained);
    netdata_mutex_destroy(&account.lock);
    return errors != 0;
}

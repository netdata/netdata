// SPDX-License-Identifier: GPL-3.0-or-later

#include "demand.h"
#include "read-footprint.h"

typedef struct {
    PGDC decoder;
    struct page_details *owner;
    time_t first;
    uint32_t file;
    RRDENG_DEMAND_PAGE gap;
    bool valid, gap_valid;
} READER_SNAPSHOT;

typedef struct {
    PGDC decoder;
    struct page_details *owner;
    time_t first, last, floor, delivered;
    uint32_t file;
    RRDENG_DEMAND_PAGE gap;
    bool active, end, gap_valid, last_gap;
} READER_VIEW;

struct rrdeng_reader {
    METRIC *metric;
    struct page_details *front;
    PDC *request;
    const RRDENG_READ_PROMISE *promise;
    RRDENG_DEMAND_PAGE page;
    PGDC cursor;
    time_t first, last;
    RRDENG_READ_ERROR error;
    RRDENG_READ_LEASE allocation, borrowed;
    uint32_t verified_file, verified_page;
    RRDENG_READER_WORK work;
    struct page_details *oldest, *newest;
    time_t keep_from, scanned_to, front_floor;
    enum { READER_UNUSED, READER_DEMAND, READER_WINDOW } mode;
    bool window_end, owns_promise;
    READER_SNAPSHOT from;
    READER_VIEW *replay;
    RRDENG_DEMAND_PAGE pending_gap;
    bool pending_gap_valid;
    RRDENG_READ_PROMISE own_promise[];
};

typedef struct {
    time_t first, last;
    uint32_t cadence, block, bytes;
    struct rrdengine_datafile *file;
    PGC_PAGE *page;
} DEMAND_CANDIDATE;

typedef struct {
    uint32_t expected;
    time_t endpoint;
    bool seen, mismatch, covers_endpoint;
    bool measure, predecessor;
    uint32_t widest;
    time_t floor, cutoff;
} CADENCE_CHECK;

static void check_page_cadence(CADENCE_CHECK *check, time_t first, time_t last, uint32_t cadence) {
    if(check->measure) {
        if(!cadence) cadence = check->expected;  // The reader substitutes the metric interval for a legacy singleton.
        // An expired predecessor ends the search without widening the requested history.
        if(!check->endpoint || (int64_t)check->endpoint - last < cadence)
            check->widest = MAX(check->widest, cadence);
        time_t at = MIN(last, check->cutoff);
        if(at >= first && cadence && at - (at - first) % cadence >= check->floor)
            check->predecessor = true;
        return;
    }
    check->seen = true;
    check->mismatch = !cadence || cadence != check->expected;
    if(check->endpoint && !check->mismatch) {
        check->mismatch = (check->endpoint - first) % cadence != 0;
        if(first <= check->endpoint && check->endpoint <= last) check->covers_endpoint = true;
    }
}

bool rrdeng_read_promise_valid(const RRDENG_READ_PROMISE *promise) {
    return promise && !__atomic_load_n(&promise->expired, __ATOMIC_ACQUIRE);
}

void rrdeng_read_expire_metric_unsafe(METRIC *metric, time_t first, time_t last) {
    struct rrdengine_instance *ctx = (struct rrdengine_instance *)mrg_metric_section(main_mrg, metric);
    for(RRDENG_READ_PROMISE *p = ctx->read_promises.head; p; p = p->next)
        if(p->metric == metric && rrdeng_read_promise_overlaps(p, first, last))
            __atomic_store_n(&p->expired, true, __ATOMIC_RELEASE);
}

static bool journal_copy(struct rrdengine_journalfile *journal, size_t offset, void *out, size_t bytes) {
    if(offset > journal->mmap.size || bytes > journal->mmap.size - offset)
        return false;
    volatile bool copied = false;
    {
        PROTECTED_ACCESS_SETUP(journal->mmap.data, journal->mmap.size, "dbengine journal", "read");
        if(no_signal_received) {
            memcpy(out, (uint8_t *)journal->mmap.data + offset, bytes);
            copied = true;
        }
    }
    return copied;
}

static bool journal_metric(struct rrdengine_journalfile *journal, const struct journal_v2_header *header,
                            const nd_uuid_t uuid, struct journal_metric_list *metric, bool *found) {
    *found = false;
    size_t size = journal->mmap.size;
    if(header->magic != JOURVAL_V2_MAGIC || header->metric_offset > size ||
       header->metric_count > (size - header->metric_offset) / sizeof(*metric))
        return false;
    if(!header->metric_count)
        return true;

    volatile bool complete = false;
    {
        // The acquired mapping and checked directory bounds cover every search probe.
        PROTECTED_ACCESS_SETUP(journal->mmap.data, journal->mmap.size, "dbengine journal", "read");
        if(no_signal_received) {
            uint32_t lo = 0, hi = header->metric_count;
            while(lo < hi) {
                uint32_t mid = lo + (hi - lo) / 2;
                memcpy(metric, (uint8_t *)journal->mmap.data + header->metric_offset + (size_t)mid * sizeof(*metric),
                       sizeof(*metric));
                int comparison = memcmp(metric->uuid, uuid, sizeof(nd_uuid_t));
                if(comparison < 0) lo = mid + 1;
                else if(comparison > 0) hi = mid;
                else { *found = true; break; }
            }
            complete = true;
        }
    }
    return complete;
}

static bool journal_directory_verified(struct rrdengine_journalfile *journal,
                                       const struct journal_v2_header *header,
                                       const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error);
static bool journal_pages_verified(struct rrdengine_journalfile *journal, const struct journal_metric_list *metric,
                                   bool verify_crc, const RRDENG_READ_OPERATION *operation,
                                   RRDENG_READ_ERROR *error, size_t *offset);

static bool journal_metric_overlaps(struct rrdengine_journalfile *journal,
                                    const struct journal_v2_header *header, const struct journal_metric_list *metric,
                                    time_t first, time_t last, bool *overlaps) {
    *overlaps = false;
    size_t offset;
    RRDENG_READ_ERROR error = {0};
    if(!journal_pages_verified(journal, metric, true, NULL, &error, &offset))
        return false;
    uint64_t base = header->start_time_ut / USEC_PER_SEC;
    uint32_t lo = 0, hi = metric->entries;
    struct journal_page_list page = {0}, probe;
    while(lo < hi) {
        uint32_t mid = lo + (hi - lo) / 2;
        if(!journal_copy(journal, offset + (size_t)mid * sizeof(probe), &probe, sizeof(probe)))
            return false;
        if(base + probe.delta_end_s < (uint64_t)first) lo = mid + 1;
        else { hi = mid; page = probe; }
    }
    // The last probe can be below the selected right bound.
    if(lo < metric->entries)
        *overlaps = base + page.delta_start_s <= (uint64_t)last;
    return true;
}

void rrdeng_read_expire_file(struct rrdengine_datafile *datafile) {
    struct rrdengine_instance *ctx = datafile->ctx;
    struct rrdengine_journalfile *journal = datafile->journalfile;
    spinlock_tracked_lock(&journal->data_spinlock);
    time_t first = journal->v2.first_time_s, last = journal->v2.last_time_s;
    if(journal->failed_first > 0 && (!first || journal->failed_first < first))
        first = journal->failed_first;
    last = MAX(last, journal->failed_last);
    spinlock_tracked_unlock(&journal->data_spinlock);
    bool acquired = journalfile_v2_data_acquire_checked(journal) != NULL;
    struct journal_v2_header header;
    RRDENG_READ_ERROR error = {0};
    bool usable = acquired && journal_copy(journal, 0, &header, sizeof(header)) &&
                  journal_directory_verified(journal, &header, NULL, &error);
    if(usable && !first) {
        uint64_t header_first = header.start_time_ut / USEC_PER_SEC;
        uint64_t header_last = header.end_time_ut / USEC_PER_SEC;
        if((time_t)header_first > 0 && (uint64_t)(time_t)header_first == header_first &&
           (time_t)header_last >= (time_t)header_first && (uint64_t)(time_t)header_last == header_last) {
            first = (time_t)header_first;
            last = (time_t)header_last;
        }
    }
    bool known_range = first > 0 && last >= first;
    spinlock_lock(&ctx->read_promises.lock);
    for(RRDENG_READ_PROMISE *p = ctx->read_promises.head; p; p = p->next) {
        if(!p->required_count || (known_range && !rrdeng_read_promise_overlaps(p, first, last)))
            continue;
        struct journal_metric_list metric;
        bool found = false;
        bool complete = usable && journal_metric(journal, &header, p->uuid, &metric, &found);
        bool overlaps = false;
        for(uint32_t i = 0; complete && found && !overlaps && i < p->required_count; i++)
            complete = journal_metric_overlaps(journal, &header, &metric,
                                               p->required[i].first, p->required[i].last, &overlaps);
        if(!complete || overlaps)
            __atomic_store_n(&p->expired, true, __ATOMIC_RELEASE);
    }
    spinlock_unlock(&ctx->read_promises.lock);
    if(acquired) journalfile_v2_data_release(journal);
    spinlock_tracked_lock(&datafile->users.spinlock);
    bool deleting = datafile->users.pending_deletion;
    spinlock_tracked_unlock(&datafile->users.spinlock);
    if(!deleting) {
        spinlock_tracked_lock(&journal->data_spinlock);
        if(!journal->read_failure.code) {
            journal->read_failure = (RRDENG_READ_ERROR){ .code = RRDENG_READ_DESCRIPTOR, .file = datafile->fileno };
            journal->failed_first = first;
            journal->failed_last = last;
        }
        spinlock_tracked_unlock(&journal->data_spinlock);
    }
}

static bool journal_crc(struct rrdengine_journalfile *journal, size_t offset, size_t bytes,
                        uint32_t expected, const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    uint8_t buffer[1024];
    uLong crc = crc32(0L, Z_NULL, 0);
    while(bytes) {
        size_t count = MIN(bytes, sizeof(buffer));
        if(!rrdeng_read_operation_poll(operation)) {
            error->code = RRDENG_READ_CANCELLED;
            return false;
        }
        if(!journal_copy(journal, offset, buffer, count)) {
            error->code = RRDENG_READ_IO;
            return false;
        }
        crc = crc32(crc, buffer, count);
        offset += count;
        bytes -= count;
    }
    if(crc != expected) { error->code = RRDENG_READ_CHECKSUM; return false; }
    return true;
}

static bool journal_pages_verified(struct rrdengine_journalfile *journal, const struct journal_metric_list *metric,
                                   bool verify_crc, const RRDENG_READ_OPERATION *operation,
                                   RRDENG_READ_ERROR *error, size_t *offset) {
    size_t size = journal->mmap.size;
    struct journal_page_header page_header;
    if(metric->page_offset > size || sizeof(page_header) > size - metric->page_offset ||
       !journal_copy(journal, metric->page_offset, &page_header, sizeof(page_header))) {
        error->code = RRDENG_READ_DESCRIPTOR;
        return false;
    }
    uint32_t header_crc = page_header.crc;
    page_header.crc = JOURVAL_V2_MAGIC;
    if(header_crc != crc32(0L, (uint8_t *)&page_header, sizeof(page_header)) ||
       !nd_uuid_eq(page_header.uuid, metric->uuid) || page_header.entries != metric->entries) {
        error->code = RRDENG_READ_CHECKSUM;
        return false;
    }
    *offset = (size_t)metric->page_offset + sizeof(page_header);
    if(page_header.entries > (size - *offset) / sizeof(struct journal_page_list)) {
        error->code = RRDENG_READ_DESCRIPTOR;
        return false;
    }
    size_t bytes = (size_t)page_header.entries * sizeof(struct journal_page_list);
    struct journal_v2_block_trailer trailer;
    if(!journal_copy(journal, *offset + bytes, &trailer, sizeof(trailer))) {
        error->code = RRDENG_READ_DESCRIPTOR;
        return false;
    }
    return !verify_crc || journal_crc(journal, *offset, bytes, trailer.crc, operation, error);
}

static bool journal_directory_verified(struct rrdengine_journalfile *journal,
                                       const struct journal_v2_header *header,
                                       const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    size_t size = journal->mmap.size;
    struct journal_v2_block_trailer trailer;
    if(size < sizeof(*header) + sizeof(trailer) || header->magic != JOURVAL_V2_MAGIC ||
       header->journal_v2_file_size != size ||
       !journal_copy(journal, size - sizeof(trailer), &trailer, sizeof(trailer))) {
        error->code = RRDENG_READ_DESCRIPTOR;
        return false;
    }
    if(trailer.crc != crc32(0L, (const uint8_t *)header, sizeof(*header))) {
        error->code = RRDENG_READ_CHECKSUM;
        return false;
    }
    spinlock_tracked_lock(&journal->data_spinlock);
    bool verified = journal->read_directory_verified;
    spinlock_tracked_unlock(&journal->data_spinlock);
    if(verified) return true;
    const size_t offsets[] = {header->extent_offset, header->metric_offset};
    const size_t trailers[] = {header->extent_trailer_offset, header->metric_trailer_offset};
    const uint32_t counts[] = {header->extent_count, header->metric_count};
    const size_t strides[] = {sizeof(struct journal_extent_list), sizeof(struct journal_metric_list)};
    for(size_t i = 0; i < 2; i++) {
        if(offsets[i] > size || counts[i] > (size - offsets[i]) / strides[i] ||
           trailers[i] != offsets[i] + (size_t)counts[i] * strides[i] ||
           !journal_copy(journal, trailers[i], &trailer, sizeof(trailer))) {
            error->code = RRDENG_READ_DESCRIPTOR;
            return false;
        }
        if(!journal_crc(journal, offsets[i], (size_t)counts[i] * strides[i], trailer.crc, operation, error))
            return false;
    }
    spinlock_tracked_lock(&journal->data_spinlock);
    journal->read_directory_verified = true;
    spinlock_tracked_unlock(&journal->data_spinlock);
    return true;
}

static bool better_candidate(const DEMAND_CANDIDATE *candidate, const DEMAND_CANDIDATE *best, time_t minimum) {
    if(!best->first) return true;
    bool covers = candidate->first <= minimum, best_covers = best->first <= minimum;
    if(covers != best_covers) return covers;
    if(covers && candidate->cadence != best->cadence)
        return candidate->cadence && (!best->cadence || candidate->cadence < best->cadence);
    return candidate->first < best->first;
}

static void candidate_release(RRDENG_READER *reader __maybe_unused, DEMAND_CANDIDATE *candidate) {
    if(candidate->page)
        rrdeng_release_observed_page(&reader->allocation, main_cache, candidate->page);
    if(candidate->file)
        datafile_release(candidate->file, DATAFILE_ACQUIRE_PAGE_DETAILS);
    *candidate = (DEMAND_CANDIDATE){0};
}

static struct rrdengine_instance *reader_context(const RRDENG_READER *reader) {
    return (struct rrdengine_instance *)mrg_metric_section(main_mrg, reader->metric);
}

static bool cache_candidate(RRDENG_READER *reader, PGC *cache, bool main, time_t minimum,
                            DEMAND_CANDIDATE *best, CADENCE_CHECK *check, RRDENG_READ_ERROR *error,
                            const RRDENG_READ_OPERATION *operation) {
    Word_t section = (Word_t)reader_context(reader);
    time_t cursor = minimum;
    PGC_SEARCH search = PGC_SEARCH_CLOSEST;
    PGC_PAGE *page;
    while((page = pgc_page_get_and_acquire(cache, section, mrg_metric_id(main_mrg, reader->metric), cursor, search))) {
        if(main) reader->work.main_lookups++;
        rrdeng_observe_page(&reader->allocation, cache, page, true);
        DEMAND_CANDIDATE candidate = {
            .first = pgc_page_start_time_s(page), .last = pgc_page_end_time_s(page),
            .cadence = pgc_page_update_every_s(page),
        };
        cursor = candidate.first;
        search = PGC_SEARCH_NEXT;
        if(!rrdeng_read_operation_poll(operation)) {
            rrdeng_release_observed_page(&reader->allocation, cache, page);
            error->code = RRDENG_READ_CANCELLED;
            return false;
        }
        if(candidate.first > reader->last) {
            rrdeng_release_observed_page(&reader->allocation, cache, page);
            break;
        }
        if(candidate.last < minimum || (main && pgc_page_data(page) == PGD_EMPTY)) {
            rrdeng_release_observed_page(&reader->allocation, cache, page);
            continue;
        }
        if(check) {
            check_page_cadence(check, candidate.first, candidate.last, candidate.cadence);
            rrdeng_release_observed_page(&reader->allocation, cache, page);
            if(check->mismatch) break;
            continue;
        }
        bool keep = better_candidate(&candidate, best, minimum);
        if(keep && !main) {
            struct extent_io_data data = *(struct extent_io_data *)pgc_page_custom_data(open_cache, page);
            candidate.file = pgc_page_data(page);
            candidate.block = data.block;
            candidate.bytes = data.bytes;
            if(!datafile_acquire(candidate.file, DATAFILE_ACQUIRE_PAGE_DETAILS)) {
                rrdeng_release_observed_page(&reader->allocation, cache, page);
                error->code = RRDENG_READ_EXPIRED;
                return false;
            }
        }
        if(keep && main)
            candidate.page = page;
        else
            rrdeng_release_observed_page(&reader->allocation, cache, page);
        if(keep) {
            candidate_release(reader, best);
            *best = candidate;
        }
        break;
    }
    return true;
}

static bool journal_candidate(RRDENG_READER *reader, struct rrdengine_datafile *file, time_t minimum,
                              DEMAND_CANDIDATE *best, CADENCE_CHECK *check,
                              const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    struct rrdengine_journalfile *journal = file->journalfile;
    struct journal_v2_header header;
    struct journal_metric_list metric;
    bool found = false;
    if(!journal_copy(journal, 0, &header, sizeof(header)) ||
       !journal_directory_verified(journal, &header, operation, error) ||
       !journal_metric(journal, &header, reader->promise->uuid, &metric, &found))
        return false;
    if(!found)
        return true;
    size_t offset;
    if(!journal_pages_verified(journal, &metric,
                               reader->verified_file != file->fileno || reader->verified_page != metric.page_offset,
                               operation, error, &offset))
        return false;
    reader->verified_file = file->fileno;
    reader->verified_page = metric.page_offset;
    time_t base = header.start_time_ut / USEC_PER_SEC;
    uint32_t lo = 0, hi = metric.entries;
    struct journal_page_list page = {0}, probe;
    while(lo < hi) {
        if(!rrdeng_read_operation_poll(operation) ||
           !journal_copy(journal, offset + (size_t)(lo + (hi - lo) / 2) * sizeof(probe), &probe, sizeof(probe)))
            return false;
        uint32_t mid = lo + (hi - lo) / 2;
        if((uint64_t)base + probe.delta_end_s < (uint64_t)minimum) lo = mid + 1;
        else { hi = mid; page = probe; }
    }
    if(lo == metric.entries)
        return true;
    if(check) {
        // The directory records only the last cadence. Inspect the descriptors intersecting this span.
        for(;;) {
            if((uint64_t)base + page.delta_start_s > (uint64_t)reader->last) break;
            if(page.delta_end_s < page.delta_start_s) return false;
            check_page_cadence(check, base + page.delta_start_s, base + page.delta_end_s, page.update_every_s);
            if(check->mismatch) break;
            if(++lo == metric.entries) break;
            if(!rrdeng_read_operation_poll(operation) ||
               !journal_copy(journal, offset + (size_t)lo * sizeof(page), &page, sizeof(page)))
                return false;
        }
        return true;
    }
    uint64_t first = (uint64_t)base + page.delta_start_s, last = (uint64_t)base + page.delta_end_s;
    if((time_t)first < 0 || (uint64_t)(time_t)first != first ||
       (time_t)last < 0 || (uint64_t)(time_t)last != last || first > last ||
       (!page.update_every_s && first != last))
        return false;
    if(first > (uint64_t)reader->last)
        return true;
    struct journal_extent_list extent;
    size_t size = journal->mmap.size;
    if(header.extent_offset > size || header.extent_count > (size - header.extent_offset) / sizeof(extent) ||
       page.extent_index >= header.extent_count ||
       !journal_copy(journal, header.extent_offset + (size_t)page.extent_index * sizeof(extent), &extent, sizeof(extent)) ||
       extent.datafile_offset % RRDENG_BLOCK_SIZE ||
       extent.datafile_offset / RRDENG_BLOCK_SIZE > UINT32_MAX || !rrdeng_valid_extent_disk_size(extent.datafile_size))
        return false;
    DEMAND_CANDIDATE candidate = {
        .first = first, .last = last, .cadence = page.update_every_s,
        .file = file, .block = OFFSET_TO_BLOCK(extent.datafile_offset), .bytes = extent.datafile_size,
    };
    if(better_candidate(&candidate, best, minimum)) {
        if(!datafile_acquire(file, DATAFILE_ACQUIRE_PAGE_DETAILS))
            return false;
        candidate_release(reader, best);
        *best = candidate;
    }
    return true;
}

static bool failed_journal(struct rrdengine_instance *ctx, time_t minimum, time_t maximum, RRDENG_READ_ERROR *error) {
    bool failed = false;
    netdata_rwlock_rdlock(&ctx->datafiles.rwlock);
    Word_t index = 0;
    Pvoid_t *value;
    bool first = true;
    while((value = JudyLFirstThenNext(ctx->datafiles.JudyL, &index, &first))) {
        struct rrdengine_journalfile *journal = (*(struct rrdengine_datafile **)value)->journalfile;
        spinlock_tracked_lock(&journal->data_spinlock);
        bool known_range = journal->failed_first > 0 && journal->failed_last >= journal->failed_first;
        if(journal->read_failure.code &&
           (!known_range || (journal->failed_first <= maximum && journal->failed_last >= minimum))) {
            *error = journal->read_failure;
            failed = true;
        }
        spinlock_tracked_unlock(&journal->data_spinlock);
        if(failed) break;
    }
    netdata_rwlock_rdunlock(&ctx->datafiles.rwlock);
    return failed;
}

static bool select_candidate(RRDENG_READER *reader, time_t minimum, DEMAND_CANDIDATE *candidate,
                             CADENCE_CHECK *check, const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    if(!cache_candidate(reader, main_cache, true, minimum, candidate, check, error, operation))
        return false;
    if((check && check->mismatch) || (candidate->page && candidate->first <= minimum))
        return true;
    if(!cache_candidate(reader, open_cache, false, minimum, candidate, check, error, operation))
        return false;
    if(check && check->mismatch) return true;
    // A width survey checks the union of its adjacent slices before publishing any result.
    if((!check || !check->measure) && failed_journal(reader_context(reader), minimum, reader->last, error)) return false;
    NJFV2IDX_FIND_STATE state = {
        .ctx = reader_context(reader), .wanted_start_time_s = minimum, .wanted_end_time_s = reader->last, .checked = true,
    };
    struct rrdengine_datafile *file;
    while((file = njfv2idx_find_and_acquire_j2_header(&state))) {
        uint32_t file_id = file->fileno;
        bool ok = rrdeng_read_operation_poll(operation) && journal_candidate(reader, file, minimum, candidate, check, operation, error);
        journalfile_v2_data_release(file->journalfile);
        datafile_release(file, DATAFILE_ACQUIRE_PAGE_DETAILS);
        if(!ok) {
            if(!error->code)
                error->code = rrdeng_read_operation_poll(operation) ? RRDENG_READ_DESCRIPTOR : RRDENG_READ_CANCELLED;
            error->file = file_id;
            return false;
        }
        if(check && check->mismatch) break;
    }
    if(state.failed) {
        *error = state.error;
        return false;
    }
    return true;
}

static void release_front(RRDENG_READER *reader) {
    if(reader->front) {
        pdc_release_page_details(reader->front);
        reader->front = NULL;
    }
}

static void finish_request(RRDENG_READER *reader) {
    pdc_release_and_destroy_if_unreferenced(reader->request, false, false);
    reader->request = NULL;
}

static void drain_reader(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation) {
    PDC *pdc = reader->request;
    if(!pdc) return;
    unsigned jobs = 0;
    while(!pdc_demand_drained(pdc)) {
        if(!rrdeng_read_operation_poll(operation))
            __atomic_store_n(&pdc->workers_should_stop, true, __ATOMIC_RELEASE);
        jobs = completion_wait_for_a_job_with_timeout(&pdc->page_completion, jobs, 100);
    }
    finish_request(reader);
}

static size_t reader_bytes(bool own_promise) {
    return sizeof(RRDENG_READER) + (own_promise ? sizeof(RRDENG_READ_PROMISE) : 0);
}

bool rrdeng_reader_open(METRIC *metric, const RRDENG_READ_PROMISE *promise,
                       time_t first, time_t last, const RRDENG_READ_OPERATION *operation,
                       RRDENG_READER **out, RRDENG_READ_ERROR *error) {
    *out = NULL;
    *error = (RRDENG_READ_ERROR){0};
    if(!rrdeng_read_operation_poll(operation)) { error->code = RRDENG_READ_CANCELLED; return false; }
    RRDENG_READ_LEASE allocation;
    size_t bytes = reader_bytes(!promise);
    if(!rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_WORKSPACE, bytes, &allocation)) {
        error->code = RRDENG_READ_ACCOUNTING;
        return false;
    }
    RRDENG_READER *reader = callocz(1, bytes);
    reader->allocation = allocation;
    reader->metric = pdc_query_metric_acquire(metric);
    if(!reader->metric) {
        error->code = RRDENG_READ_EXPIRED;
        freez(reader);
        rrdeng_read_lease_release(&allocation);
        return false;
    }
    if(!promise) {
        reader->owns_promise = true;
        rrdeng_read_freeze_metric(metric, reader->own_promise, first, last);
        promise = reader->own_promise;
    }
    reader->promise = promise;
    reader->first = MAX(first, promise->first);
    reader->last = MIN(last, promise->last);
    *out = reader;
    return true;
}

static RRDENG_DEMAND_STATUS prepare_page(RRDENG_READER *reader, time_t minimum, bool grouped,
                       const RRDENG_READ_OPERATION *operation, RRDENG_DEMAND_PAGE *out,
                       RRDENG_READ_ERROR *error) {
    *out = (RRDENG_DEMAND_PAGE){0};
    *error = reader->error;
    if(error->code) return RRDENG_DEMAND_ERROR;
    if(!rrdeng_read_operation_poll(operation)) error->code = RRDENG_READ_CANCELLED;
    else if(!rrdeng_read_promise_valid(reader->promise)) error->code = RRDENG_READ_EXPIRED;
    if(error->code) goto failed;
    minimum = MAX(minimum, reader->first);
    if(reader->first <= 0 || minimum > reader->last) return RRDENG_DEMAND_END;
    if(reader->page.data && minimum >= reader->page.first && minimum <= reader->page.last) {
        *out = reader->page;
        return RRDENG_DEMAND_READY;
    }
    drain_reader(reader, operation);
    rrdeng_read_lease_release(&reader->borrowed);
    release_front(reader);
    reader->page = (RRDENG_DEMAND_PAGE){0};
    DEMAND_CANDIDATE candidate = {0};
    if(!select_candidate(reader, minimum, &candidate, NULL, operation, error)) {
        candidate_release(reader, &candidate);
        goto failed;
    }
    if(!rrdeng_read_promise_valid(reader->promise) || !rrdeng_read_operation_poll(operation)) {
        candidate_release(reader, &candidate);
        error->code = rrdeng_read_promise_valid(reader->promise) ? RRDENG_READ_CANCELLED : RRDENG_READ_EXPIRED;
        goto failed;
    }
    if(!candidate.first) return RRDENG_DEMAND_END;
    if(reader->promise->check_cadence && candidate.cadence != reader->promise->cadence) {
        candidate_release(reader, &candidate);
        error->code = RRDENG_READ_EXPIRED;
        goto failed;
    }
    // Legacy singletons do not encode an interval. Match the ordinary cache reader fallback.
    if(!candidate.cadence && candidate.first == candidate.last) {
        candidate.cadence = mrg_metric_get_update_every_s(main_mrg, reader->metric);
        if(!candidate.cadence) candidate.cadence = nd_profile.update_every;
    }
    if(candidate.first > minimum) {
        out->first = minimum; out->last = candidate.first - 1;
        out->cadence = candidate.cadence;
        candidate_release(reader, &candidate);
        return RRDENG_DEMAND_GAP;
    }
    reader->front = pdc_demand_page(operation, !grouped && !candidate.page);
    if(!reader->front) {
        candidate_release(reader, &candidate);
        error->code = RRDENG_READ_ACCOUNTING;
        goto failed;
    }
    struct page_details *pd = reader->front;
    pd->metric_id = mrg_metric_id(main_mrg, reader->metric);
    pd->first_time_s = candidate.first; pd->last_time_s = candidate.last;
    pd->update_every_s = candidate.cadence;
    if(candidate.page) {
        // Transfer the selected reference; eviction must never intervene between selection and use.
        pd->page = candidate.page;
        candidate.page = NULL;
        pdc_page_status_set(pd, PDC_PAGE_READY | PDC_PAGE_SOURCE_MAIN_CACHE);
    }
    else {
        pd->datafile.ptr = candidate.file;
        pd->datafile.block = candidate.block; pd->datafile.bytes = candidate.bytes;
        candidate.file = NULL;
        pd->status = PDC_PAGE_DATAFILE_ACQUIRED | PDC_PAGE_DISK_PENDING;
    }
    candidate_release(reader, &candidate);
    return RRDENG_DEMAND_READY;
failed:
    reader->error = *error;
    return RRDENG_DEMAND_ERROR;
}

static RRDENG_DEMAND_STATUS publish_page(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation,
                                         RRDENG_DEMAND_PAGE *out, RRDENG_READ_ERROR *error) {
    struct page_details *pd = reader->front;
    if(pd->error.code) { *error = pd->error; goto failed; }
    if(!rrdeng_read_operation_poll(operation)) { error->code = RRDENG_READ_CANCELLED; goto failed; }
    if(!rrdeng_read_promise_valid(reader->promise)) { error->code = RRDENG_READ_EXPIRED; goto failed; }
    PGD *data = pd->private_page ? pd->private_page : pd->page ? pgc_page_data(pd->page) : NULL;
    if(!data || data == PGD_EMPTY || !pdc_page_status_check(pd, PDC_PAGE_READY)) {
        error->code = RRDENG_READ_PAYLOAD; goto failed;
    }
    if(pd->page && !pd->private_page) {
        RRDENG_PAGE_PROVENANCE *provenance = pgc_page_custom_data(main_cache, pd->page);
        rrdeng_page_provenance_lock(provenance);
        *error = provenance->error;
        rrdeng_page_provenance_unlock(provenance);
        if(error->code) goto failed;
    }
    if(reader->promise->check_cadence && pd->update_every_s != reader->promise->cadence) {
        error->code = RRDENG_READ_EXPIRED;
        goto failed;
    }
    uint64_t entries = pd->update_every_s && pd->last_time_s >= pd->first_time_s ?
        (uint64_t)(pd->last_time_s - pd->first_time_s) / pd->update_every_s + 1 : 0;
    if(!entries || entries > UINT32_MAX || entries > pgd_slots_used(data) ||
       (pd->last_time_s - pd->first_time_s) % pd->update_every_s) {
        error->code = RRDENG_READ_DESCRIPTOR; goto failed;
    }
    if(!pd->private_page && !rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_BORROWED,
                                                     pgd_memory_footprint(data), &reader->borrowed)) {
        error->code = RRDENG_READ_ACCOUNTING; goto failed;
    }
    reader->page = (RRDENG_DEMAND_PAGE){
        .data = data, .first = pd->first_time_s, .last = pd->last_time_s,
        .cadence = pd->update_every_s, .entries = entries,
    };
    reader->work.pages++;
    pgdc_reset(&reader->cursor, data, 0);
    *out = reader->page;
    return RRDENG_DEMAND_READY;
failed:
    reader->error = *error;
    return RRDENG_DEMAND_ERROR;
}

static bool start_disk_request(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation,
                               RRDENG_READ_ERROR *error) {
    reader->request = pdc_create_demand(reader->metric, reader->first, reader->last, reader->front, operation, error);
    return reader->request != NULL;
}

static RRDENG_DEMAND_STATUS acquire_page(RRDENG_READER *reader, time_t minimum,
                       const RRDENG_READ_OPERATION *operation, RRDENG_DEMAND_PAGE *out,
                       RRDENG_READ_ERROR *error) {
    RRDENG_DEMAND_STATUS status = prepare_page(reader, minimum, false, operation, out, error);
    if(status != RRDENG_DEMAND_READY || out->data) return status;
    struct page_details *pd = reader->front;
    if(pd->status & PDC_PAGE_DISK_PENDING) {
        if(!start_disk_request(reader, operation, error)) {
            reader->error = *error;
            return RRDENG_DEMAND_ERROR;
        }
        pdc_acquire(reader->request);
        if(!rrdeng_enq_cmd_allocated(reader->request->ctx, RRDENG_OPCODE_QUERY, reader->request, NULL,
                       STORAGE_PRIORITY_NORMAL, NULL, NULL, &pd->router_allocation)) {
            pd->error.code = RRDENG_READ_ACCOUNTING;
            pdc_page_status_set(pd, PDC_PAGE_FAILED);
            pdc_release_and_destroy_if_unreferenced(reader->request, true, true);
        }
        drain_reader(reader, operation);
    }
    return publish_page(reader, operation, out, error);
}

typedef struct {
    RRDENG_READER *reader;
    time_t next;
    RRDENG_DEMAND_STATUS status;
    bool done, disk;
} GROUP_MEMBER;

struct rrdeng_read_group {
    RRDENG_READ_LEASE allocation;
    RRDENG_EXTENT_WANTS wants;
    RRDENG_READ_LEASE wants_allocation;
    size_t wants_capacity;
    RRDENG_GROUP_WORK work;
    RRDENG_READ_ERROR error;
    size_t count, used, at;
    size_t scan_origin, scanned;
    time_t horizon;
    bool collecting;
    GROUP_MEMBER **order;
    GROUP_MEMBER *delivered;
    GROUP_MEMBER members[];
};

bool rrdeng_read_group_open(const RRDENG_GROUP_RANGE *ranges, size_t count,
                           const RRDENG_READ_OPERATION *operation, RRDENG_READ_GROUP **out, RRDENG_READ_ERROR *error) {
    *out = NULL;
    *error = (RRDENG_READ_ERROR){0};
    if(!rrdeng_read_operation_poll(operation)) { error->code = RRDENG_READ_CANCELLED; return false; }
    size_t stride = sizeof(GROUP_MEMBER) + sizeof(GROUP_MEMBER *);
    if(count > (SIZE_MAX - sizeof(RRDENG_READ_GROUP)) / stride) { error->code = RRDENG_READ_ACCOUNTING; return false; }
    size_t bytes = sizeof(RRDENG_READ_GROUP) + count * stride;
    RRDENG_READ_LEASE allocation;
    if(!rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_WORKSPACE, bytes, &allocation)) {
        error->code = RRDENG_READ_ACCOUNTING;
        return false;
    }
    RRDENG_READ_GROUP *group = callocz(1, bytes);
    group->allocation = allocation;
    group->order = (GROUP_MEMBER **)&group->members[count];
    for(size_t i = 0; i < count; i++) {
        const RRDENG_GROUP_RANGE *range = &ranges[i];
        GROUP_MEMBER *member = &group->members[i];
        if(!rrdeng_reader_open(range->metric, range->promise, range->first, range->last,
                              operation, &member->reader, error)) {
            rrdeng_read_group_close(group, operation);
            return false;
        }
        group->count++;
        member->next = member->reader->first;
    }
    *out = group;
    return true;
}

static int group_page_order(const void *left, const void *right) {
    const GROUP_MEMBER *a = *(GROUP_MEMBER *const *)left;
    const GROUP_MEMBER *b = *(GROUP_MEMBER *const *)right;
    const struct page_details *pa = a->reader->front;
    const struct page_details *pb = b->reader->front;
    if(pa->datafile.ptr->tier != pb->datafile.ptr->tier)
        return pa->datafile.ptr->tier < pb->datafile.ptr->tier ? -1 : 1;
    if(pa->datafile.ptr->fileno != pb->datafile.ptr->fileno)
        return pa->datafile.ptr->fileno < pb->datafile.ptr->fileno ? -1 : 1;
    if(pa->datafile.block != pb->datafile.block) return pa->datafile.block < pb->datafile.block ? -1 : 1;
    if(pa->datafile.bytes != pb->datafile.bytes) return pa->datafile.bytes < pb->datafile.bytes ? -1 : 1;
    // Both are elements of the same roster array, in caller order.
    return (a > b) - (a < b);
}

static bool group_prepare_member(RRDENG_READ_GROUP *group, GROUP_MEMBER *m, const RRDENG_READ_OPERATION *op,
                                 time_t *last) {
    RRDENG_DEMAND_PAGE page;
    m->status = prepare_page(m->reader, m->next, true, op, &page, &group->error);
    if(m->status == RRDENG_DEMAND_ERROR) return false;
    if(m->status == RRDENG_DEMAND_END) { m->done = true; return true; }
    if(m->status == RRDENG_DEMAND_GAP) m->reader->page = page;
    struct page_details *pd = m->reader->front;
    m->disk = m->status == RRDENG_DEMAND_READY && pdc_page_status_check(pd, PDC_PAGE_DISK_PENDING);
    *last = m->status == RRDENG_DEMAND_GAP ? page.last : pd->last_time_s;
    return true;
}

// The slowest stream opens a time slice. Other members contribute at most one head
// in that slice; a sparse or low-resolution member never pulls the others ahead.
static bool group_prepare_round(RRDENG_READ_GROUP *group, const RRDENG_READ_OPERATION *op, GROUP_MEMBER **ready) {
    if(!group->collecting) {
        group->at = group->used = group->scanned = 0;
        GROUP_MEMBER *first = NULL;
        for(size_t i = 0; i < group->count; i++) {
            GROUP_MEMBER *m = &group->members[i];
            if(!m->done && (!first || m->next < first->next)) first = m;
        }
        if(!first) return true;
        group->scan_origin = (size_t)(first - group->members);
        group->horizon = first->next;
        group->collecting = true;
    }
    while(group->scanned < group->count) {
        size_t i = (group->scan_origin + group->scanned++) % group->count;
        GROUP_MEMBER *m = &group->members[i];
        if(m->done || m->next > group->horizon) continue;
        time_t last;
        if(!group_prepare_member(group, m, op, &last)) return false;
        if(m->done) {
            *ready = m;
            return true;
        }
        if(group->scanned == 1) group->horizon = last;
        if(!m->disk) {
            // A cache hit needs no shared disk work. Release its pin before selecting the next member.
            *ready = m;
            return true;
        }
        group->order[group->used++] = m;
    }
    group->collecting = false;
    qsort(group->order, group->used, sizeof(*group->order), group_page_order);
    return true;
}

// Keep only future pages chosen by the ordinary reader. An extent's directory alone
// cannot distinguish overlapping pages with different collection intervals.
static void group_select_successors(RRDENG_READ_GROUP *group, GROUP_MEMBER *member, time_t minimum,
                                    const struct page_details *head, const RRDENG_READ_OPERATION *op) {
    RRDENG_EXTENT_WANTS *wants = &group->wants;
    RRDENG_READER *reader = member->reader;
    const time_t end = reader->last;
    for(size_t probe = 0; probe < MAX_PAGES_PER_EXTENT && minimum <= end &&
        wants->count < MAX_PAGES_PER_EXTENT && rrdeng_read_operation_poll(op); probe++) {
        DEMAND_CANDIDATE candidate = {0};
        RRDENG_READ_ERROR ignored = {0};
        group->work.ahead_searches++;
        bool found = select_candidate(reader, minimum, &candidate, NULL, op, &ignored);
        bool cached = candidate.page != NULL;
        bool in_file = candidate.file == head->datafile.ptr && candidate.block <= head->datafile.block;
        bool in_extent = in_file && candidate.block == head->datafile.block && candidate.bytes == head->datafile.bytes;
        found = found && (cached || in_file) && candidate.cadence &&
                candidate.first >= minimum && candidate.last >= candidate.first &&
                (!reader->promise->check_cadence || candidate.cadence == reader->promise->cadence);
        time_t first = candidate.first, last = candidate.last;
        uint32_t cadence = candidate.cadence;
        candidate_release(reader, &candidate);
        if(!found || !rrdeng_read_promise_valid(reader->promise)) break;
        if(first > minimum) {
            // At a gap the next real lookup starts at the following record.
            minimum = first;
            continue;
        }
        if(!in_extent) {
            // Advance past a page the normal reader already has, or one in an earlier block.
            // Neither needs a slot in this extent's batch.
            if(last >= end) break;
            minimum = last + 1;
            continue;
        }
        if(wants->count == group->wants_capacity) {
            size_t previous = group->wants_capacity;
            size_t capacity = previous ? MIN(MAX_PAGES_PER_EXTENT, previous * 2) : 4;
            size_t bytes = capacity * sizeof(*wants->pages);
            if(!previous) {
                if(!rrdeng_read_lease_acquire(op, RRDENG_READ_MEMORY_WORKSPACE, bytes, &group->wants_allocation)) break;
            }
            else if(!rrdeng_read_lease_resize(&group->wants_allocation, bytes + previous * sizeof(*wants->pages))) break;
            wants->pages = reallocz(wants->pages, bytes);
            group->wants_capacity = capacity;
            if(previous) rrdeng_read_lease_resize(&group->wants_allocation, bytes);
        }
        wants->pages[wants->count++] = (RRDENG_EXTENT_WANT){reader->metric, first, last, cadence};
        if(last >= end) break;
        minimum = last + 1;
    }
}

static void group_load_extent(RRDENG_READ_GROUP *group, const RRDENG_READ_OPERATION *op) {
    GROUP_MEMBER *first = group->order[group->at];
    struct rrdengine_instance *ctx = reader_context(first->reader);
    const struct page_details *head = first->reader->front;
    EPDL *list = NULL;
    size_t end = group->at;
    while(end < group->used) {
        GROUP_MEMBER *m = group->order[end];
        struct page_details *pd = m->reader->front;
        if(!m->disk || reader_context(m->reader) != ctx || pd->datafile.ptr != head->datafile.ptr ||
           pd->datafile.block != head->datafile.block || pd->datafile.bytes != head->datafile.bytes)
            break;
        if(!rrdeng_read_operation_poll(op)) { group->error.code = RRDENG_READ_CANCELLED; break; }
        if(!start_disk_request(m->reader, op, &group->error)) break;
        if(!pdc_demand_extent_add(&list, m->reader->request, op, &group->work)) {
            finish_request(m->reader);
            group->error.code = RRDENG_READ_ACCOUNTING;
            break;
        }
        m->disk = false;
        end++;
    }
    if(!list) return;
    group->wants.count = 0;
    if(!group->error.code) {
        for(size_t i = group->at; i < end; i++) {
            GROUP_MEMBER *m = group->order[i];
            time_t last = m->reader->front->last_time_s;
            if(last < m->reader->last)
                group_select_successors(group, m, last + 1, head, op);
        }
        // The time slice controls delivery. A selected metric just beyond it can still share this extent.
        for(size_t i = 0; i < group->count && group->wants.count < MAX_PAGES_PER_EXTENT; i++) {
            GROUP_MEMBER *m = &group->members[i];
            if(m->done || reader_context(m->reader) != ctx) continue;
            const struct page_details *pd = m->reader->front;
            time_t minimum = m->next;
            if(pd && pd->last_time_s >= minimum) {
                if(pd->last_time_s >= m->reader->last) continue;
                if(pd->datafile.ptr && (pd->datafile.ptr != head->datafile.ptr ||
                   pd->datafile.block >= head->datafile.block)) continue;
                minimum = pd->last_time_s + 1;
            }
            group_select_successors(group, m, minimum, head, op);
        }
    }
    if(!rrdeng_read_operation_poll(op)) group->error.code = RRDENG_READ_CANCELLED;
    if(group->error.code) epdl_dispatch_failed(list, group->error.code);
    else {
        group->work.extents_submitted++;
        size_t pages = end - group->at;
        group->work.pages_submitted += pages;
        group->work.largest_batch = MAX(group->work.largest_batch, pages);
        group->work.ahead_selected += group->wants.count;
        pdc_demand_extent_submit(list, &group->wants);
    }
    // Completion of one member does not release the references of its neighbours.
    bool stopped = false;
    for(size_t i = group->at; i < end; i++) {
        PDC *pdc = group->order[i]->reader->request;
        unsigned jobs = 0;
        while(!pdc_demand_drained(pdc)) {
            if(!stopped && !rrdeng_read_operation_poll(op)) {
                for(size_t j = i; j < end; j++)
                    __atomic_store_n(&group->order[j]->reader->request->workers_should_stop, true, __ATOMIC_RELEASE);
                stopped = true;
            }
            jobs = completion_wait_for_a_job_with_timeout(&pdc->page_completion, jobs, 100);
        }
        finish_request(group->order[i]->reader);
    }
}

RRDENG_DEMAND_STATUS rrdeng_read_group_next(RRDENG_READ_GROUP *group, const RRDENG_READ_OPERATION *operation,
                                            RRDENG_GROUP_PAGE *out, RRDENG_READ_ERROR *error) {
    *out = (RRDENG_GROUP_PAGE){0};
    if(group->delivered) {
        RRDENG_READER *r = group->delivered->reader;
        rrdeng_read_lease_release(&r->borrowed);
        release_front(r);
        r->page = (RRDENG_DEMAND_PAGE){0};
        group->delivered = NULL;
    }
    for(;;) {
        if(!rrdeng_read_operation_poll(operation) && !group->error.code) group->error.code = RRDENG_READ_CANCELLED;
        *error = group->error;
        if(error->code) return RRDENG_DEMAND_ERROR;
        GROUP_MEMBER *m = NULL;
        if(group->collecting || group->at == group->used) {
            if(!group_prepare_round(group, operation, &m)) continue;
            if(!m && !group->used) {
                bool done = true;
                for(size_t i = 0; i < group->count; i++) done &= group->members[i].done;
                if(done) return RRDENG_DEMAND_END;
                continue;
            }
        }
        if(!m) {
            m = group->order[group->at];
            if(m->disk) {
                group_load_extent(group, operation);
                continue;
            }
            group->at++;
        }
        if(!rrdeng_read_promise_valid(m->reader->promise)) { group->error.code = RRDENG_READ_EXPIRED; continue; }
        if(m->status == RRDENG_DEMAND_END) {
            // An empty tail also advances this member's consumer clock.
            *out = (RRDENG_GROUP_PAGE){.member = (size_t)(m - group->members), .reader = m->reader,
                .member_end = true};
            return RRDENG_DEMAND_GAP;
        }
        RRDENG_DEMAND_PAGE page = m->reader->page;
        if(m->status == RRDENG_DEMAND_READY &&
           publish_page(m->reader, operation, &page, &group->error) == RRDENG_DEMAND_ERROR) continue;
        *out = (RRDENG_GROUP_PAGE){(size_t)(m - group->members), m->reader, page, m->next, MIN(m->reader->last, page.last), false};
        m->done = out->member_end = out->last == m->reader->last;
        if(!m->done) m->next = out->last + 1;
        group->delivered = m;
        return m->status;
    }
}

RRDENG_GROUP_WORK rrdeng_read_group_work(const RRDENG_READ_GROUP *group) {
    return group->work;
}

RRDENG_READER_WORK rrdeng_read_group_member_work(const RRDENG_READ_GROUP *group, size_t member) {
    return rrdeng_reader_work(group->members[member].reader);
}

void rrdeng_read_group_close(RRDENG_READ_GROUP *group, const RRDENG_READ_OPERATION *operation) {
    if(!group) return;
    for(size_t i = 0; i < group->count; i++)
        rrdeng_reader_close(group->members[i].reader, operation);
    freez(group->wants.pages);
    rrdeng_read_lease_release(&group->wants_allocation);
    RRDENG_READ_LEASE allocation = group->allocation;
    freez(group);
    rrdeng_read_lease_release(&allocation);
}

RRDENG_DEMAND_STATUS rrdeng_reader_acquire(RRDENG_READER *reader, time_t minimum,
                       const RRDENG_READ_OPERATION *operation, RRDENG_DEMAND_PAGE *page,
                       RRDENG_READ_ERROR *error) {
    if(reader->mode == READER_WINDOW && !reader->error.code)
        reader->error.code = RRDENG_READ_DESCRIPTOR;
    reader->mode = READER_DEMAND;
    return acquire_page(reader, minimum, operation, page, error);
}

bool rrdeng_read_check_cadence(RRDENG_READ_PROMISE *promise, time_t first, time_t last, bool need_endpoint,
                               const RRDENG_READ_OPERATION *operation, bool *matches, RRDENG_READ_ERROR *error) {
    RRDENG_READER *reader;
    if(!rrdeng_reader_open(promise->metric, promise, first, last, operation, &reader, error)) return false;
    CADENCE_CHECK check = {.expected = promise->cadence, .endpoint = need_endpoint ? last : 0};
    DEMAND_CANDIDATE candidate = {0};
    bool ok = select_candidate(reader, first, &candidate, &check, operation, error);
    candidate_release(reader, &candidate);
    rrdeng_reader_close(reader, operation);
    if(!ok) return false;
    if(!rrdeng_read_promise_valid(promise)) { error->code = RRDENG_READ_EXPIRED; return false; }
    *matches = check.seen && !check.mismatch && (!need_endpoint || check.covers_endpoint);
    return true;
}

bool rrdeng_read_selector_width(RRDENG_READ_PROMISE *p, time_t first, time_t last, time_t evaluation,
                                const RRDENG_READ_OPERATION *operation, uint32_t *width, RRDENG_READ_ERROR *error) {
    *width = p->cadence;
    // No recorded interval is wider than UINT32_MAX seconds. Only a predecessor can precede the query.
    time_t limit = evaluation ? MAX((int64_t)p->first, (int64_t)evaluation - UINT32_MAX + 1) : MAX(p->first, first);
    time_t end = MIN(last, p->last);
    if(limit > end) return true;
    uint32_t fallback = p->cadence ? p->cadence : nd_profile.update_every;
    int64_t distance = MAX((int64_t)fallback, evaluation ? (int64_t)evaluation - first + 1 : 1);
    time_t start = evaluation ? MIN((int64_t)end, MAX((int64_t)limit, (int64_t)evaluation - distance + 1)) : limit;
    RRDENG_READER *reader;
    if(!rrdeng_reader_open(p->metric, p, limit, end, operation, &reader, error)) return false;
    CADENCE_CHECK check = {.measure = true, .expected = fallback, .widest = p->cadence, .endpoint = evaluation};
    DEMAND_CANDIDATE candidate = {0};
    bool ok;
    for(;;) {
        check.floor = start;
        check.cutoff = MIN(evaluation, end);
        reader->last = end;
        ok = select_candidate(reader, start, &candidate, &check, operation, error);
        if(!ok || !evaluation || check.predecessor || start <= limit) break;
        // No sample position was present. Examine only the preceding, disjoint interval.
        end = start - 1;
        distance = MIN((int64_t)UINT32_MAX, MAX(distance * 2, (int64_t)evaluation - end + 1));
        start = MAX((int64_t)limit, (int64_t)evaluation - distance + 1);
    }
    if(ok && failed_journal(reader_context(reader), start, MIN(last, p->last), error)) ok = false;
    candidate_release(reader, &candidate);
    rrdeng_reader_close(reader, operation);
    if(!ok) return false;
    if(!rrdeng_read_promise_valid(p)) { error->code = RRDENG_READ_EXPIRED; return false; }
    *width = check.widest;
    return true;
}

static void retain_front(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation) {
    struct page_details *pd = reader->front;
    if(!reader->page.data || reader->page.last < reader->keep_from) return;
    drain_reader(reader, operation);
    reader->front = NULL;
    // Keep the existing cache reference and private collision payload. No lookup or duplication.
    pd->retained.next = NULL;
    pd->retained.first_position = reader->front_floor;
    pd->retained.has_preceding_gap = reader->pending_gap_valid;
    pd->retained.preceding_gap_first = reader->pending_gap.first;
    reader->pending_gap_valid = false;
    pd->datafile.retained_file = 0;
    if(pd->status & PDC_PAGE_DATAFILE_ACQUIRED) {
        pd->datafile.retained_file = pd->datafile.ptr->fileno;
        datafile_release(pd->datafile.ptr, DATAFILE_ACQUIRE_PAGE_DETAILS);
        pd->status &= ~PDC_PAGE_DATAFILE_ACQUIRED;
        pd->datafile.ptr = NULL;
    }
    if(pd->private_page && pd->page) {
        // Only the private replacement supplies the retained positions.
        rrdeng_release_observed_page(&pd->allocation, main_cache, pd->page);
        pd->page = NULL;
    }
    rrdeng_read_lease_release(&pd->scratch_allocation);
    rrdeng_read_lease_release(&pd->extent_allocation);
    rrdeng_read_lease_release(&pd->router_allocation);
    rrdeng_read_lease_release(&pd->borrowed_allocation);
    pd->borrowed_allocation = reader->borrowed;
    reader->borrowed = (RRDENG_READ_LEASE){0};
    if(reader->newest) reader->newest->retained.next = pd;
    else reader->oldest = pd;
    reader->newest = pd;
    reader->page = (RRDENG_DEMAND_PAGE){0};
}

void rrdeng_reader_window_trim(RRDENG_READER *reader, time_t first) {
    reader->keep_from = MAX(first, reader->keep_from);
    while(reader->oldest && reader->oldest->last_time_s < reader->keep_from) {
        struct page_details *pd = reader->oldest;
        reader->oldest = pd->retained.next;
        if(reader->from.owner == pd) reader->from.valid = false;
        if(reader->replay && reader->replay->owner == pd) *reader->replay = (READER_VIEW){0};
        pdc_release_page_details(pd);
    }
    if(!reader->oldest) reader->newest = NULL;
    if(reader->pending_gap_valid && reader->pending_gap.last < reader->keep_from)
        reader->pending_gap_valid = false;
    if(reader->mode == READER_WINDOW && reader->page.data && reader->page.last < reader->keep_from) {
        rrdeng_read_lease_release(&reader->borrowed);
        release_front(reader);
        reader->page = (RRDENG_DEMAND_PAGE){0};
    }
}

RRDENG_DEMAND_STATUS rrdeng_reader_window_next(RRDENG_READER *reader, time_t keep_from,
                       const RRDENG_READ_OPERATION *operation, RRDENG_DEMAND_PAGE *page,
                       RRDENG_READ_ERROR *error) {
    if(reader->mode == READER_DEMAND && !reader->error.code)
        reader->error.code = RRDENG_READ_DESCRIPTOR;
    time_t minimum = reader->first;
    rrdeng_reader_window_trim(reader, keep_from);
    if(reader->mode == READER_WINDOW) {
        if(!reader->error.code && !rrdeng_read_operation_poll(operation))
            reader->error.code = RRDENG_READ_CANCELLED;
        if(!reader->error.code && !rrdeng_read_promise_valid(reader->promise))
            reader->error.code = RRDENG_READ_EXPIRED;
        if(reader->window_end || reader->error.code || reader->scanned_to >= reader->last) {
            *page = (RRDENG_DEMAND_PAGE){0};
            *error = reader->error;
            return error->code ? RRDENG_DEMAND_ERROR : RRDENG_DEMAND_END;
        }
        minimum = reader->scanned_to + 1;
        retain_front(reader, operation);
    }
    reader->mode = READER_WINDOW;
    reader->keep_from = MAX(reader->first, reader->keep_from);
    reader->front_floor = minimum;
    RRDENG_DEMAND_STATUS status = acquire_page(reader, minimum, operation, page, error);
    if(status == RRDENG_DEMAND_GAP) {
        reader->pending_gap = *page;
        reader->pending_gap_valid = true;
    }
    if(status == RRDENG_DEMAND_READY || status == RRDENG_DEMAND_GAP)
        reader->scanned_to = MIN(page->last, reader->last);
    else if(status == RRDENG_DEMAND_END) {
        reader->scanned_to = reader->last;
        reader->window_end = true;
    }
    return status;
}

static bool read_point(RRDENG_READER *reader, const RRDENG_DEMAND_PAGE *page, PGDC *cursor,
                        struct page_details *pd, uint32_t file, uint32_t position, STORAGE_POINT *point,
                        const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    *error = reader->error;
    if(error->code) return false;
    // Demand acquisition and the root output row own cancellation cadence, not each decoded point.
    if(position >= page->entries || !rrdeng_read_promise_valid(reader->promise)) {
        error->code = RRDENG_READ_EXPIRED;
        goto failed;
    }
    bool seek = cursor->pgd != page->data || cursor->position != position;
    if(seek) pgdc_reset(cursor, page->data, position);
    point->end_time_s = page->first + (time_t)position * page->cadence;
    point->start_time_s = point->end_time_s - page->cadence;
    bool valid = pgdc_get_next_point(cursor, position, point);
    if(seek) {
        reader->work.codec_prefix += cursor->codec_prefix;
        reader->work.counter_prefix += cursor->counter_prefix;
    }
    if(!valid || (point->flags & SP_FLAG_COUNTER_INVALID)) {
        error->code = RRDENG_READ_PAYLOAD;
        error->slot = position;
        if(pd) {
            error->file = file;
            error->block = pd->datafile.block;
            if(pd->page && !pd->private_page) {
                RRDENG_PAGE_PROVENANCE *provenance = pgc_page_custom_data(main_cache, pd->page);
                rrdeng_page_provenance_lock(provenance);
                if(!provenance->error.code) {
                    provenance->error = *error;
                    provenance->origin = RRDENG_PAGE_FAILED;
                }
                rrdeng_page_provenance_unlock(provenance);
            }
        }
        goto failed;
    }
    return true;
failed:
    reader->error = *error;
    return false;
}

bool rrdeng_reader_point(RRDENG_READER *reader, uint32_t position, STORAGE_POINT *point,
                        const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    // The legacy demand API retains per-point cancellation; bounded replay polls at operation boundaries.
    *error = reader->error;
    if(error->code) return false;
    if(!rrdeng_read_operation_poll(operation)) {
        error->code = RRDENG_READ_CANCELLED;
        reader->error = *error;
        return false;
    }
    struct page_details *pd = reader->front;
    return read_point(reader, &reader->page, &reader->cursor, pd,
                      pd && pd->datafile.ptr ? pd->datafile.ptr->fileno : 0, position, point, operation, error);
}

bool rrdeng_reader_window_visit(RRDENG_READER *reader, time_t first, time_t last,
                       rrdeng_window_visit_t visit, void *context,
                       const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    *error = reader->error;
    if(error->code) return false;
    if(!rrdeng_read_operation_poll(operation)) error->code = RRDENG_READ_CANCELLED;
    else if(!rrdeng_read_promise_valid(reader->promise)) error->code = RRDENG_READ_EXPIRED;
    else if(!visit || reader->mode != READER_WINDOW || first < reader->keep_from ||
            last > reader->scanned_to || last < first) error->code = RRDENG_READ_DESCRIPTOR;
    if(error->code) { reader->error = *error; return false; }

    struct page_details *front = reader->page.data ? reader->front : NULL;
    struct page_details *pd = reader->oldest ? reader->oldest : front;
    bool keep_visiting = true;
    while(pd && pd->first_time_s <= last) {
        if(first <= pd->last_time_s) {
            RRDENG_DEMAND_PAGE page = {
                .data = pd->private_page ? pd->private_page : pgc_page_data(pd->page),
                .first = pd->first_time_s, .last = pd->last_time_s, .cadence = pd->update_every_s,
                .entries = (pd->last_time_s - pd->first_time_s) / pd->update_every_s + 1,
            };
            // Overlapping descriptors contribute only the suffix selected by the forward cursor.
            time_t floor = pd == front ? reader->front_floor : pd->retained.first_position;
            uint64_t offset = (uint64_t)(MAX(MAX(first, floor), page.first) - page.first);
            uint64_t start = offset / page.cadence + (offset % page.cadence != 0);
            uint64_t end = (MIN(last, page.last) - page.first) / page.cadence;
            uint32_t file = pd == front ? (pd->datafile.ptr ? pd->datafile.ptr->fileno : 0) : pd->datafile.retained_file;
            PGDC cursor = {0};
            for(uint64_t i = start; i <= end; i++) {
                STORAGE_POINT point = STORAGE_POINT_UNSET;
                if(!read_point(reader, &page, &cursor, pd, file, (uint32_t)i, &point, NULL, error)) return false;
                reader->work.replay_points++;
                if(!visit(context, &point)) {
                    keep_visiting = false;
                    break;
                }
            }
        }
        // A physical page or the visitor's batch limit bounds the work between polls.
        if(!rrdeng_read_operation_poll(operation)) {
            error->code = RRDENG_READ_CANCELLED;
            reader->error = *error;
            return false;
        }
        if(!keep_visiting || pd == front) break;
        pd = pd->retained.next ? pd->retained.next : front;
    }
    return true;
}

static PGD *retained_page_data(struct page_details *pd) {
    return pd->private_page ? pd->private_page : (pd->page ? pgc_page_data(pd->page) : NULL);
}

static uint32_t retained_page_file(RRDENG_READER *reader, struct page_details *pd, struct page_details *front) {
    return pd == front ? (pd->datafile.ptr ? pd->datafile.ptr->fileno : 0) : pd->datafile.retained_file;
}

static time_t retained_page_floor(RRDENG_READER *reader, struct page_details *pd, struct page_details *front) {
    return pd == front ? reader->front_floor : pd->retained.first_position;
}

static struct page_details *retained_page_next(RRDENG_READER *reader, struct page_details *pd, struct page_details *front) {
    if(!pd || pd == front) return NULL;
    return pd->retained.next ? pd->retained.next : front;
}

static bool retained_page_geometry(RRDENG_READER *reader, struct page_details *pd, struct page_details *front,
                                   RRDENG_DEMAND_PAGE *page, time_t *floor, uint32_t *file) {
    if(!pd) return false;
    PGD *data = retained_page_data(pd);
    if(!data || !pd->update_every_s) return false;
    *page = (RRDENG_DEMAND_PAGE){
        .data = data,
        .first = pd->first_time_s,
        .last = pd->last_time_s,
        .cadence = pd->update_every_s,
        .entries = (uint32_t)((pd->last_time_s - pd->first_time_s) / pd->update_every_s + 1),
    };
    *floor = retained_page_floor(reader, pd, front);
    *file = retained_page_file(reader, pd, front);
    return true;
}

static struct page_details *retained_page_at(RRDENG_READER *reader, time_t first, struct page_details **front_out,
                                             time_t *floor, uint32_t *file) {
    struct page_details *front = reader->page.data ? reader->front : NULL;
    struct page_details *pd = reader->oldest ? reader->oldest : front;
    while(pd) {
        RRDENG_DEMAND_PAGE page;
        if(retained_page_geometry(reader, pd, front, &page, floor, file) && page.last >= first) {
            *front_out = front;
            return pd;
        }
        pd = retained_page_next(reader, pd, front);
    }
    *front_out = front;
    return NULL;
}

static RRDENG_DEMAND_PAGE retained_gap(RRDENG_READER *reader, struct page_details *pd, struct page_details *front,
                                       bool *valid) {
    if(pd && pd != front && pd->retained.has_preceding_gap) {
        *valid = true;
        return (RRDENG_DEMAND_PAGE){
            .first = pd->retained.preceding_gap_first,
            .last = pd->first_time_s - 1,
            .cadence = pd->update_every_s,
        };
    }
    // A gap before the current front is not a trailing gap once that front is exhausted.
    if(reader->pending_gap_valid && (pd ? reader->pending_gap.first < pd->first_time_s : !front)) {
        *valid = true;
        return reader->pending_gap;
    }
    *valid = false;
    return (RRDENG_DEMAND_PAGE){0};
}

static void position_from_decoder(RRDENG_READER *reader, PGD *page, uint32_t position) {
    pgdc_reset(&reader->from.decoder, page, position);
    reader->work.codec_prefix += reader->from.decoder.codec_prefix;
    reader->work.counter_prefix += reader->from.decoder.counter_prefix;
}

static bool initialize_from_snapshot(RRDENG_READER *reader, time_t first,
                                     const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    struct page_details *front;
    time_t floor;
    uint32_t file;
    struct page_details *pd = retained_page_at(reader, first, &front, &floor, &file);
    if(!pd) {
        reader->from = (READER_SNAPSHOT){0};
        return true;
    }
    RRDENG_DEMAND_PAGE page;
    retained_page_geometry(reader, pd, front, &page, &floor, &file);
    time_t lower = MAX(MAX(first, floor), page.first);
    uint64_t offset = (uint64_t)(lower - page.first);
    uint32_t position = (uint32_t)(offset / page.cadence + (offset % page.cadence != 0));
    // Initial creation initializes the codec. Restoring an existing snapshot never calls pgdc_reset.
    position_from_decoder(reader, page.data, position);
    reader->from.owner = pd;
    reader->from.first = first;
    reader->from.file = file;
    reader->from.gap = retained_gap(reader, pd, front, &reader->from.gap_valid);
    reader->from.valid = true;
    (void)operation;
    (void)error;
    return true;
}

static bool position_window(RRDENG_READER *reader, time_t first, time_t last, READER_VIEW *view,
                            const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    *error = reader->error;
    if(error->code) return false;
    if(!rrdeng_read_operation_poll(operation)) error->code = RRDENG_READ_CANCELLED;
    else if(!rrdeng_read_promise_valid(reader->promise)) error->code = RRDENG_READ_EXPIRED;
    else if(reader->mode != READER_WINDOW || first < reader->keep_from || last > reader->scanned_to || last < first)
        error->code = RRDENG_READ_DESCRIPTOR;
    if(error->code) {
        reader->error = *error;
        return false;
    }
    if(!reader->from.valid && !initialize_from_snapshot(reader, first, operation, error)) return false;
    struct page_details *front;
    time_t floor = 0;
    uint32_t file = 0;
    struct page_details *pd = retained_page_at(reader, first, &front, &floor, &file);
    if(!view) {
        // Only a pull replay needs its decoder to survive the callback.
        if(!reader->replay) {
            if(!rrdeng_read_lease_resize(&reader->allocation, reader_bytes(reader->owns_promise) + sizeof(*view))) {
                reader->error.code = RRDENG_READ_ACCOUNTING;
                *error = reader->error;
                return false;
            }
            reader->replay = mallocz(sizeof(*view));
        }
        view = reader->replay;
    }
    *view = (READER_VIEW){
        .owner = pd,
        .first = first,
        .last = last,
        .floor = floor,
        .file = file,
        .active = true,
    };
    view->delivered = first - 1;
    view->gap = retained_gap(reader, pd, front, &view->gap_valid);
    view->end = pd == NULL && !view->gap_valid;
    if(!pd) return true;
    RRDENG_DEMAND_PAGE page;
    retained_page_geometry(reader, pd, front, &page, &floor, &file);
    time_t lower = MAX(MAX(first, floor), page.first);
    uint64_t offset = (uint64_t)(lower - page.first);
    uint32_t start = (uint32_t)(offset / page.cadence + (offset % page.cadence != 0));
    if(reader->from.valid && reader->from.owner == pd) {
        if(reader->from.decoder.pgd != page.data) {
            error->code = RRDENG_READ_DESCRIPTOR;
            reader->error = *error;
            return false;
        }
        // Copy every live decoder field, including Gorilla and native counter state.
        view->decoder = reader->from.decoder;
        while(view->decoder.position < start) {
            STORAGE_POINT suppressed = STORAGE_POINT_UNSET;
            if(!read_point(reader, &page, &view->decoder, pd, file,
                           view->decoder.position, &suppressed, operation, error))
                return false;
            reader->work.replay_points++;
        }
    } else {
        // A real page transition is not a snapshot restore; read_point initializes this page once.
        view->decoder = (PGDC){0};
        view->decoder.position = start;
    }
    return true;
}

bool rrdeng_reader_window_begin(RRDENG_READER *reader, time_t first, time_t last,
                                const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    return position_window(reader, first, last, NULL, operation, error);
}

void rrdeng_reader_window_reset(RRDENG_READER *reader) {
    if(reader->replay) *reader->replay = (READER_VIEW){0};
}

bool rrdeng_reader_window_extend(RRDENG_READER *reader, time_t last, RRDENG_READ_ERROR *error) {
    *error = reader->error;
    if(error->code) return false;
    READER_VIEW *view = reader->replay;
    if(!view || !view->active || last < view->last || last > reader->scanned_to) {
        error->code = RRDENG_READ_DESCRIPTOR;
        reader->error = *error;
        return false;
    }
    view->last = last;
    view->end = !view->owner && !view->gap_valid;
    return true;
}

RRDENG_DEMAND_STATUS rrdeng_reader_window_read(RRDENG_READER *reader, STORAGE_POINT *point,
                                               const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    *error = reader->error;
    if(error->code) return RRDENG_DEMAND_ERROR;
    READER_VIEW *view = reader->replay;
    if(!view || !view->active) {
        error->code = RRDENG_READ_DESCRIPTOR;
        reader->error = *error;
        return RRDENG_DEMAND_ERROR;
    }
    while(!view->end) {
        if(view->gap_valid) {
            time_t duration = view->gap.last - view->gap.first + 1;
            if(view->gap.cadence && duration >= (time_t)view->gap.cadence) {
                time_t marker = MAX(view->gap.first + duration % view->gap.cadence, view->first);
                if(marker <= view->last) {
                    *point = STORAGE_POINT_UNSET;
                    point->start_time_s = marker - view->gap.cadence;
                    point->end_time_s = marker;
                    // The provider maps a missing interval to its ordinary stale marker.
                    point->sum = NAN;
                    view->gap_valid = false;
                    reader->work.replay_points++;
                    view->delivered = marker;
                    view->last_gap = true;
                    return RRDENG_DEMAND_READY;
                }
                // A larger bound can still reach this marker, so the gap stays retained.
                if(marker <= reader->scanned_to) {
                    view->end = true;
                    break;
                }
            }
            view->gap_valid = false;
            continue;
        }
        struct page_details *front = reader->page.data ? reader->front : NULL;
        RRDENG_DEMAND_PAGE page;
        time_t floor;
        uint32_t file;
        if(!retained_page_geometry(reader, view->owner, front, &page, &floor, &file)) {
            view->end = true;
            break;
        }
        if(view->decoder.position >= page.entries) {
            view->owner = retained_page_next(reader, view->owner, front);
            view->decoder = (PGDC){0};
            view->gap = retained_gap(reader, view->owner, front, &view->gap_valid);
            if(!view->owner && !view->gap_valid) {
                view->end = true;
                break;
            }
            continue;
        }
        time_t timestamp = page.first + (time_t)view->decoder.position * page.cadence;
        if(timestamp <= view->delivered) {
            // An overlapping retained page starts after the last delivered time, never at position 0.
            uint64_t skip = (uint64_t)(view->delivered - page.first) / page.cadence + 1;
            view->decoder.position = (uint32_t)MIN(skip, (uint64_t)page.entries);
            continue;
        }
        if(timestamp > view->last) {
            view->end = true;
            break;
        }
        if(!read_point(reader, &page, &view->decoder, view->owner, file,
                       view->decoder.position, point, operation, error))
            return RRDENG_DEMAND_ERROR;
        reader->work.replay_points++;
        view->delivered = point->end_time_s;
        view->last_gap = false;
        return RRDENG_DEMAND_READY;
    }
    *error = reader->error;
    return error->code ? RRDENG_DEMAND_ERROR : RRDENG_DEMAND_END;
}

bool rrdeng_reader_window_release(RRDENG_READER *reader, time_t first,
                                  const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    *error = reader->error;
    if(error->code) return false;
    if(first < reader->keep_from) return true;
    if(first > reader->scanned_to) {
        // A release may reach the first unscanned second. Scan that boundary so replay can start at from.
        if(first != nd_time_t_add_saturating(reader->scanned_to, 1) || first > reader->last) {
            error->code = RRDENG_READ_DESCRIPTOR;
            reader->error = *error;
            return false;
        }
        RRDENG_DEMAND_PAGE boundary;
        RRDENG_DEMAND_STATUS status = rrdeng_reader_window_next(reader, first, operation, &boundary, error);
        if(status == RRDENG_DEMAND_ERROR) {
            reader->error = *error;
            return false;
        }
    }
    if(first == reader->keep_from && reader->from.valid && reader->from.first == first) return true;
    // Fold/decode the discarded prefix privately, then retain the exact next-unread state.
    READER_VIEW lower;
    if(!position_window(reader, first, first, &lower, operation, error)) return false;
    reader->from = (READER_SNAPSHOT){
        .decoder = lower.decoder,
        .owner = lower.owner,
        .first = first,
        .file = lower.file,
        .gap = lower.gap,
        .valid = lower.owner != NULL,
        .gap_valid = lower.gap_valid,
    };
    // On a different retained page, begin has positioned the slot but no read has initialized its decoder.
    if(reader->from.valid && !reader->from.decoder.pgd)
        position_from_decoder(reader, retained_page_data(reader->from.owner), reader->from.decoder.position);
    rrdeng_reader_window_reset(reader);
    rrdeng_reader_window_trim(reader, first);
    return true;
}

bool rrdeng_reader_counter_before(RRDENG_READER *reader, uint32_t position, double *counter,
                                 const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    *error = reader->error;
    if(error->code) return false;
    if(!rrdeng_read_operation_poll(operation)) {
        error->code = RRDENG_READ_CANCELLED;
        goto failed;
    }
    if(!rrdeng_read_promise_valid(reader->promise)) {
        error->code = RRDENG_READ_EXPIRED;
        goto failed;
    }
    if(position > reader->page.entries || !rrdeng_page_type_is_counter(pgd_type(reader->page.data))) {
        error->code = RRDENG_READ_PAYLOAD;
        error->slot = position;
        goto failed;
    }
    double value = pgd_counter_anchor(reader->page.data);
    if(position) {
        STORAGE_POINT prefix = STORAGE_POINT_UNSET;
        if(!rrdeng_reader_point(reader, position - 1, &prefix, operation, error)) return false;
        // Missing samples hide their value, but the recurrence still carries resets and the finite origin.
        value = reader->cursor.counter_value;
    }
    if(!isfinite(value)) {
        error->code = RRDENG_READ_PAYLOAD;
        error->slot = position;
        goto failed;
    }
    *counter = value;
    return true;
failed:
    reader->error = *error;
    return false;
}

PGD *rrdeng_reader_window_page(RRDENG_READER *reader) {
    return reader->replay && reader->replay->owner ? retained_page_data(reader->replay->owner) : NULL;
}

uint32_t rrdeng_reader_window_position(RRDENG_READER *reader) {
    return reader->replay && reader->replay->decoder.position ? reader->replay->decoder.position - 1 : 0;
}

bool rrdeng_reader_window_last_gap(RRDENG_READER *reader) {
    return reader->replay && reader->replay->last_gap;
}

bool rrdeng_reader_window_counter_before(RRDENG_READER *reader, uint32_t position, double *counter,
                                         const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    *error = reader->error;
    if(error->code) return false;
    const READER_VIEW *view = reader->replay;
    if(!view || !view->active || !view->owner) {
        error->code = RRDENG_READ_DESCRIPTOR;
        reader->error = *error;
        return false;
    }
    struct page_details *front = reader->page.data ? reader->front : NULL;
    RRDENG_DEMAND_PAGE page;
    time_t floor;
    uint32_t file;
    if(!retained_page_geometry(reader, view->owner, front, &page, &floor, &file) ||
       position > page.entries || !rrdeng_page_type_is_counter(pgd_type(page.data))) {
        error->code = RRDENG_READ_PAYLOAD;
        error->slot = position;
        reader->error = *error;
        return false;
    }
    double value = pgd_counter_anchor(page.data);
    if(position) {
        PGDC prefix = reader->from.valid && reader->from.owner == view->owner ?
            reader->from.decoder : (PGDC){0};
        STORAGE_POINT point = STORAGE_POINT_UNSET;
        if(!read_point(reader, &page, &prefix, view->owner, file, position - 1,
                       &point, operation, error))
            return false;
        value = prefix.counter_value;
    }
    if(!isfinite(value)) {
        error->code = RRDENG_READ_PAYLOAD;
        error->slot = position;
        reader->error = *error;
        return false;
    }
    *counter = value;
    return true;
}

RRDENG_READER_WORK rrdeng_reader_work(const RRDENG_READER *reader) {
    return reader->work;
}

void rrdeng_reader_close(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation) {
    if(!reader) return;
    if(reader->request) __atomic_store_n(&reader->request->workers_should_stop, true, __ATOMIC_RELEASE);
    drain_reader(reader, operation);
    rrdeng_read_lease_release(&reader->borrowed);
    while(reader->oldest) {
        struct page_details *pd = reader->oldest;
        reader->oldest = pd->retained.next;
        pdc_release_page_details(pd);
    }
    release_front(reader);
    if(reader->owns_promise) rrdeng_read_unfreeze_metric(reader->own_promise);
    pdc_query_metric_release(reader->metric);
    RRDENG_READ_LEASE allocation = reader->allocation;
    freez(reader->replay);
    freez(reader);
    rrdeng_read_lease_release(&allocation);
}

bool rrdeng_counter_recover(STORAGE_METRIC_HANDLE *smh, double *counter) {
    METRIC *metric = (METRIC *)smh;
    time_t first, last;
    mrg_metric_get_retention(main_mrg, metric, &first, &last, NULL);
    if(first <= 0 || last < first) return false;
    RRDENG_READER *reader = NULL;
    RRDENG_READ_ERROR error;
    if(!rrdeng_reader_open(metric, NULL, last, last, NULL, &reader, &error)) return false;
    RRDENG_DEMAND_PAGE page;
    bool usable = rrdeng_reader_acquire(reader, last, NULL, &page, &error) == RRDENG_DEMAND_READY &&
                  rrdeng_page_type_is_counter(pgd_type(page.data));
    STORAGE_POINT point = STORAGE_POINT_UNSET;
    for(uint32_t position = 0; usable && position < page.entries; position++)
        usable = rrdeng_reader_point(reader, position, &point, NULL, &error);
    if(usable && isfinite(reader->cursor.counter_value)) *counter = reader->cursor.counter_value;
    else usable = false;
    rrdeng_reader_close(reader, NULL);
    return usable;
}

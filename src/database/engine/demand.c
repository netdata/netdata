// SPDX-License-Identifier: GPL-3.0-or-later

#include "demand.h"
#include "read-footprint.h"

// A published page keeps its own pin and decoder identity after the disk workers finish.
typedef struct reader_page {
    RRDENG_DEMAND_PAGE geometry;
    PGC_PAGE *shared;
    struct rrdengine_datafile *datafile;
    struct reader_page *next;
    RRDENG_READ_LEASE allocation, backing;
    time_t floor, preceding_gap_first, preceding_gap_last;
    uint32_t preceding_gap_cadence;
    uint8_t page_type;
    bool private_data, has_preceding_gap;
    RRDENG_PAGE_LOCATION location;
    RRDENG_PAGE_TICKET *ticket;
} READER_PAGE;

typedef struct {
    PGDC decoder;
    READER_PAGE *owner;
    time_t first;
    bool valid;
} READER_SNAPSHOT;

typedef struct {
    PGDC decoder;
    READER_PAGE *owner;
    time_t first, last, delivered;
    RRDENG_DEMAND_PAGE gap;
    bool active, end, gap_valid, last_gap;
} READER_VIEW;

struct rrdeng_reader {
    METRIC *metric;
    READER_PAGE *front, *oldest, *newest;
    struct page_details *pending;
    PDC *request;
    const RRDENG_READ_PROMISE *promise;
    PGDC cursor;
    time_t first, last;
    RRDENG_READ_ERROR error;
    RRDENG_READ_LEASE allocation;
    uint32_t verified_file, verified_page;
    RRDENG_READER_WORK work;
    time_t keep_from, scanned_to;
    enum { READER_UNUSED, READER_DEMAND, READER_WINDOW } mode;
    bool window_end, owns_promise, anchor_pins, from_anchor, to_anchor;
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
} CADENCE_CHECK;

static void check_page_cadence(CADENCE_CHECK *check, time_t first, time_t last, uint32_t cadence) {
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

// journal_pages_verified bounds the entire list before either search.
// One guard covers its probes. Keep the operation poll at each probe.
static bool journal_first_page(struct rrdengine_journalfile *journal, size_t offset, uint32_t entries,
                               uint64_t base, time_t minimum, const RRDENG_READ_OPERATION *operation,
                               uint32_t *position, struct journal_page_list *page) {
    *position = entries;
    if(!entries) return true;
    uint8_t *start = (uint8_t *)journal->mmap.data + offset;
    const size_t bytes = (size_t)entries * sizeof(*page);
    PROTECTED_ACCESS_SETUP(start, bytes, "dbengine journal", "read");
    if(!no_signal_received) return false;
    uint32_t lo = 0, hi = entries;
    while(lo < hi) {
        if(!rrdeng_read_operation_poll(operation)) return false;
        uint32_t mid = lo + (hi - lo) / 2;
        struct journal_page_list probe;
        memcpy(&probe, start + (size_t)mid * sizeof(probe), sizeof(probe));
        if(base + probe.delta_end_s < (uint64_t)minimum) lo = mid + 1;
        else { hi = mid; *page = probe; }
    }
    *position = lo;
    return true;
}

static bool journal_metric_overlaps(struct rrdengine_journalfile *journal,
                                    const struct journal_v2_header *header, const struct journal_metric_list *metric,
                                    time_t first, time_t last, bool *overlaps) {
    *overlaps = false;
    size_t offset;
    RRDENG_READ_ERROR error = {0};
    if(!journal_pages_verified(journal, metric, true, NULL, &error, &offset))
        return false;
    uint64_t base = header->start_time_ut / USEC_PER_SEC;
    uint32_t lo;
    struct journal_page_list page = {0};
    if(!journal_first_page(journal, offset, metric->entries, base, first, NULL, &lo, &page))
        return false;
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

static void remember_page_list(RRDENG_READER *reader, uint32_t file, uint32_t offset) {
    reader->verified_file = file;
    reader->verified_page = offset;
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
    // PGC can win every lookup. Keep the first verified list even then.
    if(!reader->verified_page)
        remember_page_list(reader, file->fileno, metric.page_offset);
    time_t base = header.start_time_ut / USEC_PER_SEC;
    uint32_t lo;
    struct journal_page_list page = {0};
    if(!journal_first_page(journal, offset, metric.entries, (uint64_t)base, minimum, operation, &lo, &page))
        return false;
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
        // Keep the winning list verified across successive lookups. A journal
        // for the same metric beyond the requested range must not evict it.
        remember_page_list(reader, file->fileno, metric.page_offset);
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
    if(failed_journal(reader_context(reader), minimum, reader->last, error)) return false;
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

static void park_page(RRDENG_READER *reader, READER_PAGE *pin) {
    if(!pin->geometry.data) return;
    if(reader->cursor.pgd == pin->geometry.data) reader->cursor = (PGDC){0};
    if(reader->from.owner == pin) reader->from = (READER_SNAPSHOT){0};
    if(pin->datafile) {
        datafile_release(pin->datafile, DATAFILE_ACQUIRE_PAGE_DETAILS);
        pin->datafile = NULL;
    }
    if(pin->shared) {
        rrdeng_release_observed_page(&pin->allocation, main_cache, pin->shared);
        pin->shared = NULL;
    }
    if(pin->private_data) {
        pgd_free(pin->geometry.data);
        pin->private_data = false;
    }
    pin->geometry.data = NULL;
    rrdeng_read_lease_release(&pin->backing);
}

static void release_page(RRDENG_READER *reader, READER_PAGE *pin) {
    if(reader->replay && reader->replay->owner == pin) *reader->replay = (READER_VIEW){0};
    park_page(reader, pin);
    // A failed publish may have borrowed resources without establishing geometry.data.
    if(pin->datafile) datafile_release(pin->datafile, DATAFILE_ACQUIRE_PAGE_DETAILS);
    if(pin->shared) rrdeng_release_observed_page(&pin->allocation, main_cache, pin->shared);
    rrdeng_read_lease_release(&pin->backing);
    rrdeng_page_ticket_release(pin->ticket);
    RRDENG_READ_LEASE allocation = pin->allocation;
    freez(pin);
    rrdeng_read_lease_release(&allocation);
}

static void release_front(RRDENG_READER *reader) {
    if(reader->pending) {
        pdc_release_page_details(reader->pending);
        reader->pending = NULL;
    }
    if(reader->front) {
        release_page(reader, reader->front);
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
    if(reader->front && reader->front->geometry.data &&
       minimum >= reader->front->geometry.first && minimum <= reader->front->geometry.last) {
        *out = reader->front->geometry;
        return RRDENG_DEMAND_READY;
    }
    drain_reader(reader, operation);
    release_front(reader);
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
    RRDENG_READ_LEASE allocation;
    if(!rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_WORKSPACE, sizeof(READER_PAGE), &allocation)) {
        candidate_release(reader, &candidate);
        error->code = RRDENG_READ_ACCOUNTING;
        goto failed;
    }
    READER_PAGE *pin = callocz(1, sizeof(*pin));
    reader->front = pin;
    pin->allocation = allocation;
    pin->geometry = (RRDENG_DEMAND_PAGE){.first = candidate.first, .last = candidate.last, .cadence = candidate.cadence};
    pin->floor = minimum;
    if(candidate.page) {
        // The acquired PGC reference moves directly to the reader.
        pin->shared = candidate.page;
        candidate.page = NULL;
    }
    else {
        struct page_details *pd = pdc_demand_page(operation, !grouped);
        if(!pd) {
            candidate_release(reader, &candidate);
            error->code = RRDENG_READ_ACCOUNTING;
            goto failed;
        }
        reader->pending = pd;
        pin->location.file = candidate.file->fileno;
        pin->location.block = candidate.block;
        pd->metric_id = mrg_metric_id(main_mrg, reader->metric);
        pd->first_time_s = candidate.first; pd->last_time_s = candidate.last;
        pd->update_every_s = candidate.cadence;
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
    READER_PAGE *pin = reader->front;
    RRDENG_DEMAND_PAGE *page = &pin->geometry;
    struct page_details *pd = reader->pending;
    if(pd && pd->error.code) { *error = pd->error; goto failed; }
    if(!rrdeng_read_operation_poll(operation)) { error->code = RRDENG_READ_CANCELLED; goto failed; }
    if(!rrdeng_read_promise_valid(reader->promise)) { error->code = RRDENG_READ_EXPIRED; goto failed; }
    PGC_PAGE *shared = pd ? pd->page : pin->shared;
    PGD *private_data = pd ? pd->private_page : NULL;
    PGD *data = private_data ? private_data : shared ? pgc_page_data(shared) : NULL;
    if(!data || data == PGD_EMPTY || (pd && !pdc_page_status_check(pd, PDC_PAGE_READY))) {
        error->code = RRDENG_READ_PAYLOAD; goto failed;
    }
    if(!private_data) {
        RRDENG_PAGE_PROVENANCE *provenance = pgc_page_custom_data(main_cache, shared);
        rrdeng_page_provenance_lock(provenance);
        *error = provenance->error;
        if(!error->code && reader->anchor_pins && !pin->location.bytes && !pin->ticket) {
            pin->location = rrdeng_page_provenance_location(provenance);
            if(!pin->location.bytes && provenance->origin == RRDENG_PAGE_COLLECTED) {
                if(rrdeng_read_lease_resize(&pin->allocation, sizeof(*pin) + rrdeng_page_ticket_bytes()))
                    pin->ticket = rrdeng_page_ticket_acquire(provenance);
                else
                    error->code = RRDENG_READ_ACCOUNTING;
            }
        }
        rrdeng_page_provenance_unlock(provenance);
        if(error->code) goto failed;
    }
    if(private_data && reader->anchor_pins && !pin->location.bytes) {
        pin->location = (RRDENG_PAGE_LOCATION){
            .file = pd->datafile.ptr->fileno, .block = pd->datafile.block,
            .bytes = pd->datafile.bytes, .slot = pd->extent_slot,
        };
    }
    if(reader->promise->check_cadence && page->cadence != reader->promise->cadence) {
        error->code = RRDENG_READ_EXPIRED; goto failed;
    }
    uint64_t entries = page->cadence && page->last >= page->first ?
        (uint64_t)(page->last - page->first) / page->cadence + 1 : 0;
    if(!entries || entries > UINT32_MAX || entries > pgd_slots_used(data) ||
       (page->last - page->first) % page->cadence) {
        error->code = RRDENG_READ_DESCRIPTOR; goto failed;
    }
    if(!private_data && !rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_BORROWED,
                                                   pgd_memory_footprint(data), &pin->backing)) {
        error->code = RRDENG_READ_ACCOUNTING; goto failed;
    }
    if(pd) {
        // The member publishes after its own error and promise checks, even when its peers drained first.
        pin->datafile = pd->datafile.ptr;
        pd->datafile.ptr = NULL;
        pd->status &= ~PDC_PAGE_DATAFILE_ACQUIRED;
        pin->shared = shared;
        pd->page = NULL;
        if(private_data) {
            pin->private_data = true;
            pin->backing = pd->private_allocation;
            pd->private_allocation = (RRDENG_READ_LEASE){0};
            pd->private_page = NULL;
        }
        pdc_release_page_details(pd);
        reader->pending = NULL;
    }
    page->data = data;
    pin->page_type = pgd_type(data);
    page->entries = (uint32_t)entries;
    reader->work.pages++;
    pgdc_reset(&reader->cursor, data, 0);
    *out = *page;
    return RRDENG_DEMAND_READY;
failed:
    reader->error = *error;
    return RRDENG_DEMAND_ERROR;
}

static bool start_disk_request(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation,
                               RRDENG_READ_ERROR *error) {
    reader->request = pdc_create_demand(reader->metric, reader->first, reader->last, reader->pending, operation, error);
    return reader->request != NULL;
}

struct rrdeng_read_ahead {
    RRDENG_READER *owner;
    const RRDENG_READ_OPERATION *operation;
    RRDENG_EXTENT_WANTS wants;
};

static void release_wants(RRDENG_EXTENT_WANTS *wants) {
    freez(wants->pages);
    rrdeng_read_lease_release(&wants->allocation);
}

static bool dispatch_page(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation,
                          RRDENG_READ_ERROR *error) {
    struct page_details *pd = reader->pending;
    if(pd) {
        if(!start_disk_request(reader, operation, error)) {
            reader->error = *error;
            return false;
        }
        // Demand has already resolved the extent. Only the requested page belongs to this reader.
        EPDL *list = NULL;
        struct rrdeng_read_ahead ahead = {.owner = reader, .operation = operation};
        if(pdc_demand_extent_add(&list, reader->request, NULL, NULL)) {
            if(operation && operation->read_ahead)
                operation->read_ahead(operation->context, &ahead);
            if(!rrdeng_read_operation_poll(operation)) epdl_dispatch_failed(list, RRDENG_READ_CANCELLED);
            else pdc_demand_extent_submit(list, ahead.wants.count ? &ahead.wants : NULL);
        }
        drain_reader(reader, operation);
        release_wants(&ahead.wants);
    }
    return true;
}

static RRDENG_DEMAND_STATUS acquire_page(RRDENG_READER *reader, time_t minimum,
                       const RRDENG_READ_OPERATION *operation, RRDENG_DEMAND_PAGE *out,
                       RRDENG_READ_ERROR *error) {
    RRDENG_DEMAND_STATUS status = prepare_page(reader, minimum, false, operation, out, error);
    if(status != RRDENG_DEMAND_READY || out->data) return status;
    if(!dispatch_page(reader, operation, error)) return RRDENG_DEMAND_ERROR;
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
    const struct page_details *pa = a->reader->pending;
    const struct page_details *pb = b->reader->pending;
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
    if(m->status == RRDENG_DEMAND_GAP) m->reader->pending_gap = page;
    m->disk = m->reader->pending != NULL;
    *last = m->status == RRDENG_DEMAND_GAP ? page.last : m->reader->front->geometry.last;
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
static void select_successors(RRDENG_EXTENT_WANTS *wants, RRDENG_READER *reader, time_t minimum, time_t end,
                              const struct page_details *head, const RRDENG_READ_OPERATION *op,
                              RRDENG_GROUP_WORK *work) {
    for(size_t probe = 0; probe < MAX_PAGES_PER_EXTENT && minimum <= end &&
        wants->count < MAX_PAGES_PER_EXTENT && rrdeng_read_operation_poll(op); probe++) {
        DEMAND_CANDIDATE candidate = {0};
        RRDENG_READ_ERROR ignored = {0};
        if(work) work->ahead_searches++;
        bool found = select_candidate(reader, minimum, &candidate, NULL, op, &ignored);
        bool cached = candidate.page != NULL;
        bool in_file = candidate.file == head->datafile.ptr && candidate.block <= head->datafile.block;
        bool in_extent = in_file && candidate.block == head->datafile.block && candidate.bytes == head->datafile.bytes;
        found = found && (cached || in_file) && candidate.cadence &&
                candidate.first > 0 && candidate.first <= end && candidate.last >= MAX(minimum, candidate.first) &&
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
        // A second alias can have a longer horizon than the first.
        for(size_t i = 0; in_extent && i < wants->count; i++)
            if(wants->pages[i].metric == reader->metric && wants->pages[i].first == first)
                in_extent = false;
        if(!in_extent) {
            // Advance past a page the normal reader already has, or one in an earlier block.
            // Neither needs a slot in this extent's batch.
            if(last >= end) break;
            minimum = last + 1;
            continue;
        }
        if(wants->count == wants->capacity) {
            size_t previous = wants->capacity;
            size_t capacity = previous ? MIN(MAX_PAGES_PER_EXTENT, previous * 2) : 4;
            size_t bytes = capacity * sizeof(*wants->pages);
            if(!previous) {
                if(!rrdeng_read_lease_acquire(op, RRDENG_READ_MEMORY_WORKSPACE, bytes, &wants->allocation)) break;
            }
            else if(!rrdeng_read_lease_resize(&wants->allocation, bytes + previous * sizeof(*wants->pages))) break;
            wants->pages = reallocz(wants->pages, bytes);
            wants->capacity = capacity;
            if(previous) rrdeng_read_lease_resize(&wants->allocation, bytes);
        }
        wants->pages[wants->count++] = (RRDENG_EXTENT_WANT){reader->metric, first, last, cadence};
        if(last >= end) break;
        minimum = last + 1;
    }
}

bool rrdeng_read_ahead_offer(struct rrdeng_read_ahead *ahead, RRDENG_GROUP_RANGE range,
                             const RRDENG_READER *active, time_t through) {
    const struct page_details *head = ahead->owner->pending;
    if(!rrdeng_read_promise_valid(range.promise) || (active && (active->error.code || active->window_end)))
        return true;
    // Probe with the same bounds as the eventual demand, without moving or opening the peer.
    RRDENG_READER probe = {
        .metric = range.metric, .promise = range.promise, .allocation = ahead->owner->front->allocation,
        .first = MAX(range.first, range.promise->first), .last = MIN(range.last, range.promise->last),
    };
    if(reader_context(&probe) != reader_context(ahead->owner)) return true;
    if(active && active->promise == range.promise && active->metric == range.metric) {
        probe.verified_file = active->verified_file;
        probe.verified_page = active->verified_page;
    }
    time_t minimum = probe.first, end = MIN(through, probe.last);
    if(active && active->mode == READER_WINDOW) {
        if(active->scanned_to >= end) return true;
        minimum = MAX(minimum, active->scanned_to + 1);
    }
    if(probe.metric == ahead->owner->metric && minimum >= head->first_time_s && minimum <= head->last_time_s) {
        if(head->last_time_s >= end) return true;
        minimum = head->last_time_s + 1;
    }
    select_successors(&ahead->wants, &probe, minimum, end, head, ahead->operation, NULL);
    return ahead->wants.count < MAX_PAGES_PER_EXTENT && rrdeng_read_operation_poll(ahead->operation);
}

static void group_load_extent(RRDENG_READ_GROUP *group, const RRDENG_READ_OPERATION *op) {
    GROUP_MEMBER *first = group->order[group->at];
    struct rrdengine_instance *ctx = reader_context(first->reader);
    const struct page_details *head = first->reader->pending;
    EPDL *list = NULL;
    size_t end = group->at;
    while(end < group->used) {
        GROUP_MEMBER *m = group->order[end];
        struct page_details *pd = m->reader->pending;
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
            time_t last = m->reader->front->geometry.last;
            if(last < m->reader->last)
                select_successors(&group->wants, m->reader, last + 1, m->reader->last, head, op, &group->work);
        }
        // The time slice controls delivery. A selected metric just beyond it can still share this extent.
        for(size_t i = 0; i < group->count && group->wants.count < MAX_PAGES_PER_EXTENT; i++) {
            GROUP_MEMBER *m = &group->members[i];
            if(m->done || reader_context(m->reader) != ctx) continue;
            const READER_PAGE *pin = m->reader->front;
            time_t minimum = m->next;
            if(pin && pin->geometry.last >= minimum) {
                if(pin->geometry.last >= m->reader->last) continue;
                struct rrdengine_datafile *file = m->reader->pending ? m->reader->pending->datafile.ptr : pin->datafile;
                if(file && (file != head->datafile.ptr || pin->location.block >= head->datafile.block)) continue;
                minimum = pin->geometry.last + 1;
            }
            select_successors(&group->wants, m->reader, minimum, m->reader->last, head, op, &group->work);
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
        release_front(r);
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
        RRDENG_DEMAND_PAGE page = m->reader->pending_gap;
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
    release_wants(&group->wants);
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

static bool ensure_window_page(RRDENG_READER *reader, READER_PAGE *pin,
                               const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    if(pin->geometry.data) return true;
    if(!rrdeng_read_promise_valid(reader->promise) || !rrdeng_read_operation_poll(operation)) {
        error->code = rrdeng_read_promise_valid(reader->promise) ? RRDENG_READ_CANCELLED : RRDENG_READ_EXPIRED;
        goto failed;
    }
    RRDENG_PAGE_LOCATION location = pin->location;
    if(!location.bytes && pin->ticket)
        location = rrdeng_page_ticket_location(pin->ticket);
    Word_t section = (Word_t)reader_context(reader);
    Word_t metric_id = mrg_metric_id(main_mrg, reader->metric);
    reader->work.main_lookups++;
    PGC_PAGE *cached = pgc_page_get_and_acquire(main_cache, section, metric_id, pin->geometry.first, PGC_SEARCH_EXACT);
    if(cached) {
        rrdeng_observe_page(&pin->allocation, main_cache, cached, true);
        RRDENG_PAGE_PROVENANCE *provenance = pgc_page_custom_data(main_cache, cached);
        rrdeng_page_provenance_lock(provenance);
        if(!location.bytes && pin->ticket)
            location = rrdeng_page_ticket_location(pin->ticket);
        PGD *pgd = pgc_page_data(cached);
        bool same = !provenance->error.code && pgd && pgd != PGD_EMPTY &&
                    pgd_type(pgd) == pin->page_type && pgd_slots_used(pgd) >= pin->geometry.entries &&
                    ((pin->ticket && provenance->ticket == pin->ticket) ||
                     rrdeng_page_location_equal(location, rrdeng_page_provenance_location(provenance)));
        rrdeng_page_provenance_unlock(provenance);
        if(same) {
            if(!rrdeng_read_operation_poll(operation) || !rrdeng_read_promise_valid(reader->promise)) {
                rrdeng_release_observed_page(&pin->allocation, main_cache, cached);
                error->code = rrdeng_read_promise_valid(reader->promise) ? RRDENG_READ_CANCELLED : RRDENG_READ_EXPIRED;
                goto failed;
            }
            if(!rrdeng_read_lease_acquire(operation, RRDENG_READ_MEMORY_BORROWED,
                                          pgd_memory_footprint(pgd), &pin->backing)) {
                rrdeng_release_observed_page(&pin->allocation, main_cache, cached);
                error->code = RRDENG_READ_ACCOUNTING;
                goto failed;
            }
            pin->shared = cached;
            pin->geometry.data = pgd;
            reader->work.pages++;
            return true;
        }
        rrdeng_release_observed_page(&pin->allocation, main_cache, cached);
    }
    // A collected page may have published its locator immediately before eviction.
    if(!location.bytes && pin->ticket)
        location = rrdeng_page_ticket_location(pin->ticket);
    if(!location.bytes) {
        error->code = RRDENG_READ_EXPIRED;
        goto failed;
    }
    struct rrdengine_instance *ctx = reader_context(reader);
    struct rrdengine_datafile *file = NULL;
    netdata_rwlock_rdlock(&ctx->datafiles.rwlock);
    Pvoid_t *entry = JudyLGet(ctx->datafiles.JudyL, location.file, PJE0);
    if(entry && datafile_acquire(*(struct rrdengine_datafile **)entry, DATAFILE_ACQUIRE_PAGE_DETAILS))
        file = *(struct rrdengine_datafile **)entry;
    netdata_rwlock_rdunlock(&ctx->datafiles.rwlock);
    if(!file) {
        error->code = RRDENG_READ_EXPIRED;
        goto failed;
    }
    struct page_details *pd = pdc_demand_page(operation, true);
    if(!pd) {
        datafile_release(file, DATAFILE_ACQUIRE_PAGE_DETAILS);
        error->code = RRDENG_READ_ACCOUNTING;
        goto failed;
    }
    pd->datafile.ptr = file;
    pd->datafile.block = location.block;
    pd->datafile.bytes = location.bytes;
    pd->status = PDC_PAGE_DATAFILE_ACQUIRED | PDC_PAGE_DISK_PENDING;
    pd->metric_id = metric_id;
    pd->first_time_s = pin->geometry.first;
    pd->last_time_s = pin->geometry.last;
    pd->update_every_s = pin->geometry.cadence;
    pd->exact_replay = true;
    pd->extent_slot = location.slot;

    // This demand publishes backing into the retained descriptor, without moving
    // either public position or the forward decoder of the owning reader.
    RRDENG_READER load = {
        .metric = reader->metric, .promise = reader->promise, .front = pin,
        .pending = pd, .first = pin->geometry.first, .last = pin->geometry.last,
        .anchor_pins = true,
    };
    RRDENG_DEMAND_PAGE page = {0};
    pin->location = location;
    uint8_t page_type = pin->page_type;
    if(!dispatch_page(&load, operation, error) ||
       publish_page(&load, operation, &page, error) != RRDENG_DEMAND_READY) {
        if(load.pending) pdc_release_page_details(load.pending);
        goto failed;
    }
    if(pin->page_type != page_type) {
        park_page(reader, pin);
        error->code = RRDENG_READ_DESCRIPTOR;
        goto failed;
    }
    if(pin->private_data && pin->shared) {
        rrdeng_release_observed_page(&pin->allocation, main_cache, pin->shared);
        pin->shared = NULL;
    }
    if(pin->datafile) {
        datafile_release(pin->datafile, DATAFILE_ACQUIRE_PAGE_DETAILS);
        pin->datafile = NULL;
    }
    reader->work.pages += load.work.pages;
    return true;
failed:
    reader->error = *error;
    return false;
}

static void park_window_interior(RRDENG_READER *reader, READER_PAGE *page) {
    READER_PAGE *lower = reader->oldest ? reader->oldest : reader->front;
    if(reader->anchor_pins && page && (!reader->from_anchor || page != lower) &&
       (!reader->to_anchor || page != reader->front) &&
       (!reader->replay || page != reader->replay->owner) &&
       (page->location.bytes || page->ticket))
        park_page(reader, page);
}

void rrdeng_reader_window_anchor_pins(RRDENG_READER *reader) {
    // Choice precedes the first page so every interior descriptor has a locator.
    internal_fatal(reader->mode != READER_UNUSED, "DBENGINE: page pin policy changed during a read");
    reader->anchor_pins = true;
    reader->from_anchor = reader->to_anchor = true;
}

void rrdeng_reader_window_roles(RRDENG_READER *reader, bool from, bool to) {
    if(!reader->anchor_pins) return;
    if(reader->from_anchor && !from) {
        reader->from_anchor = false;
        park_window_interior(reader, reader->oldest ? reader->oldest : reader->front);
    }
    else reader->from_anchor = from;
    if(reader->to_anchor && !to) {
        reader->to_anchor = false;
        park_window_interior(reader, reader->front);
    }
    else reader->to_anchor = to;
}

static void retain_front(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation) {
    READER_PAGE *pin = reader->front;
    if(!pin || !pin->geometry.entries || pin->geometry.last < reader->keep_from) return;
    drain_reader(reader, operation);
    reader->front = NULL;
    pin->has_preceding_gap = reader->pending_gap_valid;
    pin->preceding_gap_first = reader->pending_gap.first;
    pin->preceding_gap_last = reader->pending_gap.last;
    pin->preceding_gap_cadence = reader->pending_gap.cadence;
    reader->pending_gap_valid = false;
    if(pin->datafile) {
        datafile_release(pin->datafile, DATAFILE_ACQUIRE_PAGE_DETAILS);
        pin->datafile = NULL;
    }
    if(pin->private_data && pin->shared) {
        // Only the private replacement supplies retained positions.
        rrdeng_release_observed_page(&pin->allocation, main_cache, pin->shared);
        pin->shared = NULL;
    }
    if(reader->newest) reader->newest->next = pin;
    else reader->oldest = pin;
    reader->newest = pin;
    park_window_interior(reader, pin);
}

void rrdeng_reader_window_trim(RRDENG_READER *reader, time_t first) {
    reader->keep_from = MAX(first, reader->keep_from);
    while(reader->oldest && reader->oldest->geometry.last < reader->keep_from) {
        READER_PAGE *pin = reader->oldest;
        reader->oldest = pin->next;
        release_page(reader, pin);
    }
    if(!reader->oldest) reader->newest = NULL;
    if(reader->pending_gap_valid && reader->pending_gap.last < reader->keep_from)
        reader->pending_gap_valid = false;
    if(reader->mode == READER_WINDOW && reader->front && reader->front->geometry.entries &&
       reader->front->geometry.last < reader->keep_from)
        release_front(reader);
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

static NEVER_INLINE_COLD bool slot_failure(RRDENG_READER *reader, const READER_PAGE *pin, uint32_t position,
                                           RRDENG_READ_ERROR *error) {
    if(!reader->error.code) {
        if(!pin)
            reader->error = (RRDENG_READ_ERROR){.code = RRDENG_READ_EXPIRED};
        else {
            reader->error = (RRDENG_READ_ERROR){.code = RRDENG_READ_PAYLOAD, .slot = position,
                                                .file = pin->location.file, .block = pin->location.block};
            if(!pin->private_data && pin->shared) {
                RRDENG_PAGE_PROVENANCE *provenance = pgc_page_custom_data(main_cache, pin->shared);
                rrdeng_page_provenance_lock(provenance);
                if(!provenance->error.code) {
                    provenance->error = reader->error;
                    provenance->origin = RRDENG_PAGE_FAILED;
                }
                rrdeng_page_provenance_unlock(provenance);
            }
        }
    }
    *error = reader->error;
    return false;
}

// The projection is fixed by the caller. Specialize before the LTO partition boundary.
static ALWAYS_INLINE bool read_slot(RRDENG_READER *reader, const READER_PAGE *pin, PGDC *cursor, uint32_t position,
                                    STORAGE_POINT *point, double *origin, NETDATA_DOUBLE *gauge, RRDENG_READ_ERROR *error) {
    // Demand acquisition and the root output row own cancellation cadence, not each decoded point.
    if(unlikely(reader->error.code || !pin || position >= pin->geometry.entries || !rrdeng_read_promise_valid(reader->promise)))
        return slot_failure(reader, NULL, 0, error);
    const RRDENG_DEMAND_PAGE *page = &pin->geometry;
    bool seek = cursor->pgd != page->data || cursor->position != position;
    if(seek) pgdc_reset(cursor, page->data, position);
    bool valid;
    if(gauge)
        valid = pgdc_get_next_gauge(cursor, position, gauge);
    else {
        point->end_time_s = page->first + (time_t)position * page->cadence;
        point->start_time_s = point->end_time_s - page->cadence;
        valid = pgdc_get_next_point_with_origin(cursor, position, point, origin) &&
                !(point->flags & SP_FLAG_COUNTER_INVALID);
    }
    if(seek) {
        reader->work.codec_prefix += cursor->codec_prefix;
        reader->work.counter_prefix += cursor->counter_prefix;
    }
    if(unlikely(!valid)) return slot_failure(reader, pin, position, error);
    return true;
}

static bool read_point(RRDENG_READER *reader, const READER_PAGE *pin, PGDC *cursor, uint32_t position,
                       STORAGE_POINT *point, double *origin, RRDENG_READ_ERROR *error) {
    return read_slot(reader, pin, cursor, position, point, origin, NULL, error);
}

bool rrdeng_reader_gauge(RRDENG_READER *reader, uint32_t position, NETDATA_DOUBLE *value, RRDENG_READ_ERROR *error) {
    return read_slot(reader, reader->front, &reader->cursor, position, NULL, NULL, value, error);
}

bool rrdeng_reader_point_with_origin(RRDENG_READER *reader, uint32_t position, STORAGE_POINT *point,
                                     double *origin, RRDENG_READ_ERROR *error) {
    return read_point(reader, reader->front, &reader->cursor, position, point, origin, error);
}

bool rrdeng_reader_point(RRDENG_READER *reader, uint32_t position, STORAGE_POINT *point,
                        const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    // The legacy demand API retains per-point cancellation; bounded replay polls at operation boundaries.
    *error = reader->error;
    if(error->code) return false;
    if(operation && !rrdeng_read_operation_poll(operation)) {
        error->code = RRDENG_READ_CANCELLED;
        reader->error = *error;
        return false;
    }
    return read_point(reader, reader->front, &reader->cursor, position, point, NULL, error);
}

static READER_PAGE *published_front(RRDENG_READER *reader) {
    return reader->front && reader->front->geometry.entries ? reader->front : NULL;
}

const RRDENG_DEMAND_PAGE *rrdeng_reader_front_page(RRDENG_READER *reader) {
    READER_PAGE *pin = published_front(reader);
    return pin ? &pin->geometry : NULL;
}

static READER_PAGE *retained_page_next(READER_PAGE *pin, READER_PAGE *front) {
    if(pin == front) return NULL;
    return pin->next ? pin->next : front;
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

    READER_PAGE *front = published_front(reader);
    READER_PAGE *pin = reader->oldest ? reader->oldest : front;
    bool keep_visiting = true;
    while(pin && pin->geometry.first <= last) {
        const RRDENG_DEMAND_PAGE *page = &pin->geometry;
        if(first <= page->last) {
            if(!ensure_window_page(reader, pin, operation, error)) return false;
            // Overlapping descriptors contribute only the suffix selected by the forward cursor.
            uint64_t offset = (uint64_t)(MAX(MAX(first, pin->floor), page->first) - page->first);
            uint64_t start = offset / page->cadence + (offset % page->cadence != 0);
            uint64_t end = (MIN(last, page->last) - page->first) / page->cadence;
            PGDC cursor = {0};
            for(uint64_t i = start; i <= end; i++) {
                STORAGE_POINT point = STORAGE_POINT_UNSET;
                if(!read_point(reader, pin, &cursor, (uint32_t)i, &point, NULL, error)) {
                    park_window_interior(reader, pin);
                    return false;
                }
                reader->work.replay_points++;
                if(!visit(context, &point)) {
                    keep_visiting = false;
                    break;
                }
            }
        }
        park_window_interior(reader, pin);
        // A physical page or the visitor's batch limit bounds the work between polls.
        if(!rrdeng_read_operation_poll(operation)) {
            error->code = RRDENG_READ_CANCELLED;
            reader->error = *error;
            return false;
        }
        if(!keep_visiting) break;
        pin = retained_page_next(pin, front);
    }
    return true;
}

static READER_PAGE *retained_page_at(RRDENG_READER *reader, time_t first, READER_PAGE *front) {
    READER_PAGE *pin = reader->oldest ? reader->oldest : front;
    while(pin && pin->geometry.last < first)
        pin = retained_page_next(pin, front);
    return pin;
}

static RRDENG_DEMAND_PAGE retained_gap(RRDENG_READER *reader, READER_PAGE *pin, READER_PAGE *front,
                                       bool *valid) {
    if(pin && pin->has_preceding_gap) {
        *valid = true;
        return (RRDENG_DEMAND_PAGE){
            .first = pin->preceding_gap_first,
            .last = reader->anchor_pins ? pin->preceding_gap_last : pin->geometry.first - 1,
            .cadence = reader->anchor_pins ? pin->preceding_gap_cadence : pin->geometry.cadence,
        };
    }
    // A gap before the current front is not a trailing gap once that front is exhausted.
    bool pending_before = pin && (reader->anchor_pins ?
        reader->pending_gap.last < pin->floor : reader->pending_gap.first < pin->geometry.first);
    if(reader->pending_gap_valid && (pending_before || (!pin && !front))) {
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

static uint32_t page_first_position(const READER_PAGE *pin, time_t first) {
    const RRDENG_DEMAND_PAGE *page = &pin->geometry;
    time_t lower = MAX(MAX(first, pin->floor), page->first);
    uint64_t offset = (uint64_t)(lower - page->first);
    return (uint32_t)(offset / page->cadence + (offset % page->cadence != 0));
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
    READER_PAGE *front = published_front(reader);
    READER_PAGE *pin = retained_page_at(reader, first, front);
    if(!view && reader->replay) rrdeng_reader_window_reset(reader);
    if(pin && !ensure_window_page(reader, pin, operation, error)) return false;
    uint32_t start = pin ? page_first_position(pin, first) : 0;
    // Release can preserve a forward checkpoint only when ordinary retained lookup chooses
    // that exact page and slot. The discarded gauge slots were already decoded and validated.
    bool reuse_forward = view && pin && pin == front && start < pin->geometry.entries &&
        reader->cursor.pgd == pin->geometry.data && reader->cursor.position == start &&
        !rrdeng_page_type_is_counter(pgd_type(pin->geometry.data));
    if(pin && !reader->from.valid && !reuse_forward && (!reader->anchor_pins || first == reader->keep_from)) {
        position_from_decoder(reader, pin->geometry.data, start);
        reader->from.owner = pin;
        reader->from.first = first;
        reader->from.valid = true;
    }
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
        .owner = pin,
        .first = first,
        .last = last,
        .active = true,
    };
    view->delivered = first - 1;
    view->gap = retained_gap(reader, pin, front, &view->gap_valid);
    view->end = pin == NULL && !view->gap_valid;
    if(!pin) return true;
    if(reader->from.valid && reader->from.owner == pin) {
        if(reader->from.decoder.pgd != pin->geometry.data) {
            error->code = RRDENG_READ_DESCRIPTOR;
            reader->error = *error;
            return false;
        }
    }
    if(reuse_forward) {
        view->decoder = reader->cursor;
    } else if(reader->from.valid && reader->from.owner == pin && reader->from.decoder.position <= start) {
        // Copy every live decoder field, including Gorilla and native counter state.
        view->decoder = reader->from.decoder;
        while(view->decoder.position < start) {
            STORAGE_POINT suppressed = STORAGE_POINT_UNSET;
            if(!read_point(reader, pin, &view->decoder, view->decoder.position, &suppressed, NULL, error))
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

bool rrdeng_reader_window_reached(const RRDENG_READER *reader, time_t time) {
    return reader->mode == READER_WINDOW && time >= reader->keep_from && time <= reader->scanned_to;
}

bool rrdeng_reader_window_begin(RRDENG_READER *reader, time_t first, time_t last,
                                const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    return position_window(reader, first, last, NULL, operation, error);
}

void rrdeng_reader_window_reset(RRDENG_READER *reader) {
    if(reader->replay) {
        READER_PAGE *previous = reader->replay->owner;
        *reader->replay = (READER_VIEW){0};
        park_window_interior(reader, previous);
    }
}

void rrdeng_reader_window_suspend(RRDENG_READER *reader) {
    READER_VIEW *view = reader->replay;
    if(!reader->anchor_pins || !view || !view->owner) return;
    READER_PAGE *owner = view->owner;
    uint32_t position = view->decoder.position;
    // Keep the replay position for a later extend and drop the backing at this boundary.
    view->owner = NULL;
    park_window_interior(reader, owner);
    view->owner = owner;
    if(!owner->geometry.data) view->decoder = (PGDC){.position = position};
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

RRDENG_DEMAND_STATUS rrdeng_reader_window_read_with_origin(RRDENG_READER *reader, STORAGE_POINT *point, double *origin,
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
            if(view->gap.cadence && duration >= (time_t)view->gap.cadence && view->first <= view->gap.last) {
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
        READER_PAGE *front = published_front(reader);
        if(!view->owner) {
            view->end = true;
            break;
        }
        const RRDENG_DEMAND_PAGE *page = &view->owner->geometry;
        if(view->decoder.position >= page->entries) {
            READER_PAGE *previous = view->owner;
            view->owner = retained_page_next(previous, front);
            view->decoder = (PGDC){0};
            if(reader->anchor_pins && view->owner)
                view->decoder.position = page_first_position(view->owner, view->first);
            park_window_interior(reader, previous);
            view->gap = retained_gap(reader, view->owner, front, &view->gap_valid);
            if(!view->owner && !view->gap_valid) {
                view->end = true;
                break;
            }
            continue;
        }
        time_t timestamp = page->first + (time_t)view->decoder.position * page->cadence;
        if(timestamp <= view->delivered) {
            // An overlapping retained page starts after the last delivered time, never at position 0.
            uint64_t skip = (uint64_t)(view->delivered - page->first) / page->cadence + 1;
            view->decoder.position = (uint32_t)MIN(skip, (uint64_t)page->entries);
            continue;
        }
        if(timestamp > view->last) {
            view->end = true;
            break;
        }
        if(!ensure_window_page(reader, view->owner, operation, error) ||
           !read_point(reader, view->owner, &view->decoder, view->decoder.position, point, origin, error)) {
            rrdeng_reader_window_reset(reader);
            return RRDENG_DEMAND_ERROR;
        }
        reader->work.replay_points++;
        view->delivered = point->end_time_s;
        view->last_gap = false;
        return RRDENG_DEMAND_READY;
    }
    *error = reader->error;
    rrdeng_reader_window_suspend(reader);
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
        .valid = lower.owner != NULL,
    };
    // On a different retained page, begin has positioned the slot but no read has initialized its decoder.
    if(reader->from.valid && !reader->from.decoder.pgd)
        position_from_decoder(reader, reader->from.owner->geometry.data, reader->from.decoder.position);
    rrdeng_reader_window_trim(reader, first);
    rrdeng_reader_window_reset(reader);
    park_window_interior(reader, reader->from.owner);
    return true;
}

bool rrdeng_reader_check_origin(RRDENG_READER *reader, uint32_t position, double origin, bool replay,
                                const RRDENG_READ_OPERATION *operation, RRDENG_READ_ERROR *error) {
    *error = reader->error;
    if(error->code) return false;
    if(!replay) {
        // Preserve the interruption and promise checks of the initial origin lookup.
        if(!rrdeng_read_operation_poll(operation)) {
            error->code = RRDENG_READ_CANCELLED;
            goto failed;
        }
        if(!rrdeng_read_promise_valid(reader->promise)) {
            error->code = RRDENG_READ_EXPIRED;
            goto failed;
        }
    }
    if(!isfinite(origin)) {
        // A reset may hide a malformed predecessor. Diagnose its exact slot and
        // page provenance without disturbing the live decoder.
        if(position) {
            const READER_PAGE *pin = replay ? reader->replay->owner : published_front(reader);
            PGDC diagnostic = {0};
            STORAGE_POINT previous = STORAGE_POINT_UNSET;
            if(!read_point(reader, pin, &diagnostic, position - 1, &previous, NULL, error))
                return false;
        }
        error->code = RRDENG_READ_PAYLOAD;
        error->slot = position;
        goto failed;
    }
    return true;
failed:
    reader->error = *error;
    return false;
}

PGD *rrdeng_reader_window_page(RRDENG_READER *reader) {
    return reader->replay && reader->replay->owner ? reader->replay->owner->geometry.data : NULL;
}

uint32_t rrdeng_reader_window_position(RRDENG_READER *reader) {
    return reader->replay && reader->replay->decoder.position ? reader->replay->decoder.position - 1 : 0;
}

bool rrdeng_reader_window_last_gap(RRDENG_READER *reader) {
    return reader->replay && reader->replay->last_gap;
}

RRDENG_READER_WORK rrdeng_reader_work(const RRDENG_READER *reader) {
    return reader->work;
}

void rrdeng_reader_close(RRDENG_READER *reader, const RRDENG_READ_OPERATION *operation) {
    if(!reader) return;
    if(reader->request) __atomic_store_n(&reader->request->workers_should_stop, true, __ATOMIC_RELEASE);
    drain_reader(reader, operation);
    while(reader->oldest) {
        READER_PAGE *pin = reader->oldest;
        reader->oldest = pin->next;
        release_page(reader, pin);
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

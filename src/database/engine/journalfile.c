// SPDX-License-Identifier: GPL-3.0-or-later
#include "rrdengine.h"
#include "demand.h"

// the default value is set in ND_PROFILE, not here
time_t dbengine_journal_v2_unmount_time = 120;

/* Careful to always call this before creating a new journal file */
int journalfile_v1_extent_write(struct rrdengine_instance *ctx, struct rrdengine_datafile *datafile, WAL *wal)
{
    uv_fs_t request;
    struct rrdengine_journalfile *journalfile = datafile->journalfile;
    uv_buf_t iov;

    if (wal->size < wal->buf_size) {
        /* simulate an empty transaction to skip the rest of the block */
        *(uint8_t *) (wal->buf + wal->size) = STORE_PADDING;
    }

    uint64_t journalfile_position;
    spinlock_lock(&journalfile->unsafe.spinlock);
    journalfile_position = journalfile->unsafe.pos;
    journalfile->unsafe.pos += wal->buf_size;
    spinlock_unlock(&journalfile->unsafe.spinlock);

    iov = uv_buf_init(wal->buf, wal->buf_size);

    int retries = 10;
    int ret = -1;
    while (ret < 0 && --retries) {
        ret = uv_fs_write(NULL, &request, journalfile->file, &iov, 1, (int64_t)journalfile_position, NULL);
        uv_fs_req_cleanup(&request);
        if (ret < 0) {
            if (ret == -ENOSPC || ret == -EBADF || ret == -EACCES || ret == -EROFS || ret == -EINVAL)
                break;
            sleep_usec(300 * USEC_PER_MS);
        }
    }

    if (unlikely(ret < 0)) {
        ctx_io_error(ctx);
        goto done;
    }

    ctx_current_disk_space_increase(ctx, wal->buf_size);
    ctx_io_write_op_bytes(ctx, wal->buf_size);

done:
    wal_release(wal);
    worker_is_idle();
    return ret;
}

void journalfile_v2_generate_path(struct rrdengine_datafile *datafile, char *str, size_t maxlen)
{
    (void) snprintfz(str, maxlen, "%s/" WALFILE_PREFIX RRDENG_FILE_NUMBER_PRINT_TMPL WALFILE_EXTENSION_V2,
                    datafile_ctx(datafile)->config.dbfiles_path, datafile->tier, datafile->fileno);
}

void journalfile_v1_generate_path(struct rrdengine_datafile *datafile, char *str, size_t maxlen)
{
    (void) snprintfz(str, maxlen - 1, "%s/" WALFILE_PREFIX RRDENG_FILE_NUMBER_PRINT_TMPL WALFILE_EXTENSION,
                    datafile_ctx(datafile)->config.dbfiles_path, datafile->tier, datafile->fileno);
}

// ----------------------------------------------------------------------------

static ALWAYS_INLINE struct journal_v2_header *journalfile_v2_data_acquire_internal(
    struct rrdengine_journalfile *journalfile, size_t *data_size,
    time_t wanted_first_time_s, time_t wanted_last_time_s,
    JOURNALFILE_V2_ACCESS_HINT hint, bool cleanup_on_failure);
static bool journalfile_v2_data_needs_permanent_unmap(struct rrdengine_journalfile *journalfile);
static bool journalfile_v2_data_unmap_permanently_if_indexed(struct rrdengine_journalfile *journalfile);

ALWAYS_INLINE struct rrdengine_datafile *njfv2idx_find_and_acquire_j2_header(NJFV2IDX_FIND_STATE *s) {
    if (unlikely(!s)) return NULL;

    struct rrdengine_datafile *datafile = NULL;
    struct rrdengine_datafile *cleanup_datafile = NULL;
    Pvoid_t *PValue = NULL;

restart:
    datafile = NULL;
    cleanup_datafile = NULL;
    PValue = NULL;
    s->j2_header_acquired = NULL;

    rw_spinlock_read_lock(&s->ctx->njfv2idx.spinlock);

    if(unlikely(!s->init)) {
        s->init = true;
        s->last = s->wanted_start_time_s;

        PValue = JudyLPrev(s->ctx->njfv2idx.JudyL, &s->last, PJE0);
        if (unlikely(PValue == PJERR))
            fatal("DBENGINE: NJFV2IDX corrupted judy array");

        if(!PValue) {
            s->last = 0;
            PValue = JudyLFirst(s->ctx->njfv2idx.JudyL, &s->last, PJE0);
            if (unlikely(PValue == PJERR))
                fatal("DBENGINE: NJFV2IDX corrupted judy array");

            if(!PValue)
                s->last = s->wanted_start_time_s;
        }
    }

    while(1) {
        if (likely(!PValue)) {
            PValue = JudyLNext(s->ctx->njfv2idx.JudyL, &s->last, PJE0);
            if (unlikely(PValue == PJERR))
                fatal("DBENGINE: NJFV2IDX corrupted judy array");

            if(!PValue) {
                // cannot find anything after that point
                datafile = NULL;
                break;
            }
        }

        datafile = *PValue;

        if(s->checked && datafile && datafile->journalfile) {
            struct rrdengine_journalfile *journal = datafile->journalfile;
            spinlock_tracked_lock(&journal->data_spinlock);
            TIME_RANGE_COMPARE range = is_page_in_time_range(journal->v2.first_time_s, journal->v2.last_time_s,
                                                            s->wanted_start_time_s, s->wanted_end_time_s);
            spinlock_tracked_unlock(&journal->data_spinlock);
            if(range != PAGE_IS_IN_RANGE) {
                datafile = NULL;
                PValue = NULL;
                continue;
            }
        }

        if (!datafile || !datafile_acquire(datafile, DATAFILE_ACQUIRE_PAGE_DETAILS)) {
            if(s->checked) {
                s->failed = true;
                s->error = (RRDENG_READ_ERROR){ .code = RRDENG_READ_EXPIRED };
                datafile = NULL;
                break;
            }
            datafile = NULL;
            PValue = NULL;
            continue;
        }

        struct rrdengine_journalfile *journalfile = datafile->journalfile;

        if (!journalfile) {
            datafile_release(datafile, DATAFILE_ACQUIRE_PAGE_DETAILS);
            datafile = NULL;
            PValue = NULL;
            continue;
        }

        TIME_RANGE_COMPARE rc = is_page_in_time_range(journalfile->v2.first_time_s,
                                                      journalfile->v2.last_time_s,
                                                      s->wanted_start_time_s,
                                                      s->wanted_end_time_s);

        if(rc == PAGE_IS_IN_RANGE) {
            // This scan holds the index read lock, so write-side cleanup must be deferred.
            s->j2_header_acquired = journalfile_v2_data_acquire_internal(
                journalfile, NULL, s->wanted_start_time_s, s->wanted_end_time_s,
                JOURNALFILE_V2_ACCESS_AUTO, false);
            if(s->j2_header_acquired) {
                // this is good to return
                break;
            }

            if(s->checked) {
                s->failed = true;
                s->error = (RRDENG_READ_ERROR){ .code = RRDENG_READ_IO, .system_errno = errno,
                                               .file = datafile->fileno };
                datafile_release(datafile, DATAFILE_ACQUIRE_PAGE_DETAILS);
                datafile = NULL;
                break;
            }

            if(journalfile_v2_data_needs_permanent_unmap(journalfile)) {
                cleanup_datafile = datafile;
                datafile = NULL;
                break;
            }

            datafile_release(datafile, DATAFILE_ACQUIRE_PAGE_DETAILS);
            datafile = NULL;
            PValue = NULL;
            continue;
        }
        else {
            // The index orders end times; a later journal can start earlier and still overlap.
            datafile_release(datafile, DATAFILE_ACQUIRE_PAGE_DETAILS);
            datafile = NULL;
            PValue = NULL;
            continue;
        }
    }

    if(!datafile)
        s->j2_header_acquired = NULL;

    rw_spinlock_read_unlock(&s->ctx->njfv2idx.spinlock);

    if(cleanup_datafile) {
        journalfile_v2_data_unmap_permanently_if_indexed(cleanup_datafile->journalfile);
        datafile_release(cleanup_datafile, DATAFILE_ACQUIRE_PAGE_DETAILS);
        goto restart;
    }

    return datafile;
}

static void njfv2idx_add(struct rrdengine_datafile *datafile) {
    if(unlikely(!datafile))
        fatal("DBENGINE: NJFV2IDX trying to index a journal file with no datafile");

    struct rrdengine_instance *ctx = datafile_ctx(datafile);
    time_t last_time_s = datafile->journalfile->v2.last_time_s;

    if(unlikely(last_time_s <= 0))
        fatal("DBENGINE: NJFV2IDX trying to index a journal file with invalid last_time_s");

    if(unlikely((uintmax_t)last_time_s > (uintmax_t)(Word_t)~0UL))
        fatal("DBENGINE: NJFV2IDX trying to index a journal file with last_time_s outside Judy word range");

    Word_t indexed_as = (Word_t)last_time_s;

    rw_spinlock_write_lock(&ctx->njfv2idx.spinlock);

    // Ask Judy for the empty slot so collision probing is bounded and cannot wrap.
    int rc = JudyLFirstEmpty(ctx->njfv2idx.JudyL, &indexed_as, PJE0);
    if(unlikely(rc == JERR))
        fatal("DBENGINE: NJFV2IDX corrupted judy array");

    if(unlikely(!rc))
        fatal("DBENGINE: NJFV2IDX cannot find an empty journal file index slot");

    Pvoid_t *PValue = JudyLIns(&ctx->njfv2idx.JudyL, indexed_as, PJE0);
    if (!PValue || PValue == PJERR)
        fatal("DBENGINE: NJFV2IDX corrupted judy array");

    if(unlikely(*PValue))
        fatal("DBENGINE: NJFV2IDX selected an occupied journal file index slot");

    *PValue = datafile;
    datafile->journalfile->njfv2idx.indexed_as = indexed_as;

    rw_spinlock_write_unlock(&ctx->njfv2idx.spinlock);
}

static bool njfv2idx_remove_if_indexed(struct rrdengine_datafile *datafile) {
    struct rrdengine_instance *ctx = datafile_ctx(datafile);
    rw_spinlock_write_lock(&ctx->njfv2idx.spinlock);

    rrdeng_read_expire_file(datafile);
    if(!datafile->journalfile->njfv2idx.indexed_as) {
        rw_spinlock_write_unlock(&ctx->njfv2idx.spinlock);
        return false;
    }

    int rc = JudyLDel(&ctx->njfv2idx.JudyL, datafile->journalfile->njfv2idx.indexed_as, PJE0);
    (void)rc;
    internal_fatal(!rc, "DBENGINE: NJFV2IDX cannot remove entry");

    datafile->journalfile->njfv2idx.indexed_as = 0;

    rw_spinlock_write_unlock(&ctx->njfv2idx.spinlock);
    return true;
}

// ----------------------------------------------------------------------------

static struct journal_v2_header *journalfile_v2_mounted_data_get(struct rrdengine_journalfile *journalfile, size_t *data_size) {
    struct journal_v2_header *j2_header = NULL;
    bool mapping_failed = false;

    spinlock_tracked_lock(&journalfile->data_spinlock);

    // without an fd the mapping already failed: an acquirer that passed the availability
    // check before that must not record the zeroed size
    if(!journalfile->mmap.data && journalfile->mmap.fd != -1) {
        journalfile->mmap.data = nd_mmap(NULL, journalfile->mmap.size, PROT_READ, MAP_SHARED, journalfile->mmap.fd, 0);
        if (journalfile->mmap.data == MAP_FAILED) {
            int read_errno = errno;
            if(!journalfile->read_failure.code)
                journalfile->read_failure = (RRDENG_READ_ERROR){
                    .code = RRDENG_READ_IO, .system_errno = read_errno, .file = journalfile->datafile->fileno,
                };
            if(journalfile->v2.first_time_s > 0 && journalfile->v2.last_time_s >= journalfile->v2.first_time_s) {
                if(!journalfile->failed_first || journalfile->v2.first_time_s < journalfile->failed_first)
                    journalfile->failed_first = journalfile->v2.first_time_s;
                journalfile->failed_last = MAX(journalfile->failed_last, journalfile->v2.last_time_s);
            }
            mapping_failed = true;

            // unusable for the rest of the run, but still on disk and charged
            __atomic_store_n(&journalfile->datafile->rejected_v2_size, journalfile->mmap.size, __ATOMIC_RELAXED);

            close(journalfile->mmap.fd);
            journalfile->mmap.fd = -1;
            journalfile->mmap.data = NULL;
            journalfile->mmap.size = 0;

            journalfile->v2.flags &= ~(JOURNALFILE_FLAG_IS_AVAILABLE | JOURNALFILE_FLAG_IS_MOUNTED);

            ctx_fs_error(datafile_ctx(journalfile->datafile));
        }
        else {
            __atomic_add_fetch(&rrdeng_cache_efficiency_stats.journal_v2_mapped, 1, __ATOMIC_RELAXED);

            madvise_dontfork(journalfile->mmap.data, journalfile->mmap.size);
            madvise_dontdump(journalfile->mmap.data, journalfile->mmap.size);
            // madvise_dontneed(journalfile->mmap.data, journalfile->mmap.size);

            journalfile->v2.flags |= JOURNALFILE_FLAG_IS_AVAILABLE | JOURNALFILE_FLAG_IS_MOUNTED;
            JOURNALFILE_FLAGS flags = journalfile->v2.flags;

            if(flags & JOURNALFILE_FLAG_MOUNTED_FOR_RETENTION) {
                // sequential access pattern during MRG population
                madvise_sequential(journalfile->mmap.data, journalfile->v2.size_of_directory);
                madvise_willneed(journalfile->mmap.data, journalfile->v2.size_of_directory);
            }
            else {
                madvise_random(journalfile->mmap.data, journalfile->mmap.size);
            }
        }
    }

    if(journalfile->mmap.data) {
        j2_header = journalfile->mmap.data;

        if (data_size)
            *data_size = journalfile->mmap.size;
    }

    spinlock_tracked_unlock(&journalfile->data_spinlock);

    if (unlikely(mapping_failed)) {
        char path_v2[RRDENG_PATH_MAX];
        journalfile_v2_generate_path(journalfile->datafile, path_v2, sizeof(path_v2));
        nd_log_daemon(NDLP_ERR, "DBENGINE: journal v2 \"%s\" cannot be mapped; it is not used until the next start", path_v2);
    }

    return j2_header;
}

static bool journalfile_v2_mounted_data_unmount(struct rrdengine_journalfile *journalfile, bool have_locks, bool wait) {
    bool unmounted = false;

    if(!have_locks) {
        if(!wait) {
            if (!spinlock_tracked_trylock(&journalfile->data_spinlock))
                return false;
        }
        else
            spinlock_tracked_lock(&journalfile->data_spinlock);
    }

    if(!journalfile->v2.refcount) {
        if(journalfile->mmap.data) {
            if (nd_munmap(journalfile->mmap.data, journalfile->mmap.size)) {
                char path[RRDENG_PATH_MAX];
                journalfile_v2_generate_path(journalfile->datafile, path, sizeof(path));
                netdata_log_error("DBENGINE: failed to unmap index file \"%s\"", path);
                internal_fatal(true, "DBENGINE: failed to unmap file \"%s\"", path);
                ctx_fs_error(datafile_ctx(journalfile->datafile));
            }
            else {
                __atomic_add_fetch(&rrdeng_cache_efficiency_stats.journal_v2_unmapped, 1, __ATOMIC_RELAXED);
                journalfile->mmap.data = NULL;
                journalfile->v2.flags &= ~JOURNALFILE_FLAG_IS_MOUNTED;
            }
        }

        unmounted = true;
    }

    if(!have_locks) {
        spinlock_tracked_unlock(&journalfile->data_spinlock);
    }

    return unmounted;
}

void journalfile_v2_data_unmount_cleanup(time_t now_s) {
    // DO NOT WAIT ON ANY LOCK!!!

    for(size_t tier = 0; tier < (size_t)nd_profile.storage_tiers;tier++) {
        struct rrdengine_instance *ctx = multidb_ctx[tier];
        if(!ctx) continue;

        struct rrdengine_datafile *datafile;
        if(netdata_rwlock_tryrdlock(&ctx->datafiles.rwlock) != 0)
            continue;

        bool first_then_next = true;
        Pvoid_t *Pvalue =  NULL;
        Word_t Index = 0;

        while((Pvalue = JudyLFirstThenNext(ctx->datafiles.JudyL, &Index, &first_then_next))) {

            datafile = *Pvalue;
            if (!datafile)
                continue;

            struct rrdengine_journalfile *journalfile = datafile->journalfile;

            if(!spinlock_tracked_trylock(&journalfile->data_spinlock))
                continue;

            bool unmount = false;
            if (!journalfile->v2.refcount && (journalfile->v2.flags & JOURNALFILE_FLAG_IS_MOUNTED)) {
                // this journal has no references and it is mounted

                if (!journalfile->v2.not_needed_since_s)
                    journalfile->v2.not_needed_since_s = now_s;

                else if (
                    dbengine_journal_v2_unmount_time && now_s - journalfile->v2.not_needed_since_s >= dbengine_journal_v2_unmount_time)
                    // enough time has passed since we last needed this journal
                    unmount = true;
            }
            spinlock_tracked_unlock(&journalfile->data_spinlock);

            if (unmount)
                journalfile_v2_mounted_data_unmount(journalfile, false, false);
        }
        netdata_rwlock_rdunlock(&ctx->datafiles.rwlock);
    }
}

static bool journalfile_v2_data_release_failed_acquire(struct rrdengine_journalfile *journalfile) {
    bool needs_permanent_unmap = false;

    spinlock_tracked_lock(&journalfile->data_spinlock);

    internal_fatal(journalfile->v2.refcount < 1, "trying to release a non-acquired journalfile");

    if(likely(journalfile->v2.refcount > 0)) {
        journalfile->v2.refcount--;

        if(!journalfile->v2.refcount) {
            journalfile->v2.not_needed_since_s = 0;
            needs_permanent_unmap = !(journalfile->v2.flags & JOURNALFILE_FLAG_IS_AVAILABLE);
        }
    }

    spinlock_tracked_unlock(&journalfile->data_spinlock);

    return needs_permanent_unmap;
}

static bool journalfile_v2_data_needs_permanent_unmap(struct rrdengine_journalfile *journalfile) {
    spinlock_tracked_lock(&journalfile->data_spinlock);
    bool needs_permanent_unmap = !journalfile->v2.refcount &&
        !(journalfile->v2.flags & JOURNALFILE_FLAG_IS_AVAILABLE);
    spinlock_tracked_unlock(&journalfile->data_spinlock);

    return needs_permanent_unmap;
}

static ALWAYS_INLINE struct journal_v2_header *journalfile_v2_data_acquire_internal(struct rrdengine_journalfile *journalfile,
    size_t *data_size, time_t wanted_first_time_s, time_t wanted_last_time_s,
    JOURNALFILE_V2_ACCESS_HINT hint, bool cleanup_on_failure)
{
    spinlock_tracked_lock(&journalfile->data_spinlock);

    bool has_data = (journalfile->v2.flags & JOURNALFILE_FLAG_IS_AVAILABLE);
    bool is_mounted = (journalfile->v2.flags & JOURNALFILE_FLAG_IS_MOUNTED);
    bool do_we_need_it = false;

    if(has_data) {
        if (!wanted_first_time_s || !wanted_last_time_s ||
            is_page_in_time_range(journalfile->v2.first_time_s, journalfile->v2.last_time_s,
                                  wanted_first_time_s, wanted_last_time_s) == PAGE_IS_IN_RANGE) {
            bool was_sequential = (journalfile->v2.flags & JOURNALFILE_FLAG_MOUNTED_FOR_RETENTION);

            journalfile->v2.refcount++;

            do_we_need_it = true;

            if(hint == JOURNALFILE_V2_ACCESS_AUTO)
                hint = (!wanted_first_time_s && !wanted_last_time_s) ?
                    JOURNALFILE_V2_ACCESS_SEQUENTIAL_DIRECTORY :
                    JOURNALFILE_V2_ACCESS_RANDOM;

            bool want_sequential = (hint == JOURNALFILE_V2_ACCESS_SEQUENTIAL_DIRECTORY);
            if (want_sequential)
                journalfile->v2.flags |= JOURNALFILE_FLAG_MOUNTED_FOR_RETENTION;
            else
                journalfile->v2.flags &= ~JOURNALFILE_FLAG_MOUNTED_FOR_RETENTION;

            if (is_mounted && journalfile->mmap.data) {
                if (!was_sequential && want_sequential) {
                    madvise_sequential(journalfile->mmap.data, journalfile->v2.size_of_directory);
                    madvise_willneed(journalfile->mmap.data, journalfile->v2.size_of_directory);
                }
                else if (was_sequential && !want_sequential)
                    madvise_random(journalfile->mmap.data, journalfile->mmap.size);
            }

        }
    }
    spinlock_tracked_unlock(&journalfile->data_spinlock);

    if(do_we_need_it) {
        struct journal_v2_header *j2_header = journalfile_v2_mounted_data_get(journalfile, data_size);
        if(unlikely(!j2_header) && journalfile_v2_data_release_failed_acquire(journalfile) && cleanup_on_failure)
            journalfile_v2_data_unmap_permanently_if_indexed(journalfile);

        return j2_header;
    }

    return NULL;
}

struct journal_v2_header *journalfile_v2_data_acquire_checked(struct rrdengine_journalfile *journalfile) {
    return journalfile_v2_data_acquire_internal(journalfile, NULL, 0, 0, JOURNALFILE_V2_ACCESS_RANDOM, false);
}

ALWAYS_INLINE struct journal_v2_header *journalfile_v2_data_acquire_with_hint(struct rrdengine_journalfile *journalfile,
    size_t *data_size, time_t wanted_first_time_s, time_t wanted_last_time_s, JOURNALFILE_V2_ACCESS_HINT hint)
{
    return journalfile_v2_data_acquire_internal(
        journalfile, data_size, wanted_first_time_s, wanted_last_time_s, hint, true);
}

ALWAYS_INLINE struct journal_v2_header *journalfile_v2_data_acquire(struct rrdengine_journalfile *journalfile, size_t *data_size, time_t wanted_first_time_s, time_t wanted_last_time_s) {
    return journalfile_v2_data_acquire_with_hint(journalfile, data_size, wanted_first_time_s, wanted_last_time_s, JOURNALFILE_V2_ACCESS_AUTO);
}

ALWAYS_INLINE void journalfile_v2_data_release(struct rrdengine_journalfile *journalfile) {
    spinlock_tracked_lock(&journalfile->data_spinlock);

    internal_fatal(!journalfile->mmap.data, "trying to release a journalfile without data");
    internal_fatal(journalfile->v2.refcount < 1, "trying to release a non-acquired journalfile");

    bool unmount = false;

    journalfile->v2.refcount--;

    if(journalfile->v2.refcount == 0) {
        journalfile->v2.not_needed_since_s = 0;

        if(journalfile->v2.flags & JOURNALFILE_FLAG_MOUNTED_FOR_RETENTION)
            unmount = true;
    }
    spinlock_tracked_unlock(&journalfile->data_spinlock);

    if(unmount)
        journalfile_v2_mounted_data_unmount(journalfile, false, true);
}

bool journalfile_v2_data_available(struct rrdengine_journalfile *journalfile) {

    spinlock_tracked_lock(&journalfile->data_spinlock);
    bool has_data = (journalfile->v2.flags & JOURNALFILE_FLAG_IS_AVAILABLE);
    spinlock_tracked_unlock(&journalfile->data_spinlock);

    return has_data;
}

size_t journalfile_v2_data_size_get(struct rrdengine_journalfile *journalfile) {

    spinlock_tracked_lock(&journalfile->data_spinlock);
    size_t data_size = journalfile->mmap.size;
    spinlock_tracked_unlock(&journalfile->data_spinlock);

    return data_size;
}

void journalfile_v2_data_set(struct rrdengine_journalfile *journalfile, int fd, void *journal_data, uint32_t journal_data_size) {
    if(unlikely(!journalfile))
        fatal("DBENGINE: JOURNALFILE: trying to set journal data without a journalfile");

    if(unlikely(!journalfile->datafile))
        fatal("DBENGINE: JOURNALFILE: trying to set journal data without a datafile");

    spinlock_tracked_lock(&journalfile->data_spinlock);

    internal_fatal(journalfile->mmap.fd != -1, "DBENGINE JOURNALFILE: trying to re-set journal fd");
    internal_fatal(journalfile->mmap.data, "DBENGINE JOURNALFILE: trying to re-set journal_data");
    internal_fatal(journalfile->v2.refcount, "DBENGINE JOURNALFILE: trying to re-set journal_data of referenced journalfile");

    journalfile->mmap.fd = fd;
    journalfile->read_directory_verified = false;
    journalfile->mmap.data = journal_data;
    journalfile->mmap.size = journal_data_size;
    journalfile->v2.not_needed_since_s = now_monotonic_sec();
    journalfile->v2.flags |= JOURNALFILE_FLAG_IS_AVAILABLE | JOURNALFILE_FLAG_IS_MOUNTED;

    struct journal_v2_header *j2_header = journalfile->mmap.data;
    journalfile->v2.first_time_s = (time_t)(j2_header->start_time_ut / USEC_PER_SEC);
    journalfile->v2.last_time_s = (time_t)(j2_header->end_time_ut / USEC_PER_SEC);
    journalfile->v2.size_of_directory = MIN(j2_header->metric_trailer_offset, journalfile->mmap.size);

    journalfile_v2_mounted_data_unmount(journalfile, true, true);

    spinlock_tracked_unlock(&journalfile->data_spinlock);

    njfv2idx_add(journalfile->datafile);
}

static void journalfile_v2_data_clear_unmapped_state(struct rrdengine_journalfile *journalfile) {
    bool has_references = false;
    char path_v2[RRDENG_PATH_MAX];

    journalfile_v2_generate_path(journalfile->datafile, path_v2, sizeof(path_v2));

    do {
        if (has_references)
            sleep_usec(10 * USEC_PER_MS);

        spinlock_tracked_lock(&journalfile->data_spinlock);

        if(journalfile_v2_mounted_data_unmount(journalfile, true, true)) {
            if(journalfile->mmap.fd != -1)
                close(journalfile->mmap.fd);

            journalfile->mmap.fd = -1;
            journalfile->read_directory_verified = false;
            journalfile->mmap.data = NULL;
            journalfile->mmap.size = 0;
            journalfile->v2.first_time_s = 0;
            journalfile->v2.last_time_s = 0;
            journalfile->read_directory_verified = false;
            journalfile->v2.flags = 0;
            has_references = false;
        }
        else {
            has_references = true;
            nd_log_limit_static_global_var(journalfile_erl, 10, 0);
            nd_log_limit(&journalfile_erl, NDLS_DAEMON, NDLP_WARNING, "DBENGINE: journalfile \"%s\" is not available for unmap", path_v2);
        }

        spinlock_tracked_unlock(&journalfile->data_spinlock);

    } while(has_references);
}

// Before a datafile is freed: whatever its availability (a failed mapping or populate
// clears it while the journal can still be indexed), nothing may reach it through
// ctx->njfv2idx, and its v2 is unmapped and closed.
static void journalfile_v2_data_unmap_permanently(struct rrdengine_journalfile *journalfile) {
    (void)njfv2idx_remove_if_indexed(journalfile->datafile);
    journalfile_v2_data_clear_unmapped_state(journalfile);
}

static bool journalfile_v2_data_unmap_permanently_if_indexed(struct rrdengine_journalfile *journalfile) {
    if(!njfv2idx_remove_if_indexed(journalfile->datafile))
        return false;

    journalfile_v2_data_clear_unmapped_state(journalfile);
    return true;
}

struct rrdengine_journalfile *journalfile_alloc_and_init(struct rrdengine_datafile *datafile)
{
    struct rrdengine_journalfile *journalfile = callocz(1, sizeof(struct rrdengine_journalfile));
    journalfile->datafile = datafile;
    spinlock_tracked_init(&journalfile->data_spinlock);
    spinlock_init(&journalfile->unsafe.spinlock);
    journalfile->mmap.fd = -1;
    journalfile->file = -1;
    datafile->journalfile = journalfile;
    return journalfile;
}

static int close_uv_file(struct rrdengine_datafile *datafile, uv_file file)
{
    int ret;
    char path[RRDENG_PATH_MAX];

    struct rrdengine_instance *ctx = datafile_ctx(datafile);
    journalfile_v1_generate_path(datafile, path, sizeof(path));

    CLOSE_FILE(ctx, path, file, ret);
    return ret;
}

// Closes the journal v1, if this journal holds it open. -1 means not open: 0 is a
// valid fd.
static int journalfile_v1_close(struct rrdengine_journalfile *journalfile, struct rrdengine_datafile *datafile)
{
    if (journalfile->file < 0)
        return 0;

    int ret = close_uv_file(datafile, journalfile->file);
    journalfile->file = -1;
    return ret;
}

// The journal v2 and the journal v1 are independent: a v1 replayed and indexed at
// startup, or written while running, stays open next to its v2.
int journalfile_close(struct rrdengine_journalfile *journalfile, struct rrdengine_datafile *datafile)
{
    journalfile_v2_data_unmap_permanently(journalfile);

    return journalfile_v1_close(journalfile, datafile);
}

int journalfile_unlink(struct rrdengine_journalfile *journalfile)
{
    struct rrdengine_datafile *datafile = journalfile->datafile;
    struct rrdengine_instance *ctx = datafile_ctx(datafile);
    int ret;

    char path[RRDENG_PATH_MAX];
    journalfile_v1_generate_path(datafile, path, sizeof(path));

    UNLINK_FILE(ctx, path, ret);
    if (ret == 0)
        __atomic_add_fetch(&ctx->stats.journalfile_deletions, 1, __ATOMIC_RELAXED);

    return ret;
}

// A missing file is not an error: a journal v2 does not always exist next to its v1.
static int journalfile_unlink_if_exists(struct rrdengine_instance *ctx, const char *path)
{
    uv_fs_t req;
    int ret = uv_fs_unlink(NULL, &req, path, NULL);
    if (ret != 0 && ret != UV_ENOENT) {
        netdata_log_error("DBENGINE: uv_fs_unlink(\"%s\"): %s", path, uv_strerror(ret));
        ctx_fs_error(ctx);
    }
    uv_fs_req_cleanup(&req);

    return ret;
}

int journalfile_v2_unlink(struct rrdengine_journalfile *journalfile)
{
    struct rrdengine_datafile *datafile = journalfile->datafile;
    struct rrdengine_instance *ctx = datafile_ctx(datafile);

    char path[RRDENG_PATH_MAX];
    journalfile_v2_generate_path(datafile, path, sizeof(path));

    int ret = journalfile_unlink_if_exists(ctx, path);
    if (ret == 0)
        __atomic_add_fetch(&ctx->stats.journalfile_deletions, 1, __ATOMIC_RELAXED);

    return ret;
}

uint8_t journalfile_destroy_unsafe(struct rrdengine_journalfile *journalfile, struct rrdengine_datafile *datafile)
{
    struct rrdengine_instance *ctx = datafile_ctx(datafile);
    char path[RRDENG_PATH_MAX];
    char path_v2[RRDENG_PATH_MAX];

    journalfile_v1_generate_path(datafile, path, sizeof(path));
    journalfile_v2_generate_path(datafile, path_v2, sizeof(path_v2));

    (void)journalfile_v1_close(journalfile, datafile);

    // Wait for all references to be released and unmap before deleting files.
    // This prevents SIGBUS when threads are still accessing the mmap'd data.
    journalfile_v2_data_unmap_permanently(journalfile);

    // Now safe to delete the files - no threads are accessing them
    uint8_t deleted = 0;

    if (journalfile_unlink_if_exists(ctx, path_v2) == 0)
        deleted |= JOURNALFILE_DELETED_V2;

    if (journalfile_unlink_if_exists(ctx, path) == 0)
        deleted |= JOURNALFILE_DELETED_V1;

    __atomic_add_fetch(&ctx->stats.journalfile_deletions, __builtin_popcount(deleted), __ATOMIC_RELAXED);

    return deleted;
}

int journalfile_create(struct rrdengine_journalfile *journalfile, struct rrdengine_datafile *datafile)
{
    struct rrdengine_instance *ctx = datafile_ctx(datafile);
    uv_fs_t req;
    uv_file file;
    int ret, fd;
    struct rrdeng_jf_sb *superblock = NULL;
    uv_buf_t iov;
    char path[RRDENG_PATH_MAX];

    journalfile_v1_generate_path(datafile, path, sizeof(path));
    fd = open_file_for_io(path, O_CREAT | O_RDWR | O_TRUNC, &file, dbengine_use_direct_io);
    if (fd < 0) {
        ctx_fs_error(ctx);
        return fd;
    }
    journalfile->file = file;

    (void)posix_memalignz((void *)&superblock, RRDFILE_ALIGNMENT, sizeof(*superblock));
    memset(superblock, 0, sizeof(*superblock));
    (void) strncpy(superblock->magic_number, RRDENG_JF_MAGIC, RRDENG_MAGIC_SZ);
    (void) strncpy(superblock->version, RRDENG_JF_VER, RRDENG_VER_SZ);

    iov = uv_buf_init((void *)superblock, sizeof(*superblock));

    int retries = 10;
    ret = -1;
    while (ret < 0 && --retries) {
        ret = uv_fs_write(NULL, &req, file, &iov, 1, 0, NULL);
        uv_fs_req_cleanup(&req);
        if (ret < 0) {
            if (ret == -ENOSPC || ret == -EBADF || ret == -EACCES || ret == -EROFS || ret == -EINVAL)
                break;
            sleep_usec(300 * USEC_PER_MS);
        }
    }

    posix_memalign_freez(superblock);

    if (ret < 0) {
        journalfile_destroy_unsafe(journalfile, datafile);
        ctx_io_error(ctx);
        nd_log_limit_static_global_var(dbengine_erl, 10, 0);
        nd_log_limit(&dbengine_erl, NDLS_DAEMON, NDLP_ERR, "DBENGINE: Failed to create journlfile \"%s\"", path);
        return ret;
    }

    __atomic_add_fetch(&ctx->stats.journalfile_creations, 1, __ATOMIC_RELAXED);
    journalfile->unsafe.pos = sizeof(*superblock);
    ctx_io_write_op_bytes(ctx, sizeof(*superblock));

    return 0;
}

static int journalfile_check_superblock(uv_file file)
{
    int ret;
    struct rrdeng_jf_sb *superblock = NULL;
    uv_buf_t iov;
    uv_fs_t req;

    (void)posix_memalignz((void *)&superblock, RRDFILE_ALIGNMENT, sizeof(*superblock));
    iov = uv_buf_init((void *)superblock, sizeof(*superblock));

    ret = uv_fs_read(NULL, &req, file, &iov, 1, 0, NULL);
    if (ret < 0) {
        netdata_log_error("DBENGINE: uv_fs_read: %s", uv_strerror(ret));
        uv_fs_req_cleanup(&req);
        goto error;
    }
    fatal_assert(req.result >= 0);
    uv_fs_req_cleanup(&req);


    char jf_magic[RRDENG_MAGIC_SZ] = RRDENG_JF_MAGIC;
    char jf_ver[RRDENG_VER_SZ] = RRDENG_JF_VER;
    if (strncmp(superblock->magic_number, jf_magic, RRDENG_MAGIC_SZ) != 0 ||
        strncmp(superblock->version, jf_ver, RRDENG_VER_SZ) != 0) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "DBENGINE: File has invalid superblock.");
        ret = UV_EINVAL;
    } else {
        ret = 0;
    }
    error:
        posix_memalign_freez(superblock);
    return ret;
}

static void journalfile_restore_extent_metadata(struct rrdengine_instance *ctx, struct rrdengine_journalfile *journalfile, void *buf, unsigned max_size)
{
    static bool page_error_map[UINT8_MAX + 1];
    unsigned i, count, payload_length, descr_size;
    struct rrdeng_jf_store_data *jf_metric_data;

    jf_metric_data = buf;
    count = jf_metric_data->number_of_pages;
    descr_size = sizeof(*jf_metric_data->descr) * count;
    payload_length = sizeof(*jf_metric_data) + descr_size;
    if (payload_length > max_size || !rrdeng_valid_extent_disk_size(jf_metric_data->extent_size)) {
        netdata_log_error("DBENGINE: corrupted transaction payload.");
        return;
    }

    time_t now_s = max_acceptable_collected_time();
    time_t extent_first_time_s = journalfile->v2.first_time_s ? journalfile->v2.first_time_s : LONG_MAX;
    time_t extent_last_time_s = journalfile->v2.last_time_s ? journalfile->v2.last_time_s : 0;
    for (i = 0; i < count ; ++i) {
        nd_uuid_t *temp_id;
        uint8_t page_type = jf_metric_data->descr[i].type;

        if (page_type > RRDENG_PAGE_TYPE_MAX) {
            if (!__atomic_exchange_n(&page_error_map[page_type], true, __ATOMIC_RELAXED)) {
                netdata_log_error("DBENGINE: unknown page type %d encountered.", page_type);
            }
            continue;
        }

        temp_id = (nd_uuid_t *)jf_metric_data->descr[i].uuid;
        METRIC *metric = mrg_metric_get_and_acquire_by_uuid(main_mrg, temp_id, (Word_t)ctx);

        struct rrdeng_extent_page_descr *descr = &jf_metric_data->descr[i];
        VALIDATED_PAGE_DESCRIPTOR vd = validate_extent_page_descr(
                descr, now_s,
                (metric) ? mrg_metric_get_update_every_s(main_mrg, metric) : 0,
                false);

        if(!vd.is_valid) {
            if(metric)
                mrg_metric_release(main_mrg, metric);

            continue;
        }

        bool update_metric_time = true;
        if (!metric) {
            MRG_ENTRY entry = {
                    .uuid = temp_id,
                    .section = (Word_t)ctx,
                    .first_time_s = vd.start_time_s,
                    .last_time_s = vd.end_time_s,
                    .latest_update_every_s = vd.update_every_s,
            };

            bool added;
            metric = mrg_metric_add_and_acquire(main_mrg, entry, &added);
            if(added)
                update_metric_time = false;
        }
        Word_t metric_id = mrg_metric_id(main_mrg, metric);

        // the page is on disk in this datafile: its slots are samples of it
        rrdeng_datafile_samples_charge(journalfile->datafile, vd.entries);

        if (update_metric_time)
            mrg_metric_expand_retention(main_mrg, metric, vd.start_time_s, vd.end_time_s, vd.update_every_s);

        pgc_open_add_hot_page(
            (Word_t)ctx,
            metric_id,
            mrg_metric_uuidmap_id(main_mrg, metric),
            vd.start_time_s,
            vd.end_time_s,
            vd.update_every_s,
            journalfile->datafile,
            jf_metric_data->extent_offset,
            jf_metric_data->extent_size);

        extent_first_time_s = MIN(extent_first_time_s, vd.start_time_s);
        extent_last_time_s = MAX(extent_last_time_s, vd.end_time_s);

        mrg_metric_release(main_mrg, metric);
    }

    journalfile->v2.first_time_s = extent_first_time_s;
    journalfile->v2.last_time_s = extent_last_time_s;

    time_t old = __atomic_load_n(&ctx->atomic.first_time_s, __ATOMIC_RELAXED);;
    do {
        if(old <= extent_first_time_s)
            break;
    } while(!__atomic_compare_exchange_n(&ctx->atomic.first_time_s, &old, extent_first_time_s, false, __ATOMIC_RELAXED, __ATOMIC_RELAXED));
}

/*
 * Replays transaction by interpreting up to max_size bytes from buf.
 * Sets id to the current transaction id or to 0 if unknown.
 * Returns size of transaction record or 0 for unknown size.
 */
static unsigned journalfile_replay_transaction(struct rrdengine_instance *ctx, struct rrdengine_journalfile *journalfile,
                                               void *buf, uint64_t *id, unsigned max_size)
{
    unsigned payload_length, size_bytes;
    int ret;
    /* persistent structures */
    struct rrdeng_jf_transaction_header *jf_header;
    struct rrdeng_jf_transaction_trailer *jf_trailer;
    uLong crc;

    *id = 0;
    jf_header = buf;
    if (STORE_PADDING == jf_header->type) {
        return 0;
    }
    if (sizeof(*jf_header) > max_size) {
        netdata_log_error("DBENGINE: corrupted transaction record, skipping.");
        return 0;
    }
    *id = jf_header->id;
    payload_length = jf_header->payload_length;
    size_bytes = sizeof(*jf_header) + payload_length + sizeof(*jf_trailer);
    if (size_bytes > max_size) {
        netdata_log_error("DBENGINE: corrupted transaction record, skipping.");
        return 0;
    }
    jf_trailer = buf + sizeof(*jf_header) + payload_length;
    crc = crc32(0L, Z_NULL, 0);
    crc = crc32(crc, buf, sizeof(*jf_header) + payload_length);
    ret = crc32cmp(jf_trailer->checksum, crc);
    if (unlikely(ret)) {
        netdata_log_error("DBENGINE: transaction %"PRIu64" was read from disk. CRC32 check: FAILED", *id);
        return size_bytes;
    }
    switch (jf_header->type) {
    case STORE_DATA:
            journalfile_restore_extent_metadata(ctx, journalfile, buf + sizeof(*jf_header), payload_length);
        break;
    default:
        netdata_log_error("DBENGINE: unknown transaction type, skipping record.");
        break;
    }

    return size_bytes;
}


#define READAHEAD_BYTES (RRDENG_BLOCK_SIZE * 256)
/*
 * Iterates journal file transactions and populates the page cache.
 * Page cache must already be initialized.
 * Returns the maximum transaction id it discovered.
 */
static uint64_t journalfile_iterate_transactions(struct rrdengine_instance *ctx, struct rrdengine_journalfile *journalfile)
{
    uv_file file;
    uint64_t file_size;
    int ret;
    uint64_t pos, pos_i, max_id, id;
    unsigned size_bytes;
    void *buf = NULL;
    uv_buf_t iov;
    uv_fs_t req;

    file = journalfile->file;
    file_size = journalfile->unsafe.pos;

    max_id = 1;
    (void)posix_memalignz((void *)&buf, RRDFILE_ALIGNMENT, READAHEAD_BYTES);

    for (pos = sizeof(struct rrdeng_jf_sb); pos < file_size; pos += READAHEAD_BYTES) {
        size_bytes = MIN(READAHEAD_BYTES, file_size - pos);
        iov = uv_buf_init(buf, size_bytes);
        ret = uv_fs_read(NULL, &req, file, &iov, 1, pos, NULL);
        if (ret < 0) {
            netdata_log_error("DBENGINE: uv_fs_read: pos=%" PRIu64 ", %s", pos, uv_strerror(ret));
            uv_fs_req_cleanup(&req);
            goto skip_file;
        }
        fatal_assert(req.result >= 0);
        uv_fs_req_cleanup(&req);
        ctx_io_read_op_bytes(ctx, size_bytes);

        for (pos_i = 0; pos_i < size_bytes;) {
            unsigned max_size;

            max_size = size_bytes - pos_i;
            ret = journalfile_replay_transaction(ctx, journalfile, buf + pos_i, &id, max_size);
            if (!ret)
                /* unknown transaction size, move on to the next block */
                pos_i = ALIGN_BYTES_FLOOR(pos_i + RRDENG_BLOCK_SIZE);
            else
                pos_i += ret;
            max_id = MAX(max_id, id);
        }
    }
skip_file:
    posix_memalign_freez(buf);
    return max_id;
}

// Checks that the extent list checksum is valid
static int journalfile_check_v2_extent_list (void *data_start, size_t file_size)
{
    uLong crc;

    struct journal_v2_header *j2_header = (void *) data_start;
    struct journal_v2_block_trailer *journal_v2_trailer;

    // Bound the header-controlled offsets against the trusted file size before
    // reading through them. Check extent_offset first so the subtraction cannot
    // underflow, then bound extent_count via division instead of multiplying
    // extent_count * sizeof(...), which would wrap size_t on 32-bit builds. The
    // on-disk layout (journalfile_migrate_to_v2_callback) places the extent
    // trailer immediately after the extent list. Same pattern as the walk in
    // journalfile_v2_populate_retention_to_mrg().
    if ((size_t)j2_header->extent_offset > file_size ||
        (size_t)j2_header->extent_count > (file_size - (size_t)j2_header->extent_offset) / sizeof(struct journal_extent_list) ||
        (size_t)j2_header->extent_trailer_offset > file_size ||
        file_size - (size_t)j2_header->extent_trailer_offset < sizeof(struct journal_v2_block_trailer) ||
        (size_t)j2_header->extent_trailer_offset != (size_t)j2_header->extent_offset + (size_t)j2_header->extent_count * sizeof(struct journal_extent_list)) {
        netdata_log_error("DBENGINE: extent list header offsets out of range");
        return 1;
    }

    journal_v2_trailer = (struct journal_v2_block_trailer *) ((uint8_t *) data_start + j2_header->extent_trailer_offset);
    crc = crc32(0L, Z_NULL, 0);
    crc = crc32(crc, (uint8_t *) data_start + j2_header->extent_offset, j2_header->extent_count * sizeof(struct journal_extent_list));
    if (unlikely(crc32cmp(journal_v2_trailer->checksum, crc))) {
        netdata_log_error("DBENGINE: extent list CRC32 check: FAILED");
        return 1;
    }

    return 0;
}

// Checks that the metric list (UUIDs) checksum is valid
static int journalfile_check_v2_metric_list(void *data_start, size_t file_size)
{
    uLong crc;

    struct journal_v2_header *j2_header = (void *) data_start;
    struct journal_v2_block_trailer *journal_v2_trailer;

    // Bound the header-controlled offsets against the trusted file size before
    // reading through them. Check metric_offset first so the subtraction cannot
    // underflow, then bound metric_count via division instead of multiplying
    // metric_count * sizeof(...), which would wrap size_t on 32-bit builds. The
    // on-disk layout (journalfile_migrate_to_v2_callback) places the metric
    // trailer immediately after the metric list. Same pattern as the walk in
    // journalfile_v2_populate_retention_to_mrg().
    if ((size_t)j2_header->metric_offset > file_size ||
        (size_t)j2_header->metric_count > (file_size - (size_t)j2_header->metric_offset) / sizeof(struct journal_metric_list) ||
        (size_t)j2_header->metric_trailer_offset > file_size ||
        file_size - (size_t)j2_header->metric_trailer_offset < sizeof(struct journal_v2_block_trailer) ||
        (size_t)j2_header->metric_trailer_offset != (size_t)j2_header->metric_offset + (size_t)j2_header->metric_count * sizeof(struct journal_metric_list)) {
        netdata_log_error("DBENGINE: metric list header offsets out of range");
        return 1;
    }

    journal_v2_trailer = (struct journal_v2_block_trailer *) ((uint8_t *) data_start + j2_header->metric_trailer_offset);
    crc = crc32(0L, Z_NULL, 0);
    crc = crc32(crc, (uint8_t *) data_start + j2_header->metric_offset, j2_header->metric_count * sizeof(struct journal_metric_list));
    if (unlikely(crc32cmp(journal_v2_trailer->checksum, crc))) {
        netdata_log_error("DBENGINE: metric list CRC32 check: FAILED");
        return 1;
    }
    return 0;
}

//
// Return
//   0 Ok
//   1 Invalid
//   2 Force rebuild
//   3 skip

static int journalfile_v2_validate(void *data_start, size_t journal_v2_file_size, size_t journal_v1_file_size)
{
    int rc;
    uLong crc;

    struct journal_v2_header *j2_header = (void *) data_start;
    struct journal_v2_block_trailer *journal_v2_trailer;

    if (j2_header->magic == JOURVAL_V2_REBUILD_MAGIC)
        return 2;

    if (j2_header->magic == JOURVAL_V2_SKIP_MAGIC)
        return 3;

    // Magic failure
    if (j2_header->magic != JOURVAL_V2_MAGIC)
        return 1;

    if (j2_header->journal_v2_file_size != journal_v2_file_size)
        return 1;

    if (journal_v1_file_size && j2_header->journal_v1_file_size != journal_v1_file_size)
        return 1;

    journal_v2_trailer = (struct journal_v2_block_trailer *) ((uint8_t *) data_start + journal_v2_file_size - sizeof(*journal_v2_trailer));

    crc = crc32(0L, Z_NULL, 0);
    crc = crc32(crc, (void *) j2_header, sizeof(*j2_header));

    rc = crc32cmp(journal_v2_trailer->checksum, crc);
    if (unlikely(rc)) {
        netdata_log_error("DBENGINE: file CRC32 check: FAILED");
        return 1;
    }

    rc = journalfile_check_v2_extent_list(data_start, journal_v2_file_size);
    if (rc) return 1;

    if (!db_engine_journal_check)
        return 0;

    rc = journalfile_check_v2_metric_list(data_start, journal_v2_file_size);
    if (rc) return 1;

    // Verify complete UUID chain

    struct journal_metric_list *metric = (void *) (data_start + j2_header->metric_offset);

    unsigned verified = 0;
    unsigned entries;
    unsigned total_pages = 0;

    netdata_log_info("DBENGINE: checking %u metrics that exist in the journal", j2_header->metric_count);
    for (entries = 0; entries < j2_header->metric_count; entries++) {

        char uuid_str[UUID_STR_LEN];
        uuid_unparse_lower(metric->uuid, uuid_str);
        size_t page_offset = (size_t)metric->page_offset;
        if (page_offset > journal_v2_file_size ||
            journal_v2_file_size - page_offset < sizeof(struct journal_page_header)) {
            netdata_log_info(
                "DBENGINE: verification failed invalid page list header offset -- index %u at offset %u",
                entries, metric->page_offset);
            return 1;
        }

        struct journal_page_header *metric_list_header = (void *) ((uint8_t *) data_start + page_offset);
        struct journal_page_header local_metric_list_header = *metric_list_header;

        local_metric_list_header.crc = JOURVAL_V2_MAGIC;

        crc = crc32(0L, Z_NULL, 0);
        crc = crc32(crc, (void *) &local_metric_list_header, sizeof(local_metric_list_header));
        rc = crc32cmp(metric_list_header->checksum, crc);

        if (!rc) {
            size_t page_list_room = journal_v2_file_size - page_offset - sizeof(struct journal_page_header);
            if (page_list_room < sizeof(struct journal_v2_block_trailer) ||
                (size_t)metric_list_header->entries > (page_list_room - sizeof(struct journal_v2_block_trailer)) / sizeof(struct journal_page_list)) {
                netdata_log_info("DBENGINE: verification failed invalid page list entries -- index %u entries %u at offset %u",
                                 entries, metric_list_header->entries, metric->page_offset);
                return 1;
            }

            struct journal_v2_block_trailer *journal_trailer =
                (void *) ((uint8_t *) data_start + page_offset + sizeof(struct journal_page_header) +
                          (metric_list_header->entries * sizeof(struct journal_page_list)));

            crc = crc32(0L, Z_NULL, 0);
            crc = crc32(crc, (uint8_t *) metric_list_header + sizeof(struct journal_page_header), metric_list_header->entries * sizeof(struct journal_page_list));
            rc = crc32cmp(journal_trailer->checksum, crc);
            internal_error(rc, "DBENGINE: index %u : %s entries %u at offset %u verified, DATA CRC computed %lu, stored %u", entries, uuid_str, metric->entries, metric->page_offset,
                           crc, metric_list_header->crc);
            if (!rc) {
                total_pages += metric_list_header->entries;
                verified++;
            }
        }

        metric++;
        if ((uint32_t)((uint8_t *) metric - (uint8_t *) data_start) > (uint32_t) journal_v2_file_size) {
            netdata_log_info("DBENGINE: verification failed EOF reached -- total entries %u, verified %u", entries, verified);
            return 1;
        }
    }

    if (entries != verified) {
        netdata_log_info("DBENGINE: verification failed -- total entries %u, verified %u", entries, verified);
        return 1;
    }
    netdata_log_info("DBENGINE: verification succeeded -- total entries %u, verified %u (%u total pages)", entries, verified, total_pages);

    return 0;
}

_Static_assert(JOURNAL_V2_SAMPLES_DESCRIPTOR_OFFSET >= sizeof(struct journal_v2_header) + sizeof(struct journal_v2_block_trailer),
               "journal v2 samples descriptor overlaps the journal v2 header");
_Static_assert(JOURNAL_V2_SAMPLES_DESCRIPTOR_OFFSET + sizeof(struct journal_v2_samples_descriptor) <= RRDENG_BLOCK_SIZE,
               "journal v2 samples descriptor does not fit in the journal v2 header padding");

_Static_assert(sizeof(struct journal_v2_samples_descriptor) == 24, "journal v2 samples descriptor has padding");

// The validated samples descriptor of a journal v2 file, or false when it has
// none (older files) or an invalid one (then the caller estimates). Reads only
// the header page: file_size must be the size of the mapping, and the caller
// must be inside a protected region, since this reads the mmap.
bool journalfile_v2_samples_descriptor(const uint8_t *data_start, size_t file_size, struct journal_v2_samples_descriptor *out) {
    const struct journal_v2_header *j2_header = (const void *)data_start;

    if (file_size < RRDENG_BLOCK_SIZE)
        return false;

    struct journal_v2_samples_descriptor descriptor;
    memcpy(&descriptor, data_start + JOURNAL_V2_SAMPLES_DESCRIPTOR_OFFSET, sizeof(descriptor));
    if (descriptor.magic != JOURNAL_V2_SAMPLES_MAGIC)
        return false;

    uLong crc = crc32(0L, Z_NULL, 0);
    crc = crc32(crc, (void *)&descriptor, offsetof(struct journal_v2_samples_descriptor, crc));
    if (descriptor.crc != (uint32_t)crc)
        return false;

    // one entry per metric, 4-byte aligned, after the metric list and its
    // trailer, ending with its own trailer exactly where the file trailer
    // starts - which is where the writer puts it
    if (descriptor.count != j2_header->metric_count)
        return false;

    if ((descriptor.offset % sizeof(uint32_t)) ||
        (size_t)descriptor.offset < (size_t)j2_header->metric_trailer_offset ||
        (size_t)descriptor.offset - (size_t)j2_header->metric_trailer_offset < sizeof(struct journal_v2_block_trailer) ||
        (size_t)descriptor.offset > file_size ||
        file_size - (size_t)descriptor.offset < 2 * sizeof(struct journal_v2_block_trailer))
        return false;

    // the array fills the space between its offset and the two trailers;
    // compare by division, since count * sizeof(uint32_t) wraps size_t on
    // 32-bit builds
    size_t samples_bytes = file_size - (size_t)descriptor.offset - 2 * sizeof(struct journal_v2_block_trailer);
    if (samples_bytes % sizeof(uint32_t) || samples_bytes / sizeof(uint32_t) != descriptor.count)
        return false;

    // the total cannot exceed one uint32_t per metric
    if (descriptor.samples > samples_bytes / sizeof(uint32_t) * (uint64_t)UINT32_MAX)
        return false;

    *out = descriptor;
    return true;
}

// The per-metric samples of a journal v2 file, or NULL when it has no valid
// samples section: no valid descriptor, a damaged array, or an array that does
// not add up to the descriptor's total. This faults in the array; the startup
// loader does not need it, only per-metric consumers do.
const uint32_t *journalfile_v2_samples_section(const uint8_t *data_start, size_t file_size) {
    struct journal_v2_samples_descriptor descriptor;
    if (!journalfile_v2_samples_descriptor(data_start, file_size, &descriptor))
        return NULL;

    size_t samples_bytes = (size_t)descriptor.count * sizeof(uint32_t);
    const uint8_t *samples = data_start + descriptor.offset;
    const struct journal_v2_block_trailer *trailer = (const void *)(samples + samples_bytes);
    uLong crc = crc32(0L, Z_NULL, 0);
    crc = crc32(crc, samples, samples_bytes);
    if (crc32cmp((void *)trailer->checksum, crc))
        return NULL;

    uint64_t total = 0;
    for (size_t i = 0; i < descriptor.count; i++)
        total += ((const uint32_t *)samples)[i];
    if (total != descriptor.samples)
        return NULL;

    return (const uint32_t *)samples;
}

// The samples of a metric entry of a journal v2 file without a samples section:
// the slots its time range would hold at its latest collection frequency, and
// never fewer than its pages - every page holds at least one slot.
uint64_t journalfile_v2_metric_estimated_samples(const struct journal_metric_list *metric) {
    if (!metric->update_every_s || metric->delta_end_s < metric->delta_start_s)
        return metric->entries;

    uint64_t samples = page_entries_by_time(metric->delta_start_s, metric->delta_end_s, metric->update_every_s);
    return samples > metric->entries ? samples : metric->entries;
}

// A loaded journal v2 that cannot be used: it is unmapped and its size is kept, so
// that datafile_delete() discharges it. When its journal v1 was not replayed in this
// run, populate_mrg_rebuild_rejected_journals() rebuilds it from the v1 before the
// tier is ready. When it was, the v1 pages are already clean in the open cache, so a
// second replay would index nothing: the journal v2 stays on disk for the next start.
static void journalfile_v2_reject(struct rrdengine_journalfile *journalfile, size_t v2_size) {
    struct rrdengine_datafile *datafile = journalfile->datafile;

    if (datafile->populate_mrg.v1_replayed) {
        // its samples came from the replay, and the open cache may still serve some
        rrdeng_datafile_samples_set(datafile, __atomic_load_n(&datafile->samples.charged, __ATOMIC_RELAXED), true);
        nd_log_daemon(NDLP_WARNING, "DBENGINE: tier %d: the rejected journal v2 of datafile %u is not rebuilt, "
                      "its journal v1 was already replayed; it is loaded again on the next start",
                      datafile_ctx(datafile)->config.tier, datafile->fileno);
    }
    else
        // its samples are unknown until the journal is rebuilt
        rrdeng_datafile_samples_set(datafile, 0, true);

    journalfile_v2_data_unmap_permanently_if_indexed(journalfile);
    __atomic_store_n(&datafile->rejected_v2_size, v2_size, __ATOMIC_RELAXED);
}

void journalfile_v2_populate_retention_to_mrg(struct rrdengine_instance *ctx, struct rrdengine_journalfile *journalfile) {
    usec_t started_ut = now_monotonic_usec();

    size_t data_size = 0;
    struct journal_v2_header *j2_header = journalfile_v2_data_acquire_with_hint(
        journalfile, &data_size, 0, 0, JOURNALFILE_V2_ACCESS_SEQUENTIAL_DIRECTORY);
    if(!j2_header) {
        // no journal v2 was loaded, or the loaded one cannot be mapped (the acquire
        // recorded its size)
        size_t rejected_v2_size = __atomic_load_n(&journalfile->datafile->rejected_v2_size, __ATOMIC_RELAXED);
        if (rejected_v2_size)
            journalfile_v2_reject(journalfile, rejected_v2_size);
        return;
    }

    uint8_t *data_start = (uint8_t *)j2_header;

    char path_v2[RRDENG_PATH_MAX];
    journalfile_v2_generate_path(journalfile->datafile, path_v2, sizeof(path_v2));
    time_t global_first_time_s = 0;
    bool failed = false;
    uint32_t entries = 0;
    // the samples of this file, charged to its datafile once it is loaded
    uint64_t journal_samples = 0;
    bool samples_estimated = true;

    // Protect the whole walk -- both the optional CRC check and the mrg update
    // read into the mmap'd v2 journal. If a backing page cannot be paged in
    // (file truncated, sparse hole, transient I/O error) the kernel raises
    // SIGBUS; without a protected region active the process aborts. Same
    // pattern as journalfile_v2_validate() in journalfile_v2_load().
    PROTECTED_ACCESS_SETUP(journalfile->mmap.data, journalfile->mmap.size, path_v2, "mrg-load");
    if(no_signal_received) {
        // Validate header-controlled offsets against the actual mapping size
        // BEFORE reading through them. PROTECTED_ACCESS_SETUP only catches
        // faults whose address falls within [data_start, data_start+mmap.size);
        // an over-read driven by a corrupted offset past the registered range
        // would not be recovered and the process would still abort. Out-of-
        // range offsets are treated as a rebuild trigger (same outcome as a
        // CRC failure).
        size_t mmap_size = journalfile->mmap.size;
        // Order matters: short-circuit on metric_offset > mmap_size first so the
        // subtraction below cannot underflow, then compare metric_count against
        // the available slot capacity via division rather than multiplying out
        // metric_count * sizeof(...), which would wrap size_t on 32-bit builds
        // and silently pass a malformed header. Only after those two checks is
        // metric_count * sizeof(...) known to fit in size_t, which lets the
        // trailer-ordering check below compute the expected trailer offset
        // safely. The on-disk layout (see journalfile_migrate_to_v2_callback)
        // places the metric-list trailer immediately after the metric list, so
        // any deviation indicates a corrupted header that would otherwise let
        // the CRC compare against bytes inside the metric list itself.
        if ((size_t)j2_header->metric_offset > mmap_size ||
            (size_t)j2_header->metric_count > (mmap_size - (size_t)j2_header->metric_offset) / sizeof(struct journal_metric_list) ||
            (size_t)j2_header->metric_trailer_offset > mmap_size ||
            mmap_size - (size_t)j2_header->metric_trailer_offset < sizeof(struct journal_v2_block_trailer) ||
            (size_t)j2_header->metric_trailer_offset != (size_t)j2_header->metric_offset + (size_t)j2_header->metric_count * sizeof(struct journal_metric_list)) {
            // header offsets out of range -- needs rebuild
            nd_log_daemon(NDLP_ERR,
                          "DBENGINE: journal v2 \"%s\" has out-of-range header offsets "
                          "(metric_offset=%u, metric_count=%u, metric_trailer_offset=%u, mmap_size=%zu); "
                          "marking unavailable for rebuild",
                          path_v2,
                          j2_header->metric_offset,
                          j2_header->metric_count,
                          j2_header->metric_trailer_offset,
                          mmap_size);
            failed = true;
        }
        else if (journalfile->v2.flags & JOURNALFILE_FLAG_METRIC_CRC_CHECK) {
            journalfile->v2.flags &= ~JOURNALFILE_FLAG_METRIC_CRC_CHECK;
            // Pass the verified mmap_size, not the header-controlled
            // j2_header->journal_v2_file_size; the helper currently ignores the
            // size argument (UNUSED) but the value at the call site should
            // still reflect the trusted bound for clarity and future-proofing.
            if (journalfile_check_v2_metric_list(data_start, mmap_size)) {
                // needs rebuild
                failed = true;
            }
        }

        if (!failed) {
            entries = j2_header->metric_count;
            struct journal_metric_list *metric = (struct journal_metric_list *) (data_start + j2_header->metric_offset);
            time_t header_start_time_s  = (time_t) (j2_header->start_time_ut / USEC_PER_SEC);
            global_first_time_s = header_start_time_s;
            time_t now_s = max_acceptable_collected_time();
            // the samples of this file come from its descriptor (in the header
            // page, read anyway); the per-metric array at the end of the file is
            // not touched, so it costs no page faults at startup
            struct journal_v2_samples_descriptor samples_descriptor;
            bool samples_known = journalfile_v2_samples_descriptor(data_start, mmap_size, &samples_descriptor);
            samples_estimated = !samples_known;
            if (samples_known)
                journal_samples = samples_descriptor.samples;
            if (!samples_known && mmap_size >= RRDENG_BLOCK_SIZE &&
                ((const struct journal_v2_samples_descriptor *)(data_start + JOURNAL_V2_SAMPLES_DESCRIPTOR_OFFSET))->magic == JOURNAL_V2_SAMPLES_MAGIC) {
                nd_log_limit_static_global_var(erl, 60, 0);
                nd_log_limit(&erl, NDLS_DAEMON, NDLP_WARNING,
                             "DBENGINE: journal v2 \"%s\" has a samples section that failed validation; "
                             "estimating its samples instead", path_v2);
            }
            for (size_t i=0; i < entries; i++) {
                // Copy uuid out of the mmap onto the stack BEFORE calling mrg.
                // If a backing page is unreadable, uuid_copy SIGBUSes here and
                // the protected region recovers cleanly; the mrg call then
                // never executes. If we passed &metric->uuid into mrg, a
                // SIGBUS could fire INSIDE mrg while it holds internal locks,
                // and siglongjmp would skip mrg's unlock paths.
                nd_uuid_t local_uuid;
                uuid_copy(local_uuid, metric->uuid);
                time_t start_time_s = header_start_time_s + metric->delta_start_s;
                time_t end_time_s = header_start_time_s + metric->delta_end_s;
                uint32_t update_every_s = metric->update_every_s;

                mrg_update_metric_retention_and_granularity_by_uuid(
                    main_mrg,
                    (Word_t)ctx,
                    &local_uuid,
                    start_time_s,
                    end_time_s,
                    update_every_s,
                    now_s);

                if (!samples_known)
                    journal_samples += journalfile_v2_metric_estimated_samples(metric);

                metric++;
            }
        }
    }
    else {
        // SIGBUS/SIGSEGV inside the mmap walk. The PROTECTED_ACCESS_SETUP
        // macro already rate-limits the error log.
        failed = true;
    }

    if (unlikely(failed)) {
        // Clear IS_AVAILABLE under the data spinlock BEFORE releasing our
        // refcount, so no concurrent journalfile_v2_data_acquire_with_hint()
        // can succeed and walk the (potentially corrupted) mmap between here
        // and the permanent unmap. The bounds, CRC, and signal-recovery paths
        // all converge through this single transition.
        spinlock_tracked_lock(&journalfile->data_spinlock);
        journalfile->v2.flags &= ~JOURNALFILE_FLAG_IS_AVAILABLE;
        spinlock_tracked_unlock(&journalfile->data_spinlock);
    }

    journalfile_v2_data_release(journalfile);

    if (unlikely(failed)) {
        journalfile_v2_reject(journalfile, data_size);
        return;
    }

    // SET, not add: this file's samples are what its journal says, whatever was
    // charged before (e.g. a startup migration that could not write a section) -
    // every later startup reads the same value from this file
    rrdeng_datafile_samples_set(journalfile->datafile, journal_samples, samples_estimated);

    usec_t ended_ut = now_monotonic_usec();

    nd_log_daemon(NDLP_DEBUG, "DBENGINE: journal v2 of tier %d, datafile %u populated, size: %0.2f MiB, metrics: %0.2f k, %0.2f ms"
        , ctx->config.tier, journalfile->datafile->fileno
        , (double)data_size / 1024 / 1024
        , (double)entries / 1000
        , ((double)(ended_ut - started_ut) / USEC_PER_MS)
        );

    // A zero header start time means this v2 file carries no usable retention
    // start (a header written by an older agent, or one whose metrics had an
    // unknown first time); it is not a retention start of the epoch. Letting it
    // win the MIN below pins the whole tier's global first time to the epoch
    // permanently, for every consumer of storage_engine_global_first_time_s().
    if(global_first_time_s > 0) {
        time_t old = __atomic_load_n(&ctx->atomic.first_time_s, __ATOMIC_RELAXED);
        do {
            if(old <= global_first_time_s)
                break;
        } while(!__atomic_compare_exchange_n(&ctx->atomic.first_time_s, &old, global_first_time_s, false, __ATOMIC_RELAXED, __ATOMIC_RELAXED));
    }
}

int journalfile_v2_load(struct rrdengine_instance *ctx, struct rrdengine_journalfile *journalfile, struct rrdengine_datafile *datafile)
{
    int ret, fd;
    char path_v1[RRDENG_PATH_MAX];
    char path_v2[RRDENG_PATH_MAX];
    struct stat statbuf;
    size_t journal_v1_file_size = 0;
    size_t journal_v2_file_size;

    journalfile_v1_generate_path(datafile, path_v1, sizeof(path_v1));
    ret = stat(path_v1, &statbuf);
    if (!ret)
        journal_v1_file_size = (uint32_t)statbuf.st_size;

    journalfile_v2_generate_path(datafile, path_v2, sizeof(path_v2));
    fd = open(path_v2, O_RDONLY | O_CLOEXEC);
    if (fd < 0) {
        if (errno == ENOENT)
            return 1;
        ctx_fs_error(ctx);
        netdata_log_error("DBENGINE: failed to open \"%s\"", path_v2);
        return 1;
    }

    ret = fstat(fd, &statbuf);
    if (ret) {
        netdata_log_error("DBENGINE: failed to get file information for \"%s\"", path_v2);
        close(fd);
        return 1;
    }

    journal_v2_file_size = (size_t)statbuf.st_size;

    if (journal_v2_file_size < sizeof(struct journal_v2_header)) {
        error_report("Invalid file \"%s\". Not the expected size", path_v2);
        close(fd);
        return 1;
    }

    usec_t mmap_start_ut = now_monotonic_usec();
    uint8_t *data_start = nd_mmap(NULL, journal_v2_file_size, PROT_READ, MAP_SHARED, fd, 0);
    if (data_start == MAP_FAILED) {
        close(fd);
        return 1;
    }

    // validation reads the file sequentially — hint the kernel to prefetch
    madvise_sequential(data_start, journal_v2_file_size);
    madvise_willneed(data_start, journal_v2_file_size);

    nd_log_daemon(NDLP_DEBUG, "DBENGINE: checking integrity of \"%s\"", path_v2);

    usec_t validation_start_ut = now_monotonic_usec();

    int rc = 0;
    PROTECTED_ACCESS_SETUP(data_start, journal_v2_file_size, path_v2, "validate");
    if(no_signal_received) {
        rc = journalfile_v2_validate(data_start, journal_v2_file_size, journal_v1_file_size);
    }
    else {
        rc = 2;
    }

    if (unlikely(rc)) {
        if (rc == 2)
            error_report("File \"%s\" needs to be rebuilt", path_v2);
        else if (rc == 3)
            error_report("File \"%s\" will be skipped", path_v2);
        else
            error_report("File \"%s\" is invalid and it will be rebuilt", path_v2);

        if (unlikely(nd_munmap(data_start, journal_v2_file_size)))
            netdata_log_error("DBENGINE: failed to unmap \"%s\"", path_v2);

        close(fd);
        return rc;
    }

    struct journal_v2_header *j2_header = (void *) data_start;
    uint32_t entries = j2_header->metric_count;

    if (unlikely(!entries)) {
        if (unlikely(nd_munmap(data_start, journal_v2_file_size)))
            netdata_log_error("DBENGINE: failed to unmap \"%s\"", path_v2);

        close(fd);
        return 1;
    }

    usec_t finished_ut = now_monotonic_usec();

    nd_log_daemon(NDLP_DEBUG, "DBENGINE: journal v2 \"%s\" loaded, size: %0.2f MiB, metrics: %0.2f k, "
         "mmap: %0.2f ms, validate: %0.2f ms"
         , path_v2
         , (double)journal_v2_file_size / 1024 / 1024
         , (double)entries / 1000
         , ((double)(validation_start_ut - mmap_start_ut) / USEC_PER_MS)
         , ((double)(finished_ut - validation_start_ut) / USEC_PER_MS)
         );

    // Initialize the journal file to be able to access the data

    if (!db_engine_journal_check)
        journalfile->v2.flags |= JOURNALFILE_FLAG_METRIC_CRC_CHECK;

    journalfile_v2_data_set(journalfile, fd, data_start, journal_v2_file_size);

    ctx_current_disk_space_increase(ctx, journal_v2_file_size);

    // File is OK load it
    return 0;
}

struct journal_metric_list_to_sort {
    struct jv2_metrics_info *metric_info;
};

static int journalfile_metric_compare (const void *item1, const void *item2)
{
    const struct jv2_metrics_info *metric1 = ((struct journal_metric_list_to_sort *) item1)->metric_info;
    const struct jv2_metrics_info *metric2 = ((struct journal_metric_list_to_sort *) item2)->metric_info;

    return memcmp(metric1->uuid, metric2->uuid, sizeof(nd_uuid_t));
}


// Write list of extents for the journalfile
void *journalfile_v2_write_extent_list(Pvoid_t JudyL_extents_pos, void *data)
{
    Pvoid_t *PValue;
    struct journal_extent_list *j2_extent_base = (void *) data;
    struct jv2_extents_info *ext_info;

    bool first = true;
    Word_t pos = 0;
    size_t count = 0;
    while ((PValue = JudyLFirstThenNext(JudyL_extents_pos, &pos, &first))) {
        ext_info = *PValue;
        size_t index = ext_info->index;
        j2_extent_base[index].file_index = 0;
        j2_extent_base[index].datafile_offset = BLOCK_TO_OFFSET(ext_info->block);
        j2_extent_base[index].datafile_size = ext_info->bytes;
        j2_extent_base[index].pages = ext_info->number_of_pages;
        count++;
    }
    return j2_extent_base + count;
}

static int journalfile_verify_space(struct journal_v2_header *j2_header, void *data, uint32_t bytes)
{
    if ((unsigned long)(((uint8_t *) data - (uint8_t *)  j2_header->data) + bytes) > (j2_header->journal_v2_file_size - sizeof(struct journal_v2_block_trailer)))
        return 1;

    return 0;
}

void *journalfile_v2_write_metric_page(struct journal_v2_header *j2_header, void *data, struct jv2_metrics_info *metric_info, uint32_t pages_offset)
{
    struct journal_metric_list *metric = (void *) data;

    if (journalfile_verify_space(j2_header, data, sizeof(*metric)))
        return NULL;

    uuid_copy(metric->uuid, *metric_info->uuid);
    metric->entries = metric_info->number_of_pages;
    metric->page_offset = pages_offset;
    metric->delta_start_s = (uint32_t)(metric_info->first_time_s - (time_t)(j2_header->start_time_ut / USEC_PER_SEC));
    metric->delta_end_s = (uint32_t)(metric_info->last_time_s - (time_t)(j2_header->start_time_ut / USEC_PER_SEC));
    metric->update_every_s = 0;

    return ++metric;
}

void *journalfile_v2_write_data_page_header(struct journal_v2_header *j2_header __maybe_unused, void *data, struct jv2_metrics_info *metric_info, uint32_t uuid_offset)
{
    struct journal_page_header *data_page_header = (void *) data;
    uLong crc;

    uuid_copy(data_page_header->uuid, *metric_info->uuid);
    data_page_header->entries = metric_info->number_of_pages;
    data_page_header->uuid_offset = uuid_offset;        // data header OFFSET poings to METRIC in the directory
    data_page_header->crc = JOURVAL_V2_MAGIC;
    crc = crc32(0L, Z_NULL, 0);
    crc = crc32(crc, (void *) data_page_header, sizeof(*data_page_header));
    crc32set(data_page_header->checksum, crc);
    return ++data_page_header;
}

void *journalfile_v2_write_data_page_trailer(struct journal_v2_header *j2_header __maybe_unused, void *data, void *page_header)
{
    struct journal_page_header *data_page_header = (void *) page_header;
    struct journal_v2_block_trailer *journal_trailer = (void *) data;
    uLong crc;

    crc = crc32(0L, Z_NULL, 0);
    crc = crc32(crc, (uint8_t *) page_header + sizeof(struct journal_page_header), data_page_header->entries * sizeof(struct journal_page_list));
    crc32set(journal_trailer->checksum, crc);
    return ++journal_trailer;
}

void *journalfile_v2_write_data_page(struct journal_v2_header *j2_header, void *data, struct jv2_page_info *page_info)
{
    struct journal_page_list *data_page = data;

    if (journalfile_verify_space(j2_header, data, sizeof(*data_page)))
        return NULL;

    data_page->delta_start_s = (uint32_t) (page_info->start_time_s - (time_t) (j2_header->start_time_ut) / USEC_PER_SEC);
    data_page->delta_end_s = (uint32_t) (page_info->end_time_s - (time_t) (j2_header->start_time_ut) / USEC_PER_SEC);
    data_page->extent_index = page_info->extent_index;

    data_page->update_every_s = page_info->update_every_s;
    data_page->page_length = 0;
    data_page->type = 0;

    return ++data_page;
}

// Must be recorded in metric_info->entries
static void *journalfile_v2_write_descriptors(struct journal_v2_header *j2_header, void *data, struct jv2_metrics_info *metric_info,
        struct journal_metric_list *current_metric)
{
    Pvoid_t *PValue;

    struct journal_page_list *data_page = (void *)data;
    // We need to write all descriptors with index metric_info->min_index_time_s, metric_info->max_index_time_s
    // that belong to this journal file
    Pvoid_t JudyL_array = metric_info->JudyL_pages_by_start_time;

    Word_t index_time = 0;
    bool first = true;
    struct jv2_page_info *page_info;
    uint32_t update_every_s = 0;
    while ((PValue = JudyLFirstThenNext(JudyL_array, &index_time, &first))) {
        page_info = *PValue;
        // Write one descriptor and return the next data page location
        data_page = journalfile_v2_write_data_page(j2_header, (void *) data_page, page_info);
        update_every_s = page_info->update_every_s;
        if (NULL == data_page)
            break;
    }
    current_metric->update_every_s = update_every_s;
    return data_page;
}

// Migrate the journalfile pointed by datafile
// activate : make the new file active immediately
//            journafile data will be set and descriptors (if deleted) will be repopulated as needed
// startup  : if the migration is done during agent startup
//            this will allow us to optimize certain things

bool journalfile_migrate_to_v2_callback(Word_t section, unsigned datafile_fileno __maybe_unused, uint8_t type __maybe_unused,
                                        Pvoid_t JudyL_metrics, Pvoid_t JudyL_extents_pos,
                                        size_t number_of_extents, size_t number_of_metrics, size_t number_of_pages, void *user_data)
{
    char path[RRDENG_PATH_MAX];
    Pvoid_t *PValue;
    struct rrdengine_instance *ctx = (struct rrdengine_instance *) section;
    struct rrdengine_journalfile *journalfile = (struct rrdengine_journalfile *) user_data;
    struct rrdengine_datafile *datafile = journalfile->datafile;

    // Nothing to migrate if no metrics. Every page may have been rejected (all
    // of deleted metrics): they become unreachable, so the datafile holds no
    // indexed samples - drop the flush-time charge, like the reset below does
    if (number_of_metrics == 0) {
        internal_fatal(datafile->writers.running || datafile->writers.flushed_to_open_running,
                       "DBENGINE: resetting the samples of a datafile that has writers");
        rrdeng_datafile_samples_set(datafile, 0, false);
        return true;
    }
    time_t min_time_s = LONG_MAX;
    time_t max_time_s = 0;
    struct jv2_metrics_info *metric_info;

    journalfile_v2_generate_path(datafile, path, sizeof(path));

    netdata_log_info("DBENGINE: tier %d: indexing " WALFILE_PREFIX RRDENG_FILE_NUMBER_PRINT_TMPL WALFILE_EXTENSION_V2 ": extents %zu, metrics %zu, pages %zu",
        ctx->config.tier, datafile->tier, datafile->fileno,
        number_of_extents,
        number_of_metrics,
        number_of_pages);

#ifdef NETDATA_INTERNAL_CHECKS
    usec_t start_loading = now_monotonic_usec();
#endif

    // The slots of every metric, for the samples section, derived from the time
    // ranges of its indexed pages: a page holds one slot per update_every from
    // its start to its end (rrdeng_store_metric_next() fills in-page gaps with
    // empty slots, validate_page() reconciles replayed v1 pages), and a page with
    // no update_every (replayed from a v1 journal before its metric was known) is
    // a single slot - what queries read from it. The section is written only when
    // every metric fits in uint32_t; otherwise the file has no section and
    // loaders estimate its samples.
    bool samples_exact = true;
    uint64_t file_samples = 0;
    {
        Word_t metric_index = 0;
        bool metric_first = true;
        while ((PValue = JudyLFirstThenNext(JudyL_metrics, &metric_index, &metric_first))) {
            metric_info = *PValue;
            metric_info->samples = 0;

            Pvoid_t *PValue2;
            Word_t start_time = 0;
            bool page_first = true;
            while ((PValue2 = JudyLFirstThenNext(metric_info->JudyL_pages_by_start_time, &start_time, &page_first))) {
                struct jv2_page_info *page_info = *PValue2;
                metric_info->samples += page_entries_by_time(
                    page_info->start_time_s, page_info->end_time_s, page_info->update_every_s);
            }

            if (metric_info->samples > UINT32_MAX)
                samples_exact = false;

            file_samples += metric_info->samples;
        }
    }

    size_t total_file_size = 0;
    total_file_size  += (sizeof(struct journal_v2_header) + JOURNAL_V2_HEADER_PADDING_SZ);

    // Extents will start here
    uint32_t extent_offset = total_file_size;
    total_file_size  += (number_of_extents * sizeof(struct journal_extent_list));

    uint32_t extent_offset_trailer = total_file_size;
    total_file_size  += sizeof(struct journal_v2_block_trailer);

    // UUID list will start here
    uint32_t metrics_offset = total_file_size;
    total_file_size  += (number_of_metrics * sizeof(struct journal_metric_list));

    // UUID list trailer
    uint32_t metric_offset_trailer = total_file_size;
    total_file_size  += sizeof(struct journal_v2_block_trailer);

    // descr @ time will start here
    uint32_t pages_offset = total_file_size;
    total_file_size  += (number_of_pages * (sizeof(struct journal_page_list) + sizeof(struct journal_page_header) + sizeof(struct journal_v2_block_trailer)));

    // samples section (optional), after the page section - never the reason
    // a journal outgrows the uint32_t offsets of its header
    uint32_t samples_offset = 0;
    size_t samples_size = number_of_metrics * sizeof(uint32_t) + sizeof(struct journal_v2_block_trailer);
    if (samples_exact && total_file_size + samples_size + sizeof(struct journal_v2_block_trailer) > UINT32_MAX)
        samples_exact = false;

    if (samples_exact) {
        samples_offset = total_file_size;
        total_file_size += samples_size;
    }

    // File trailer
    uint32_t trailer_offset = total_file_size;
    total_file_size  += sizeof(struct journal_v2_block_trailer);

    int fd_v2 = -1;
    uint8_t *data_start = nd_mmap_advanced(path, total_file_size, MAP_SHARED, 0, false, true, &fd_v2);
    if(!data_start) {
        if(fd_v2 != -1)
            close(fd_v2);
        nd_log_daemon(NDLP_WARNING, "DBENGINE: Failed to allocate %zu bytes of memory for journal file \"%s\". Will retry later", total_file_size, path);
        return false;
    }

    // Recovery cleanup reads this after siglongjmp(), including after allocation.
    struct journal_metric_list_to_sort * volatile uuid_list = NULL;

    PROTECTED_ACCESS_SETUP(data_start, total_file_size, path, "migrate");
    if(no_signal_received) {
        fatal_assert(extent_offset <= total_file_size);
        memset(data_start, 0, extent_offset);

        // Write header
        struct journal_v2_header j2_header;
        memset(&j2_header, 0, sizeof(j2_header));

        j2_header.magic = JOURVAL_V2_MAGIC;
        j2_header.start_time_ut = 0;
        j2_header.end_time_ut = 0;
        j2_header.extent_count = number_of_extents;
        j2_header.extent_offset = extent_offset;
        j2_header.metric_count = number_of_metrics;
        j2_header.metric_offset = metrics_offset;
        j2_header.page_count = number_of_pages;
        j2_header.page_offset = pages_offset;
        j2_header.extent_trailer_offset = extent_offset_trailer;
        j2_header.metric_trailer_offset = metric_offset_trailer;
        j2_header.journal_v2_file_size = total_file_size;
        j2_header.journal_v1_file_size = (uint32_t)journalfile_current_size(journalfile);
        j2_header.data = data_start; // Used during migration

        struct journal_v2_block_trailer *journal_v2_trailer;

        uint8_t *data = journalfile_v2_write_extent_list(JudyL_extents_pos, data_start + extent_offset);
        internal_error(
            true, "DBENGINE: write extent list so far %llu", (now_monotonic_usec() - start_loading) / USEC_PER_MS);

        fatal_assert(data == data_start + extent_offset_trailer);

        // Calculate CRC for extents
        journal_v2_trailer = (struct journal_v2_block_trailer *)(data_start + extent_offset_trailer);
        uLong crc;
        crc = crc32(0L, Z_NULL, 0);
        crc = crc32(crc, (uint8_t *)data_start + extent_offset, number_of_extents * sizeof(struct journal_extent_list));
        crc32set(journal_v2_trailer->checksum, crc);

        internal_error(
            true, "DBENGINE: CALCULATE CRC FOR EXTENT %llu", (now_monotonic_usec() - start_loading) / USEC_PER_MS);
        // Skip the trailer, point to the metrics off
        data += sizeof(struct journal_v2_block_trailer);

        // Sanity check -- we must be at the metrics_offset
        fatal_assert(data == data_start + metrics_offset);

        // Allocate array to sort UUIDs and keep them sorted in the journal because we want to do binary search when we do lookups
        uuid_list = mallocz(number_of_metrics * sizeof(struct journal_metric_list_to_sort));

        Word_t Index = 0;
        size_t count = 0;
        bool first_then_next = true;
        while ((PValue = JudyLFirstThenNext(JudyL_metrics, &Index, &first_then_next))) {
            metric_info = *PValue;

            fatal_assert(metric_info != NULL);
            fatal_assert(count < number_of_metrics);
            uuid_list[count++].metric_info = metric_info;
            min_time_s = MIN(min_time_s, metric_info->first_time_s);
            max_time_s = MAX(max_time_s, metric_info->last_time_s);
        }

        fatal_assert(count == number_of_metrics);

        // Check if not properly set in the loop above to prevent overflow
        if (min_time_s == LONG_MAX)
            min_time_s = 0;

        // Store in the header
        j2_header.start_time_ut = min_time_s * USEC_PER_SEC;
        j2_header.end_time_ut = max_time_s * USEC_PER_SEC;

        qsort(&uuid_list[0], number_of_metrics, sizeof(struct journal_metric_list_to_sort), journalfile_metric_compare);
        internal_error(
            true, "DBENGINE: traverse and qsort  UUID %llu", (now_monotonic_usec() - start_loading) / USEC_PER_MS);

        for (Index = 0; Index < number_of_metrics; Index++) {
            metric_info = uuid_list[Index].metric_info;

            // Calculate current UUID offset from start of file. We will store this in the data page header
            uint32_t uuid_offset = data - data_start;

            struct journal_metric_list *current_metric = (void *)data;
            // Write the UUID we are processing
            data = (void *)journalfile_v2_write_metric_page(&j2_header, data, metric_info, pages_offset);
            if (unlikely(!data))
                break;

            // its samples, in metric list order
            if (samples_exact)
                ((uint32_t *)(data_start + samples_offset))[Index] = (uint32_t)metric_info->samples;

            // Next we will write
            //   Header
            //   Detailed entries (descr @ time)
            //   Trailer (checksum)

            // Keep the page_list_header, to be used for migration when where agent is running
            metric_info->page_list_header = pages_offset;
            // Write page header
            void *metric_page =
                journalfile_v2_write_data_page_header(&j2_header, data_start + pages_offset, metric_info, uuid_offset);

            // Start writing descr @ time
            void *page_trailer = journalfile_v2_write_descriptors(&j2_header, metric_page, metric_info, current_metric);
            if (unlikely(!page_trailer))
                break;

            // Trailer (checksum)
            uint8_t *next_page_address =
                journalfile_v2_write_data_page_trailer(&j2_header, page_trailer, data_start + pages_offset);

            // Calculate start of the pages start for next descriptor
            pages_offset +=
                (metric_info->number_of_pages * (sizeof(struct journal_page_list)) +
                 sizeof(struct journal_page_header) + sizeof(struct journal_v2_block_trailer));
            // Verify we are at the right location
            if (pages_offset != (uint32_t)(next_page_address - data_start)) {
                // make sure checks fail so that we abort
                data = data_start;
                break;
            }
        }

        if (data == data_start + metric_offset_trailer) {
            internal_error(
                true, "DBENGINE: WRITE METRICS AND PAGES  %llu", (now_monotonic_usec() - start_loading) / USEC_PER_MS);

            // Calculate CRC for metrics
            journal_v2_trailer = (struct journal_v2_block_trailer *)(data_start + metric_offset_trailer);
            crc = crc32(0L, Z_NULL, 0);
            crc = crc32(
                crc, (uint8_t *)data_start + metrics_offset, number_of_metrics * sizeof(struct journal_metric_list));
            crc32set(journal_v2_trailer->checksum, crc);
            internal_error(
                true, "DBENGINE: CALCULATE CRC FOR UUIDs  %llu", (now_monotonic_usec() - start_loading) / USEC_PER_MS);

            if (samples_exact) {
                size_t samples_bytes = number_of_metrics * sizeof(uint32_t);
                journal_v2_trailer = (struct journal_v2_block_trailer *)(data_start + samples_offset + samples_bytes);
                crc = crc32(0L, Z_NULL, 0);
                crc = crc32(crc, data_start + samples_offset, samples_bytes);
                crc32set(journal_v2_trailer->checksum, crc);

                struct journal_v2_samples_descriptor samples_descriptor = {
                    .magic = JOURNAL_V2_SAMPLES_MAGIC,
                    .count = (uint32_t)number_of_metrics,
                    .samples = file_samples,
                    .offset = samples_offset,
                };
                crc = crc32(0L, Z_NULL, 0);
                crc = crc32(crc, (void *)&samples_descriptor, offsetof(struct journal_v2_samples_descriptor, crc));
                samples_descriptor.crc = (uint32_t)crc;
                memcpy(data_start + JOURNAL_V2_SAMPLES_DESCRIPTOR_OFFSET, &samples_descriptor, sizeof(samples_descriptor));
            }

            // File trailer: CRC32 of the header struct only (data pointer cleared first so the CRC is stable)
            j2_header.data = NULL;
            journal_v2_trailer = (struct journal_v2_block_trailer *)(data_start + trailer_offset);
            crc = crc32(0L, Z_NULL, 0);
            crc = crc32(crc, (void *)&j2_header, sizeof(j2_header));
            crc32set(journal_v2_trailer->checksum, crc);

            // Write header to the file
            memcpy(data_start, &j2_header, sizeof(j2_header));

            internal_error(
                true, "DBENGINE: FILE COMPLETED --------> %llu", (now_monotonic_usec() - start_loading) / USEC_PER_MS);

            char size_for_humans[128];
            size_snprintf(size_for_humans, sizeof(size_for_humans), total_file_size, "B", false);
            netdata_log_info("DBENGINE: tier %d: migrated " WALFILE_PREFIX RRDENG_FILE_NUMBER_PRINT_TMPL WALFILE_EXTENSION_V2 ", %s",
                           ctx->config.tier, datafile->tier, datafile->fileno, size_for_humans);

            // msync(data_start, total_file_size, MS_SYNC);
            journalfile_v2_data_set(journalfile, fd_v2, data_start, total_file_size);

            // From now on this datafile is described by this journal: its samples
            // are the indexed ones (duplicate pages and pages of deleted metrics
            // were dropped). Without a section the next startup estimates them,
            // so keep what was charged at flush time until then.
            if (samples_exact) {
                // the reset replaces the charge: a flush charging this datafile at
                // the same time would be lost - the indexer only picks datafiles
                // without writers (journal_v2_indexing_tp_worker), so there is none
                internal_fatal(datafile->writers.running || datafile->writers.flushed_to_open_running,
                               "DBENGINE: resetting the samples of a datafile that has writers");
                rrdeng_datafile_samples_set(datafile, file_samples, false);
            }

            internal_error(
                true, "DBENGINE: ACTIVATING NEW INDEX JNL %llu", (now_monotonic_usec() - start_loading) / USEC_PER_MS);
            ctx_current_disk_space_increase(ctx, total_file_size);
            freez(uuid_list);
            return true;
        }
    }
    else {
        nd_log(NDLS_DAEMON, NDLP_ERR, "DBENGINE: failed to write journal file \"%s\" (SIGBUS)", path);
    }

    freez(uuid_list);

    netdata_log_info("DBENGINE: failed to build index \"%s\", file will be skipped", path);

    nd_munmap(data_start, total_file_size);
    if(fd_v2 != -1)
        close(fd_v2);
    unlink(path);
    return false;
}

// Replays an open journal v1 into the open cache and the MRG. The journal keeps
// the file. Returns 0 on success.
static int journalfile_v1_replay(struct rrdengine_instance *ctx, struct rrdengine_journalfile *journalfile,
                                 uv_file file, uint64_t file_size, const char *path)
{
    file_size = ALIGN_BYTES_FLOOR(file_size);
    journalfile->unsafe.pos = file_size;
    journalfile->file = file;

    int ret = journalfile_check_superblock(file);
    if (ret) {
        netdata_log_info("DBENGINE: invalid journal file \"%s\" ; superblock check failed.", path);
        return ret;
    }
    ctx_io_read_op_bytes(ctx, sizeof(struct rrdeng_jf_sb));

    nd_log_daemon(NDLP_DEBUG, "DBENGINE: loading journal file \"%s\"", path);

    uint64_t max_id = journalfile_iterate_transactions(ctx, journalfile);

    __atomic_store_n(&ctx->atomic.transaction_id, MAX(__atomic_load_n(&ctx->atomic.transaction_id, __ATOMIC_RELAXED), max_id + 1), __ATOMIC_RELAXED);

    nd_log_daemon(NDLP_DEBUG, "DBENGINE: journal file \"%s\" loaded (size:%" PRIu64 ").", path, file_size);
    return 0;
}

// The journal v2 of this datafile loaded, so its journal v1 was not replayed,
// but the v2 was rejected while populating the MRG (its metric list failed its
// checks). Do what journalfile_load() does for an invalid journal v2: replay
// the v1 and index it into a new v2. The caller excludes the journal indexer of
// the tier. Returns true when the new journal v2 is active.
bool journalfile_v2_rebuild_from_v1(struct rrdengine_instance *ctx, struct rrdengine_journalfile *journalfile)
{
    struct rrdengine_datafile *datafile = journalfile->datafile;
    char path[RRDENG_PATH_MAX];
    uv_file file;
    uint64_t file_size;

    journalfile_v1_generate_path(datafile, path, sizeof(path));

    int fd = open_file_for_io(path, O_RDWR, &file, dbengine_use_direct_io);
    if (fd < 0) {
        ctx_fs_error(ctx);
        nd_log_daemon(NDLP_ERR, "DBENGINE: tier %d: cannot open \"%s\" to rebuild its rejected journal v2; "
                      "the data of this datafile will not be available", ctx->config.tier, path);
        return false;
    }

    int ret = check_file_properties(file, &file_size, sizeof(struct rrdeng_df_sb));
    if (ret) {
        int close_ret;  // CLOSE_FILE() sets it: ret keeps the failure
        CLOSE_FILE(ctx, path, file, close_ret);
    }
    else {
        // the replay hands the file to the journal, also when it fails
        ret = journalfile_v1_replay(ctx, journalfile, file, file_size, path);
        if (ret)
            (void)journalfile_v1_close(journalfile, datafile);
    }

    if (ret) {
        nd_log_daemon(NDLP_ERR, "DBENGINE: tier %d: cannot replay \"%s\" to rebuild its rejected journal v2; "
                      "the data of this datafile will not be available", ctx->config.tier, path);
        return false;
    }

    pgc_open_cache_to_journal_v2(
        open_cache,
        (Word_t)ctx,
        (int)datafile->fileno,
        ctx->config.page_type,
        journalfile_migrate_to_v2_callback,
        (void *)journalfile,
        false);

    // sealed: nothing writes to its v1 again (like a datafile whose v2 loaded)
    (void)journalfile_v1_close(journalfile, datafile);

    // the new journal v2 is charged by the migration and overwrote the rejected one
    bool rebuilt = journalfile_v2_data_available(journalfile);
    if (rebuilt) {
        ctx_current_disk_space_decrease(ctx, __atomic_exchange_n(&datafile->rejected_v2_size, 0, __ATOMIC_RELAXED));
        nd_log_daemon(NDLP_NOTICE, "DBENGINE: tier %d: the rejected journal v2 of datafile %u was rebuilt from its journal v1",
                      ctx->config.tier, datafile->fileno);
        return true;
    }

    // No new journal v2: the v1 held no indexable pages, or writing it failed.
    // The rejected one must not fail again at every start: remove it, so that the
    // next start replays the v1 as for a missing journal v2. If it cannot be
    // removed, datafile_delete() discharges it, or the journal indexer when it
    // indexes the replayed pages.
    datafile->rebuild_unpublished = true;
    journalfile_v2_generate_path(datafile, path, sizeof(path));
    bool removed = unlink(path) == 0;
    if (removed)
        __atomic_add_fetch(&ctx->stats.journalfile_deletions, 1, __ATOMIC_RELAXED);

    if (removed || errno == ENOENT) {
        ctx_current_disk_space_decrease(ctx, __atomic_exchange_n(&datafile->rejected_v2_size, 0, __ATOMIC_RELAXED));
        nd_log_daemon(NDLP_WARNING, "DBENGINE: tier %d: no journal v2 was written for datafile %u from its journal v1; "
                      "the rejected one was removed", ctx->config.tier, datafile->fileno);
    }
    else
        nd_log_daemon(NDLP_ERR, "DBENGINE: tier %d: no journal v2 was written for datafile %u from its journal v1, "
                      "and the rejected one \"%s\" cannot be removed", ctx->config.tier, datafile->fileno, path);

    return false;
}

int journalfile_load(struct rrdengine_instance *ctx, struct rrdengine_journalfile *journalfile,
                     struct rrdengine_datafile *datafile)
{
    uv_file file;
    int ret, fd, error;
    uint64_t file_size;
    char path[RRDENG_PATH_MAX];
    bool loaded_v2 = false;

    // Do not try to load jv2 of the latest file
    if (datafile->fileno != ctx_last_fileno_get(ctx))
        loaded_v2 = journalfile_v2_load(ctx, journalfile, datafile) == 0;

    journalfile_v1_generate_path(datafile, path, sizeof(path));

    fd = open_file_for_io(path, O_RDWR, &file, dbengine_use_direct_io);
    if (fd < 0) {
        ctx_fs_error(ctx);

        if(loaded_v2)
            return 0;

        return fd;
    }

    ret = check_file_properties(file, &file_size, sizeof(struct rrdeng_df_sb));
    if (ret) {
        error = ret;
        goto cleanup;
    }

    if(loaded_v2) {
        journalfile->unsafe.pos = file_size;
        error = 0;
        goto cleanup;
    }

    ret = journalfile_v1_replay(ctx, journalfile, file, file_size, path);
    if (ret) {
        // the replay handed the file to the journal
        (void)journalfile_v1_close(journalfile, datafile);
        return ret;
    }
    datafile->populate_mrg.v1_replayed = true;

    bool is_last_file = (ctx_last_fileno_get(ctx) == journalfile->datafile->fileno);
    bool has_old_data = false;
    if (ctx->config.tier == 0 && journalfile->v2.last_time_s > 0)
        has_old_data = (now_realtime_sec() - journalfile->v2.last_time_s) > 86400;

    if (is_last_file && journalfile->datafile->pos <= rrdeng_target_data_file_size(ctx) / 3 && !has_old_data) {
        ctx->loading.create_new_datafile_pair = false;
        return 0;
    }

    pgc_open_cache_to_journal_v2(
        open_cache,
        (Word_t)ctx,
        (int)datafile->fileno,
        ctx->config.page_type,
        journalfile_migrate_to_v2_callback,
        (void *)datafile->journalfile,
        true);

    if (is_last_file)
        ctx->loading.create_new_datafile_pair = true;

    return 0;

cleanup:
    CLOSE_FILE(ctx, path, file, ret);
    return error;
}

// SPDX-License-Identifier: GPL-3.0-or-later

#include "mrg-internals.h"
#include "rrdengine.h"
#include "demand.h"

// Global dummy rrdengine_instances for tests
static struct rrdengine_instance test_ctx_0 = {0};
static struct rrdengine_instance test_ctx_1 = {0};
static struct rrdengine_instance test_ctx_tier[4] = { 0 }; // For stress test tiers

static int mrg_allocation_alignment_unittest(MRG *mrg) {
    if((uintptr_t)mrg % _Alignof(MRG) == 0)
        return 0;

    fprintf(stderr,
            "DBENGINE METRIC: MRG allocation is not aligned to %zu bytes\n",
            (size_t)_Alignof(MRG));
    return 1;
}

struct mrg_stress_entry {
    nd_uuid_t uuid;
    time_t after;
    time_t before;
};

struct mrg_stress {
    MRG *mrg;
    bool stop;
    size_t entries;
    struct mrg_stress_entry *array;
    size_t updates;
};

static void mrg_stress(void *ptr) {
    struct mrg_stress *t = ptr;
    MRG *mrg = t->mrg;

    ssize_t start = 0;
    ssize_t end = (ssize_t)t->entries;
    ssize_t step = 1;

    if(gettid_cached() % 2) {
        start = (ssize_t)t->entries - 1;
        end = -1;
        step = -1;
    }

    while(!__atomic_load_n(&t->stop, __ATOMIC_RELAXED) && !nd_thread_signaled_to_cancel()) {
        for (ssize_t i = start; i != end; i += step) {
            struct mrg_stress_entry *e = &t->array[i];

            time_t after = __atomic_sub_fetch(&e->after, 1, __ATOMIC_RELAXED);
            time_t before = __atomic_add_fetch(&e->before, 1, __ATOMIC_RELAXED);

            mrg_update_metric_retention_and_granularity_by_uuid(
                mrg, (Word_t)&test_ctx_0, &e->uuid, after, before, 1, before);

            __atomic_add_fetch(&t->updates, 1, __ATOMIC_RELAXED);
        }
    }
}

static int mrg_unittest_expect_counter_sub(
    struct rrdengine_instance *ctx,
    uint64_t initial,
    uint64_t decrement,
    bool expected_rc,
    uint64_t expected_value,
    const char *name)
{
    uint64_t counter = initial;
    bool rc = rrdeng_atomic_uint64_sub_saturating(ctx, &counter, decrement, "unittest", name);

    if(rc == expected_rc && counter == expected_value)
        return 0;

    fprintf(stderr,
            "DBENGINE METRIC: counter subtraction test '%s' failed, expected rc=%s value=%"PRIu64
            ", got rc=%s value=%"PRIu64"\n",
            name,
            expected_rc ? "true" : "false",
            expected_value,
            rc ? "true" : "false",
            counter);
    return 1;
}

// The tier's samples counter must always equal the sum of what is charged to its
// datafiles: charges add, a set replaces one datafile's charge (journal v2 load or
// a successful journal v2 write), an uncharge removes it (datafile deletion).
static int dbengine_datafile_samples_unittest(void) {
    int errors = 0;
    struct rrdengine_instance ctx = {0};
    ctx.config.tier = 0;
    struct rrdengine_datafile df1 = { .ctx = &ctx }, df2 = { .ctx = &ctx };

#define EXPECT_SAMPLES(what, got, want) do { \
        if((uint64_t)(got) != (uint64_t)(want)) { \
            fprintf(stderr, "DBENGINE: datafile samples test '%s' failed, expected %"PRIu64" got %"PRIu64"\n", \
                    what, (uint64_t)(want), (uint64_t)(got)); \
            errors++; \
        } \
    } while(0)

    // flushed extents / replayed pages of two datafiles
    rrdeng_datafile_samples_charge(&df1, 100);
    rrdeng_datafile_samples_charge(&df1, 20);
    rrdeng_datafile_samples_charge(&df2, 7);
    rrdeng_datafile_samples_charge(&df2, 0);
    EXPECT_SAMPLES("charge df1", df1.samples.charged, 120);
    EXPECT_SAMPLES("charge df2", df2.samples.charged, 7);
    EXPECT_SAMPLES("charge total", ctx.atomic.samples, 127);

    // journal v2 written for df1: duplicates were rejected, the indexed count is lower
    rrdeng_datafile_samples_set(&df1, 110, false);
    EXPECT_SAMPLES("reconcile down df1", df1.samples.charged, 110);
    EXPECT_SAMPLES("reconcile down total", ctx.atomic.samples, 117);

    // setting the same value again (a retried write) changes nothing
    rrdeng_datafile_samples_set(&df1, 110, false);
    EXPECT_SAMPLES("reconcile twice total", ctx.atomic.samples, 117);

    // an estimate larger than what was charged
    rrdeng_datafile_samples_set(&df2, 9, true);
    EXPECT_SAMPLES("reconcile up df2", df2.samples.charged, 9);
    EXPECT_SAMPLES("reconcile up total", ctx.atomic.samples, 119);
    if(!df2.samples.estimated || df1.samples.estimated) {
        fprintf(stderr, "DBENGINE: datafile samples test 'estimated flag' failed\n");
        errors++;
    }

    // deleting a datafile removes exactly its charge
    rrdeng_datafile_samples_uncharge(&df1);
    EXPECT_SAMPLES("uncharge df1", df1.samples.charged, 0);
    EXPECT_SAMPLES("uncharge df1 total", ctx.atomic.samples, 9);

    // deleting it again removes nothing
    rrdeng_datafile_samples_uncharge(&df1);
    EXPECT_SAMPLES("uncharge twice total", ctx.atomic.samples, 9);

    rrdeng_datafile_samples_uncharge(&df2);
    EXPECT_SAMPLES("uncharge all total", ctx.atomic.samples, 0);

#undef EXPECT_SAMPLES
    return errors;
}

// The estimate for a metric entry of a journal v2 file without a samples section:
// its span at its latest cadence, never below its page count.
static int dbengine_estimated_samples_unittest(void) {
    int errors = 0;

    struct {
        const char *name;
        struct journal_metric_list metric;
        uint64_t expected;
    } cases[] = {
        // 100 s at 1 s: 101 slots, more than its 2 pages
        { "span at cadence", { .entries = 2, .delta_start_s = 100, .delta_end_s = 200, .update_every_s = 1 }, 101 },
        // one point, one page
        { "single point", { .entries = 1, .delta_start_s = 100, .delta_end_s = 100, .update_every_s = 1 }, 1 },
        // cadence got coarser: 100 s at 60 s is 2 slots, but the file holds 5 pages
        { "floored at pages", { .entries = 5, .delta_start_s = 100, .delta_end_s = 200, .update_every_s = 60 }, 5 },
        // unknown cadence: one slot per page
        { "no update every", { .entries = 3, .delta_start_s = 100, .delta_end_s = 200, .update_every_s = 0 }, 3 },
        // corrupt range: one slot per page
        { "reversed range", { .entries = 4, .delta_start_s = 200, .delta_end_s = 100, .update_every_s = 1 }, 4 },
    };

    for(size_t i = 0; i < _countof(cases); i++) {
        uint64_t got = journalfile_v2_metric_estimated_samples(&cases[i].metric);
        if(got != cases[i].expected) {
            fprintf(stderr, "DBENGINE: estimated samples test '%s' failed, expected %"PRIu64" got %"PRIu64"\n",
                    cases[i].name, cases[i].expected, got);
            errors++;
        }
    }

    return errors;
}

static int dbengine_accounting_helpers_unittest(void) {
    int errors = 0;
    errors += dbengine_estimated_samples_unittest();
    struct rrdengine_instance ctx = {0};
    ctx.config.tier = 1;

    errors += mrg_unittest_expect_counter_sub(&ctx, 9, 4, true, 5, "normal decrement");
    errors += mrg_unittest_expect_counter_sub(&ctx, 9, 0, true, 9, "zero decrement");

#ifndef NETDATA_INTERNAL_CHECKS
    errors += mrg_unittest_expect_counter_sub(&ctx, 3, 9, false, 0, "underflow saturation");
#endif

    ctx.atomic.metrics = 11;
    ctx.atomic.samples = 22;
    rrdeng_reset_accounting_if_fresh(&ctx, false);
    if(ctx.atomic.metrics != 11 || ctx.atomic.samples != 22) {
        fprintf(stderr,
                "DBENGINE METRIC: global-context accounting reset policy failed, expected 11/22 got %"PRIu64"/%"PRIu64"\n",
                ctx.atomic.metrics,
                ctx.atomic.samples);
        errors++;
    }

    rrdeng_reset_accounting_if_fresh(&ctx, true);
    if(ctx.atomic.metrics != 0 || ctx.atomic.samples != 0) {
        fprintf(stderr,
                "DBENGINE METRIC: fresh-context accounting reset policy failed, expected 0/0 got %"PRIu64"/%"PRIu64"\n",
                ctx.atomic.metrics,
                ctx.atomic.samples);
        errors++;
    }

    errors += dbengine_datafile_samples_unittest();

    return errors;
}

#ifndef NETDATA_INTERNAL_CHECKS
static int mrg_metrics_delete_underflow_unittest(MRG *mrg) {
    nd_uuid_t uuid;
    uuid_generate(uuid);

    MRG_ENTRY entry = {
        .uuid = &uuid,
        .section = (Word_t)&test_ctx_0,
        .first_time_s = 0,
        .last_time_s = 0,
        .latest_update_every_s = 1,
    };

    bool added = false;
    METRIC *metric = mrg_metric_add_and_acquire(mrg, entry, &added);
    if(!metric || !added) {
        fprintf(stderr, "DBENGINE METRIC: failed to add no-retention metric for delete-underflow test\n");
        return 1;
    }

    __atomic_store_n(&test_ctx_0.atomic.metrics, 0, __ATOMIC_RELAXED);

    bool deleted = mrg_metric_release_and_delete(mrg, metric);
    uint64_t metrics = __atomic_load_n(&test_ctx_0.atomic.metrics, __ATOMIC_RELAXED);

    if(!deleted || metrics != 0) {
        fprintf(stderr,
                "DBENGINE METRIC: delete-underflow test failed, expected deleted=true metrics=0, got deleted=%s metrics=%"PRIu64"\n",
                deleted ? "true" : "false",
                metrics);
        return 1;
    }

    return 0;
}
#endif

static int mrg_destroy_referenced_metric_unittest(void) {
    int errors = 0;

    MRG *mrg = mrg_create_for_unittest();
    errors += mrg_allocation_alignment_unittest(mrg);
    nd_uuid_t uuid;
    uuid_generate(uuid);

    MRG_ENTRY entry = {
        .uuid = &uuid,
        .section = (Word_t)&test_ctx_0,
        .first_time_s = 0,
        .last_time_s = 0,
        .latest_update_every_s = 1,
    };

    bool added = false;
    METRIC *metric = mrg_metric_add_and_acquire(mrg, entry, &added);
    if(!metric || !added) {
        fprintf(stderr, "DBENGINE METRIC: failed to add metric for referenced-destroy test\n");
        mrg_destroy(mrg);
        return 1;
    }

    size_t referenced = mrg_destroy(mrg);
    if(referenced != 1) {
        fprintf(stderr,
                "DBENGINE METRIC: referenced-destroy test failed, expected 1 referenced metric, got %zu\n",
                referenced);
        errors++;
    }

    if(!mrg_metric_release(mrg, metric)) {
        fprintf(stderr, "DBENGINE METRIC: referenced-destroy release did not delete metric\n");
        errors++;
    }

    referenced = mrg_destroy(mrg);
    if(referenced != 0) {
        fprintf(stderr,
                "DBENGINE METRIC: referenced-destroy cleanup failed, expected 0 referenced metrics, got %zu\n",
                referenced);
        errors++;
    }

    return errors;
}

static int mrg_entries_acquired_counter_unittest(MRG *mrg) {
    int errors = 0;

    nd_uuid_t uuid;
    uuid_generate(uuid);

    struct mrg_statistics baseline;
    mrg_get_statistics(mrg, &baseline);

    MRG_ENTRY entry = {
        .uuid = &uuid,
        .section = (Word_t)&test_ctx_0,
        .first_time_s = 10,
        .last_time_s = 20,
        .latest_update_every_s = 1,
    };

    bool added = false;
    METRIC *metric = mrg_metric_add_and_acquire(mrg, entry, &added);
    if(!metric || !added) {
        fprintf(stderr, "DBENGINE METRIC: failed to add retained metric for acquired-counter test\n");
        return 1;
    }

    struct mrg_statistics stats;
    mrg_get_statistics(mrg, &stats);
    if(stats.entries != baseline.entries + 1 ||
       stats.entries_acquired != baseline.entries_acquired + 1 ||
       stats.current_references != baseline.current_references + 1) {
        fprintf(stderr,
                "DBENGINE METRIC: acquired-counter add failed, expected entries/acquired/references %zu/%zd/%zd, got %zu/%zd/%zd\n",
                baseline.entries + 1,
                baseline.entries_acquired + 1,
                baseline.current_references + 1,
                stats.entries,
                stats.entries_acquired,
                stats.current_references);
        errors++;
    }

    bool deleted = mrg_metric_release(mrg, metric);
    if(deleted) {
        fprintf(stderr, "DBENGINE METRIC: acquired-counter retained metric was deleted on release\n");
        errors++;
    }

    mrg_get_statistics(mrg, &stats);
    if(stats.entries_acquired != baseline.entries_acquired ||
       stats.current_references != baseline.current_references) {
        fprintf(stderr,
                "DBENGINE METRIC: acquired-counter release failed, expected acquired/references %zd/%zd, got %zd/%zd\n",
                baseline.entries_acquired,
                baseline.current_references,
                stats.entries_acquired,
                stats.current_references);
        errors++;
    }

    metric = mrg_metric_get_and_acquire_by_uuid(mrg, &uuid, entry.section);
    if(!metric) {
        fprintf(stderr, "DBENGINE METRIC: acquired-counter retained metric not found after release\n");
        return errors + 1;
    }

    mrg_get_statistics(mrg, &stats);
    if(stats.entries_acquired != baseline.entries_acquired + 1 ||
       stats.current_references != baseline.current_references + 1) {
        fprintf(stderr,
                "DBENGINE METRIC: acquired-counter reacquire failed, expected acquired/references %zd/%zd, got %zd/%zd\n",
                baseline.entries_acquired + 1,
                baseline.current_references + 1,
                stats.entries_acquired,
                stats.current_references);
        errors++;
    }

    deleted = mrg_metric_release(mrg, metric);
    if(deleted) {
        fprintf(stderr, "DBENGINE METRIC: acquired-counter reacquired retained metric was deleted on release\n");
        errors++;
    }

    mrg_get_statistics(mrg, &stats);
    if(stats.entries_acquired != baseline.entries_acquired ||
       stats.current_references != baseline.current_references) {
        fprintf(stderr,
                "DBENGINE METRIC: acquired-counter second release failed, expected acquired/references %zd/%zd, got %zd/%zd\n",
                baseline.entries_acquired,
                baseline.current_references,
                stats.entries_acquired,
                stats.current_references);
        errors++;
    }

    metric = mrg_metric_get_and_acquire_by_uuid(mrg, &uuid, entry.section);
    if(!metric) {
        fprintf(stderr, "DBENGINE METRIC: acquired-counter retained metric not found for cleanup\n");
        return errors + 1;
    }

    mrg_metric_clear_retention(mrg, metric);
    deleted = mrg_metric_release_and_delete(mrg, metric);
    if(!deleted) {
        fprintf(stderr, "DBENGINE METRIC: acquired-counter cleanup did not delete metric\n");
        errors++;
    }

    mrg_get_statistics(mrg, &stats);
    if(stats.entries != baseline.entries ||
       stats.entries_acquired != baseline.entries_acquired ||
       stats.current_references != baseline.current_references) {
        fprintf(stderr,
                "DBENGINE METRIC: acquired-counter cleanup failed, expected entries/acquired/references %zu/%zd/%zd, got %zu/%zd/%zd\n",
                baseline.entries,
                baseline.entries_acquired,
                baseline.current_references,
                stats.entries,
                stats.entries_acquired,
                stats.current_references);
        errors++;
    }

    return errors;
}

// ----------------------------------------------------------------------------
// Concurrent lookup-vs-delete on the uuid path.
//
// mrg_metric_get_and_acquire_by_uuid() resolves the uuid with uuidmap_peek_id(),
// which returns an id it holds NO reference on. That is only safe because every
// METRIC owns a uuidmap reference for its whole lifetime, so an id that resolves
// to a metric is necessarily still alive, and because ids are unique for the
// lifetime of the uuidmap, so a stale id can only miss -- never alias a different
// uuid. (uuidmap_destroy() restarts the sequence, but it cannot succeed while a
// METRIC holds a reference.)
//
// This exercises exactly that window: readers look metrics up by uuid while
// writers add and delete metrics for the same uuid pool. Any mismatch between the
// uuid asked for and the uuid of the metric returned means the id aliased, which
// is the failure mode the contract forbids.

#define MRG_UUID_RACE_ENTRIES 512
#define MRG_UUID_RACE_SECS 3
#define MRG_UUID_RACE_READERS 4
#define MRG_UUID_RACE_WRITERS 4

struct mrg_uuid_race {
    MRG *mrg;
    nd_uuid_t *uuids;
    size_t entries;
    size_t churn_from;      // uuids below this index are stable, above they churn
    bool stop;
    // counted per region: an aggregate hit counter cannot distinguish "a reader
    // queried a churning uuid while it was being deleted" from "a reader only
    // ever hit the stable half", which is the whole point of the test
    size_t stable_hits;
    size_t stable_misses;
    size_t churn_hits;
    size_t churn_misses;
    size_t mismatches;
    size_t deletes;        // deletions actually performed, by whichever side won
};

struct mrg_uuid_race_writer_ctx {
    struct mrg_uuid_race *t;
    size_t from, to;            // this writer's exclusive slice of the churn region
};

static void mrg_uuid_race_writer(void *ptr) {
    struct mrg_uuid_race_writer_ctx *w = ptr;
    struct mrg_uuid_race *t = w->t;

    size_t span = w->to - w->from;
    METRIC **held = callocz(span, sizeof(METRIC *));
    size_t i = 0;

    // Each writer owns its slice exclusively, and keeps every metric it creates
    // alive until its next sweep over that slot. Without that window the
    // add/delete pair is back-to-back and readers can only ever miss - the churn
    // region then contributes nothing and the race is not actually exercised.
    while(!__atomic_load_n(&t->stop, __ATOMIC_RELAXED)) {
        i = (i + 1) % span;
        size_t idx = w->from + i;

        if(held[i]) {
            // it has been visible to readers for a full sweep - retire it now
            if(mrg_metric_release_and_delete(t->mrg, held[i]))
                __atomic_add_fetch(&t->deletes, 1, __ATOMIC_RELAXED);
            held[i] = NULL;
        }

        bool added = false;
        // no retention on purpose: metric_release() only deletes a metric that
        // has none (acquired_metric_has_retention()), and this test needs the
        // delete path to actually run
        MRG_ENTRY entry = {
            .uuid = &t->uuids[idx],
            .section = (Word_t)&test_ctx_0,
            .first_time_s = 0,
            .last_time_s = 0,
            .latest_update_every_s = 0,
        };
        held[i] = mrg_metric_add_and_acquire(t->mrg, entry, &added);
    }

    for(size_t k = 0; k < span ;k++) {
        if(held[k] && mrg_metric_release_and_delete(t->mrg, held[k]))
            __atomic_add_fetch(&t->deletes, 1, __ATOMIC_RELAXED);
    }
    freez(held);
}

static void mrg_uuid_race_reader(void *ptr) {
    struct mrg_uuid_race *t = ptr;
    size_t i = 0;

    while(!__atomic_load_n(&t->stop, __ATOMIC_RELAXED)) {
        i = (i + 1) % t->entries;

        bool churned = (i >= t->churn_from);

        METRIC *metric = mrg_metric_get_and_acquire_by_uuid(t->mrg, &t->uuids[i], (Word_t)&test_ctx_0);
        if(!metric) {
            // a miss is legitimate in the churn region - the writers delete constantly.
            // In the stable region it is a defect: those metrics are never deleted.
            __atomic_add_fetch(churned ? &t->churn_misses : &t->stable_misses, 1, __ATOMIC_RELAXED);
            continue;
        }

        // we hold the metric, so its uuidmap entry cannot go away underneath us
        nd_uuid_t *got = mrg_metric_uuid(t->mrg, metric);
        if(!got || uuid_compare(*got, t->uuids[i]) != 0)
            __atomic_add_fetch(&t->mismatches, 1, __ATOMIC_RELAXED);
        else
            __atomic_add_fetch(churned ? &t->churn_hits : &t->stable_hits, 1, __ATOMIC_RELAXED);

        // If the writer retired this metric while we held it, the writer's
        // release could not delete it and OUR release performs the deletion.
        // Counting only the writer side would undercount, and could report zero
        // deletions - a false failure - in a run where readers always won.
        if(mrg_metric_release(t->mrg, metric))
            __atomic_add_fetch(&t->deletes, 1, __ATOMIC_RELAXED);
    }
}

static int mrg_uuid_lookup_delete_race_unittest(void) {
    fprintf(stderr, "\nTesting concurrent MRG lookup-by-uuid vs delete (%d readers, %d writers, %ds)...\n",
            MRG_UUID_RACE_READERS, MRG_UUID_RACE_WRITERS, MRG_UUID_RACE_SECS);

    int errors = 0;

    // isolated MRG so the churn cannot disturb the accounting the other tests check
    MRG *mrg = mrg_create_for_unittest();

    struct mrg_uuid_race t = {
        .mrg = mrg,
        .entries = MRG_UUID_RACE_ENTRIES,
        .uuids = callocz(MRG_UUID_RACE_ENTRIES, sizeof(nd_uuid_t)),
    };
    for(size_t i = 0; i < t.entries ;i++)
        uuid_generate_random(t.uuids[i]);

    // Seed the lower half with metrics that HAVE retention. metric_release()
    // refuses to delete those, so they stay put and give the readers something
    // they must reliably find; the upper half is left to the writers to churn.
    // Without both halves the test proves nothing: all-stable means the delete
    // path never runs, all-churn means the lookup path never succeeds.
    t.churn_from = t.entries / 2;
    for(size_t i = 0; i < t.churn_from ;i++) {
        bool added = false;
        MRG_ENTRY entry = {
            .uuid = &t.uuids[i],
            .section = (Word_t)&test_ctx_0,
            .first_time_s = 2,
            .last_time_s = 3,
            .latest_update_every_s = 1,
        };
        METRIC *m = mrg_metric_add_and_acquire(mrg, entry, &added);
        if(m) mrg_metric_release(mrg, m);
    }

    ND_THREAD *th[MRG_UUID_RACE_READERS + MRG_UUID_RACE_WRITERS];
    struct mrg_uuid_race_writer_ctx wctx[MRG_UUID_RACE_WRITERS];
    size_t n = 0;
    size_t churn_span = t.entries - t.churn_from;
    for(size_t i = 0; i < MRG_UUID_RACE_WRITERS ;i++) {
        char buf[15 + 1];
        snprintfz(buf, sizeof(buf) - 1, "MRGRW[%zu]", i);
        wctx[i].t = &t;
        wctx[i].from = t.churn_from + (churn_span * i) / MRG_UUID_RACE_WRITERS;
        wctx[i].to   = t.churn_from + (churn_span * (i + 1)) / MRG_UUID_RACE_WRITERS;
        th[n++] = nd_thread_create(buf, NETDATA_THREAD_OPTION_DONT_LOG, mrg_uuid_race_writer, &wctx[i]);
    }
    for(size_t i = 0; i < MRG_UUID_RACE_READERS ;i++) {
        char buf[15 + 1];
        snprintfz(buf, sizeof(buf) - 1, "MRGRD[%zu]", i);
        th[n++] = nd_thread_create(buf, NETDATA_THREAD_OPTION_DONT_LOG, mrg_uuid_race_reader, &t);
    }

    sleep_usec(MRG_UUID_RACE_SECS * USEC_PER_SEC);
    __atomic_store_n(&t.stop, true, __ATOMIC_RELAXED);

    for(size_t i = 0; i < n ;i++)
        nd_thread_join(th[i]);

    fprintf(stderr, "  stable: %zu hit / %zu miss   churn: %zu hit / %zu miss   deletes: %zu   MISMATCHES: %zu\n",
            t.stable_hits, t.stable_misses, t.churn_hits, t.churn_misses, t.deletes, t.mismatches);

    if(t.mismatches) {
        fprintf(stderr, "ERROR: %zu lookups returned a metric for the wrong UUID\n", t.mismatches);
        errors++;
    }

    // stable metrics are never deleted, so they must always be findable
    if(t.stable_misses) {
        fprintf(stderr, "ERROR: %zu lookups missed a metric that is never deleted\n", t.stable_misses);
        errors++;
    }
    if(!t.stable_hits) {
        fprintf(stderr, "ERROR: no stable lookup succeeded - the readers did not run\n");
        errors++;
    }

    // The real requirement: readers must have queried CHURNING uuids and seen
    // them both present and absent. Hits alone could all come from the stable
    // half, and deletes alone say nothing about what the readers were doing --
    // neither would prove a lookup overlapped an in-flight deletion.
    if(!t.churn_hits) {
        fprintf(stderr, "ERROR: no churn-region hit - readers never caught a churning metric alive\n");
        errors++;
    }
    if(!t.churn_misses) {
        fprintf(stderr, "ERROR: no churn-region miss - readers never caught a churning metric deleted\n");
        errors++;
    }
    if(!t.deletes) {
        fprintf(stderr, "ERROR: no deletion happened - the race was never exercised\n");
        errors++;
    }

    freez(t.uuids);

    size_t referenced = mrg_destroy(mrg);
    if(referenced) {
        fprintf(stderr, "ERROR: %zu metrics still referenced after the race (leaked reference)\n", referenced);
        errors++;
    }

    if(errors)
        fprintf(stderr, "MRG uuid lookup/delete race test: %d ERROR(S)\n", errors);
    else
        fprintf(stderr, "MRG uuid lookup/delete race test: OK\n");

    return errors;
}

// Deterministic proof of the property the race test can only sample: an id
// borrowed by uuidmap_peek_id() and then invalidated must MISS, never alias.
//
// This reproduces the exact handoff mrg_metric_get_and_acquire_by_uuid() performs
// -- peek the id, then use it as a bare MRG key -- but drives the invalidation by
// hand instead of hoping threads interleave, so it cannot pass vacuously.
static int mrg_stale_peeked_id_unittest(void) {
    fprintf(stderr, "\nTesting stale peeked id cannot alias (deterministic)...\n");
    int errors = 0;

    MRG *mrg = mrg_create_for_unittest();

    nd_uuid_t victim;
    uuid_generate_random(victim);

    // 1. a metric exists for `victim`, so its uuid is in the uuidmap
    bool added = false;
    MRG_ENTRY entry = {
        .uuid = &victim,
        .section = (Word_t)&test_ctx_0,
        .first_time_s = 0,          // no retention, so it is deletable on release
        .last_time_s = 0,
        .latest_update_every_s = 0,
    };
    METRIC *metric = mrg_metric_add_and_acquire(mrg, entry, &added);
    if(!metric) {
        fprintf(stderr, "ERROR: cannot add the victim metric\n");
        mrg_destroy(mrg);
        return 1;
    }

    // 2. borrow the id exactly as the production lookup does - no reference taken
    UUIDMAP_ID borrowed = uuidmap_peek_id(victim);
    if(!borrowed) {
        // Without a borrowed id there is nothing that can go stale, and the
        // assertion below would look up id 0 and pass vacuously. Stop here.
        fprintf(stderr, "ERROR: peek could not resolve a uuid that has a metric\n");
        (void) mrg_metric_release_and_delete(mrg, metric);
        (void)mrg_destroy(mrg);
        fprintf(stderr, "Stale peeked id test: 1 ERROR(S)\n");
        return 1;
    }

    // 3. delete the metric. metric_release() also drops the METRIC's uuidmap
    //    reference, so the uuidmap entry goes away and `borrowed` becomes stale.
    if(!mrg_metric_release_and_delete(mrg, metric)) {
        fprintf(stderr, "ERROR: the victim metric was not deleted\n");
        errors++;
    }

    if(uuidmap_peek_id(victim) != 0) {
        fprintf(stderr, "ERROR: peek still resolves a uuid whose only metric was deleted\n");
        errors++;
    }

    // 4. churn plenty of new metrics through the same section. If ids were ever
    //    recycled, one of these would land on `borrowed`.
    enum { DECOYS = 4096 };
    for(size_t i = 0; i < DECOYS ;i++) {
        nd_uuid_t decoy;
        uuid_generate_random(decoy);
        decoy[15] = victim[15];     // same partition => same id sequence
        bool decoy_added = false;
        MRG_ENTRY d = {
            .uuid = &decoy,
            .section = (Word_t)&test_ctx_0,
            .first_time_s = 2,
            .last_time_s = 3,
            .latest_update_every_s = 1,
        };
        METRIC *dm = mrg_metric_add_and_acquire(mrg, d, &decoy_added);
        if(dm) mrg_metric_release(mrg, dm);
    }

    // 5. THE assertion: the stale id must not resolve to anything at all.
    //    A non-NULL result here is the aliasing bug the contract forbids.
    METRIC *ghost = mrg_metric_get_and_acquire_by_id(mrg, borrowed, (Word_t)&test_ctx_0);
    if(ghost) {
        nd_uuid_t *ghost_uuid = mrg_metric_uuid(mrg, ghost);
        char b[UUID_STR_LEN] = "?";
        if(ghost_uuid) uuid_unparse_lower(*ghost_uuid, b);
        fprintf(stderr, "ERROR: stale borrowed id %u resolved to a metric (uuid %s) - it aliased\n",
                borrowed, b);
        errors++;
        mrg_metric_release(mrg, ghost);
    }

    // A non-zero result means metrics were still referenced and the MRG was left
    // alive - i.e. this test leaked a reference. Ignoring it would let a cleanup
    // regression pass silently.
    size_t referenced = mrg_destroy(mrg);
    if(referenced) {
        fprintf(stderr, "ERROR: %zu metrics still referenced - the MRG was not destroyed\n", referenced);
        errors++;
    }

    if(errors)
        fprintf(stderr, "Stale peeked id test: %d ERROR(S)\n", errors);
    else
        fprintf(stderr, "Stale peeked id test: OK\n");

    return errors;
}

// Locks in the contract that any holder of a bare METRIC pointer depends on.
//
// No cache keys on a METRIC address any more - PGC's page->metric_id is the
// metric's UUIDMAP_ID (mrg_metric_id()) - so this is no longer about PGC. It
// still matters for ANY code that keeps a METRIC * without holding a reference:
// such a pointer can outlive the METRIC, and two things then follow:
//
//   1. mrg_metric_dup() CANNOT reject such a pointer. ARAL writes its free-list
//      header over the first 16 bytes of a freed element, which on 64bit
//      overlays metric->uuid and metric->refcount with the halves of the
//      free-list 'next' pointer. With 'next' NULL the refcount reads 0, which
//      is a legal unreferenced-but-alive value, so the acquire succeeds.
//
//   2. Because it succeeds, a NULL uuid is not a safe signal to act on: it is
//      still the result of dereferencing a dead pointer. Production code must
//      not dereference such a pointer at all; it carries the UUIDMAP_ID and
//      resolves that through the MRG index instead.
//
// The guard below is keyed to FSANITIZE_ADDRESS, which is what makes ARAL fall
// back to plain malloc/free (see aral_mallocz_internal() / aral_freez_internal()
// in src/libnetdata/aral/aral.c). ONLY in that configuration is the access below
// a real use-after-free, and only then must the test be skipped.
//
// -DENABLE_ADDRESS_SANITIZER defines FSANITIZE_ADDRESS itself
// (packaging/cmake/Modules/NetdataCompilerFlags.cmake), so an ASan build skips
// this test through the guard below; ARAL without its pooling is what ASan needs
// to see the free at all.
//
// It is deliberately NOT keyed to __SANITIZE_ADDRESS__, which only says the
// translation unit is instrumented. Instrumentation without the ARAL bypass
// leaves the element inside a live ARAL page, so the access below is ordinary
// in-bounds memory that ASan has nothing to say about, and skipping on it would
// drop this coverage for no reason.
static int mrg_stale_metric_pointer_unittest(void) {
#if defined(FSANITIZE_ADDRESS)
    fprintf(stderr, "\nTesting stale METRIC pointer contract... SKIPPED (FSANITIZE_ADDRESS)\n");
    return 0;
#else
    fprintf(stderr, "\nTesting stale METRIC pointer contract (deterministic)...\n");
    int errors = 0;

    MRG *mrg = mrg_create_for_unittest();

    nd_uuid_t victim;
    uuid_generate_random(victim);

    bool added = false;
    MRG_ENTRY entry = {
        .uuid = &victim,
        .section = (Word_t)&test_ctx_0,
        .first_time_s = 0,          // no retention, so it is deletable on release
        .last_time_s = 0,
        .latest_update_every_s = 0,
    };
    METRIC *metric = mrg_metric_add_and_acquire(mrg, entry, &added);
    if(!metric) {
        fprintf(stderr, "ERROR: cannot add the victim metric\n");
        (void)mrg_destroy(mrg);
        return 1;
    }

    // Keep the raw pointer the way PGC pages kept page->metric_id before it became the
    // uuidmap id: as a bare value, with no reference behind it.
    METRIC *stale = metric;

    // Delete it. From here on `stale` points into the MRG partition ARAL's
    // free list - this is the situation a page with a stale metric_id is in.
    if(!mrg_metric_release_and_delete(mrg, metric)) {
        fprintf(stderr, "ERROR: the victim metric was not deleted\n");
        (void)mrg_destroy(mrg);
        return 1;
    }

    // Snapshot the overlaid bytes so we can put them back: the acquire below
    // mutates the free-list 'next' pointer this slot now holds.
    REFCOUNT refcount_before = __atomic_load_n(&stale->refcount, __ATOMIC_RELAXED);

    METRIC *resurrected = mrg_metric_dup(mrg, stale);
    if(!resurrected) {
        // The acquire refused the freed slot. That is strictly better than what
        // we expect, and it means the hazard below cannot arise in this build.
        // Not an error - just record that the premise did not apply here.
        fprintf(stderr, "  note: acquire refused the freed slot (refcount read %d)\n",
                refcount_before);
    }
    else {
        // THE assertion: an acquire that succeeded on a dead pointer must not
        // also produce a resolvable uuid. This is a premise test only: neither
        // outcome makes dereferencing an unowned pointer valid.
        nd_uuid_t *uuid = mrg_metric_uuid(mrg, resurrected);
        if(uuid) {
            char b[UUID_STR_LEN] = "?";
            uuid_unparse_lower(*uuid, b);
            fprintf(stderr,
                    "ERROR: a freed METRIC was re-acquired AND resolved to uuid %s - "
                    "the stale-pointer contract is broken\n", b);
            errors++;
        }

        // Undo the acquire by hand. mrg_metric_release() must NOT be used here:
        // it is exactly the double free this test exists to describe. Restore
        // the bytes the acquire changed, and the stats it bumped, so the ARAL
        // free list and the MRG counters are consistent for mrg_destroy().
        __atomic_store_n(&stale->refcount, refcount_before, __ATOMIC_RELAXED);
        __atomic_sub_fetch(&mrg->index[stale->partition].stats.current_references, 1, __ATOMIC_RELAXED);
        if(refcount_before == 0)
            __atomic_sub_fetch(&mrg->index[stale->partition].stats.entries_acquired, 1, __ATOMIC_RELAXED);
    }

    size_t referenced = mrg_destroy(mrg);
    if(referenced) {
        fprintf(stderr, "ERROR: %zu metrics still referenced - the MRG was not destroyed\n", referenced);
        errors++;
    }

    if(errors)
        fprintf(stderr, "Stale METRIC pointer test: %d ERROR(S)\n", errors);
    else
        fprintf(stderr, "Stale METRIC pointer test: OK\n");

    return errors;
#endif
}

// Regression test for the jv2 stale-metric double free.
//
// Guards the !uuid branch of pgc_open_cache_to_journal_v2(): it must skip the
// page WITHOUT releasing the metric. Releasing a stale METRIC takes the bogus
// refcount it read out of the ARAL free list down to DELETED and aral_freez()es
// an already-free element - the 'ARAL: mrg[N] double free' fatal seen in the
// field.
//
// mrg_stale_metric_pointer_unittest() above establishes WHY a stale pointer
// survives the acquire. This test drives the real function and asserts the
// behaviour, so it fails against the pre-fix code instead of passing anyway.
//
// THE assertion is that the indexer leaves the freed slot COMPLETELY UNTOUCHED.
// Anything weaker is not enough: an earlier version of this fix skipped the page
// without RELEASING the metric, which stopped the double free but left the bogus
// acquire's refcount CAS in place - and on a freed slot refcount is the high half
// of ARAL's free-list 'next' pointer, so the free list stayed corrupted and the
// next allocation from that page returned a wild pointer. A test that only
// checked "was not released" passed that broken change.
//
// To keep every outcome an integer comparison rather than a crash, we plant
// refcount = PLANTED (> 1) instead of the 0 that a NULL free-list 'next'
// naturally produces. Untouched => PLANTED. Acquired and left outstanding =>
// PLANTED+1. Acquired then released => PLANTED again, which refcount alone
// cannot distinguish from correct - so we also assert on uuid and on the MRG
// reference counter.
//
// Same guard rationale as mrg_stale_metric_pointer_unittest() above: keyed to
// FSANITIZE_ADDRESS because that is what bypasses ARAL, not to the presence of
// -fsanitize=address.
static bool jv2_stale_metric_migrate_cb(
    Word_t section __maybe_unused, unsigned datafile_fileno __maybe_unused,
    uint8_t type __maybe_unused, Pvoid_t JudyL_metrics __maybe_unused,
    Pvoid_t JudyL_extents_pos __maybe_unused, size_t count_of_unique_extents __maybe_unused,
    size_t count_of_unique_metrics __maybe_unused, size_t count_of_unique_pages __maybe_unused,
    void *data __maybe_unused) {
    // false => the caller unwinds the pages without trying to write a journal
    return false;
}

static void jv2_stale_metric_free_clean_cb(PGC *cache __maybe_unused, PGC_ENTRY entry __maybe_unused) { ; }
static void jv2_stale_metric_save_dirty_cb(
    PGC *cache __maybe_unused, PGC_ENTRY *entries_array __maybe_unused,
    PGC_PAGE **pages_array __maybe_unused, size_t entries __maybe_unused) { ; }

// the open cache every jv2 test indexes: no-op callbacks, extent_io_data per page
static PGC *jv2_test_cache_create(const char *name) {
    return pgc_create(
        name,
        32 * 1024 * 1024, jv2_stale_metric_free_clean_cb,
        64, NULL, jv2_stale_metric_save_dirty_cb,
        10, 10, 1000, 10,
        PGC_OPTIONS_DEFAULT, 1, sizeof(struct extent_io_data));
}

// A deleted metric's cache pages must never be found by a different metric.
//
// Rotation deletes a metric while its clean main-cache pages stay in the cache (they are not
// retention, and nothing evicts them). When the page key was the METRIC address, ARAL handed the
// freed slot to the next metric of the partition and that metric found the old pages as its own.
// The key is the uuidmap id now, and ids are never reused while the map lives.
static int mrg_page_key_not_reused_unittest(void) {
    fprintf(stderr, "\nTesting a deleted metric's pages are not found by a new metric...\n");
    int errors = 0;

    const Word_t section = (Word_t)&test_ctx_0;
    MRG *mrg = mrg_create_for_unittest();
    PGC *cache = jv2_test_cache_create("page-key-reuse-test");

    nd_uuid_t old_uuid, new_uuid;
    uuid_generate_random(old_uuid);

    // the same MRG partition, so the new metric can get the freed slot
    do {
        uuid_generate_random(new_uuid);
    } while(uuid_to_uuidmap_partition(new_uuid) != uuid_to_uuidmap_partition(old_uuid));

    bool added = false;
    MRG_ENTRY entry = {
        .uuid = &old_uuid,
        .section = section,
        .first_time_s = 0,
        .last_time_s = 0,
        .latest_update_every_s = 0,
    };
    METRIC *old_metric = mrg_metric_add_and_acquire(mrg, entry, &added);
    Word_t old_key = mrg_metric_id(mrg, old_metric);
    METRIC *new_metric = NULL;
    Word_t new_key = 0;

    // a clean page of the old metric
    struct extent_io_data xio = { 0 };
    bool page_added = false;
    PGC_PAGE *page = pgc_page_add_and_acquire(cache, (PGC_ENTRY){
        .section = section,
        .metric_id = old_key,
        .start_time_s = 100,
        .end_time_s = 200,
        .size = 4096,
        .data = NULL,
        .update_every_s = 1,
        .hot = false,
        .custom_data = (uint8_t *)&xio,
    }, &page_added);

    if(!page || !page_added) {
        fprintf(stderr, "ERROR: cannot add the old metric's page\n");
        errors++;
        goto cleanup;
    }
    pgc_page_release(cache, page);

    if(!mrg_metric_release_and_delete(mrg, old_metric)) {
        fprintf(stderr, "ERROR: the old metric was not deleted\n");
        errors++;
        goto cleanup;
    }

    entry.uuid = &new_uuid;
    new_metric = mrg_metric_add_and_acquire(mrg, entry, &added);
    new_key = mrg_metric_id(mrg, new_metric);

    if(new_key == old_key) {
        fprintf(stderr, "ERROR: the new metric got the deleted metric's page key\n");
        errors++;
    }

    page = pgc_page_get_and_acquire(cache, section, new_key, 0, PGC_SEARCH_FIRST);
    if(page) {
        fprintf(stderr, "ERROR: the new metric found the deleted metric's page (start %ld)\n",
                (long)pgc_page_start_time_s(page));
        errors++;
        pgc_page_release(cache, page);
    }

    mrg_metric_release(mrg, new_metric);

cleanup:
    pgc_destroy(cache, false);
    (void)mrg_destroy(mrg);

    fprintf(stderr, "Testing a deleted metric's pages are not found by a new metric: %s\n",
            errors ? "FAILED" : "OK");
    return errors;
}

static int mrg_jv2_stale_metric_not_dereferenced_unittest(void) {
#if defined(FSANITIZE_ADDRESS)
    fprintf(stderr, "\nTesting jv2 does not dereference a stale METRIC... SKIPPED (FSANITIZE_ADDRESS)\n");
    return 0;
#else
    fprintf(stderr, "\nTesting jv2 does not dereference a stale METRIC (deterministic)...\n");
    int errors = 0;

    enum {
        TEST_FILENO = 7,
        PLANTED     = 5,        // > 1, so a release cannot reach aral_freez()
    };
    const Word_t section = (Word_t)&test_ctx_0;

    MRG *mrg = mrg_create_for_unittest();

    // pgc_open_cache_to_journal_v2() resolves metrics through the global
    // main_mrg, so point it at our test MRG for the duration.
    MRG *saved_main_mrg = main_mrg;
    main_mrg = mrg;

    PGC *cache = jv2_test_cache_create("jv2-stale-metric-test");

    // 1. a real metric, with no retention so it is deletable on release
    nd_uuid_t victim;
    uuid_generate_random(victim);
    bool added = false;
    MRG_ENTRY entry = {
        .uuid = &victim,
        .section = section,
        .first_time_s = 0,
        .last_time_s = 0,
        .latest_update_every_s = 0,
    };
    METRIC *metric = mrg_metric_add_and_acquire(mrg, entry, &added);
    if(!metric) {
        fprintf(stderr, "ERROR: cannot add the victim metric\n");
        pgc_destroy(cache, false);
        main_mrg = saved_main_mrg;
        (void)mrg_destroy(mrg);
        return 1;
    }

    METRIC *stale = metric;

    // The id the open-cache page will carry. Captured while the metric is still
    // alive, exactly as pgc_open_add_hot_page() does in production. After the
    // delete below it no longer resolves, which is what the indexer must detect.
    const UUIDMAP_ID stale_uuid_id = mrg_metric_uuidmap_id(mrg, metric);
    const uint8_t stale_partition = stale->partition;   // survives the free (offset > 16)

    // 2. delete it - `stale` now points into the partition ARAL's free list,
    //    exactly like a PGC page holding a metric_id whose METRIC has gone.
    if(!mrg_metric_release_and_delete(mrg, metric)) {
        fprintf(stderr, "ERROR: the victim metric was not deleted\n");
        pgc_destroy(cache, false);
        main_mrg = saved_main_mrg;
        (void)mrg_destroy(mrg);
        return 1;
    }

    // 3. plant the overlaid bytes. uuid 0 makes mrg_metric_uuid() return NULL,
    //    which is what a freed slot with a NULL free-list 'next' produces.
    //    refcount PLANTED keeps a release away from the deletion path so the
    //    pre-fix behaviour is measurable instead of fatal.
    //
    //    uuid and refcount together ARE this slot's free-list 'next' pointer.
    //    Snapshot BOTH before overwriting and restore exactly these values at
    //    teardown. Restoring zeros instead would be correct only while this
    //    slot happens to be the tail of its incoming list; on any other slot it
    //    would cut every entry behind it out of the free list.
    const UUIDMAP_ID overlay_uuid_before = __atomic_load_n(&stale->uuid, __ATOMIC_RELAXED);
    const REFCOUNT overlay_refcount_before = __atomic_load_n(&stale->refcount, __ATOMIC_RELAXED);

    __atomic_store_n(&stale->uuid, 0, __ATOMIC_RELAXED);
    __atomic_store_n(&stale->refcount, (REFCOUNT)PLANTED, __ATOMIC_RELAXED);

    // 4. a hot page in the section/datafile the indexer will walk, carrying the
    //    stale pointer as its metric_id - the pre-fix layout.
    struct extent_io_data xio = {
        .fileno = TEST_FILENO,
        .block = 4096,
        .bytes = 4096,
        .uuid_id = stale_uuid_id,
    };
    bool page_added = false;
    PGC_PAGE *page = pgc_page_add_and_acquire(cache, (PGC_ENTRY){
        .section = section,
        .metric_id = (Word_t)stale,
        .start_time_s = 100,
        .end_time_s = 200,
        .size = 4096,
        .data = NULL,
        .update_every_s = 1,
        .hot = true,
        .custom_data = (uint8_t *)&xio,
    }, &page_added);

    if(!page || !page_added) {
        fprintf(stderr, "ERROR: cannot add the hot page carrying the stale metric_id\n");
        if(page) pgc_page_release(cache, page);
        pgc_destroy(cache, false);
        main_mrg = saved_main_mrg;
        (void)mrg_destroy(mrg);
        return 1;
    }

    // 5. run the indexer over it.
    //    Snapshot the partition's search-miss counter first: a correct indexer
    //    resolves the metric through the MRG index, so a dead id MUST show up
    //    here as a miss. A version that went back to dereferencing
    //    page->metric_id would never perform a lookup at all, and this counter
    //    would not move. That is what makes this test discriminate - the
    //    slot-unchanged assertions below cannot, because an acquire followed by
    //    a release restores every byte it touched.
    const size_t misses_before =
        __atomic_load_n(&mrg->index[stale_partition].stats.search_misses, __ATOMIC_RELAXED);

    pgc_open_cache_to_journal_v2(cache, section, TEST_FILENO, 1,
                                 jv2_stale_metric_migrate_cb, NULL, true);

    const size_t misses_after =
        __atomic_load_n(&mrg->index[stale_partition].stats.search_misses, __ATOMIC_RELAXED);

    // 6. THE assertion: the freed slot must be bit-for-bit unchanged, and the
    //    MRG must not have recorded a reference against it.
    REFCOUNT after_refcount = __atomic_load_n(&stale->refcount, __ATOMIC_RELAXED);
    UUIDMAP_ID after_uuid = __atomic_load_n(&stale->uuid, __ATOMIC_RELAXED);

    if(after_refcount != (REFCOUNT)PLANTED) {
        fprintf(stderr,
                "ERROR: pgc_open_cache_to_journal_v2() mutated a freed slot's "
                "refcount (%d -> %d). refcount is the high half of ARAL's "
                "free-list 'next' pointer, so this corrupts the free list\n",
                (int)PLANTED, (int)after_refcount);
        errors++;
    }

    if(after_uuid != 0) {
        fprintf(stderr,
                "ERROR: pgc_open_cache_to_journal_v2() mutated a freed slot's "
                "uuid (0 -> %" PRIu32 ") - the low half of the same free-list pointer\n",
                after_uuid);
        errors++;
    }

    if(__atomic_load_n(&mrg->index[stale_partition].stats.current_references,
                       __ATOMIC_RELAXED) != 0) {
        fprintf(stderr,
                "ERROR: the indexer took an MRG reference on a dead metric "
                "(current_references != 0)\n");
        errors++;
    }

    if(misses_after == misses_before) {
        fprintf(stderr,
                "ERROR: the indexer did not look the metric up in the MRG index "
                "(search_misses unchanged at %zu) - it must resolve the page's "
                "uuid_id, never dereference page->metric_id\n",
                misses_after);
        errors++;
    }

    // 7. tear down without touching the stale slot through the MRG API.
    pgc_page_release(cache, page);
    pgc_destroy(cache, false);

    // Restore the overlay bytes THIS TEST planted. A correct indexer changes
    // nothing here, so there is nothing of its doing to undo - and no MRG stats
    // compensation, because it never acquires the dead metric. The assertion
    // above is what proves that.
    //
    // Restore the SNAPSHOT, not zeros: these two fields are the slot's
    // free-list 'next' pointer, and zeroing a non-NULL one would cut every slot
    // behind it out of the list.
    __atomic_store_n(&stale->refcount, overlay_refcount_before, __ATOMIC_RELAXED);
    __atomic_store_n(&stale->uuid, overlay_uuid_before, __ATOMIC_RELAXED);

    main_mrg = saved_main_mrg;

    size_t referenced = mrg_destroy(mrg);
    if(referenced) {
        fprintf(stderr, "ERROR: %zu metrics still referenced - the MRG was not destroyed\n", referenced);
        errors++;
    }

    if(errors)
        fprintf(stderr, "jv2 stale METRIC test: %d ERROR(S)\n", errors);
    else
        fprintf(stderr, "jv2 stale METRIC test: OK\n");

    return errors;
#endif
}

// Captures what the indexer grouped, so the test can assert on it.
struct jv2_group_capture {
    size_t metrics;
    size_t pages;
    size_t pages_in_judy;       // pages actually reachable in the per-metric JudyLs
    bool number_of_pages_ok;    // every mi->number_of_pages matched its JudyL count
    bool called;
    bool return_success;        // what the callback reports to the indexer

    size_t extents;             // extents the indexer reports to the writer
    bool writer_invariants_ok;  // what journalfile_migrate_to_v2_callback() would need

    // the single indexed page, when there is exactly one
    time_t only_end_time_s;
    size_t only_page_length;
    uint32_t only_update_every_s;
    uint32_t only_extent_index;
};

static bool jv2_group_capture_cb(
    Word_t section __maybe_unused, unsigned datafile_fileno __maybe_unused,
    uint8_t type __maybe_unused, Pvoid_t JudyL_metrics,
    Pvoid_t JudyL_extents_pos, size_t count_of_unique_extents,
    size_t count_of_unique_metrics, size_t count_of_unique_pages,
    void *data) {
    struct jv2_group_capture *c = data;
    c->metrics = count_of_unique_metrics;
    c->pages = count_of_unique_pages;
    c->extents = count_of_unique_extents;
    c->called = true;

    // Re-derive what journalfile_migrate_to_v2_callback() relies on: it writes a
    // metric's page descriptors by WALKING JudyL_pages_by_start_time, but advances
    // pages_offset by mi->number_of_pages. If those two disagree its offset check
    // fails and the entire migration is discarded, so assert the invariant here
    // rather than only counting pages.
    c->number_of_pages_ok = true;
    c->writer_invariants_ok = true;
    c->pages_in_judy = 0;

    // The real writer sizes the file from count_of_unique_pages /
    // count_of_unique_extents, but then addresses it through per-metric and
    // per-extent numbers. Check the two things it would trip on, so a stubbed
    // callback still catches a miscounted migration:
    //
    //   1. sum(mi->number_of_pages) == count_of_unique_pages, because pages_offset
    //      is advanced per metric while the file was sized from the total.
    //   2. extent indices are exactly 0..count_of_unique_extents-1, because
    //      journalfile_v2_write_extent_list() writes at j2_extent_base[ei->index]
    //      and returns base + count.
    size_t total_pages_claimed = 0;

    Pvoid_t seen_extent_index = NULL;
    size_t extents_walked = 0;
    Pvoid_t *ext_pptr;
    bool ext_first = true;
    Word_t ext_block = 0;
    while((ext_pptr = JudyLFirstThenNext(JudyL_extents_pos, &ext_block, &ext_first))) {
        struct jv2_extents_info *ei = *ext_pptr;
        extents_walked++;

        if(ei->index >= count_of_unique_extents) {
            fprintf(stderr, "ERROR: extent index %u is out of range for %zu extents\n",
                    ei->index, count_of_unique_extents);
            c->writer_invariants_ok = false;
            continue;
        }

        Pvoid_t *seen = JudyLIns(&seen_extent_index, (Word_t)ei->index, PJE0);
        if(!seen || seen == PJERR) {
            fprintf(stderr, "ERROR: cannot record extent index %u\n", ei->index);
            c->writer_invariants_ok = false;
        }
        else if(*seen) {
            fprintf(stderr, "ERROR: extent index %u is used twice\n", ei->index);
            c->writer_invariants_ok = false;
        }
        else
            *seen = (void *)ei;
    }
    JudyLFreeArray(&seen_extent_index, PJE0);

    if(extents_walked != count_of_unique_extents) {
        fprintf(stderr, "ERROR: %zu extents are reachable but %zu were reported\n",
                extents_walked, count_of_unique_extents);
        c->writer_invariants_ok = false;
    }

    Pvoid_t *mi_pptr;
    bool mi_first = true;
    Word_t uuid_id = 0;
    while((mi_pptr = JudyLFirstThenNext(JudyL_metrics, &uuid_id, &mi_first))) {
        struct jv2_metrics_info *mi = *mi_pptr;

        size_t counted = 0;
        Pvoid_t *pi_pptr;
        bool pi_first = true;
        Word_t start_time = 0;
        while((pi_pptr = JudyLFirstThenNext(mi->JudyL_pages_by_start_time, &start_time, &pi_first)))
            counted++;

        c->pages_in_judy += counted;
        total_pages_claimed += mi->number_of_pages;

        if(counted != mi->number_of_pages) {
            fprintf(stderr, "ERROR: uuid id %" PRIu32 " claims %zu pages but its JudyL holds %zu\n",
                    (UUIDMAP_ID)uuid_id, (size_t)mi->number_of_pages, counted);
            c->number_of_pages_ok = false;
        }
    }

    if(total_pages_claimed != count_of_unique_pages) {
        fprintf(stderr, "ERROR: metrics claim %zu pages in total but %zu were reported - "
                        "the writer's pages_offset would not land on its own trailer\n",
                total_pages_claimed, count_of_unique_pages);
        c->writer_invariants_ok = false;
    }

    if(c->pages_in_judy == 1) {
        // record the surviving descriptor, so a caller that planted two DIFFERENT
        // pages can assert WHICH one was kept
        Word_t first_uuid_id = 0;
        Pvoid_t *only_mi_pptr = JudyLFirst(JudyL_metrics, &first_uuid_id, PJE0);
        if(only_mi_pptr) {
            struct jv2_metrics_info *only_mi = *only_mi_pptr;

            Word_t first_start_time = 0;
            Pvoid_t *only_pi_pptr = JudyLFirst(only_mi->JudyL_pages_by_start_time, &first_start_time, PJE0);
            if(only_pi_pptr) {
                struct jv2_page_info *only_pi = *only_pi_pptr;
                c->only_end_time_s = only_pi->end_time_s;
                c->only_page_length = only_pi->page_length;
                c->only_update_every_s = only_pi->update_every_s;
                c->only_extent_index = only_pi->extent_index;
            }
        }
    }

    return c->return_success;
}

// The state a metric deletion + recreation leaves behind: two DIFFERENT METRIC
// pointers for ONE uuidmap id.
//
// `pinned` emulates another tier's METRIC holding the uuid. Without it, deleting the
// first metric would drop the uuidmap entry and the re-created metric would get a
// DIFFERENT id, which is not the case under test.
//
// `decoy` consumes the ARAL slot the delete just freed, so the re-created metric is
// forced onto a different address - otherwise ARAL hands the same slot straight back
// and there is no "two pointers, one uuid" case at all. It shares the victim's uuid
// partition (last byte) so it allocates from the same partition ARAL, and it is held
// until teardown so the slot is not released again.
//
// Returns the number of errors. On success (0) the caller owns `pinned` (a uuidmap
// reference) plus one MRG reference on each of `live` and `decoy`; on failure this
// releases everything it took, so the caller has nothing to undo. A premise that does
// not hold is REPORTED, never silently passed.
struct jv2_two_pointers {
    UUIDMAP_ID pinned;
    UUIDMAP_ID shared_id;
    METRIC *stale_ptr;      // the freed first metric's address - never dereferenced
    METRIC *live;
    METRIC *decoy;
};

// Releases everything jv2_make_two_pointers_one_uuid() took and zeroes the struct,
// so the same struct can never be released twice - neither by a failure path inside
// the maker, nor by the caller's cleanup afterwards.
static void jv2_two_pointers_undo(MRG *mrg, struct jv2_two_pointers *tp) {
    if(tp->live) {
        mrg_metric_release_and_delete(mrg, tp->live);
        tp->live = NULL;
    }
    if(tp->decoy) {
        mrg_metric_release_and_delete(mrg, tp->decoy);
        tp->decoy = NULL;
    }
    if(tp->pinned) {
        uuidmap_free(tp->pinned);
        tp->pinned = 0;
    }
    tp->shared_id = 0;
    tp->stale_ptr = NULL;
}

static int jv2_make_two_pointers_one_uuid(MRG *mrg, Word_t section, struct jv2_two_pointers *out) {
    memset(out, 0, sizeof(*out));

    nd_uuid_t shared;
    uuid_generate_random(shared);

    out->pinned = uuidmap_create(shared);

    MRG_ENTRY entry = {
        .uuid = &shared,
        .section = section,
        .first_time_s = 0,          // no retention, so it is deletable on release
        .last_time_s = 0,
        .latest_update_every_s = 0,
    };

    bool added = false;
    METRIC *first = mrg_metric_add_and_acquire(mrg, entry, &added);
    if(!first) {
        fprintf(stderr, "ERROR: cannot add the first metric\n");
        jv2_two_pointers_undo(mrg, out);
        return 1;
    }
    out->stale_ptr = first;

    // delete it; `pinned` keeps the uuid (and therefore the id) alive
    if(!mrg_metric_release_and_delete(mrg, first)) {
        // the reference is dropped either way; false only means it was retained
        fprintf(stderr, "ERROR: the first metric was not deleted\n");
        jv2_two_pointers_undo(mrg, out);
        return 1;
    }

    nd_uuid_t decoy_uuid;
    uuid_generate_random(decoy_uuid);
    decoy_uuid[15] = shared[15];
    bool decoy_added = false;
    MRG_ENTRY decoy_entry = {
        .uuid = &decoy_uuid,
        .section = section,
        .first_time_s = 2,          // retention, so it is not deletable on release
        .last_time_s = 3,
        .latest_update_every_s = 1,
    };
    out->decoy = mrg_metric_add_and_acquire(mrg, decoy_entry, &decoy_added);
    if(!out->decoy) {
        fprintf(stderr, "ERROR: cannot add the decoy metric\n");
        jv2_two_pointers_undo(mrg, out);
        return 1;
    }

    // re-create for the same uuid -> new pointer, same id
    added = false;
    out->live = mrg_metric_add_and_acquire(mrg, entry, &added);
    if(!out->live || !added) {
        fprintf(stderr, "ERROR: cannot re-create the metric for the same uuid\n");
        jv2_two_pointers_undo(mrg, out);
        return 1;
    }
    out->shared_id = mrg_metric_uuidmap_id(mrg, out->live);

    METRIC *new_ptr = out->live;
    if(new_ptr == out->stale_ptr) {
        // ARAL handed back the same slot, so there is no "two pointers, one uuid"
        // situation. Not a product defect - an inconclusive run, and better reported
        // than silently passing.
        fprintf(stderr, "ERROR: re-created metric reused the same address; "
                        "the case under test cannot be formed\n");
        jv2_two_pointers_undo(mrg, out);
        return 1;
    }

    if(out->shared_id != out->pinned) {
        fprintf(stderr, "ERROR: re-created metric got uuid id %" PRIu32 ", expected the "
                        "pinned %" PRIu32 " - the premise does not hold\n",
                out->shared_id, out->pinned);
        jv2_two_pointers_undo(mrg, out);
        return 1;
    }

    return 0;
}

// Two open-cache pages for the SAME uuid but with DIFFERENT page->metric_id
// values must be indexed as ONE metric.
//
// This USED to happen in production, while page->metric_id was a bare METRIC
// pointer: a metric deleted and re-created for the same uuid got a new pointer,
// while older open-cache pages still carried the old one. The uuidmap id survives
// the deletion whenever something else still references that uuid - another tier's
// METRIC for the same dimension, for instance - so both pages legitimately carried
// the same uuid_id.
//
// It can no longer arise from a production caller: page->metric_id IS the uuidmap
// id now (mrg_metric_id()), so both incarnations share one key. This test injects
// the divergence by hand to keep the indexer honest, because the property it locks
// in - group by uuid, never by whatever PGC uses as its index key - is what makes
// the journal correct regardless of how that key is chosen.
//
// It matters because journal v2 wants one entry per uuid:
// journalfile_migrate_to_v2_callback() builds and sorts a uuid list, and its
// readers bsearch() by uuid. Two entries for one uuid means one group's pages
// are unreachable in the written journal.
//
// Keying JudyL_metrics by page->metric_id produces two groups here. Keying it by
// the page's uuid_id produces one.
//
// Note the divergence only became reachable at all once metrics were resolved by
// id: while the indexer dereferenced page->metric_id, the older page failed to
// resolve and was skipped, so the duplicate could not form.
// start_old / start_new are the two pages' start times, and expected_pages is how
// many pages the indexer should end up with. Distinct start times => both pages
// are indexed. IDENTICAL start times => the two pages collide inside the single
// uuid group, and exactly one of them must be kept.
static int mrg_jv2_same_uuid_grouped_once_check(
    const char *label, time_t start_old, time_t start_new,
    time_t end_old, time_t end_new, size_t expected_pages,
    time_t expected_end_time_s, size_t expected_extents, bool callback_success) {
    fprintf(stderr, "\nTesting jv2 groups one uuid once, %s (deterministic)...\n", label);
    int errors = 0;

    enum { TEST_FILENO = 9 };
    const Word_t section = (Word_t)&test_ctx_0;

    MRG *mrg = mrg_create_for_unittest();
    MRG *saved_main_mrg = main_mrg;
    main_mrg = mrg;

    PGC *cache = jv2_test_cache_create("jv2-same-uuid-test");

    // declared before the goto below, so jumping to cleanup cannot skip an
    // initialization and leave the teardown reading indeterminate values
    struct jv2_two_pointers tp = { 0 };
    METRIC *old_ptr = NULL, *new_ptr = NULL, *second = NULL, *decoy = NULL;
    UUIDMAP_ID shared_id = 0, pinned = 0;

    if(jv2_make_two_pointers_one_uuid(mrg, section, &tp)) {
        // the helper released everything it took, so there is nothing to undo
        errors++;
        goto cleanup_early;
    }
    old_ptr = tp.stale_ptr;
    new_ptr = tp.live;
    shared_id = tp.shared_id;
    pinned = tp.pinned;
    second = tp.live;
    decoy = tp.decoy;

    // two hot pages, same section and datafile, same uuid_id, DIFFERENT
    // metric_id; the start times decide whether they collide
    struct extent_io_data xio_old = {
        .fileno = TEST_FILENO, .block = 4096, .bytes = 4096, .uuid_id = shared_id,
    };
    struct extent_io_data xio_new = {
        .fileno = TEST_FILENO, .block = 8192, .bytes = 4096, .uuid_id = shared_id,
    };

    bool a1 = false, a2 = false;
    PGC_PAGE *p_old = pgc_page_add_and_acquire(cache, (PGC_ENTRY){
        .section = section, .metric_id = (Word_t)old_ptr,
        .start_time_s = start_old, .end_time_s = end_old, .size = 4096, .data = NULL,
        .update_every_s = 1, .hot = true, .custom_data = (uint8_t *)&xio_old,
    }, &a1);
    PGC_PAGE *p_new = pgc_page_add_and_acquire(cache, (PGC_ENTRY){
        .section = section, .metric_id = (Word_t)new_ptr,
        .start_time_s = start_new, .end_time_s = end_new, .size = 4096, .data = NULL,
        .update_every_s = 1, .hot = true, .custom_data = (uint8_t *)&xio_new,
    }, &a2);

    if(!p_old || !p_new || !a1 || !a2) {
        fprintf(stderr, "ERROR: cannot add the two hot pages\n");
        errors++;
    }
    else {
        struct jv2_group_capture cap = { 0 };
        cap.return_success = callback_success;
        pgc_open_cache_to_journal_v2(cache, section, TEST_FILENO, 1,
                                     jv2_group_capture_cb, &cap, true);

        if(!cap.called) {
            fprintf(stderr, "ERROR: the migrate callback was never invoked\n");
            errors++;
        }
        else {
            // THE assertion.
            if(cap.metrics != 1) {
                fprintf(stderr,
                        "ERROR: the indexer grouped one uuid into %zu metric "
                        "entries (expected 1) - journal v2 wants one entry per "
                        "uuid, so the extra group's pages become unreachable\n",
                        cap.metrics);
                errors++;
            }
            if(cap.pages != expected_pages) {
                fprintf(stderr,
                        "ERROR: the indexer saw %zu pages (expected %zu)\n",
                        cap.pages, expected_pages);
                errors++;
            }
            if(cap.pages_in_judy != expected_pages) {
                fprintf(stderr,
                        "ERROR: %zu pages are reachable in the per-metric JudyLs "
                        "(expected %zu)\n",
                        cap.pages_in_judy, expected_pages);
                errors++;
            }
            if(!cap.number_of_pages_ok) {
                fprintf(stderr,
                        "ERROR: mi->number_of_pages disagrees with the pages actually "
                        "indexed - journalfile_migrate_to_v2_callback() would discard "
                        "the whole migration\n");
                errors++;
            }
            if(callback_success) {
                // THE guard for the dropped page. Publishing the journal makes
                // every page this datafile owns clean; a page the indexer dropped
                // but forgot to dispose of stays hot, keeps its
                // DATAFILE_ACQUIRE_OPEN_CACHE reference, and its datafile can then
                // never be deleted (datafile.c refuses deletion while lockers
                // remain).
                size_t still_hot = pgc_hot_and_dirty_entries(cache);
                if(still_hot != 0) {
                    fprintf(stderr,
                            "ERROR: %zu pages are still hot after the journal was "
                            "published (expected 0) - a dropped page pins its "
                            "datafile forever\n",
                            still_hot);
                    errors++;
                }
            }
            if(!cap.writer_invariants_ok) {
                fprintf(stderr,
                        "ERROR: the indexer's output would break "
                        "journalfile_migrate_to_v2_callback()\n");
                errors++;
            }
            if(cap.extents != expected_extents) {
                // A page that never entered the index must not leave an extent
                // behind: journalfile_v2_write_extent_list() emits one
                // journal_extent_list per extent and the file is sized from this
                // count, so an empty extent inflates the journal and
                // stats->extents_pages.
                fprintf(stderr,
                        "ERROR: the indexer reported %zu extents (expected %zu)\n",
                        cap.extents, expected_extents);
                errors++;
            }
            if(cap.pages_in_judy == 1 && cap.only_extent_index >= cap.extents) {
                // extent indices are array positions in the written journal
                fprintf(stderr,
                        "ERROR: the surviving page points at extent index %u, but only "
                        "%zu extents are written - compaction left a stale index\n",
                        cap.only_extent_index, cap.extents);
                errors++;
            }
            if(expected_end_time_s && cap.only_end_time_s != expected_end_time_s) {
                fprintf(stderr,
                        "ERROR: the indexer kept the page ending at %ld (expected %ld) - "
                        "the surviving page must be chosen deterministically, not by the "
                        "order the hot queue happens to yield\n",
                        (long)cap.only_end_time_s, (long)expected_end_time_s);
                errors++;
            }
        }
    }

    if(p_old) pgc_page_release(cache, p_old);
    if(p_new) pgc_page_release(cache, p_new);

    // reached only on the success path; the goto above jumps straight to cleanup_early
    if(second) mrg_metric_release_and_delete(mrg, second);
    if(decoy) mrg_metric_release_and_delete(mrg, decoy);

cleanup_early:
    pgc_destroy(cache, false);
    if(pinned) uuidmap_free(pinned);
    main_mrg = saved_main_mrg;

    size_t referenced = mrg_destroy(mrg);
    if(referenced) {
        fprintf(stderr, "ERROR: %zu metrics still referenced - the MRG was not destroyed\n", referenced);
        errors++;
    }

    if(errors)
        fprintf(stderr, "jv2 same-uuid grouping test (%s): %d ERROR(S)\n", label, errors);
    else
        fprintf(stderr, "jv2 same-uuid grouping test (%s): OK\n", label);

    return errors;
}

// The mkdtemp() template appended to the temporary directory.
#define JV2_TMPDIR_TEMPLATE "/netdata-jv2-writer-XXXXXX"

// Longest name journalfile_v2_generate_path() appends to dbfiles_path:
// "/" WALFILE_PREFIX RRDENG_FILE_NUMBER_PRINT_TMPL WALFILE_EXTENSION_V2 is ~31 bytes.
// Round up generously - being wrong here means a silently truncated journal path.
#define JV2_JOURNAL_NAME_MAX 64

// Is this directory safe to build the test's temporary tree in?
//
// TMPDIR comes from the environment, so it is not trusted. The value ends up in
// mkdtemp() and then in ctx.config.dbfiles_path, where journalfile_v2_generate_path()
// snprintfz()es a filename onto it - so a bad value means creating directories in an
// unexpected place, or a truncated path that the unlink() in teardown would then miss.
//
// Checks, in order:
//   - non-empty, and absolute, so nothing is ever created relative to the cwd;
//   - no control characters, so a mangled environment cannot produce odd filenames;
//   - no ".." anywhere, so the path cannot be walked outside the directory it names;
//   - an existing directory we may create in (W_OK|X_OK), rather than a path we would
//     only discover was unusable after mkdtemp(). Symlinks are followed on purpose:
//     /tmp itself is a symlink on macOS, so rejecting them would reject the fallback;
//   - short enough that the template AND the journal filename still fit in every
//     buffer downstream.
//
// Note this is a TEST-side guard, not a security boundary: whoever sets TMPDIR already
// runs this binary. It exists so a hostile-looking or simply broken TMPDIR degrades to
// /tmp instead of producing confusing failures or stray files.
static bool jv2_tmpdir_is_usable(const char *dir, size_t dst_size) {
    if(!dir || !*dir)
        return false;

    if(dir[0] != '/')
        return false;

    // the filesystem root is not a temporary directory, however writable it is
    if(!dir[strspn(dir, "/")])
        return false;

    const size_t len = strlen(dir);
    const size_t needed = len + sizeof(JV2_TMPDIR_TEMPLATE) + JV2_JOURNAL_NAME_MAX;
    if(needed > dst_size || needed > RRDENG_PATH_MAX || needed > FILENAME_MAX)
        return false;

    for(size_t i = 0; i < len; i++) {
        unsigned char c = (unsigned char)dir[i];
        if(c < 0x20 || c == 0x7f)
            return false;
    }

    if(strstr(dir, ".."))
        return false;

    struct stat st;
    if(stat(dir, &st) != 0 || !S_ISDIR(st.st_mode))
        return false;

    if(access(dir, W_OK | X_OK) != 0)
        return false;

    return true;
}

// Create the test's temporary directory under a sanitized TMPDIR, falling back to
// /tmp. Returns false only if neither can be used, in which case the caller skips
// rather than fails - an unusable /tmp is an environment problem, not a defect in the
// code under test.
static bool jv2_make_tmpdir(char *dst, size_t dst_size) {
    const char *base = getenv("TMPDIR");

    if(!jv2_tmpdir_is_usable(base, dst_size)) {
        if(base && *base)
            fprintf(stderr, "TMPDIR is not usable for this test; falling back to /tmp\n");
        base = "/tmp";

        if(!jv2_tmpdir_is_usable(base, dst_size))
            return false;
    }

    // trim trailing slashes so we never build a path containing "//"
    size_t len = strlen(base);
    while(len > 1 && base[len - 1] == '/')
        len--;

    snprintfz(dst, dst_size, "%.*s" JV2_TMPDIR_TEMPLATE, (int)len, base);

    return mkdtemp(dst) != NULL;
}

// A real journal on disk for the jv2 writer tests: a tier-0 ctx, one datafile and its
// journalfile, and a test MRG installed as main_mrg (pgc_open_cache_to_journal_v2()
// resolves metrics through it). ctx and datafile point at each other, so a fixture is
// initialized in place and never copied. The caller owns its cache, pages and metrics
// and releases them, in its own order, before jv2_journal_fixture_destroy().
struct jv2_journal_fixture {
    char dbpath[FILENAME_MAX + 1];
    struct rrdengine_instance ctx;
    struct rrdengine_datafile datafile;
    struct rrdengine_journalfile *journalfile;
    Word_t section;
    MRG *mrg;
    MRG *saved_main_mrg;
};

// Returns false, having built nothing, when no temporary directory is usable. That is
// an environment problem, not a defect in the code under test, and jv2_make_tmpdir()
// documents that its caller skips on it - so the caller reports the skip and succeeds
// rather than failing the whole MRG unit test.
static bool jv2_journal_fixture_init(struct jv2_journal_fixture *fx, unsigned fileno) {
    memset(fx, 0, sizeof(*fx));

    if(!jv2_make_tmpdir(fx->dbpath, sizeof(fx->dbpath))) {
        fprintf(stderr, "SKIPPED: no usable temporary directory for the journal\n");
        return false;
    }

    // A zeroed fixture is NOT enough: activation validates the datafile and takes
    // locks that must be constructed, not merely zeroed. Mirror what production does.
    //
    //   - initialize_single_ctx() (rrdengineapi.c) builds the two ctx locks. It is
    //     static, so they are constructed here: njfv2idx.spinlock is taken by
    //     njfv2idx_add(), which journalfile_v2_data_set() calls on activation.
    //   - datafile_alloc_and_init() (datafile.c) stamps DATAFILE_MAGIC and builds the
    //     datafile locks. It is static AND asserts tier == 1, so it is replicated.
    //     Without the magic, datafile_ctx() fatals with "invalid magic" as soon as the
    //     writer resolves the ctx from the datafile.
    //   - journalfile_alloc_and_init() IS exported, so it is used rather than
    //     hand-rolled: it builds data_spinlock (taken by journalfile_v2_data_set()),
    //     builds unsafe.spinlock (read by journalfile_current_size()), sets
    //     mmap.fd = -1, and links itself to the datafile.
    fx->ctx.config.tier = 0;
    strncpyz(fx->ctx.config.dbfiles_path, fx->dbpath, sizeof(fx->ctx.config.dbfiles_path) - 1);
    fatal_assert(0 == netdata_rwlock_init(&fx->ctx.datafiles.rwlock));
    rw_spinlock_init(&fx->ctx.njfv2idx.spinlock);

    fx->datafile.tier = 1;          // datafile_alloc_and_init() asserts exactly this
    fx->datafile.fileno = fileno;
    fx->datafile.ctx = &fx->ctx;
    fx->datafile.magic1 = fx->datafile.magic2 = DATAFILE_MAGIC;
    fx->datafile.users.available = true;
    fatal_assert(0 == netdata_rwlock_init(&fx->datafile.extent_rwlock));
    spinlock_tracked_init(&fx->datafile.users.spinlock);
    spinlock_init(&fx->datafile.writers.spinlock);
    rw_spinlock_init(&fx->datafile.extent_epdl.spinlock);

    fx->journalfile = journalfile_alloc_and_init(&fx->datafile);
    fx->section = (Word_t)&fx->ctx;

    fx->mrg = mrg_create_for_unittest();
    fx->saved_main_mrg = main_mrg;
    main_mrg = fx->mrg;

    return true;
}

// Runs the real writer over the cache's hot pages of this fixture's section and
// datafile. Returns true once the v2 journal is activated.
static bool jv2_journal_fixture_publish(struct jv2_journal_fixture *fx, PGC *cache) {
    pgc_open_cache_to_journal_v2(cache, fx->section, fx->datafile.fileno, 1,
                                 journalfile_migrate_to_v2_callback, fx->journalfile, true);

    if(!journalfile_v2_data_available(fx->journalfile)) {
        fprintf(stderr, "ERROR: the writer did not activate a v2 journal\n");
        return false;
    }

    return true;
}

// Restores main_mrg, destroys the MRG, closes the journal and removes it from disk.
// Returns the number of errors found (metrics still referenced).
static int jv2_journal_fixture_destroy(struct jv2_journal_fixture *fx) {
    int errors = 0;

    main_mrg = fx->saved_main_mrg;

    size_t referenced = mrg_destroy(fx->mrg);
    if(referenced) {
        fprintf(stderr, "ERROR: %zu metrics still referenced - the MRG was not destroyed\n",
                referenced);
        errors++;
    }

    // journalfile_close() removes the datafile from ctx.njfv2idx and unmaps the file,
    // and closes only what is still open
    journalfile_close(fx->journalfile, &fx->datafile);
    freez(fx->journalfile);

    netdata_rwlock_destroy(&fx->datafile.extent_rwlock);
    netdata_rwlock_destroy(&fx->ctx.datafiles.rwlock);

    char path[FILENAME_MAX + 1];
    journalfile_v2_generate_path(&fx->datafile, path, sizeof(path));
    unlink(path);
    rmdir(fx->dbpath);

    return errors;
}

// Drives the REAL writer end to end: journalfile_migrate_to_v2_callback() computes the
// file size, writes the extent/metric/page structures, checksums them, and activates
// the result through journalfile_v2_data_set(). We then read the SERIALIZED bytes back.
//
// The stub-callback cases above prove the indexer's in-memory output. This proves the
// bytes it produces are the ones the reader expects - the offset arithmetic in
// journalfile.c is driven by counters this change rewrote (mi->number_of_pages and the
// extent indices), and a stub callback cannot exercise any of it.
//
// The collision is the interesting input: two pages of one uuid at one start time on
// two different extents, so the writer must emit exactly one metric, one page and one
// extent, with the surviving page's descriptor pointing at a valid extent.
static int mrg_jv2_real_writer_unittest(void) {
    fprintf(stderr, "\nTesting jv2 real writer publishes and reloads (deterministic)...\n");
    int errors = 0;

    enum { TEST_FILENO = 11 };
    enum { START_TIME = 100, END_SHORT = 200, END_LONG = 400 };

    struct jv2_journal_fixture fx;
    if(!jv2_journal_fixture_init(&fx, TEST_FILENO))
        return 0;

    PGC *cache = jv2_test_cache_create("jv2-real-writer-test");

    // everything the cleanup path can touch, and everything the gotos below jump
    // over, is declared and initialized up front
    struct jv2_two_pointers tp = { 0 };
    PGC_PAGE *p_old = NULL, *p_new = NULL;
    bool a1 = false, a2 = false;
    struct extent_io_data xio_old = { 0 }, xio_new = { 0 };

    if(jv2_make_two_pointers_one_uuid(fx.mrg, fx.section, &tp)) {
        errors++;
        goto cleanup;
    }

    // two different extents, so the rejected page's extent must not be serialized
    xio_old.fileno = TEST_FILENO; xio_old.block = 4096;
    xio_old.bytes = 4096; xio_old.uuid_id = tp.shared_id;

    xio_new.fileno = TEST_FILENO; xio_new.block = 8192;
    xio_new.bytes = 4096; xio_new.uuid_id = tp.shared_id;
    p_old = pgc_page_add_and_acquire(cache, (PGC_ENTRY){
        .section = fx.section, .metric_id = (Word_t)tp.stale_ptr,
        .start_time_s = START_TIME, .end_time_s = END_SHORT, .size = 4096, .data = &fx.datafile,
        .update_every_s = 1, .hot = true, .custom_data = (uint8_t *)&xio_old,
    }, &a1);
    p_new = pgc_page_add_and_acquire(cache, (PGC_ENTRY){
        .section = fx.section, .metric_id = (Word_t)mrg_metric_id(fx.mrg, tp.live),
        .start_time_s = START_TIME, .end_time_s = END_LONG, .size = 4096, .data = &fx.datafile,
        .update_every_s = 1, .hot = true, .custom_data = (uint8_t *)&xio_new,
    }, &a2);

    if(!p_old || !p_new || !a1 || !a2) {
        fprintf(stderr, "ERROR: cannot add the two hot pages\n");
        errors++;
        goto cleanup;
    }

    if(!jv2_journal_fixture_publish(&fx, cache)) {
        errors++;
        goto cleanup;
    }

    // Read the serialized structures back through the same mmap the reader uses.
    {
        struct journal_v2_header *j2 = journalfile_v2_data_acquire(fx.journalfile, NULL, START_TIME, END_LONG);
        if(!j2) {
            fprintf(stderr, "ERROR: cannot acquire the published v2 journal data\n");
            errors++;
        }
        else {
            if(j2->magic != JOURVAL_V2_MAGIC) {
                fprintf(stderr, "ERROR: published journal has magic 0x%x\n", j2->magic);
                errors++;
            }
            if(j2->metric_count != 1) {
                fprintf(stderr, "ERROR: published journal has %u metrics (expected 1)\n",
                        j2->metric_count);
                errors++;
            }
            if(j2->page_count != 1) {
                fprintf(stderr, "ERROR: published journal has %u pages (expected 1) - the "
                                "colliding duplicate must not be serialized\n", j2->page_count);
                errors++;
            }
            if(j2->extent_count != 1) {
                fprintf(stderr, "ERROR: published journal has %u extents (expected 1) - the "
                                "rejected page's extent must not be serialized\n",
                        j2->extent_count);
                errors++;
            }

            if(!errors) {
                // the single metric's single page descriptor must be the SURVIVOR
                struct journal_metric_list *metric_list =
                    (void *)((uint8_t *)j2 + j2->metric_offset);
                time_t journal_start_s = (time_t)(j2->start_time_ut / USEC_PER_SEC);

                struct journal_page_header *page_header =
                    (void *)((uint8_t *)j2 + metric_list[0].page_offset);
                struct journal_page_list *page_list =
                    (void *)((uint8_t *)page_header + sizeof(*page_header));

                // delta_end_s is what the reader turns back into the page end
                time_t got_end_s = journal_start_s + (time_t)page_list[0].delta_end_s;

                if(page_header->entries != 1) {
                    fprintf(stderr, "ERROR: the metric's page header claims %u entries "
                                    "(expected 1)\n", page_header->entries);
                    errors++;
                }
                if(got_end_s != END_LONG) {
                    fprintf(stderr, "ERROR: the serialized page ends at %ld (expected %d) - "
                                    "the writer kept the wrong duplicate\n",
                            (long)got_end_s, END_LONG);
                    errors++;
                }
                if(page_list[0].extent_index >= j2->extent_count) {
                    fprintf(stderr, "ERROR: the serialized page points at extent %u of %u\n",
                            page_list[0].extent_index, j2->extent_count);
                    errors++;
                }

                // the samples section counts only the page the index kept
                const uint32_t *samples = journalfile_v2_samples_section((const uint8_t *)j2, j2->journal_v2_file_size);
                if(!samples || samples[0] != END_LONG - START_TIME + 1) {
                    fprintf(stderr, "ERROR: the samples section has %u for the metric (expected %d, the surviving "
                                    "page only)\n", samples ? samples[0] : 0, END_LONG - START_TIME + 1);
                    errors++;
                }
            }

            journalfile_v2_data_release(fx.journalfile);
        }
    }

cleanup:
    if(p_old) pgc_page_release(cache, p_old);
    if(p_new) pgc_page_release(cache, p_new);

    if(tp.live) mrg_metric_release_and_delete(fx.mrg, tp.live);
    tp.live = NULL;
    if(tp.decoy) mrg_metric_release_and_delete(fx.mrg, tp.decoy);
    tp.decoy = NULL;

    pgc_destroy(cache, false);
    jv2_two_pointers_undo(fx.mrg, &tp);
    errors += jv2_journal_fixture_destroy(&fx);

    if(errors)
        fprintf(stderr, "jv2 real writer test: %d ERROR(S)\n", errors);
    else
        fprintf(stderr, "jv2 real writer test: OK\n");

    return errors;
}

// Writes a buffer at an offset of the journal file on disk.
static bool jv2_file_pwrite(const char *path, const void *buf, size_t size, off_t offset) {
    int fd = open(path, O_RDWR | O_CLOEXEC);
    if(fd == -1)
        return false;

    bool ok = pwrite(fd, buf, size, offset) == (ssize_t)size;
    close(fd);
    return ok;
}

// A charge no journal of these tests holds, set before reloading so a loader that
// does not set the charge cannot pass because it was already right.
#define JV2_STALE_CHARGE 0xBADC0FFEEULL

// Reloads the journal as startup does and checks what its datafile is charged.
// Returns the number of errors found.
static int jv2_expect_loaded_charge(struct jv2_journal_fixture *fx, uint64_t want, bool want_estimated, const char *when) {
    rrdeng_datafile_samples_set(&fx->datafile, JV2_STALE_CHARGE, !want_estimated);
    journalfile_v2_populate_retention_to_mrg(&fx->ctx, fx->journalfile);
    if(fx->datafile.samples.charged != want || fx->datafile.samples.estimated != want_estimated) {
        fprintf(stderr, "ERROR: %s the loader charged %" PRIu64 " (estimated %d), expected %" PRIu64 " (estimated %d)\n",
                when, fx->datafile.samples.charged, fx->datafile.samples.estimated, want, want_estimated);
        return 1;
    }
    return 0;
}

// Reloads the journal when it is the only datafile of the tier, and checks that both
// the datafile and the tier hold exactly its samples. Returns the number of errors found.
static int jv2_expect_reloaded_tier(struct jv2_journal_fixture *fx, uint64_t want, const char *when) {
    rrdeng_datafile_samples_set(&fx->datafile, JV2_STALE_CHARGE, false);
    journalfile_v2_populate_retention_to_mrg(&fx->ctx, fx->journalfile);
    if(fx->ctx.atomic.samples != want || fx->datafile.samples.charged != want) {
        fprintf(stderr, "ERROR: %s the tier holds %" PRIu64 " (datafile %" PRIu64 "), expected %" PRIu64 "\n",
                when, (uint64_t)fx->ctx.atomic.samples, fx->datafile.samples.charged, want);
        return 1;
    }
    return 0;
}

// Checks whether the per-metric reader accepts the journal's samples section. A journal
// that cannot be acquired is an error, never a rejection. Returns the number of errors found.
static int jv2_expect_samples_section(struct rrdengine_journalfile *journalfile, bool want_accepted, const char *when) {
    size_t data_size = 0;
    struct journal_v2_header *j2 = journalfile_v2_data_acquire(journalfile, &data_size, 0, 0);
    if(!j2) {
        fprintf(stderr, "ERROR: %s the v2 journal data cannot be acquired\n", when);
        return 1;
    }

    int errors = 0;
    bool accepted = journalfile_v2_samples_section((const uint8_t *)j2, data_size) != NULL;
    if(accepted != want_accepted) {
        fprintf(stderr, "ERROR: %s the samples section was %s\n", when, accepted ? "accepted" : "rejected");
        errors++;
    }

    journalfile_v2_data_release(journalfile);
    return errors;
}

// Exact samples in journal v2 (stored slots):
//  - the writer sums the slots of every metric's indexed pages (derived from
//    their time ranges; a page with no update_every is a single slot) into the
//    samples section, in metric list order, and resets the datafile's charge to
//    that total;
//  - the startup loader charges the section's total, or a per-entry estimate when
//    the file has no valid section (absent, or damaged on disk).
#define JV2_SAMPLES_METRICS 3
#define JV2_SAMPLES_PAGES 2

static int mrg_jv2_samples_section_check(void) {
    int errors = 0;
    enum { TEST_FILENO = 12, FLUSH_CHARGE = 999 };

    struct jv2_journal_fixture fx;
    if(!jv2_journal_fixture_init(&fx, TEST_FILENO))
        return 0;

    PGC *cache = jv2_test_cache_create("jv2-samples-test");

    nd_uuid_t uuids[JV2_SAMPLES_METRICS];
    METRIC *metrics[JV2_SAMPLES_METRICS] = { 0 };
    PGC_PAGE *pages[JV2_SAMPLES_METRICS][JV2_SAMPLES_PAGES] = { 0 };
    uint64_t expected[JV2_SAMPLES_METRICS] = { 0 };
    uint64_t expected_total = 0, expected_estimate = 0;

    // what the extents flushed to this datafile charged
    rrdeng_datafile_samples_charge(&fx.datafile, FLUSH_CHARGE);

    for(size_t m = 0; m < JV2_SAMPLES_METRICS; m++) {
        uuid_generate(uuids[m]);
        MRG_ENTRY entry = {
            .uuid = &uuids[m], .section = fx.section,
            .first_time_s = 100, .last_time_s = 100, .latest_update_every_s = 1,
        };
        bool added;
        metrics[m] = mrg_metric_add_and_acquire(fx.mrg, entry, &added);

        for(size_t p = 0; p < JV2_SAMPLES_PAGES; p++) {
            time_t start = 100 + (time_t)(p * 1000);
            time_t end = start + 50 + (time_t)(m * 10);
            uint32_t update_every_s = 1;
            // a single-point page replayed from a v1 journal for a metric not yet
            // in MRG has no update_every; it is one slot. The first page, so the
            // metric keeps its update_every (taken from its last page) and the
            // estimate below does not change.
            if(m == 1 && p == 0) {
                end = start;
                update_every_s = 0;
            }
            uint32_t slots = (uint32_t)(end - start + 1);

            struct extent_io_data xio = {
                .fileno = TEST_FILENO, .block = (uint32_t)(4096 * (1 + m * JV2_SAMPLES_PAGES + p)),
                .bytes = 4096, .uuid_id = mrg_metric_uuidmap_id(fx.mrg, metrics[m]),
            };
            bool page_added;
            pages[m][p] = pgc_page_add_and_acquire(cache, (PGC_ENTRY){
                .section = fx.section, .metric_id = mrg_metric_id(fx.mrg, metrics[m]),
                .start_time_s = start, .end_time_s = end, .size = 4096, .data = &fx.datafile,
                .update_every_s = update_every_s, .hot = true, .custom_data = (uint8_t *)&xio,
            }, &page_added);
            if(!pages[m][p] || !page_added) {
                fprintf(stderr, "ERROR: cannot add hot page %zu of metric %zu\n", p, m);
                errors++;
                goto cleanup;
            }
            expected[m] += slots;
        }
        expected_total += expected[m];
        // estimate: the metric spans [100, 1000 + 150 + m*10] at 1s
        expected_estimate += (uint64_t)((1000 + 150 + (time_t)(m * 10)) - 100) + 1;
    }

    if(!jv2_journal_fixture_publish(&fx, cache)) {
        errors++;
        goto cleanup;
    }

    // the writer's section and the datafile charge
    {
        size_t data_size = 0;
        struct journal_v2_header *j2 = journalfile_v2_data_acquire(fx.journalfile, &data_size, 0, 0);
        if(!j2) {
            fprintf(stderr, "ERROR: cannot acquire the published v2 journal data\n");
            errors++;
            goto cleanup;
        }

        const uint32_t *samples = journalfile_v2_samples_section((const uint8_t *)j2, data_size);
        if(!samples) {
            fprintf(stderr, "ERROR: the writer did not write a valid samples section\n");
            errors++;
        }
        else {
            const struct journal_metric_list *list = (const void *)((uint8_t *)j2 + j2->metric_offset);
            for(size_t i = 0; i < j2->metric_count; i++) {
                for(size_t m = 0; m < JV2_SAMPLES_METRICS; m++) {
                    if(nd_uuid_eq(list[i].uuid, uuids[m]) && samples[i] != expected[m]) {
                        fprintf(stderr, "ERROR: metric %zu has %u samples in the section (expected %" PRIu64 ")\n",
                                m, samples[i], expected[m]);
                        errors++;
                    }
                }
            }
        }

        if(fx.datafile.samples.charged != expected_total || fx.ctx.atomic.samples != expected_total || fx.datafile.samples.estimated) {
            fprintf(stderr, "ERROR: after the write the datafile is charged %" PRIu64 " (tier %" PRIu64 ", estimated %d), expected %" PRIu64 "\n",
                    fx.datafile.samples.charged, (uint64_t)fx.ctx.atomic.samples, fx.datafile.samples.estimated, expected_total);
            errors++;
        }

        journalfile_v2_data_release(fx.journalfile);
    }

    // the startup loader
    journalfile_v2_populate_retention_to_mrg(&fx.ctx, fx.journalfile);
    {
        uint64_t want = expected_total;
        if(fx.datafile.samples.charged != want || fx.ctx.atomic.samples != want || fx.datafile.samples.estimated) {
            fprintf(stderr, "ERROR: the loader charged %" PRIu64 " (tier %" PRIu64 ", estimated %d), expected %" PRIu64 " (estimated %d)\n",
                    fx.datafile.samples.charged, (uint64_t)fx.ctx.atomic.samples, fx.datafile.samples.estimated, want, 0);
            errors++;
        }
    }

    // rotation: the tier total is always what the remaining datafiles hold.
    // A second datafile (its charge stands for its own journal) joins the tier,
    // this datafile is deleted, then loading the remaining journal afresh gives
    // the same total as the running counter.
    {
        uint64_t want = expected_total;
        struct rrdengine_datafile other = { .ctx = &fx.ctx };
        rrdeng_datafile_samples_set(&other, 12345, false);
        if(fx.ctx.atomic.samples != want + 12345) {
            fprintf(stderr, "ERROR: with a second datafile the tier holds %" PRIu64 ", expected %" PRIu64 "\n",
                    (uint64_t)fx.ctx.atomic.samples, want + 12345);
            errors++;
        }

        // delete the second datafile: only this journal remains
        rrdeng_datafile_samples_uncharge(&other);
        errors += jv2_expect_reloaded_tier(&fx, want, "after deleting the second datafile");

        // delete this datafile too: nothing remains
        rrdeng_datafile_samples_set(&other, 12345, false);
        rrdeng_datafile_samples_uncharge(&fx.datafile);
        if(fx.ctx.atomic.samples != 12345) {
            fprintf(stderr, "ERROR: after deleting this datafile the tier holds %" PRIu64 ", expected 12345\n",
                    (uint64_t)fx.ctx.atomic.samples);
            errors++;
        }

        // and loading its journal again restores exactly its samples
        rrdeng_datafile_samples_uncharge(&other);
        errors += jv2_expect_reloaded_tier(&fx, want, "after deleting and reloading this datafile");
    }

    // damage on disk: the loader trusts the descriptor alone (it never reads the
    // array), per-metric readers need both
    {
        char path[FILENAME_MAX + 1];
        journalfile_v2_generate_path(&fx.datafile, path, sizeof(path));

        struct journal_v2_samples_descriptor descriptor = { 0 };
        uint32_t original_value = 0;
        int fd = open(path, O_RDWR | O_CLOEXEC);
        if(fd == -1 ||
           pread(fd, &descriptor, sizeof(descriptor), JOURNAL_V2_SAMPLES_DESCRIPTOR_OFFSET) != (ssize_t)sizeof(descriptor)) {
            fprintf(stderr, "ERROR: cannot read the samples descriptor back\n");
            errors++;
        }
        else {
            if(descriptor.samples != expected_total) {
                fprintf(stderr, "ERROR: the descriptor total is %" PRIu64 ", expected %" PRIu64 "\n",
                        descriptor.samples, expected_total);
                errors++;
            }

            uint32_t value;
            if(pread(fd, &value, sizeof(value), descriptor.offset) == (ssize_t)sizeof(value)) {
                original_value = value;
                value ^= 0x5a5a;
                if(pwrite(fd, &value, sizeof(value), descriptor.offset) != (ssize_t)sizeof(value)) {
                    fprintf(stderr, "ERROR: cannot damage the samples section\n");
                    errors++;
                }
            }
        }
        if(fd != -1)
            close(fd);

        // a damaged array: the loader still charges the descriptor's total,
        // the per-metric reader rejects the section
        errors += jv2_expect_loaded_charge(&fx, expected_total, false, "with a damaged array");
        errors += jv2_expect_samples_section(fx.journalfile, false, "with a damaged array");

        // a damaged descriptor: the loader estimates
        {
            struct journal_v2_samples_descriptor damaged = descriptor;
            damaged.samples ^= 1;
            if(!jv2_file_pwrite(path, &damaged, sizeof(damaged), JOURNAL_V2_SAMPLES_DESCRIPTOR_OFFSET)) {
                fprintf(stderr, "ERROR: cannot damage the samples descriptor\n");
                errors++;
            }

            errors += jv2_expect_loaded_charge(&fx, expected_estimate, true, "with a damaged descriptor");

            if(!jv2_file_pwrite(path, &descriptor, sizeof(descriptor), JOURNAL_V2_SAMPLES_DESCRIPTOR_OFFSET)) {
                fprintf(stderr, "ERROR: cannot restore the samples descriptor\n");
                errors++;
            }
        }

        // undo the damage: the section must be accepted again, so that the bad
        // descriptors below are rejected by their field checks, not by the CRC
        if(!jv2_file_pwrite(path, &original_value, sizeof(original_value), descriptor.offset)) {
            fprintf(stderr, "ERROR: cannot restore the samples section\n");
            errors++;
        }

        errors += jv2_expect_loaded_charge(&fx, expected_total, false, "with the section restored");
        errors += jv2_expect_samples_section(fx.journalfile, true, "with the section restored");

        // descriptors whose own CRC is valid but whose fields are wrong must be
        // rejected by the field checks themselves
        struct {
            const char *name;
            int32_t count_delta;
            int32_t offset_delta;
            int64_t samples_delta;
        } bad_descriptors[] = {
            { "count off by one", 1, 0, 0 },
            { "section not at the file trailer", 0, 4, 0 },
            { "section overlapping the metric list", 0, -(int32_t)(descriptor.offset) + 8, 0 },
            { "section pointing into the page region", 0, -64, 0 },
            { "total disagreeing with the array", 0, 0, 1 },
        };
        for(size_t b = 0; b < _countof(bad_descriptors); b++) {
            struct journal_v2_samples_descriptor bad = descriptor;
            bad.count = (uint32_t)((int64_t)bad.count + bad_descriptors[b].count_delta);
            bad.offset = (uint32_t)((int64_t)bad.offset + bad_descriptors[b].offset_delta);
            bad.samples = (uint64_t)((int64_t)bad.samples + bad_descriptors[b].samples_delta);
            uLong crc = crc32(0L, Z_NULL, 0);
            crc = crc32(crc, (void *)&bad, offsetof(struct journal_v2_samples_descriptor, crc));
            bad.crc = (uint32_t)crc;

            if(!jv2_file_pwrite(path, &bad, sizeof(bad), JOURNAL_V2_SAMPLES_DESCRIPTOR_OFFSET)) {
                fprintf(stderr, "ERROR: cannot write the bad descriptor '%s'\n", bad_descriptors[b].name);
                errors++;
            }

            char when[128];
            snprintfz(when, sizeof(when), "with the bad descriptor '%s'", bad_descriptors[b].name);
            errors += jv2_expect_samples_section(fx.journalfile, false, when);

            // the loader trusts a well-formed descriptor without reading the
            // array: a total that disagrees with the array is charged as is
            // (by design - the array is not touched at startup)
            if(bad_descriptors[b].samples_delta)
                errors += jv2_expect_loaded_charge(&fx, bad.samples, false, when);
        }
    }

cleanup:
    for(size_t m = 0; m < JV2_SAMPLES_METRICS; m++)
        for(size_t p = 0; p < JV2_SAMPLES_PAGES; p++)
            if(pages[m][p]) pgc_page_release(cache, pages[m][p]);

    pgc_destroy(cache, false);

    for(size_t m = 0; m < JV2_SAMPLES_METRICS; m++)
        if(metrics[m]) mrg_metric_release_and_delete(fx.mrg, metrics[m]);

    errors += jv2_journal_fixture_destroy(&fx);

    return errors;
}

static int mrg_jv2_samples_section_unittest(void) {
    fprintf(stderr, "\nTesting jv2 samples section (writer, loader, damaged section)...\n");
    int errors = mrg_jv2_samples_section_check();
    fprintf(stderr, "jv2 samples section test: %s\n", errors ? "FAILED" : "OK");
    return errors;
}

// A journal v2 of one metric published by the real writer, for the rejection and
// close tests. The test owns the cache, page and metric until jv2_one_metric_destroy().
struct jv2_one_metric {
    struct jv2_journal_fixture fx;
    PGC *cache;
    nd_uuid_t uuid;
    METRIC *metric;
    PGC_PAGE *page;
};

// Builds on an initialized fixture. Returns true once the journal v2 is published.
static bool jv2_one_metric_publish(struct jv2_one_metric *t) {
    t->cache = jv2_test_cache_create("jv2-rejected-test");

    uuid_generate(t->uuid);
    MRG_ENTRY entry = {
        .uuid = &t->uuid, .section = t->fx.section,
        .first_time_s = 100, .last_time_s = 100, .latest_update_every_s = 1,
    };
    bool added;
    t->metric = mrg_metric_add_and_acquire(t->fx.mrg, entry, &added);

    struct extent_io_data xio = {
        .fileno = t->fx.datafile.fileno, .block = 4096, .bytes = 4096,
        .uuid_id = mrg_metric_uuidmap_id(t->fx.mrg, t->metric),
    };
    t->page = pgc_page_add_and_acquire(t->cache, (PGC_ENTRY){
        .section = t->fx.section, .metric_id = mrg_metric_id(t->fx.mrg, t->metric),
        .start_time_s = 100, .end_time_s = 200, .size = 4096, .data = &t->fx.datafile,
        .update_every_s = 1, .hot = true, .custom_data = (uint8_t *)&xio,
    }, &added);

    if(!t->page || !added) {
        fprintf(stderr, "ERROR: cannot add the hot page\n");
        return false;
    }

    return jv2_journal_fixture_publish(&t->fx, t->cache);
}

static int jv2_one_metric_destroy(struct jv2_one_metric *t) {
    if(t->page)
        pgc_page_release(t->cache, t->page);
    if(t->cache)
        pgc_destroy(t->cache, false);
    if(t->metric)
        mrg_metric_release_and_delete(t->fx.mrg, t->metric);
    return jv2_journal_fixture_destroy(&t->fx);
}

#ifndef NETDATA_INTERNAL_CHECKS
// The journal v2 is mapped on demand: journalfile_v2_data_set() leaves only its fd.
// Swapping it for an fd that cannot be mapped (/dev/null) makes the next mapping fail,
// as an mmap() failure does in production.
// Not with internal checks: the failed mapping is an internal_fatal() there.
static bool jv2_break_next_mapping(struct rrdengine_journalfile *journalfile) {
    int fd = open("/dev/null", O_RDONLY | O_CLOEXEC);
    if(fd == -1) {
        fprintf(stderr, "ERROR: cannot open /dev/null to break the journal v2 mapping\n");
        return false;
    }

    close(journalfile->mmap.fd);
    journalfile->mmap.fd = fd;
    return true;
}

#endif

static bool fd_is_open(int fd) {
    return fcntl(fd, F_GETFD) != -1;
}

#ifndef NETDATA_INTERNAL_CHECKS

// A loaded journal v2 that cannot be mapped while populating the MRG is rejected like
// one that fails its checks: its size is kept for the rebuild and for deletion. Its
// journal v1 is not open, so closing the journal must not close fd 0.
static int mrg_jv2_rejected_on_mapping_failure_check(void) {
    int errors = 0;
    enum { TEST_FILENO = 13 };

    struct jv2_one_metric t = { 0 };
    if(!jv2_journal_fixture_init(&t.fx, TEST_FILENO))
        return 0;

    if(!jv2_one_metric_publish(&t)) {
        errors++;
        goto cleanup;
    }

    struct rrdengine_journalfile *journalfile = t.fx.journalfile;
    size_t loaded_size = journalfile_v2_data_size_get(journalfile);

    if(!jv2_break_next_mapping(journalfile)) {
        errors++;
        goto cleanup;
    }
    journalfile_v2_populate_retention_to_mrg(&t.fx.ctx, journalfile);

    if(journalfile_v2_data_available(journalfile)) {
        fprintf(stderr, "ERROR: a journal v2 that cannot be mapped is still available\n");
        errors++;
    }
    if(t.fx.datafile.rejected_v2_size != loaded_size) {
        fprintf(stderr, "ERROR: the rejected journal v2 recorded %zu bytes, expected %zu\n",
                t.fx.datafile.rejected_v2_size, loaded_size);
        errors++;
    }
    if(t.fx.datafile.samples.charged != 0 || !t.fx.datafile.samples.estimated) {
        fprintf(stderr, "ERROR: the rejected journal v2 left %" PRIu64 " samples (estimated %d), expected 0 (estimated 1)\n",
                t.fx.datafile.samples.charged, t.fx.datafile.samples.estimated);
        errors++;
    }

    int devnull = -1;
    if(!fd_is_open(0))
        devnull = open("/dev/null", O_RDONLY | O_CLOEXEC);  // the lowest free fd: 0

    if(!fd_is_open(0)) {
        fprintf(stderr, "ERROR: cannot open fd 0 for the test\n");
        errors++;
    }
    else {
        int saved = dup(0);
        if(saved == -1) {
            fprintf(stderr, "ERROR: cannot save fd 0 for the test\n");
            errors++;
        }
        else {
            journalfile_close(journalfile, &t.fx.datafile);

            if(!fd_is_open(0)) {
                fprintf(stderr, "ERROR: closing a journal whose v1 is not open closed fd 0\n");
                errors++;
                dup2(saved, 0);
            }
            close(saved);
        }
    }

    if(devnull != -1)
        close(devnull);

cleanup:
    errors += jv2_one_metric_destroy(&t);
    return errors;
}

#endif

// The journal owns its v1 fd whatever its number, and closes it even when its v2 is
// available (a v1 replayed and indexed at startup, or written while running).
static int mrg_jv2_close_owned_v1_check(void) {
    int errors = 0;
    enum { TEST_FILENO = 14 };

    struct jv2_one_metric t = { 0 };
    if(!jv2_journal_fixture_init(&t.fx, TEST_FILENO))
        return 0;

    if(!jv2_one_metric_publish(&t)) {
        errors++;
        goto cleanup;
    }

    struct rrdengine_journalfile *journalfile = t.fx.journalfile;
    int v1 = open("/dev/null", O_RDONLY | O_CLOEXEC);
    if(v1 == -1) {
        fprintf(stderr, "ERROR: cannot open a v1 fd for the test\n");
        errors++;
        goto cleanup;
    }
    journalfile->file = v1;

    journalfile_close(journalfile, &t.fx.datafile);

    if(fd_is_open(v1)) {
        fprintf(stderr, "ERROR: closing a journal with an available v2 left its v1 fd open\n");
        errors++;
        close(v1);
    }
    if(journalfile->file != -1) {
        fprintf(stderr, "ERROR: the closed journal still holds v1 fd %d\n", (int)journalfile->file);
        errors++;
    }
    if(journalfile_v2_data_available(journalfile)) {
        fprintf(stderr, "ERROR: the closed journal still has its v2 available\n");
        errors++;
    }

    // an owned fd 0 is closed like any other; fd 0 is left as it was found
    bool fd0_was_open = fd_is_open(0);
    int saved = fd0_was_open ? dup(0) : -1;
    int devnull = open("/dev/null", O_RDONLY | O_CLOEXEC);
    if((fd0_was_open && saved == -1) || devnull == -1 || dup2(devnull, 0) != 0) {
        fprintf(stderr, "ERROR: cannot set up an owned fd 0 for the test\n");
        errors++;
    }
    else {
        journalfile->file = 0;
        journalfile_close(journalfile, &t.fx.datafile);
        if(fd_is_open(0)) {
            fprintf(stderr, "ERROR: closing a journal that owns fd 0 left it open\n");
            errors++;
        }
        if(journalfile->file != -1) {
            fprintf(stderr, "ERROR: the closed journal still holds v1 fd %d\n", (int)journalfile->file);
            errors++;
        }
    }
    if(saved != -1) {
        dup2(saved, 0);
        close(saved);
    }
    else if(!fd0_was_open && fd_is_open(0))
        close(0);
    if(devnull > 0)
        close(devnull);

cleanup:
    errors += jv2_one_metric_destroy(&t);
    return errors;
}

#ifndef NETDATA_INTERNAL_CHECKS
// A journal v2 that cannot be mapped for a query is unusable for the rest of the run:
// its size is recorded (datafile_delete() discharges it; not exercised here).
static int mrg_jv2_query_mapping_failure_check(void) {
    int errors = 0;
    enum { TEST_FILENO = 16 };

    struct jv2_one_metric t = { 0 };
    if(!jv2_journal_fixture_init(&t.fx, TEST_FILENO))
        return 0;

    if(!jv2_one_metric_publish(&t)) {
        errors++;
        goto cleanup;
    }

    struct rrdengine_journalfile *journalfile = t.fx.journalfile;
    size_t loaded_size = journalfile_v2_data_size_get(journalfile);
    if(!jv2_break_next_mapping(journalfile)) {
        errors++;
        goto cleanup;
    }

    size_t data_size = 0;
    if(journalfile_v2_data_acquire(journalfile, &data_size, 0, 0)) {
        fprintf(stderr, "ERROR: a journal v2 that cannot be mapped was acquired\n");
        errors++;
        journalfile_v2_data_release(journalfile);
    }
    if(journalfile_v2_data_available(journalfile)) {
        fprintf(stderr, "ERROR: a journal v2 that cannot be mapped for a query is still available\n");
        errors++;
    }
    if(t.fx.datafile.rejected_v2_size != loaded_size) {
        fprintf(stderr, "ERROR: the journal v2 that cannot be mapped for a query recorded %zu bytes, expected %zu\n",
                t.fx.datafile.rejected_v2_size, loaded_size);
        errors++;
    }

    // a second acquirer that passed the availability check before the mapping failed
    // finds the journal already cleared: it must keep the recorded size
    journalfile->v2.flags |= JOURNALFILE_FLAG_IS_AVAILABLE;
    if(journalfile_v2_data_acquire(journalfile, &data_size, 0, 0)) {
        fprintf(stderr, "ERROR: a journal v2 whose mapping failed was acquired again\n");
        errors++;
        journalfile_v2_data_release(journalfile);
    }
    journalfile->v2.flags &= ~JOURNALFILE_FLAG_IS_AVAILABLE;
    if(t.fx.datafile.rejected_v2_size != loaded_size) {
        fprintf(stderr, "ERROR: a second acquire of a journal v2 whose mapping failed left %zu bytes recorded, expected %zu\n",
                t.fx.datafile.rejected_v2_size, loaded_size);
        errors++;
    }

cleanup:
    errors += jv2_one_metric_destroy(&t);
    return errors;
}

// A rejected journal v2 whose journal v1 is unusable (shorter than its superblock)
// cannot be rebuilt: the rebuild fails and leaves the rejected v2 on disk, recorded.
static int mrg_jv2_rebuild_with_unusable_v1_check(void) {
    int errors = 0;
    enum { TEST_FILENO = 15 };

    struct jv2_one_metric t = { 0 };
    if(!jv2_journal_fixture_init(&t.fx, TEST_FILENO))
        return 0;

    char v1_path[FILENAME_MAX + 1];
    journalfile_v1_generate_path(&t.fx.datafile, v1_path, sizeof(v1_path));

    if(!jv2_one_metric_publish(&t)) {
        errors++;
        goto cleanup;
    }

    struct rrdengine_journalfile *journalfile = t.fx.journalfile;
    size_t loaded_size = journalfile_v2_data_size_get(journalfile);
    if(!jv2_break_next_mapping(journalfile)) {
        errors++;
        goto cleanup;
    }
    journalfile_v2_populate_retention_to_mrg(&t.fx.ctx, journalfile);

    int v1_fd = open(v1_path, O_CREAT | O_TRUNC | O_WRONLY | O_CLOEXEC, 0600);
    bool v1_written = v1_fd != -1 && write(v1_fd, "x", 1) == 1;
    if(v1_fd != -1)
        close(v1_fd);
    if(!v1_written) {
        fprintf(stderr, "ERROR: cannot write the short journal v1\n");
        errors++;
        goto cleanup;
    }

    if(journalfile_v2_rebuild_from_v1(&t.fx.ctx, journalfile)) {
        fprintf(stderr, "ERROR: a journal v2 was rebuilt from an unusable journal v1\n");
        errors++;
    }

    char v2_path[FILENAME_MAX + 1];
    journalfile_v2_generate_path(&t.fx.datafile, v2_path, sizeof(v2_path));
    if(access(v2_path, F_OK) != 0) {
        fprintf(stderr, "ERROR: the rejected journal v2 was removed although its v1 is unusable\n");
        errors++;
    }
    if(t.fx.datafile.rejected_v2_size != loaded_size) {
        fprintf(stderr, "ERROR: the rejected journal v2 records %zu bytes after the failed rebuild, expected %zu\n",
                t.fx.datafile.rejected_v2_size, loaded_size);
        errors++;
    }
    if(journalfile->file != -1) {
        fprintf(stderr, "ERROR: the failed rebuild left v1 fd %d in the journal\n", (int)journalfile->file);
        errors++;
    }

cleanup:
    unlink(v1_path);
    errors += jv2_one_metric_destroy(&t);
    return errors;
}

#endif

// A journal v2 that is no longer available (a failed mapping or populate clears the flag)
// can still be indexed: closing it must drop the index entry and its fd anyway, or the
// datafile is freed with ctx.njfv2idx still pointing at it.
static int mrg_jv2_close_unavailable_indexed_check(void) {
    int errors = 0;
    enum { TEST_FILENO = 17 };

    struct jv2_one_metric t = { 0 };
    if(!jv2_journal_fixture_init(&t.fx, TEST_FILENO))
        return 0;

    if(!jv2_one_metric_publish(&t)) {
        errors++;
        goto cleanup;
    }

    struct rrdengine_journalfile *journalfile = t.fx.journalfile;
    int v2 = journalfile->mmap.fd;
    if(!journalfile->njfv2idx.indexed_as || v2 == -1) {
        fprintf(stderr, "ERROR: the published journal v2 is not indexed or has no fd\n");
        errors++;
        goto cleanup;
    }

    spinlock_tracked_lock(&journalfile->data_spinlock);
    journalfile->v2.flags &= ~JOURNALFILE_FLAG_IS_AVAILABLE;
    spinlock_tracked_unlock(&journalfile->data_spinlock);

    journalfile_close(journalfile, &t.fx.datafile);

    if(journalfile->njfv2idx.indexed_as || JudyLCount(t.fx.ctx.njfv2idx.JudyL, 0, -1, PJE0)) {
        fprintf(stderr, "ERROR: closing an unavailable journal v2 left it in the journal index\n");
        errors++;
    }
    if(journalfile->mmap.fd != -1 || fd_is_open(v2)) {
        fprintf(stderr, "ERROR: closing an unavailable journal v2 left its fd %d open\n", v2);
        errors++;
    }

cleanup:
    errors += jv2_one_metric_destroy(&t);
    return errors;
}

struct jv2_close_in_thread {
    struct jv2_journal_fixture *fx;
    bool done;
};

static void jv2_close_in_thread(void *ptr) {
    struct jv2_close_in_thread *c = ptr;
    journalfile_close(c->fx->journalfile, &c->fx->datafile);
    __atomic_store_n(&c->done, true, __ATOMIC_RELEASE);
}

// Closing an unavailable journal v2 that a reader still holds waits for the reader,
// then finishes once it releases: the v2 is never unmapped under a live reference.
static int mrg_jv2_close_unavailable_referenced_check(void) {
    int errors = 0;
    enum { TEST_FILENO = 18 };

    struct jv2_one_metric t = { 0 };
    if(!jv2_journal_fixture_init(&t.fx, TEST_FILENO))
        return 0;

    if(!jv2_one_metric_publish(&t)) {
        errors++;
        goto cleanup;
    }

    struct rrdengine_journalfile *journalfile = t.fx.journalfile;
    size_t data_size = 0;
    if(!journalfile_v2_data_acquire(journalfile, &data_size, 0, 0)) {
        fprintf(stderr, "ERROR: cannot acquire the published journal v2\n");
        errors++;
        goto cleanup;
    }

    spinlock_tracked_lock(&journalfile->data_spinlock);
    journalfile->v2.flags &= ~JOURNALFILE_FLAG_IS_AVAILABLE;
    spinlock_tracked_unlock(&journalfile->data_spinlock);

    struct jv2_close_in_thread c = { .fx = &t.fx };
    ND_THREAD *th = nd_thread_create("JV2CLOSE", NETDATA_THREAD_OPTION_DONT_LOG, jv2_close_in_thread, &c);
    if(!th) {
        fprintf(stderr, "ERROR: cannot start the closing thread\n");
        errors++;
        journalfile_v2_data_release(journalfile);
        goto cleanup;
    }

    // the close drops the index entry right before it waits for readers: once the entry
    // is gone the thread is in teardown, and our reference must keep it there
    bool in_teardown = false;
    for(int i = 0; i < 500 && !in_teardown && !__atomic_load_n(&c.done, __ATOMIC_ACQUIRE); i++) {
        rw_spinlock_read_lock(&t.fx.ctx.njfv2idx.spinlock);
        in_teardown = !journalfile->njfv2idx.indexed_as;
        rw_spinlock_read_unlock(&t.fx.ctx.njfv2idx.spinlock);

        if(!in_teardown)
            sleep_usec(10 * USEC_PER_MS);
    }
    if(!in_teardown) {
        fprintf(stderr, "ERROR: closing an unavailable journal v2 did not drop its index entry\n");
        errors++;
    }

    sleep_usec(100 * USEC_PER_MS);
    if(__atomic_load_n(&c.done, __ATOMIC_ACQUIRE)) {
        fprintf(stderr, "ERROR: an unavailable journal v2 was closed under a live reference\n");
        errors++;
    }

    journalfile_v2_data_release(journalfile);

    for(int i = 0; i < 1000 && !__atomic_load_n(&c.done, __ATOMIC_ACQUIRE); i++)
        sleep_usec(10 * USEC_PER_MS);

    if(!__atomic_load_n(&c.done, __ATOMIC_ACQUIRE)) {
        // the closing thread is stuck and still uses t and c on this stack frame:
        // returning would let it write into frames the next tests reuse, joining would hang
        fatal("closing an unavailable journal v2 did not finish after its reader released it");
    }
    nd_thread_join(th);

    if(journalfile->njfv2idx.indexed_as || JudyLCount(t.fx.ctx.njfv2idx.JudyL, 0, -1, PJE0)) {
        fprintf(stderr, "ERROR: closing a referenced unavailable journal v2 left it in the journal index\n");
        errors++;
    }

cleanup:
    errors += jv2_one_metric_destroy(&t);
    return errors;
}

static int mrg_jv2_rejected_journal_unittest(void) {
    fprintf(stderr, "\nTesting rejected journal v2 end states (mapping failure, v1 close, rebuild)...\n");
    int errors = mrg_jv2_close_owned_v1_check();
    errors += mrg_jv2_close_unavailable_indexed_check();
    errors += mrg_jv2_close_unavailable_referenced_check();
#ifndef NETDATA_INTERNAL_CHECKS
    errors += mrg_jv2_rejected_on_mapping_failure_check();
    errors += mrg_jv2_rebuild_with_unusable_v1_check();
    errors += mrg_jv2_query_mapping_failure_check();
#endif
    fprintf(stderr, "jv2 rejected journal test: %s\n", errors ? "FAILED" : "OK");
    return errors;
}

static int mrg_jv2_same_uuid_grouped_once_unittest(void) {
    // distinct start times: one group, both pages kept
    int errors = mrg_jv2_same_uuid_grouped_once_check(
        "distinct start times", 100, 300, 200, 400, 2, 0, 2, false);

    // Identical start times: the two pages of the same uuid collide inside the
    // group. Before this was handled, the second page hit
    // internal_fatal("Page is already in JudyL metric pages") and, with internal
    // checks off, still counted itself into mi->number_of_pages while never
    // entering the JudyL - which made the journal v2 writer discard the migration.
    //
    // The two pages are NOT interchangeable, so assert WHICH one survives: the one
    // covering more time.
    //
    // Both cases plant p_old first and p_new second, and the hot queue is walked in
    // insertion order, so the page VISITED first is always the same. What the two
    // cases swap is which page carries the larger end_time_s - that is what makes
    // them discriminating: a comparator degenerating to "first visited always wins"
    // fails one case, "last visited always wins" fails the other, and an inverted
    // comparison fails both.
    //
    // Swapping it also drives both sides of the extent bookkeeping, because the two
    // pages sit on DIFFERENT extent blocks and exactly one extent must be reported
    // either way. When the larger page comes second it REPLACES an already indexed
    // page, so the extent already created for the loser has to be dropped and the
    // survivors renumbered; when it comes first the loser is rejected before it ever
    // creates an extent.
    errors += mrg_jv2_same_uuid_grouped_once_check(
        "colliding start times, longer page second", 100, 100, 200, 400, 1, 400, 1, false);
    errors += mrg_jv2_same_uuid_grouped_once_check(
        "colliding start times, longer page first", 100, 100, 400, 200, 1, 400, 1, false);

    // Same collision, but the callback now reports success, so the indexer really
    // publishes the journal and has to dispose of the page it dropped. A dropped
    // page left hot would hold its DATAFILE_ACQUIRE_OPEN_CACHE reference forever
    // and its datafile could never be deleted.
    errors += mrg_jv2_same_uuid_grouped_once_check(
        "colliding start times, journal published", 100, 100, 200, 400, 1, 400, 1, true);

    return errors;
}

int mrg_read_promises_unittest(void) {
    int errors = 0;
#define READ_CHECK(condition, label) do { if(!(condition)) { \
    fprintf(stderr, "read promise failure: %s\n", label); errors++; } } while(0)
    MRG *mrg = mrg_create_for_unittest();
    MRG *saved = main_mrg;
    main_mrg = mrg;
    struct rrdengine_instance contexts[3] = {0};
    METRIC *metrics[RRD_STORAGE_TIERS] = {0};
    RRDENG_READ_PROMISE promises[RRD_STORAGE_TIERS] = {0};
    RRDENG_READ_TIER_SPAN spans[RRDENG_READ_MAX_SPANS];
    uint32_t count = 0;
    nd_uuid_t uuid;
    uuid_generate(uuid);
    for(uint32_t tier = 0; tier < 3; tier++) {
        rw_spinlock_init(&contexts[tier].njfv2idx.spinlock);
        spinlock_init(&contexts[tier].read_promises.lock);
        bool added = false;
        metrics[tier] = mrg_metric_add_and_acquire(mrg, (MRG_ENTRY){
            .uuid = &uuid, .section = (Word_t)&contexts[tier],
            .first_time_s = 100 - 10 * tier, .last_time_s = 120 + 10 * tier,
            .latest_update_every_s = 1 << tier,
        }, &added);
        READ_CHECK(metrics[tier] && added, "acquired tier metric");
    }
    if(!metrics[0] || !metrics[1] || !metrics[2]) goto cleanup;
    bool frozen = rrdeng_read_freeze_tier_spans(metrics, RRD_STORAGE_TIERS, promises, 85, 135, false, NULL, spans, &count);
    READ_CHECK(frozen, "all-tier freeze");
    if(!frozen) goto cleanup;
    READ_CHECK(count == 5, "coarse-fine-coarse spans");
    const RRDENG_READ_TIER_SPAN expected[] = {{85, 89, 2}, {90, 99, 1}, {100, 120, 0}, {121, 130, 1}, {131, 135, 2}};
    for(uint32_t i = 0; i < count && i < 5; i++)
        READ_CHECK(spans[i].first == expected[i].first && spans[i].last == expected[i].last &&
                   spans[i].tier == expected[i].tier, "frozen interval geometry");
    mrg_metric_set_first_time_s(mrg, metrics[0], 95);
    mrg_metric_set_clean_latest_time_s(mrg, metrics[0], 125);
    READ_CHECK(promises[0].first == 100 && promises[0].last == 120 &&
               rrdeng_read_promise_valid(&promises[0]), "growth preserves frozen coverage");
    mrg_metric_set_first_time_s(mrg, metrics[2], 81);
    READ_CHECK(rrdeng_read_promise_valid(&promises[2]), "unused prefix shrink does not expire");
    spinlock_lock(&contexts[2].read_promises.lock);
    rrdeng_read_expire_metric_unsafe(metrics[2], 91, 99);
    spinlock_unlock(&contexts[2].read_promises.lock);
    READ_CHECK(rrdeng_read_promise_valid(&promises[2]), "unused coarse interval does not expire");
    spinlock_lock(&contexts[2].read_promises.lock);
    rrdeng_read_expire_metric_unsafe(metrics[2], 133, 134);
    spinlock_unlock(&contexts[2].read_promises.lock);
    READ_CHECK(!rrdeng_read_promise_valid(&promises[2]) && rrdeng_read_promise_valid(&promises[1]),
               "required coarse interval expires only its metric");
    mrg_metric_set_clean_latest_time_s(mrg, metrics[0], 110);
    READ_CHECK(!rrdeng_read_promise_valid(&promises[0]), "required fine endpoint shrink expires");
    for(uint32_t tier = 0; tier < RRD_STORAGE_TIERS; tier++) rrdeng_read_unfreeze_metric(&promises[tier]);
    for(uint32_t tier = 0; tier < 3; tier++) READ_CHECK(!contexts[tier].read_promises.head, "promises drained");
    READ_CHECK(rrdeng_read_freeze_tier_spans(metrics, RRD_STORAGE_TIERS, promises, 300, 400, false, NULL, spans, &count) && !count,
               "initially absent coverage is empty");
    for(uint32_t tier = 0; tier < 3; tier++)
        READ_CHECK(!promises[tier].required_count && !contexts[tier].read_promises.head,
                   "empty coverage registers no promise");
    const time_t starts[] = {900, 660, 60}, ends[] = {1201, 1080, 1200};
    const uint32_t cadences[] = {1, 60, 3600};
    for(unsigned i = 0; i < 3; i++) {
        mrg_metric_set_first_time_s(mrg, metrics[i], starts[i]);
        mrg_metric_set_clean_latest_time_s(mrg, metrics[i], ends[i]);
        mrg_metric_set_update_every(mrg, metrics[i], cadences[i]);
    }
    const struct {
        const char *description;
        time_t first, last;
        uint32_t ceiling;
        bool fine_tail;
        uint32_t span_count;
        RRDENG_READ_TIER_SPAN spans[3];
    } cases[] = {
        {"birth on a minute boundary", 600, 1080, 60, false, 1, {{660, 1080, 1}}},
        {"publication can still occur at the next collection", 900, 1200, 60, false, 1, {{900, 1080, 1}}},
        {"coarse coverage ended too early", 900, 1201, 60, false, 1, {{900, 1201, 0}}},
        {"finer ceiling", 900, 1200, 1, false, 1, {{900, 1200, 0}}},
        {"older retention and a published window", 300, 1200, 60, false, 2, {{300, 600, 2}, {660, 1080, 1}}},
        {"older retention and fresh selector tail", 300, 1200, 60, true, 3, {{300, 600, 2}, {660, 1080, 1}, {1081, 1200, 0}}},
    };
    for(size_t c = 0; c < sizeof(cases) / sizeof(cases[0]); c++) {
        RRDENG_READ_RESOLUTION rule = { .max_cadence = cases[c].ceiling, .last_evaluation = cases[c].last,
                                        .fine_tail = cases[c].fine_tail };
        bool ok = rrdeng_read_freeze_tier_spans(metrics, 3, promises, cases[c].first, cases[c].last, false, &rule, spans, &count);
        READ_CHECK(ok && count == cases[c].span_count, cases[c].description);
        for(uint32_t i = 0; i < count && i < cases[c].span_count; i++) {
            const RRDENG_READ_TIER_SPAN expected_span = cases[c].spans[i];
            READ_CHECK(spans[i].first == expected_span.first && spans[i].last == expected_span.last &&
                       spans[i].tier == expected_span.tier, cases[c].description);
            const RRDENG_READ_PROMISE *p = &promises[expected_span.tier];
            READ_CHECK(p->required_count == 1 && p->required[0].first == expected_span.first &&
                       p->required[0].last == expected_span.last, cases[c].description);
        }
        for(unsigned i = 0; i < 3; i++) rrdeng_read_unfreeze_metric(&promises[i]);
    }

    RRDENG_READ_RESOLUTION selector_age = {.max_cadence = 60, .last_evaluation = 1003,
                                           .fine_tail = true, .implicit_lookback_at = 1003};
    bool covered = rrdeng_read_freeze_tier_spans(metrics, 3, promises, 995, 1003, false, &selector_age, spans, &count);
    READ_CHECK(covered && count == 1 && spans[0].tier == 1 && spans[0].first == 944 &&
               spans[0].last == 1003 && promises[1].required[0].first == 944,
               "implicit lookback reserves a full interval at the first evaluation");
    for(unsigned i = 0; i < 3; i++) rrdeng_read_unfreeze_metric(&promises[i]);
    for(time_t first_fine = 900; first_fine <= 901; first_fine++) {
        mrg_metric_set_first_time_s(mrg, metrics[0], first_fine);
        bool ok = rrdeng_read_freeze_tier_spans(metrics, 3, promises, 300, 1200, true, NULL, spans, &count);
        READ_CHECK(ok && count == 3 && spans[0].counter_boundary_s == 0 && spans[1].last == first_fine - 1 &&
                   spans[1].counter_boundary_s == (first_fine == 900) && spans[2].first == first_fine &&
                   promises[1].required[0].last == 900,
                   "only a crossing minute endpoint extends the counter promise; fine input remains available");
        for(unsigned i = 0; i < 3; i++) rrdeng_read_unfreeze_metric(&promises[i]);
    }
    mrg_metric_set_first_time_s(mrg, metrics[0], 300);
    RRDENG_READ_RESOLUTION recent = {.max_cadence = 60, .last_evaluation = 1200};
    bool ok = rrdeng_read_freeze_tier_spans(metrics, 3, promises, 300, 1200, false, &recent, spans, &count);
    READ_CHECK(ok && count == 2 &&
               spans[0].tier == 0 && spans[0].first == 300 && spans[0].last == 600 &&
               spans[1].tier == 1 && spans[1].first == 660 && spans[1].last == 1080,
               "fine history before the first selected bucket is preserved");
cleanup:
    for(uint32_t tier = 0; tier < RRD_STORAGE_TIERS; tier++) rrdeng_read_unfreeze_metric(&promises[tier]);
    for(uint32_t tier = 0; tier < 3; tier++) {
        if(metrics[tier]) mrg_metric_release(mrg, metrics[tier]);
#ifdef SPINLOCK_IMPL_WITH_MUTEX
        netdata_mutex_destroy(&contexts[tier].read_promises.lock.inner);
#endif
    }
    READ_CHECK(!mrg_destroy(mrg), "all metric references released");
    main_mrg = saved;
#undef READ_CHECK
    fprintf(stderr, "read promise checks: %d failures\n", errors);
    return errors;
}

int mrg_unittest(void) {
    int errors = dbengine_accounting_helpers_unittest();
    errors += mrg_read_promises_unittest();
    errors += mrg_destroy_referenced_metric_unittest();
    errors += mrg_stale_peeked_id_unittest();
    errors += mrg_stale_metric_pointer_unittest();
    errors += mrg_page_key_not_reused_unittest();
    errors += mrg_jv2_stale_metric_not_dereferenced_unittest();
    errors += mrg_jv2_same_uuid_grouped_once_unittest();
    errors += mrg_jv2_real_writer_unittest();
    errors += mrg_jv2_samples_section_unittest();
    errors += mrg_jv2_rejected_journal_unittest();
    errors += mrg_uuid_lookup_delete_race_unittest();

    // Use mrg_create_for_unittest to avoid pre-loaded metrics that block deletion
    MRG *mrg = mrg_create_for_unittest();
    errors += mrg_allocation_alignment_unittest(mrg);

#ifndef NETDATA_INTERNAL_CHECKS
    errors += mrg_metrics_delete_underflow_unittest(mrg);
#endif
    errors += mrg_entries_acquired_counter_unittest(mrg);

    if(errors) {
        mrg_destroy(mrg);
        return errors;
    }

    METRIC *m1_t0, *m2_t0, *m3_t0, *m4_t0;
    METRIC *m1_t1, *m2_t1, *m3_t1, *m4_t1;
    bool ret;

    nd_uuid_t test_uuid;
    uuid_generate(test_uuid);
    MRG_ENTRY entry = {
        .uuid = &test_uuid,
        .section = (Word_t)&test_ctx_0,
        .first_time_s = 2,
        .last_time_s = 3,
        .latest_update_every_s = 4,
    };
    m1_t0 = mrg_metric_add_and_acquire(mrg, entry, &ret);
    if(!ret)
        fatal("DBENGINE METRIC: failed to add metric");

    // add the same metric again
    m2_t0 = mrg_metric_add_and_acquire(mrg, entry, &ret);
    if(m2_t0 != m1_t0)
        fatal("DBENGINE METRIC: adding the same metric twice, does not return the same pointer");
    if(ret)
        fatal("DBENGINE METRIC: managed to add the same metric twice");

    m3_t0 = mrg_metric_get_and_acquire_by_uuid(mrg, entry.uuid, entry.section);
    if(m3_t0 != m1_t0)
        fatal("DBENGINE METRIC: cannot find the metric added");

    // add the same metric again
    m4_t0 = mrg_metric_add_and_acquire(mrg, entry, &ret);
    if(m4_t0 != m1_t0)
        fatal("DBENGINE METRIC: adding the same metric twice, does not return the same pointer");
    if(ret)
        fatal("DBENGINE METRIC: managed to add the same metric twice");

    // add the same metric in another section
    entry.section = (Word_t)&test_ctx_1;
    m1_t1 = mrg_metric_add_and_acquire(mrg, entry, &ret);
    if(!ret)
        fatal("DBENGINE METRIC: failed to add metric in section %zu", (size_t)entry.section);

    // add the same metric again
    m2_t1 = mrg_metric_add_and_acquire(mrg, entry, &ret);
    if(m2_t1 != m1_t1)
        fatal("DBENGINE METRIC: adding the same metric twice (section %zu), does not return the same pointer", (size_t)entry.section);
    if(ret)
        fatal("DBENGINE METRIC: managed to add the same metric twice in (section 0)");

    m3_t1 = mrg_metric_get_and_acquire_by_uuid(mrg, entry.uuid, entry.section);
    if(m3_t1 != m1_t1)
        fatal("DBENGINE METRIC: cannot find the metric added (section %zu)", (size_t)entry.section);

    // add the same metric again in section 1
    m4_t1 = mrg_metric_add_and_acquire(mrg, entry, &ret);
    if(m4_t1 != m1_t1)
        fatal("DBENGINE METRIC: adding the same metric twice (section %zu), does not return the same pointer", (size_t)entry.section);
    if(ret)
        fatal("DBENGINE METRIC: managed to add the same metric twice in (section %zu)", (size_t)entry.section);

    // Release all references to these initial test metrics
    mrg_metric_release(mrg, m2_t0);
    mrg_metric_release(mrg, m3_t0);
    mrg_metric_release(mrg, m4_t0);
    mrg_metric_release(mrg, m1_t0);

    mrg_metric_release(mrg, m2_t1);
    mrg_metric_release(mrg, m3_t1);
    mrg_metric_release(mrg, m4_t1);
    mrg_metric_release(mrg, m1_t1);

    size_t entries = 100000;  // Reduced from 1M to make deletion test feasible
    size_t threads = _countof(mrg->index) / 3 + 1;
    size_t tiers = 3;
    size_t run_for_secs = 5;
    fprintf(stderr, "preparing stress test of %zu entries...\n", entries);
    struct mrg_stress t = {
        .mrg = mrg,
        .entries = entries,
        .array = callocz(entries, sizeof(struct mrg_stress_entry)),
    };

    time_t now = max_acceptable_collected_time();
    for(size_t i = 0; i < entries ;i++) {
        uuid_generate_random(t.array[i].uuid);
        t.array[i].after = now / 3;
        t.array[i].before = now / 2;
    }
    fprintf(stderr, "stress test is populating MRG with 3 tiers...\n");
    for(size_t i = 0; i < entries ;i++) {
        struct mrg_stress_entry *e = &t.array[i];
        for(size_t tier = 1; tier <= tiers ;tier++) {
            mrg_update_metric_retention_and_granularity_by_uuid(
                mrg, (Word_t)&test_ctx_tier[tier],
                &e->uuid,
                e->after,
                e->before,
                1,
                e->before);
        }
    }
    fprintf(stderr, "stress test ready to run...\n");

    usec_t started_ut = now_monotonic_usec();

    ND_THREAD *th[threads];
    for(size_t i = 0; i < threads ; i++) {
        char buf[15 + 1];
        snprintfz(buf, sizeof(buf) - 1, "TH[%zu]", i);
        th[i] = nd_thread_create(buf, NETDATA_THREAD_OPTION_DONT_LOG, mrg_stress, &t);
    }

    sleep_usec(run_for_secs * USEC_PER_SEC);
    __atomic_store_n(&t.stop, true, __ATOMIC_RELAXED);

    for(size_t i = 0; i < threads ; i++)
        nd_thread_signal_cancel(th[i]);

    for(size_t i = 0; i < threads ; i++)
        nd_thread_join(th[i]);

    usec_t ended_ut = now_monotonic_usec();

    struct mrg_statistics stats;
    mrg_get_statistics(mrg, &stats);

    fprintf(stderr, "DBENGINE METRIC: did %zu additions, %zu duplicate additions, "
                     "%zu deletions, %zu wrong deletions, "
                     "%zu successful searches, %zu wrong searches, "
                     "in %"PRIu64" usecs\n",
                     stats.additions, stats.additions_duplicate,
                     stats.deletions, stats.delete_misses,
                     stats.search_hits, stats.search_misses,
                     ended_ut - started_ut);

    fprintf(stderr, "DBENGINE METRIC: updates performance: %0.2fk/sec total, %0.2fk/sec/thread\n",
                     (double)t.updates / (double)((ended_ut - started_ut) / USEC_PER_SEC) / 1000.0,
                     (double)t.updates / (double)((ended_ut - started_ut) / USEC_PER_SEC) / 1000.0 / threads);

    fprintf(stderr, "DBENGINE METRIC: addition rate: %0.2fk/sec, search rate: %0.2fk/sec, deletion rate: %zu/%zu attempted\n",
                     (double)stats.additions / (double)((ended_ut - started_ut) / USEC_PER_SEC) / 1000.0,
                     (double)(stats.search_hits + stats.search_misses) / (double)((ended_ut - started_ut) / USEC_PER_SEC) / 1000.0,
                     stats.deletions, stats.deletions + stats.delete_misses);

    // Phase 3: Measure final statistics
    struct mrg_statistics final_stats;
    mrg_get_statistics(mrg, &final_stats);
    fprintf(stderr, "DBENGINE METRIC: final MRG state - %zu entries, %zd acquired\n",
                     final_stats.entries, final_stats.entries_acquired);

    freez(t.array);

    // Destroy MRG (will handle cleanup of any remaining metrics)
    size_t leaked = mrg_destroy(mrg);
    if(leaked > 0) {
        fprintf(stderr, "DBENGINE METRIC: warning - %zu metrics still referenced during destroy\n", leaked);
    } else {
        fprintf(stderr, "DBENGINE METRIC: all metrics properly cleaned up\n");
    }

    fprintf(stderr, "DBENGINE METRIC: all tests passed!\n");

    return 0;
}

// ============================================================================
// MRG Retention Benchmark
// ============================================================================

#define MRG_BENCH_MAX_THREADS 64
#define MRG_BENCH_TEST_DURATION_SEC 1
#define MRG_BENCH_STOP_SIGNAL UINT64_MAX
#define MRG_BENCH_MAX_CONFIGS 12

typedef struct {
    uint64_t operations;
    uint64_t violations;        // consistency check failures
    usec_t test_time;
    volatile int ready;
} mrg_bench_thread_stats_t;

typedef struct {
    netdata_cond_t cond;
    netdata_mutex_t cond_mutex;
    uint64_t run_flag;  // accessed by multiple threads via __atomic builtins
} mrg_bench_thread_control_t;

typedef enum {
    MRG_BENCH_READER,
    MRG_BENCH_WRITER
} mrg_bench_thread_type_t;

typedef struct {
    int thread_id;
    mrg_bench_thread_type_t type;
    MRG *mrg;
    METRIC *metric;
    mrg_bench_thread_stats_t *stats;
    mrg_bench_thread_control_t *control;
    ND_THREAD *thread;
} mrg_bench_thread_context_t;

typedef struct {
    double reader_ops_per_sec[MRG_BENCH_MAX_CONFIGS];
    double writer_ops_per_sec[MRG_BENCH_MAX_CONFIGS];
    uint64_t total_violations[MRG_BENCH_MAX_CONFIGS];
    int readers[MRG_BENCH_MAX_CONFIGS];
    int writers[MRG_BENCH_MAX_CONFIGS];
    int config_count;
} mrg_bench_summary_stats_t;

static void mrg_bench_wait_for_start(netdata_cond_t *cond, netdata_mutex_t *mutex, uint64_t *flag) {
    netdata_mutex_lock(mutex);
    while (__atomic_load_n(flag, __ATOMIC_RELAXED) == 0)
        netdata_cond_wait(cond, mutex);
    netdata_mutex_unlock(mutex);
}

static void mrg_bench_thread(void *arg) {
    mrg_bench_thread_context_t *ctx = (mrg_bench_thread_context_t *)arg;
    mrg_bench_thread_control_t *tc = ctx->control;
    MRG *mrg = ctx->mrg;
    METRIC *metric = ctx->metric;

    while(1) {
        mrg_bench_wait_for_start(&tc->cond, &tc->cond_mutex, &tc->run_flag);

        if(__atomic_load_n(&tc->run_flag, __ATOMIC_RELAXED) == MRG_BENCH_STOP_SIGNAL)
            break;

        usec_t start = now_monotonic_high_precision_usec();
        uint64_t operations = 0;
        uint64_t violations = 0;

        if(ctx->type == MRG_BENCH_WRITER) {
            // Writer: expand retention with incrementing timestamps
            time_t seq = 1000;
            while(__atomic_load_n(&tc->run_flag, __ATOMIC_RELAXED)) {
                seq++;
                // Expand retention with incrementing first and last time
                mrg_metric_expand_retention(mrg, metric, seq - 100, seq, 10);
                operations++;
            }
        }
        else {
            // Reader: read retention and check consistency invariant
            while(__atomic_load_n(&tc->run_flag, __ATOMIC_RELAXED)) {
                time_t first_time_s, last_time_s;
                uint32_t update_every_s;
                mrg_metric_get_retention(mrg, metric, &first_time_s, &last_time_s, &update_every_s);

                // Consistency check: first_time_s <= last_time_s
                if(unlikely(first_time_s > 0 && last_time_s > 0 && first_time_s > last_time_s))
                    violations++;

                operations++;
            }
        }

        usec_t test_time = now_monotonic_high_precision_usec() - start;
        __atomic_store_n(&ctx->stats[ctx->thread_id].test_time, test_time, __ATOMIC_RELEASE);
        __atomic_store_n(&ctx->stats[ctx->thread_id].operations, operations, __ATOMIC_RELEASE);
        __atomic_store_n(&ctx->stats[ctx->thread_id].violations, violations, __ATOMIC_RELEASE);
        __atomic_store_n(&ctx->stats[ctx->thread_id].ready, 1, __ATOMIC_RELEASE);
    }
}

static void mrg_bench_print_thread_stats(const char *test_name, int readers, int writers,
                                          mrg_bench_thread_context_t *contexts,
                                          mrg_bench_thread_stats_t *stats,
                                          mrg_bench_summary_stats_t *summary, int config_idx) {
    fprintf(stderr, "\n%-20s (readers: %d, writers: %d)\n", test_name, readers, writers);
    fprintf(stderr, "%4s %8s %12s %12s %12s %12s\n",
            "THR", "TYPE", "OPS", "OPS/SEC", "VIOLATIONS", "TIME (ms)");

    double reader_ops_per_sec = 0;
    double writer_ops_per_sec = 0;
    uint64_t total_violations = 0;

    for(int i = 0; i < readers + writers; i++) {
        uint64_t ops = __atomic_load_n(&stats[i].operations, __ATOMIC_RELAXED);
        uint64_t viol = __atomic_load_n(&stats[i].violations, __ATOMIC_RELAXED);
        usec_t time = __atomic_load_n(&stats[i].test_time, __ATOMIC_RELAXED);
        double ops_per_sec = time > 0 ? (double)ops * USEC_PER_SEC / time : 0.0;

        fprintf(stderr, "%4d %8s %12"PRIu64" %12.0f %12"PRIu64" %12.2f\n",
                i,
                contexts[i].type == MRG_BENCH_READER ? "READER" : "WRITER",
                ops, ops_per_sec, viol, (double)time / 1000.0);

        total_violations += viol;

        if(contexts[i].type == MRG_BENCH_READER)
            reader_ops_per_sec += ops_per_sec;
        else
            writer_ops_per_sec += ops_per_sec;
    }

    if(total_violations > 0) {
        fprintf(stderr, "\nFATAL ERROR: Detected %"PRIu64" consistency violations (torn reads)!\n",
                total_violations);
        fflush(stderr);
        _exit(1);
    }

    summary->reader_ops_per_sec[config_idx] = reader_ops_per_sec;
    summary->writer_ops_per_sec[config_idx] = writer_ops_per_sec;
    summary->total_violations[config_idx] = total_violations;
    summary->readers[config_idx] = readers;
    summary->writers[config_idx] = writers;
}

static void mrg_bench_run_test(const char *name, int readers, int writers,
                                mrg_bench_thread_context_t *contexts,
                                mrg_bench_thread_stats_t *stats,
                                mrg_bench_thread_control_t *controls,
                                mrg_bench_summary_stats_t *summary, int config_idx) {
    int total_threads = readers + writers;

    fprintf(stderr, "\nRunning test: %s with %d readers and %d writers...\n",
            name, readers, writers);

    // Reset
    memset(stats, 0, total_threads * sizeof(mrg_bench_thread_stats_t));

    // Signal threads to start
    for(int i = 0; i < total_threads; i++) {
        netdata_mutex_lock(&controls[i].cond_mutex);
        __atomic_store_n(&controls[i].run_flag, 1, __ATOMIC_RELAXED);
        netdata_cond_signal(&controls[i].cond);
        netdata_mutex_unlock(&controls[i].cond_mutex);
    }

    sleep_usec(MRG_BENCH_TEST_DURATION_SEC * USEC_PER_SEC);

    // Signal stop
    for(int i = 0; i < total_threads; i++)
        __atomic_store_n(&controls[i].run_flag, 0, __ATOMIC_RELEASE);

    // Wait for results
    for(int i = 0; i < total_threads; i++) {
        while(!__atomic_load_n(&stats[i].ready, __ATOMIC_ACQUIRE))
            sleep_usec(10);
    }

    mrg_bench_print_thread_stats(name, readers, writers, contexts, stats, summary, config_idx);
}

static void mrg_bench_print_summary(const mrg_bench_summary_stats_t *summary) {
    fprintf(stderr, "\n=== MRG Retention Benchmark Summary (Million ops/sec) ===\n\n");
    fprintf(stderr, "%-8s %-8s %16s %16s\n",
            "Readers", "Writers", "Reader Ops/s", "Writer Ops/s");
    fprintf(stderr, "----------------------------------------------------------------------\n");

    for(int config = 0; config < summary->config_count; config++) {
        double reader_ops = summary->reader_ops_per_sec[config];
        double writer_ops = summary->writer_ops_per_sec[config];

        fprintf(stderr, "%-8d %-8d %16.2f %16.2f\n",
                summary->readers[config],
                summary->writers[config],
                reader_ops / 1000000.0,
                writer_ops / 1000000.0);
    }
    fprintf(stderr, "\n");
}

int mrg_retention_benchmark(void) {
    mrg_bench_summary_stats_t summary = {0};

    // Use mrg_create_for_unittest() to avoid loading from database
    MRG *mrg = mrg_create_for_unittest();
    nd_uuid_t test_uuid;
    uuid_generate(test_uuid);

    MRG_ENTRY entry = {
        .uuid = &test_uuid,
        .section = (Word_t)&test_ctx_0,
        .first_time_s = 1000,
        .last_time_s = 2000,
        .latest_update_every_s = 10,
    };
    bool added;
    METRIC *metric = mrg_metric_add_and_acquire(mrg, entry, &added);

    if(!added) {
        fatal("DBENGINE METRIC: failed to add metric for benchmark");
    }

    mrg_bench_thread_stats_t stats[MRG_BENCH_MAX_THREADS];
    mrg_bench_thread_control_t controls[MRG_BENCH_MAX_THREADS];
    mrg_bench_thread_context_t contexts[MRG_BENCH_MAX_THREADS];

    fprintf(stderr, "\nStarting MRG retention benchmark...\n");
    fprintf(stderr, "Creating threads...\n");

    // Initialize per-thread controls
    for(int i = 0; i < MRG_BENCH_MAX_THREADS; i++) {
        netdata_cond_init(&controls[i].cond);
        netdata_mutex_init(&controls[i].cond_mutex);
        __atomic_store_n(&controls[i].run_flag, 0, __ATOMIC_RELAXED);
    }

    // Create threads
    for(int i = 0; i < MRG_BENCH_MAX_THREADS; i++) {
        char thr_name[32];
        snprintf(thr_name, sizeof(thr_name), "mrgbench%d", i);

        contexts[i] = (mrg_bench_thread_context_t){
            .thread_id = i,
            .type = MRG_BENCH_READER,
            .mrg = mrg,
            .metric = metric,
            .stats = stats,
            .control = &controls[i],
        };
        contexts[i].thread =
            nd_thread_create(thr_name, NETDATA_THREAD_OPTION_DONT_LOG, mrg_bench_thread, &contexts[i]);
    }

    // Test configurations: [readers, writers]
    int configs[][2] = {
        {1, 0},   // Single reader (no contention baseline)
        {0, 1},   // Single writer (write throughput baseline)
        {1, 1},   // 1 reader + 1 writer
        {2, 1},   // 2 readers + 1 writer (typical seqlock sweet spot)
        {4, 1},   // 4 readers + 1 writer
        {8, 1},   // 8 readers + 1 writer (high read contention)
        {16, 1},  // 16 readers + 1 writer
    };

    const int num_configs = sizeof(configs) / sizeof(configs[0]);
    summary.config_count = num_configs;

    // Warm up
    sleep_usec(100000);

    for(int i = 0; i < num_configs; i++) {
        int readers = configs[i][0];
        int writers = configs[i][1];
        int total = readers + writers;

        // Assign reader/writer roles
        int thread_idx = 0;
        for(int r = 0; r < readers; r++) {
            contexts[thread_idx].type = MRG_BENCH_READER;
            thread_idx++;
        }
        for(int w = 0; w < writers; w++) {
            contexts[thread_idx].type = MRG_BENCH_WRITER;
            thread_idx++;
        }

        // Reset roles for unused threads
        for(int j = total; j < MRG_BENCH_MAX_THREADS; j++) {
            contexts[j].type = MRG_BENCH_READER;
        }

        char test_name[64];
        snprintf(test_name, sizeof(test_name), "mrg_retention %dR/%dW", readers, writers);
        mrg_bench_run_test(test_name, readers, writers, contexts, stats, controls, &summary, i);
    }

    mrg_bench_print_summary(&summary);

    // Stop all threads
    fprintf(stderr, "Stopping threads...\n");
    for(int i = 0; i < MRG_BENCH_MAX_THREADS; i++) {
        netdata_mutex_lock(&controls[i].cond_mutex);
        __atomic_store_n(&controls[i].run_flag, MRG_BENCH_STOP_SIGNAL, __ATOMIC_RELAXED);
        netdata_cond_signal(&controls[i].cond);
        netdata_mutex_unlock(&controls[i].cond_mutex);
    }

    fprintf(stderr, "Waiting for threads to exit...\n");
    for(int i = 0; i < MRG_BENCH_MAX_THREADS; i++) {
        nd_thread_join(contexts[i].thread);
    }

    // Cleanup
    for(int i = 0; i < MRG_BENCH_MAX_THREADS; i++) {
        netdata_cond_destroy(&controls[i].cond);
        netdata_mutex_destroy(&controls[i].cond_mutex);
    }

    mrg_metric_release(mrg, metric);
    mrg_destroy(mrg);

    fprintf(stderr, "All benchmark tests passed.\n");
    return 0;
}

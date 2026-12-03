// SPDX-License-Identifier: GPL-3.0-or-later

#include "database/rrd.h"
#include "database/rrddim-collection.h"
#include "daemon/unit_test_bridge.h"

#ifdef ENABLE_DBENGINE

#define CHARTS 64 // the most charts the region test uses
#define DIMS 16 // region_charts * DIMS dimensions
#define REGIONS 11
#define POINTS_PER_REGION 16384
static const int REGION_UPDATE_EVERY[REGIONS] = {1, 15, 3, 20, 2, 6, 30, 12, 5, 4, 10};

// how many of the CHARTS the region test uses: fewer in -W unittest, all of them in -W dbenginetest
static size_t region_charts = CHARTS;

#define START_TIMESTAMP MAX(2 * API_RELATIVE_TIME_MAX, 200000000)

static time_t region_start_time(time_t previous_region_end_time, time_t update_every) {
    // leave a small gap between regions
    // but keep them close together, so that cross-region queries will be fast

    time_t rc = previous_region_end_time + update_every;
    rc += update_every - (rc % update_every);
    rc += update_every;
    return rc;
}

static inline collected_number point_value_get(size_t region, size_t chart, size_t dim, size_t point) {
    // calculate the value to be stored for each point in the database

    collected_number r = (collected_number)region;
    collected_number c = (collected_number)chart;
    collected_number d = (collected_number)dim;
    collected_number p = (collected_number)point;

    return (r * CHARTS * DIMS * POINTS_PER_REGION +
            c * DIMS * POINTS_PER_REGION +
            d * POINTS_PER_REGION +
            p) % 10000000;
}

static inline void storage_point_check(size_t region, size_t chart, size_t dim, size_t point, time_t now, time_t update_every, STORAGE_POINT sp, size_t *value_errors, size_t *time_errors, size_t *update_every_errors) {
    // check the supplied STORAGE_POINT retrieved from the database
    // against the computed timestamp, update_every and expected value

    if(storage_point_is_gap(sp)) sp.min = sp.max = sp.sum = NAN;

    collected_number expected = point_value_get(region, chart, dim, point);

    if(roundndd(expected) != roundndd(sp.sum)) {
        if(*value_errors < DIMS * 2) {
            fprintf(stderr, " >>> DBENGINE: VALUE DOES NOT MATCH: "
                            "region %zu, chart %zu, dimension %zu, point %zu, time %" PRId64 ": "
                            "expected %lld, found %f\n",
                    region, chart, dim, point, (int64_t)now, expected, sp.sum);
        }

        (*value_errors)++;
    }

    if(sp.start_time_s > now || sp.end_time_s < now) {
        if(*time_errors < DIMS * 2) {
            fprintf(stderr, " >>> DBENGINE: TIMESTAMP DOES NOT MATCH: "
                            "region %zu, chart %zu, dimension %zu, point %zu, timestamp %" PRId64 ": "
                            "expected %" PRId64 ", found %" PRId64 " - %" PRId64 "\n",
                    region, chart, dim, point, (int64_t)now, (int64_t)now, (int64_t)sp.start_time_s, (int64_t)sp.end_time_s);
        }

        (*time_errors)++;
    }

    if(update_every != sp.end_time_s - sp.start_time_s) {
        if(*update_every_errors < DIMS * 2) {
            fprintf(stderr, " >>> DBENGINE: UPDATE EVERY DOES NOT MATCH: "
                            "region %zu, chart %zu, dimension %zu, point %zu, timestamp %" PRId64 ": "
                            "expected %" PRId64 ", found %" PRId64 "\n",
                    region, chart, dim, point, (int64_t)now, (int64_t)update_every, (int64_t)(sp.end_time_s - sp.start_time_s));
        }

        (*update_every_errors)++;
    }
}

static inline void rrddim_set_by_pointer_fake_time(RRDDIM *rd, collected_number value, time_t now) {
    rd->collector.last_collected_time.tv_sec = now;
    rd->collector.last_collected_time.tv_usec = 0;
    rrddim_set_collected_int(rd, value);
    rrddim_set_updated(rd);

    rd->collector.counter++;

    rrddim_update_collected_max_from_int(rd, value);
}

static RRDHOST *dbengine_rrdhost_find_or_create(char *name) {
    /* We don't want to drop metrics when generating load,
     * we prefer to block data generation itself */

    SYSTEM_TZ tz = system_tz_get();
    RRDHOST *host = rrdhost_find_or_create(
        name,
        name,
        name,
        os_type,
        tz.timezone,
        tz.abbrev_timezone,
        tz.utc_offset,
        program_name,
        NETDATA_VERSION,
        nd_profile.update_every,
        default_rrd_history_entries,
        RRD_DB_MODE_DBENGINE,
        health_plugin_enabled(),
        stream_send.enabled,
        stream_send.parents.destination,
        stream_send.api_key,
        stream_send.send_charts_matching,
        stream_receive.replication.enabled,
        stream_receive.replication.period,
        stream_receive.replication.step,
        NULL,
        0
        );
    system_tz_free(&tz);

    // nothing removes hosts while these tests run
    if (host)
        rrdhost_pin_release(host);

    return host;
}

static void test_dbengine_create_charts(RRDHOST *host, RRDSET *st[CHARTS], RRDDIM *rd[CHARTS][DIMS],
                                        int update_every) {
    fprintf(stderr, "DBENGINE Creating Test Charts...\n");

    size_t i, j;
    char name[101];

    for (i = 0 ; i < region_charts ; ++i) {
        snprintfz(name, sizeof(name) - 1, "dbengine-chart-%zu", i);

        // create the chart
        st[i] = rrdset_create(host, "netdata", name, name, "netdata", NULL, "Unit Testing", "a value", "unittest",
                              NULL, 1, update_every, RRDSET_TYPE_LINE);
        rrdset_flag_set(st[i], RRDSET_FLAG_STORE_FIRST);
        for (j = 0 ; j < DIMS ; ++j) {
            snprintfz(name, sizeof(name) - 1, "dim-%zu", j);

            rd[i][j] = rrddim_add(st[i], name, NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }
    }

    // Initialize DB with the very first entries
    for (i = 0 ; i < region_charts ; ++i) {
        for (j = 0 ; j < DIMS ; ++j) {
            rd[i][j]->collector.last_collected_time.tv_sec =
                st[i]->last_collected_time.tv_sec = st[i]->last_updated.tv_sec = START_TIMESTAMP - 1;
            rd[i][j]->collector.last_collected_time.tv_usec =
                st[i]->last_collected_time.tv_usec = st[i]->last_updated.tv_usec = 0;
        }
    }
    for (i = 0 ; i < region_charts ; ++i) {
        st[i]->usec_since_last_update = USEC_PER_SEC;

        for (j = 0; j < DIMS; ++j) {
            rrddim_set_by_pointer_fake_time(rd[i][j], 69, START_TIMESTAMP); // set first value to 69
        }

        struct timeval now;
        now_realtime_timeval(&now);
        rrdset_timed_done(st[i], now, false);
    }
    // Flush pages for subsequent real values
    for (i = 0 ; i < region_charts ; ++i) {
        for (j = 0; j < DIMS; ++j) {
            rrdeng_store_metric_flush_current_page((rd[i][j])->tiers[0].sch);
        }
    }
}

static time_t test_dbengine_create_metrics(
    RRDSET *st[CHARTS],
    RRDDIM *rd[CHARTS][DIMS],
    size_t current_region,
    time_t time_start) {

    time_t update_every = REGION_UPDATE_EVERY[current_region];
    fprintf(stderr, "DBENGINE Single Region Write  to "
                    "region %zu, from %" PRId64 " to %" PRId64 ", with update every %" PRId64 "...\n",
            current_region, (int64_t)time_start, (int64_t)(time_start + POINTS_PER_REGION * update_every), (int64_t)update_every);

    // for the database to save the metrics at the right time, we need to set
    // the last data collection time to be just before the first data collection.
    time_t time_now = time_start;
    for (size_t c = 0 ; c < region_charts ; ++c) {
        for (size_t d = 0 ; d < DIMS ; ++d) {
            storage_engine_store_change_collection_frequency(rd[c][d]->tiers[0].sch, (uint32_t)update_every);

            // setting these timestamps, to the data collection time, prevents interpolation
            // during data collection, so that our value will be written as-is to the
            // database.

            rd[c][d]->collector.last_collected_time.tv_sec =
                st[c]->last_collected_time.tv_sec = st[c]->last_updated.tv_sec = time_now;

            rd[c][d]->collector.last_collected_time.tv_usec =
                st[c]->last_collected_time.tv_usec = st[c]->last_updated.tv_usec = 0;
        }
    }

    // set the samples to the database
    for (size_t p = 0; p < POINTS_PER_REGION ; ++p) {
        for (size_t c = 0 ; c < region_charts ; ++c) {
            st[c]->usec_since_last_update = USEC_PER_SEC * update_every;

            for (size_t d = 0; d < DIMS; ++d)
                rrddim_set_by_pointer_fake_time(rd[c][d], point_value_get(current_region, c, d, p), time_now);

            rrdset_timed_done(st[c], (struct timeval){ .tv_sec = time_now, .tv_usec = 0 }, false);
        }

        time_now += update_every;
    }

    return time_now;
}

// Checks the metric data for the given region, returns number of errors
static size_t test_dbengine_check_metrics(
    RRDSET *st[CHARTS] __maybe_unused,
    RRDDIM *rd[CHARTS][DIMS],
    size_t current_region,
    time_t time_start,
    time_t time_end) {

    time_t update_every = REGION_UPDATE_EVERY[current_region];
    fprintf(stderr, "DBENGINE Single Region Read from "
                    "region %zu, from %" PRId64 " to %" PRId64 ", with update every %" PRId64 "...\n",
            current_region, (int64_t)time_start, (int64_t)time_end, (int64_t)update_every);

    // initialize all queries
    struct storage_engine_query_handle handles[CHARTS * DIMS] = { 0 };
    for (size_t c = 0 ; c < region_charts ; ++c) {
        for (size_t d = 0; d < DIMS; ++d) {
            storage_engine_query_init(rd[c][d]->tiers[0].seb,
                                      rd[c][d]->tiers[0].smh,
                                      &handles[c * DIMS + d],
                                      time_start,
                                      time_end,
                                      STORAGE_PRIORITY_NORMAL);
        }
    }

    // check the stored samples
    size_t value_errors = 0, time_errors = 0, update_every_errors = 0;
    time_t time_now = time_start;
    for(size_t p = 0; p < POINTS_PER_REGION ;p++) {
        for (size_t c = 0 ; c < region_charts ; ++c) {
            for (size_t d = 0; d < DIMS; ++d) {
                STORAGE_POINT sp = storage_engine_query_next_metric(&handles[c * DIMS + d]);
                storage_point_check(current_region, c, d, p, time_now, update_every, sp,
                                    &value_errors, &time_errors, &update_every_errors);
            }
        }

        time_now += update_every;
    }

    // finalize the queries
    for (size_t c = 0 ; c < region_charts ; ++c) {
        for (size_t d = 0; d < DIMS; ++d) {
            storage_engine_query_finalize(&handles[c * DIMS + d]);
        }
    }

    if(value_errors)
        fprintf(stderr, "%zu value errors encountered (out of %zu checks)\n", value_errors, POINTS_PER_REGION * region_charts * DIMS);

    if(time_errors)
        fprintf(stderr, "%zu time errors encountered (out of %zu checks)\n", time_errors, POINTS_PER_REGION * region_charts * DIMS);

    if(update_every_errors)
        fprintf(stderr, "%zu update every errors encountered (out of %zu checks)\n", update_every_errors, POINTS_PER_REGION * region_charts * DIMS);

    return value_errors + time_errors + update_every_errors;
}

static size_t dbengine_test_rrdr_single_region(
    RRDSET *st[CHARTS],
    RRDDIM *rd[CHARTS][DIMS],
    size_t current_region,
    time_t time_start,
    time_t time_end) {

    time_t update_every = REGION_UPDATE_EVERY[current_region];
    fprintf(stderr, "RRDR Single Region Test on "
                    "region %zu, start time %lld, end time %lld, update every %lld, on %zu dimensions...\n",
            current_region, (long long)time_start, (long long)time_end, (long long)update_every, region_charts * DIMS);

    size_t errors = 0, value_errors = 0, time_errors = 0, update_every_errors = 0;
    long points = (time_end - time_start) / update_every;
    for(size_t c = 0; c < region_charts ;c++) {
        ONEWAYALLOC *owa = onewayalloc_create(0);
        RRDR *r = rrd2rrdr_legacy(owa, st[c], points, time_start, time_end,
                                  RRDR_GROUPING_AVERAGE, 0, RRDR_OPTION_NATURAL_POINTS,
                                  NULL, NULL, 0, 0,
                                  QUERY_SOURCE_UNITTEST, STORAGE_PRIORITY_NORMAL);
        if (!r) {
            fprintf(stderr, " >>> DBENGINE: %s: empty RRDR on region %zu\n", rrdset_name(st[c]), current_region);
            onewayalloc_destroy(owa);
            errors++;
            continue;
        }

        if(r->internal.qt->request.st != st[c])
            fatal("queried wrong chart");

        if(rrdr_rows(r) != POINTS_PER_REGION)
            fatal("query returned wrong number of points (expected %d, got %zu)", POINTS_PER_REGION, rrdr_rows(r));

        time_t time_now = time_start;
        for (size_t p = 0; p < rrdr_rows(r); p++) {
            size_t d = 0;
            RRDDIM *dim;
            rrddim_foreach_read(dim, r->internal.qt->request.st) {
                if(unlikely(d >= r->d))
                    fatal("got more dimensions (%zu) than expected (%zu)", d, r->d);

                if(rd[c][d] != dim)
                    fatal("queried wrong dimension");

                RRDR_VALUE_FLAGS *co = &r->o[ p * r->d ];
                NETDATA_DOUBLE *cn = &r->v[ p * r->d ];

                STORAGE_POINT sp = STORAGE_POINT_UNSET;
                sp.min = sp.max = sp.sum = (co[d] & RRDR_VALUE_EMPTY) ? NAN :cn[d];
                sp.count = 1;
                sp.end_time_s = r->t[p];
                sp.start_time_s = sp.end_time_s - r->view.update_every;

                storage_point_check(current_region, c, d, p, time_now, update_every, sp, &value_errors, &time_errors, &update_every_errors);
                d++;
            }
            rrddim_foreach_done(dim);
            time_now += update_every;
        }

        rrdr_free(owa, r);
        onewayalloc_destroy(owa);
    }

    if(value_errors)
        fprintf(stderr, "%zu value errors encountered (out of %zu checks)\n", value_errors, POINTS_PER_REGION * region_charts * DIMS);

    if(time_errors)
        fprintf(stderr, "%zu time errors encountered (out of %zu checks)\n", time_errors, POINTS_PER_REGION * region_charts * DIMS);

    if(update_every_errors)
        fprintf(stderr, "%zu update every errors encountered (out of %zu checks)\n", update_every_errors, POINTS_PER_REGION * region_charts * DIMS);

    return errors + value_errors + time_errors + update_every_errors;
}

static size_t test_dbengine_burst_retention_case(
    RRDHOST *host, const char *id,
    size_t points, size_t leading_gaps, bool flush_before_check,
    time_t expected_first, time_t expected_last) {
    size_t errors = 0;

    fprintf(stderr, "DBENGINE Burst Retention Test: '%s', %zu points (%zu leading gaps)...\n",
            id, points, leading_gaps);

    RRDSET *st = rrdset_create(host, "netdata", id, id, "netdata", NULL, "Unit Testing", "a value", "unittest",
                               NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "dim", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

    // burst-store points at fixed timestamps, the way the streaming receiver
    // stores replicated history of a newly-created chart: many points land in
    // the open hot page before any retention reader runs
    time_t t0 = START_TIMESTAMP;
    for(size_t p = 0; p < points; p++) {
        if(p < leading_gaps)
            rrddim_store_metric(rd, (usec_t)(t0 + 1 + (time_t)p) * USEC_PER_SEC, NAN, SN_EMPTY_SLOT);
        else
            rrddim_store_metric(rd, (usec_t)(t0 + 1 + (time_t)p) * USEC_PER_SEC, (NETDATA_DOUBLE)(p % 10), SN_DEFAULT_FLAGS);
    }

    // gap-only cases must flush before the first retention read: pages that
    // never received a real value are discarded at flush and must not leave
    // any retention behind
    if(flush_before_check) {
        for(size_t tier = 0; tier < nd_profile.storage_tiers; tier++)
            storage_engine_store_flush(rd->tiers[tier].sch);
    }

    // this is the first retention reader; it used to stamp first_time_s from
    // the newest hot point (sub-page bursts) or the first page flush had
    // already stamped the page end time (multi-page bursts), hiding all
    // earlier points of the burst from queries until a restart
    time_t first = 0, last = 0;
    rrdeng_metric_retention_by_id(host->db[0].si, rd->uuid, &first, &last);

    if(first != expected_first) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' first_entry is %" PRId64 ", expected %" PRId64 "\n",
                id, (int64_t)first, (int64_t)expected_first);
        errors++;
    }

    if(last != expected_last) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' last_entry is %" PRId64 ", expected %" PRId64 "\n",
                id, (int64_t)last, (int64_t)expected_last);
        errors++;
    }

    // a second read must return the same retention (the first read must not
    // have persisted anything different)
    time_t first2 = 0, last2 = 0;
    rrdeng_metric_retention_by_id(host->db[0].si, rd->uuid, &first2, &last2);

    if(first2 != first || last2 != last) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' retention is not stable across reads: "
                        "%" PRId64 " - %" PRId64 ", then %" PRId64 " - %" PRId64 "\n",
                id, (int64_t)first, (int64_t)last, (int64_t)first2, (int64_t)last2);
        errors++;
    }

    return errors;
}

// a gap-only metric whose last point exactly fills its page: the page-full flush discards the page, and storing that
// point sets the hot time again with no page behind it, so the final flush finds no page and must still leave no
// retention behind
static size_t test_dbengine_burst_retention_page_full_case(RRDHOST *host, const char *id) {
    size_t errors = 0;

    fprintf(stderr, "DBENGINE Burst Retention Test: '%s', gap-only points exactly filling a page...\n", id);

    RRDSET *st = rrdset_create(host, "netdata", id, id, "netdata", NULL, "Unit Testing", "a value", "unittest",
                               NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "dim", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    struct rrdeng_collect_handle *handle = (struct rrdeng_collect_handle *)rd->tiers[0].sch;

    time_t t0 = START_TIMESTAMP;
    rrddim_store_metric(rd, (usec_t)(t0 + 1) * USEC_PER_SEC, NAN, SN_EMPTY_SLOT);

    size_t capacity = handle->page_entries_max;
    for(size_t p = 1; p < capacity; p++)
        rrddim_store_metric(rd, (usec_t)(t0 + 1 + (time_t)p) * USEC_PER_SEC, NAN, SN_EMPTY_SLOT);

    if(!capacity || handle->pgc_page) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' the page did not fill (capacity %zu)\n", id, capacity);
        return 1;
    }

    for(size_t tier = 0; tier < nd_profile.storage_tiers; tier++)
        storage_engine_store_flush(rd->tiers[tier].sch);

    time_t first = 0, last = 0;
    rrdeng_metric_retention_by_id(host->db[0].si, rd->uuid, &first, &last);

    if(first || last) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' retention is %" PRId64 " - %" PRId64 ", expected none\n",
                id, (int64_t)first, (int64_t)last);
        errors++;
    }

    return errors;
}

// rotation's retention check of a metric whose only page is still hot: the collector may flush that page right
// after the check, so the check must leave the page's end as the clean time - a clean time of 0 would leave the
// metric without retention once the flush clears the hot time, with its page still dirty
static size_t test_dbengine_zero_retention_check_keeps_hot_page(RRDHOST *host, const char *id) {
    fprintf(stderr, "DBENGINE Burst Retention Test: '%s', retention check while the page is hot...\n", id);

    RRDSET *st = rrdset_create(host, "netdata", id, id, "netdata", NULL, "Unit Testing", "a value", "unittest",
                               NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "dim", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    struct rrdeng_collect_handle *handle = (struct rrdeng_collect_handle *)rd->tiers[0].sch;

    time_t t0 = START_TIMESTAMP;
    for(size_t p = 0; p < 10; p++)
        rrddim_store_metric(rd, (usec_t)(t0 + 1 + (time_t)p) * USEC_PER_SEC, (NETDATA_DOUBLE)p, SN_DEFAULT_FLAGS);

    if(!handle->pgc_page) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' has no hot page\n", id);
        return 1;
    }

    mrg_metric_has_zero_disk_retention(main_mrg, handle->metric);

    time_t clean = mrg_metric_get_latest_clean_time_s(main_mrg, handle->metric);
    if(clean != t0 + 10) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' clean time is %" PRId64 ", expected %" PRId64 "\n",
                id, (int64_t)clean, (int64_t)(t0 + 10));
        return 1;
    }

    return 0;
}

// rotation's retention check of a metric whose only page is hot and holds gaps only: the flush will discard that
// page, so the check must not record it as retention, or the stopped metric is never deleted
static size_t test_dbengine_zero_retention_check_ignores_gap_only_page(RRDHOST *host, const char *id) {
    fprintf(stderr, "DBENGINE Burst Retention Test: '%s', retention check while a gap-only page is hot...\n", id);

    RRDSET *st = rrdset_create(host, "netdata", id, id, "netdata", NULL, "Unit Testing", "a value", "unittest",
                               NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "dim", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    struct rrdeng_collect_handle *handle = (struct rrdeng_collect_handle *)rd->tiers[0].sch;

    time_t t0 = START_TIMESTAMP;
    for(size_t p = 0; p < 10; p++)
        rrddim_store_metric(rd, (usec_t)(t0 + 1 + (time_t)p) * USEC_PER_SEC, NAN, SN_EMPTY_SLOT);

    if(!handle->pgc_page) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' has no hot page\n", id);
        return 1;
    }

    mrg_metric_has_zero_disk_retention(main_mrg, handle->metric);

    for(size_t tier = 0; tier < nd_profile.storage_tiers; tier++)
        storage_engine_store_flush(rd->tiers[tier].sch);

    // the end of retention decides deletion (the first time may keep the hot time the retention reader stamped
    // while the page was hot)
    time_t first = 0, last = 0;
    rrdeng_metric_retention_by_id(host->db[0].si, rd->uuid, &first, &last);
    if(last) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' retention is %" PRId64 " - %" PRId64 ", expected no end\n",
                id, (int64_t)first, (int64_t)last);
        return 1;
    }

    return 0;
}

// two collectors writing the same metric (a duplicate writer): one of them flushing must not clear the hot time the
// other one stored, whether it stored nothing itself or stored before the other, or the metric reports no current
// data until the next store
static size_t test_dbengine_flush_keeps_other_writer_hot_time(RRDHOST *host, const char *id) {
    fprintf(stderr, "DBENGINE Burst Retention Test: '%s', a flush with a duplicate writer...\n", id);

    RRDSET *st = rrdset_create(host, "netdata", id, id, "netdata", NULL, "Unit Testing", "a value", "unittest",
                               NULL, 1, 1, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "dim", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);

    time_t t0 = START_TIMESTAMP;
    for(size_t p = 0; p < 5; p++)
        rrddim_store_metric(rd, (usec_t)(t0 + 1 + (time_t)p) * USEC_PER_SEC, (NETDATA_DOUBLE)p, SN_DEFAULT_FLAGS);

    size_t errors = 0;
    STORAGE_COLLECT_HANDLE *other = rrdeng_store_metric_init(rd->tiers[0].smh, 1, st->smg[0]);
    if(!other) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' failed to create the duplicate writer\n", id);
        return 1;
    }
    METRIC *metric = ((struct rrdeng_collect_handle *)other)->metric;

    // the new writer has stored nothing: its flush must leave the first writer's hot time
    rrdeng_store_metric_flush_current_page(other);
    time_t latest = mrg_metric_get_latest_time_s(main_mrg, metric);
    if(latest != t0 + 5) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' after an idle writer's flush the latest time is %" PRId64
                        ", expected %" PRId64 "\n", id, (int64_t)latest, (int64_t)(t0 + 5));
        errors++;
    }

    // the new writer stores a newer point: the first writer's flush must leave it
    rrdeng_store_metric_next(other, (usec_t)(t0 + 6) * USEC_PER_SEC, 6, 6, 6, 1, 0, SN_DEFAULT_FLAGS);
    rrdeng_store_metric_flush_current_page(rd->tiers[0].sch);
    latest = mrg_metric_get_latest_time_s(main_mrg, metric);
    if(latest != t0 + 6) {
        fprintf(stderr, " >>> DBENGINE: BURST RETENTION: '%s' after the older writer's flush the latest time is %" PRId64
                        ", expected %" PRId64 "\n", id, (int64_t)latest, (int64_t)(t0 + 6));
        errors++;
    }

    rrdeng_store_metric_finalize(other);
    return errors;
}

static size_t test_dbengine_burst_retention(RRDHOST *host) {
    size_t errors = 0;
    time_t t0 = START_TIMESTAMP;

    // sub-page burst: no page flush happens while storing
    errors += test_dbengine_burst_retention_case(host, "dbengine-burst-subpage",
                                                 100, 0, false, t0 + 1, t0 + 100);

    // multi-page burst: the first pages fill and are flushed while storing
    errors += test_dbengine_burst_retention_case(host, "dbengine-burst-multipage",
                                                 4000, 0, false, t0 + 1, t0 + 4000);

    // leading gaps: retention starts at the page start (like journal replay
    // registers pages with leading gaps), stamped when the first real value
    // arrives
    errors += test_dbengine_burst_retention_case(host, "dbengine-burst-leading-gaps",
                                                 100, 5, false, t0 + 1, t0 + 100);

    // gap-only pages: discarded at flush, and the flush clears the hot
    // time, so nothing is left as retention
    errors += test_dbengine_burst_retention_case(host, "dbengine-burst-all-gaps",
                                                 100, 100, true, 0, 0);

    // gap-only pages discarded at page-full rotation: same, at capacity
    errors += test_dbengine_burst_retention_case(host, "dbengine-burst-all-gaps-capacity",
                                                 1100, 1100, true, 0, 0);

    // the last gap fills the page exactly, so the final flush finds no page
    errors += test_dbengine_burst_retention_page_full_case(host, "dbengine-burst-all-gaps-page-full");

    errors += test_dbengine_zero_retention_check_keeps_hot_page(host, "dbengine-zero-retention-hot-page");
    errors += test_dbengine_zero_retention_check_ignores_gap_only_page(host, "dbengine-zero-retention-gap-only-page");
    errors += test_dbengine_flush_keeps_other_writer_hot_time(host, "dbengine-duplicate-writer-hot-time");

    return errors;
}

typedef struct dbengine_cadence_expected_point {
    time_t start_time_s;
    time_t end_time_s;
    NETDATA_DOUBLE value;
} DBENGINE_CADENCE_EXPECTED_POINT;

static RRDDIM *dbengine_cadence_test_create_metric(
    RRDHOST *host, const char *id_prefix, int update_every) {
    char id[128];
    snprintfz(id, sizeof(id) - 1, "%s-%d", id_prefix, getpid());

    RRDSET *st = rrdset_create(
        host, "netdata", id, id, "netdata", NULL, "Unit Testing", "a value", "unittest",
        NULL, 1, update_every, RRDSET_TYPE_LINE);
    RRDDIM *rd = rrddim_add(st, "dim", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    if(!rd || rd->tiers[0].seb != STORAGE_ENGINE_BACKEND_DBENGINE ||
       !rd->tiers[0].smh || !rd->tiers[0].sch) {
        fprintf(stderr, " >>> DBENGINE: %s metric initialization failed\n", id);
        return NULL;
    }

    return rd;
}

static void dbengine_cadence_test_store_point(
    RRDDIM *rd, time_t end_time_s, NETDATA_DOUBLE value) {
    unittest_storage_engine_store_metric(
        rd->tiers[0].sch, (usec_t)end_time_s * USEC_PER_SEC,
        value, value, value, 1, 0, SN_DEFAULT_FLAGS);
}

static size_t dbengine_cadence_test_query_points(
    RRDDIM *rd,
    time_t start_time_s,
    time_t end_time_s,
    const DBENGINE_CADENCE_EXPECTED_POINT *expected,
    size_t expected_points,
    const char *id) {
    size_t errors = 0;
    struct storage_engine_query_handle seqh = { 0 };
    unittest_storage_engine_query_init(
        rd->tiers[0].seb, rd->tiers[0].smh, &seqh,
        start_time_s, end_time_s, STORAGE_PRIORITY_SYNCHRONOUS);

    size_t points = 0;
    bool finished = false;
    for(size_t safety = 0; safety < 8; safety++) {
        if(unittest_storage_engine_query_is_finished(&seqh)) {
            finished = true;
            break;
        }

        STORAGE_POINT sp = unittest_storage_engine_query_next_metric(&seqh);
        if(points >= expected_points) {
            fprintf(stderr,
                    " >>> DBENGINE: %s returned unexpected point %zu: %jd-%jd, value %f\n",
                    id, points, (intmax_t)sp.start_time_s, (intmax_t)sp.end_time_s, sp.sum);
            errors++;
            points++;
            continue;
        }

        const DBENGINE_CADENCE_EXPECTED_POINT *ep = &expected[points];
        if(sp.start_time_s != ep->start_time_s || sp.end_time_s != ep->end_time_s ||
           sp.min != ep->value || sp.max != ep->value || sp.sum != ep->value ||
           storage_point_is_gap(sp) || sp.count != 1 || sp.anomaly_count != 0 ||
           sp.flags != SN_DEFAULT_FLAGS) {
            fprintf(stderr,
                    " >>> DBENGINE: %s point %zu is %jd-%jd min=%f max=%f sum=%f count=%u "
                    "anomalies=%u flags=0x%x; expected %jd-%jd value=%f\n",
                    id, points, (intmax_t)sp.start_time_s, (intmax_t)sp.end_time_s,
                    sp.min, sp.max, sp.sum, sp.count, sp.anomaly_count, (unsigned)sp.flags,
                    (intmax_t)ep->start_time_s, (intmax_t)ep->end_time_s, ep->value);
            errors++;
        }

        points++;
    }

    if(!finished && unittest_storage_engine_query_is_finished(&seqh))
        finished = true;

    if(!finished) {
        fprintf(stderr, " >>> DBENGINE: %s query did not finish within 8 points\n", id);
        errors++;
    }

    if(points != expected_points) {
        fprintf(stderr,
                " >>> DBENGINE: %s returned %zu points, expected %zu\n",
                id, points, expected_points);
        errors++;
    }

    unittest_storage_engine_query_finalize(&seqh);
    return errors;
}

static size_t test_dbengine_long_collection_cadence(RRDHOST *host) {
    const time_t t = START_TIMESTAMP + 4000000;
    const uint32_t update_every = 90000;
    RRDDIM *rd = dbengine_cadence_test_create_metric(
        host, "dbengine-long-cadence", (int)update_every);
    if(!rd)
        return 1;

    dbengine_cadence_test_store_point(rd, t + update_every, 1);
    dbengine_cadence_test_store_point(rd, t + 2 * update_every, 2);
    unittest_storage_engine_store_flush(rd->tiers[0].sch);

    const DBENGINE_CADENCE_EXPECTED_POINT expected[] = {
        { t,                t + update_every,     1 },
        { t + update_every, t + 2 * update_every, 2 },
    };

    size_t invalid_before =
        rrdeng_get_cache_efficiency_stats().pages_invalid_update_every_fixed;
    size_t errors = dbengine_cadence_test_query_points(
        rd, t + update_every, t + 2 * update_every,
        expected, _countof(expected), "long-cadence");
    size_t invalid_after =
        rrdeng_get_cache_efficiency_stats().pages_invalid_update_every_fixed;

    if(invalid_after != invalid_before) {
        fprintf(stderr,
                " >>> DBENGINE: valid long-cadence query reported %zu invalid page durations, expected 0\n",
                invalid_after - invalid_before);
        errors++;
    }

    return errors;
}

static size_t test_dbengine_zero_page_cadence_is_repaired(RRDHOST *host) {
    const time_t t = START_TIMESTAMP + 4250000;
    RRDDIM *rd = dbengine_cadence_test_create_metric(host, "dbengine-zero-page-cadence", 10);
    if(!rd)
        return 1;

    unittest_storage_engine_store_change_collection_frequency(rd->tiers[0].sch, 0);
    dbengine_cadence_test_store_point(rd, t + 100, 1);
    dbengine_cadence_test_store_point(rd, t + 110, 2);

    size_t errors = 0;
    struct rrdeng_collect_handle *handle = (struct rrdeng_collect_handle *)rd->tiers[0].sch;
    if(!handle->pgc_page || pgc_page_data(handle->pgc_page) == PGD_EMPTY ||
       pgd_slots_used(pgc_page_data(handle->pgc_page)) != 2 ||
       pgc_page_start_time_s(handle->pgc_page) != t + 100 ||
       pgc_page_end_time_s(handle->pgc_page) != t + 110 ||
       pgc_page_update_every_s(handle->pgc_page) != 0) {
        fprintf(stderr,
                " >>> DBENGINE: zero-page-cadence fixture did not retain a nonempty 0-second page\n");
        errors++;
        goto cleanup;
    }

    const DBENGINE_CADENCE_EXPECTED_POINT expected[] = {
        { t + 90,  t + 100, 1 },
        { t + 100, t + 110, 2 },
    };

    size_t invalid_before =
        rrdeng_get_cache_efficiency_stats().pages_invalid_update_every_fixed;
    errors += dbengine_cadence_test_query_points(
        rd, t + 100, t + 110, expected, _countof(expected), "zero-page-cadence-first");
    size_t invalid_after_first =
        rrdeng_get_cache_efficiency_stats().pages_invalid_update_every_fixed;

    if(invalid_after_first != invalid_before + 1 ||
       pgc_page_update_every_s(handle->pgc_page) != 10) {
        fprintf(stderr,
                " >>> DBENGINE: zero page cadence repairs=%zu cadence=%u, expected 1 and 10\n",
                invalid_after_first - invalid_before,
                pgc_page_update_every_s(handle->pgc_page));
        errors++;
    }

    errors += dbengine_cadence_test_query_points(
        rd, t + 100, t + 110, expected, _countof(expected), "zero-page-cadence-repeat");
    size_t invalid_after_repeat =
        rrdeng_get_cache_efficiency_stats().pages_invalid_update_every_fixed;

    if(invalid_after_repeat != invalid_after_first) {
        fprintf(stderr,
                " >>> DBENGINE: repeated zero-page-cadence query reported %zu repairs, expected 0\n",
                invalid_after_repeat - invalid_after_first);
        errors++;
    }

cleanup:
    unittest_storage_engine_store_flush(rd->tiers[0].sch);
    return errors;
}


// The ML training scheduler orders dimensions by rrdeng_store_metric_page_time_to_close_s(): how many seconds of data
// the current page still needs before the point that fills it and makes it flush. Verify it against the engine's own
// page sequence, for a cadence of 1 s and one of 5 s (the first page is shortened to the chart's slot, down to the
// max_slots / 3 floor), by storing points one by one and watching when the page actually flushes. The data is dated months before the local
// clock, so this also checks that the value depends only on the dimension's own timestamps (a lagging child).
static time_t test_dbengine_page_close_of(STORAGE_COLLECT_HANDLE *sch, time_t last_point_s) {
    time_t to_close = rrdeng_store_metric_page_time_to_close_s(sch);
    return to_close < 0 ? 0 : last_point_s + to_close;
}

static size_t test_dbengine_page_close_time(RRDHOST *host) {
    size_t errors = 0;
    const int cadences[] = { 1, 5 };

    for(size_t c = 0; c < _countof(cadences); c++) {
        const int ue = cadences[c];
        char prefix[64];
        snprintfz(prefix, sizeof(prefix) - 1, "dbengine-page-close-%d", ue);

        RRDDIM *rd = dbengine_cadence_test_create_metric(host, prefix, ue);
        if(!rd)
            return errors + 1;

        STORAGE_COLLECT_HANDLE *sch = rd->tiers[0].sch;

        if(rrdeng_store_metric_page_time_to_close_s(sch) != -1) {
            fprintf(stderr, " >>> DBENGINE: page-close ue=%d: a handle without a page must report -1\n", ue);
            errors++;
        }

        // deliberately not aligned to anything, so the first page is alignment-shortened. The data is written
        // BEFORE the region test's time range: pages dated after it, sharing the first datafile with the first
        // region charts, made those charts' region-0 tier-0 pages unreachable in the second verification pass
        // (queries fell back to tier 1). Recorded as a separate observation; this test does not exercise it.
        time_t t = START_TIMESTAMP - 10000000 + 17;
        time_t predicted = 0;       // the close reported while the current page was open (0: no page)
        size_t pages = 0, points = 0;

        while(pages < 4 && points < 20000) {
            dbengine_cadence_test_store_point(rd, t, (NETDATA_DOUBLE)points);
            points++;

            time_t close = test_dbengine_page_close_of(sch, t);

            if(!predicted) {
                // the point just stored opened a page
                if(!close) {
                    fprintf(stderr, " >>> DBENGINE: page-close ue=%d: a stored point must open a page (t=%ld)\n", ue, (long)t);
                    errors++;
                    break;
                }
                predicted = close;
            }
            else if(!close) {
                // the page just flushed: the point that flushed it must be the predicted close
                if(t != predicted) {
                    fprintf(stderr, " >>> DBENGINE: page-close ue=%d: page %zu flushed at %ld, predicted %ld\n", ue, pages, (long)t, (long)predicted);
                    errors++;
                }
                pages++;
                predicted = 0;
            }
            else if(close != predicted) {
                fprintf(stderr, " >>> DBENGINE: page-close ue=%d: close moved from %ld to %ld while the page was open\n", ue, (long)predicted, (long)close);
                errors++;
                predicted = close;
            }

            t += ue;
        }

        if(pages < 4) {
            fprintf(stderr, " >>> DBENGINE: page-close ue=%d: only %zu pages flushed in %zu points\n", ue, pages, points);
            errors++;
        }

        // an explicit flush (chart reset after a gap) leaves no page
        dbengine_cadence_test_store_point(rd, t, 0);
        unittest_storage_engine_store_flush(sch);
        if(rrdeng_store_metric_page_time_to_close_s(sch) != -1) {
            fprintf(stderr, " >>> DBENGINE: page-close ue=%d: a flushed handle must report -1\n", ue);
            errors++;
        }

        // a collection frequency change flushes too, and the next page closes on the new cadence
        t += ue;
        dbengine_cadence_test_store_point(rd, t, 0);
        unittest_storage_engine_store_change_collection_frequency(sch, ue * 2);
        if(rrdeng_store_metric_page_time_to_close_s(sch) != -1) {
            fprintf(stderr, " >>> DBENGINE: page-close ue=%d: a frequency change must flush the page\n", ue);
            errors++;
        }
        t += ue * 2;
        dbengine_cadence_test_store_point(rd, t, 0);
        time_t to_close = rrdeng_store_metric_page_time_to_close_s(sch);
        if(to_close <= 0 || (to_close % (ue * 2)) != 0) {
            fprintf(stderr, " >>> DBENGINE: page-close ue=%d: %ld seconds to close after a frequency change to %d is not on the new cadence\n", ue, (long)to_close, ue * 2);
            errors++;
        }
        unittest_storage_engine_store_flush(sch);
    }

    return errors;
}

// The page phase of a chart (the slot of the page cycle its pages close at) must depend only on the chart's identity:
// a restart creates new metrics groups, and their pages must close exactly where the previous process closed them,
// or data written before the restart is packed into extents in an order nothing reads in after it. For each cadence,
// writers on one metric with the chart's own group, a fresh group of the same identity and a group of another
// identity each open a page at three positions a third of a page cycle apart, every point in its own page cycle so
// the pages never collide. A page must close at the same phase of the cycle (max_slots points) wherever it started,
// except where the max_slots / 3 floor stretches a first page (at most one of the three positions).
#define PAGE_PHASE_POSITIONS 3

static void test_dbengine_page_phase_closes(RRDDIM *rd, STORAGE_METRICS_GROUP *smg, size_t max_slots, int ue,
                                            time_t base, size_t writer, time_t phases[PAGE_PHASE_POSITIONS]) {
    const time_t cycle_s = (time_t)max_slots * ue;
    for(size_t k = 0; k < PAGE_PHASE_POSITIONS; k++) {
        time_t t = base + (time_t)((writer * PAGE_PHASE_POSITIONS + k) * max_slots + k * (max_slots / 3)) * ue;
        STORAGE_COLLECT_HANDLE *sch = rrdeng_store_metric_init(rd->tiers[0].smh, ue, smg);
        if(!sch) {
            phases[k] = -1;
            continue;
        }
        rrdeng_store_metric_next(sch, (usec_t)t * USEC_PER_SEC, 1, 1, 1, 1, 0, SN_DEFAULT_FLAGS);
        time_t to_close = rrdeng_store_metric_page_time_to_close_s(sch);
        phases[k] = to_close < 0 ? -1 : (t + to_close) % cycle_s;
        rrdeng_store_metric_finalize(sch);
    }
}

static size_t test_dbengine_page_phase_seed(RRDHOST *host) {
    size_t errors = 0;
    const int cadences[] = { 1, 5, 60 };

    STORAGE_INSTANCE *si = host->db[0].si;
    struct rrdengine_instance *ctx = (struct rrdengine_instance *)si;
    const size_t max_slots = tier_page_size[ctx->config.tier] / CTX_POINT_SIZE_BYTES(ctx);
    const time_t base = START_TIMESTAMP - 20000000;

    for(size_t c = 0; c < _countof(cadences); c++) {
        const int ue = cadences[c];
        char prefix[64];
        snprintfz(prefix, sizeof(prefix) - 1, "dbengine-page-phase-%d", ue);

        RRDDIM *rd = dbengine_cadence_test_create_metric(host, prefix, ue);
        if(!rd)
            return errors + 1;

        RRDSET *st = rd->rrdset;
        uint64_t seed = rrdset_storage_phase_seed(&host->host_id, rrdset_id(st));
        if(((struct pg_alignment *)st->smg[0])->seed != seed) {
            fprintf(stderr, " >>> DBENGINE: page-phase ue=%d: the chart's metrics group is not seeded from its identity\n", ue);
            errors++;
        }

        // another chart identity on a different slot
        uint64_t other_seed = seed;
        for(size_t i = 0; other_seed % max_slots == seed % max_slots; i++) {
            char id[64];
            snprintfz(id, sizeof(id) - 1, "netdata.dbengine-page-phase-other-%zu", i);
            other_seed = rrdset_storage_phase_seed(&host->host_id, id);
        }

        STORAGE_METRICS_GROUP *same = rrdeng_metrics_group_get(si, seed);
        STORAGE_METRICS_GROUP *other = rrdeng_metrics_group_get(si, other_seed);

        time_t own[PAGE_PHASE_POSITIONS], fresh[PAGE_PHASE_POSITIONS], another[PAGE_PHASE_POSITIONS];
        test_dbengine_page_phase_closes(rd, st->smg[0], max_slots, ue, base, 0, own);
        test_dbengine_page_phase_closes(rd, same, max_slots, ue, base, 1, fresh);
        test_dbengine_page_phase_closes(rd, other, max_slots, ue, base, 2, another);

        rrdeng_metrics_group_release(si, same);
        rrdeng_metrics_group_release(si, other);

        bool other_differs = false;
        size_t agreeing = 0;
        for(size_t k = 0; k < PAGE_PHASE_POSITIONS; k++) {
            if(own[k] < 0 || fresh[k] != own[k]) {
                fprintf(stderr, " >>> DBENGINE: page-phase ue=%d: at position %zu a new metrics group of the same chart "
                                "closes its page at phase %ld s, the chart's own writer at %ld s\n",
                        ue, k, (long)fresh[k], (long)own[k]);
                errors++;
            }
            if(another[k] != own[k])
                other_differs = true;

            size_t same_phase = 0;
            for(size_t j = 0; j < PAGE_PHASE_POSITIONS; j++)
                same_phase += own[j] == own[k];
            if(same_phase > agreeing)
                agreeing = same_phase;
        }
        if(agreeing < PAGE_PHASE_POSITIONS - 1) {
            fprintf(stderr, " >>> DBENGINE: page-phase ue=%d: pages close at phases %ld, %ld, %ld s, depending on where "
                            "they started\n", ue, (long)own[0], (long)own[1], (long)own[2]);
            errors++;
        }
        if(!other_differs) {
            fprintf(stderr, " >>> DBENGINE: page-phase ue=%d: another chart closes its pages where this chart does\n", ue);
            errors++;
        }
    }

    // charts spread over the slots: no flush bursts
    ND_UUID host_id = { 0 };
    host_id.uuid[0] = 1;

    // the same chart id on another host is another identity
    ND_UUID other_host_id = host_id;
    other_host_id.uuid[15] = 1;
    if(rrdset_storage_phase_seed(&host_id, "system.cpu") == rrdset_storage_phase_seed(&other_host_id, "system.cpu")) {
        fprintf(stderr, " >>> DBENGINE: page-phase: the seed ignores the host\n");
        errors++;
    }
    size_t per_slot[max_slots];
    memset(per_slot, 0, sizeof(per_slot));
    size_t used = 0, worst = 0;
    for(size_t i = 0; i < max_slots; i++) {
        char id[64];
        snprintfz(id, sizeof(id) - 1, "system.chart%zu", i);
        size_t slot = rrdset_storage_phase_seed(&host_id, id) % max_slots;
        if(!per_slot[slot]++) used++;
        if(per_slot[slot] > worst) worst = per_slot[slot];
    }
    if(worst > 8 || used < max_slots / 2) {
        fprintf(stderr, " >>> DBENGINE: page-phase: %zu charts use %zu slots, up to %zu in one\n", max_slots, used, worst);
        errors++;
    }

    return errors;
}

static size_t test_dbengine_single_missing_sample_reuse(RRDHOST *host) {
    const time_t t = START_TIMESTAMP + 2750000;
    RRDDIM *rd = dbengine_cadence_test_create_metric(host, "dbengine-single-missing-sample", 1);
    if(!rd)
        return 1;

    dbengine_cadence_test_store_point(rd, t + 100, 1);
    dbengine_cadence_test_store_point(rd, t + 101, 2);
    unittest_storage_engine_store_flush(rd->tiers[0].sch);
    dbengine_cadence_test_store_point(rd, t + 103, 3);
    unittest_storage_engine_store_flush(rd->tiers[0].sch);

    const DBENGINE_CADENCE_EXPECTED_POINT expected[] = {
        { t + 99, t + 100, 1 },
        { t + 100, t + 101, 2 },
        { t + 102, t + 103, 3 },
    };
    struct rrdeng_cache_efficiency_stats before = rrdeng_get_cache_efficiency_stats();
    size_t errors = dbengine_cadence_test_query_points(
        rd, t + 100, t + 103, expected, _countof(expected), "single-missing-sample-first");
    struct rrdeng_cache_efficiency_stats after_first = rrdeng_get_cache_efficiency_stats();

    if(after_first.prep_time_in_journal_v2_lookup.count !=
           before.prep_time_in_journal_v2_lookup.count + 1 ||
       after_first.queries_planned_with_gaps != before.queries_planned_with_gaps + 1) {
        fprintf(stderr,
                " >>> DBENGINE: first single-missing-sample query used %zu journal lookups and %zu planner gaps, "
                "expected 1 and 1\n",
                after_first.prep_time_in_journal_v2_lookup.count - before.prep_time_in_journal_v2_lookup.count,
                after_first.queries_planned_with_gaps - before.queries_planned_with_gaps);
        errors++;
    }

    errors += dbengine_cadence_test_query_points(
        rd, t + 100, t + 103, expected, _countof(expected), "single-missing-sample-repeat");
    struct rrdeng_cache_efficiency_stats after_repeat = rrdeng_get_cache_efficiency_stats();

    if(after_repeat.prep_time_in_journal_v2_lookup.count !=
           after_first.prep_time_in_journal_v2_lookup.count ||
       after_repeat.queries_planned_with_gaps != after_first.queries_planned_with_gaps) {
        fprintf(stderr,
                " >>> DBENGINE: repeated single-missing-sample query used %zu journal lookups and %zu planner gaps, "
                "expected 0 and 0\n",
                after_repeat.prep_time_in_journal_v2_lookup.count -
                    after_first.prep_time_in_journal_v2_lookup.count,
                after_repeat.queries_planned_with_gaps - after_first.queries_planned_with_gaps);
        errors++;
    }

    return errors;
}

static size_t dbengine_crc_test_valid_points(RRDDIM *rd, time_t start_time_s, time_t end_time_s) {
    struct storage_engine_query_handle seqh = { 0 };
    unittest_storage_engine_query_init(
        rd->tiers[0].seb, rd->tiers[0].smh, &seqh, start_time_s, end_time_s, STORAGE_PRIORITY_SYNCHRONOUS);

    size_t points = 0;
    for(size_t safety = 0; safety < 16 && !unittest_storage_engine_query_is_finished(&seqh); safety++) {
        STORAGE_POINT sp = unittest_storage_engine_query_next_metric(&seqh);
        if(!storage_point_is_gap(sp))
            points++;
    }

    unittest_storage_engine_query_finalize(&seqh);
    return points;
}

// a buffered write is visible to the engine's O_DIRECT reads (the kernel writes the range back first), so no fsync
static bool dbengine_crc_test_flip_byte(const char *path, uint64_t offset) {
    int fd = open(path, O_RDWR | O_CLOEXEC);
    if(fd == -1)
        return false;

    // libuv's positional I/O is portable: UCRT64 has no pread()/pwrite()
    uint8_t byte;
    uv_fs_t req;
    uv_buf_t iov = uv_buf_init((char *)&byte, 1);
    bool ok = uv_fs_read(NULL, &req, fd, &iov, 1, (int64_t)offset, NULL) >= 0 && req.result == 1;
    uv_fs_req_cleanup(&req);
    if(ok) {
        byte ^= 0xFF;
        ok = uv_fs_write(NULL, &req, fd, &iov, 1, (int64_t)offset, NULL) >= 0 && req.result == 1;
        uv_fs_req_cleanup(&req);
    }
    close(fd);
    return ok;
}

// A CRC-failing extent read from disk must not be cached: neither the extent (extent cache) nor empty pages for it
// (main cache). Otherwise a transient bad read stays sticky and the good bytes on disk are never read again.
// Flip a byte of a flushed extent on disk, query it (it must fail, once), restore the byte and query again: the
// second query must read the extent from disk again and return the original samples.
static size_t test_dbengine_corrupt_extent_is_not_cached(RRDHOST *host) {
    const time_t t = START_TIMESTAMP + 4500000;
    struct rrdengine_instance *ctx = (struct rrdengine_instance *)host->db[0].si;
    RRDDIM *rd = dbengine_cadence_test_create_metric(host, "dbengine-corrupt-extent", 1);
    if(!rd)
        return 1;

    const DBENGINE_CADENCE_EXPECTED_POINT expected[] = {
        { t + 0, t + 1, 1 },
        { t + 1, t + 2, 2 },
        { t + 2, t + 3, 3 },
        { t + 3, t + 4, 4 },
        { t + 4, t + 5, 5 },
    };
    for(size_t i = 0; i < _countof(expected); i++)
        dbengine_cadence_test_store_point(rd, expected[i].end_time_s, expected[i].value);
    unittest_storage_engine_store_flush(rd->tiers[0].sch);

    // write the page to disk; the extent is on disk once the page is in the open cache (the background flusher may
    // have claimed the page first, so the flush below can return before that write completes)
    Word_t metric_id = mrg_metric_id(main_mrg, (METRIC *)rd->tiers[0].smh);
    PGC_PAGE *open_page = NULL;
    for(size_t i = 0; i < 100 && !open_page; i++) {
        if(i)
            sleep_usec(100 * USEC_PER_MS);

        pgc_flush_dirty_pages(main_cache, (Word_t)ctx);
        open_page = pgc_page_get_and_acquire(open_cache, (Word_t)ctx, metric_id, t + 1, PGC_SEARCH_CLOSEST);
    }
    if(!open_page) {
        fprintf(stderr, " >>> DBENGINE: corrupt-extent page did not reach the open cache\n");
        return 1;
    }

    char path[RRDENG_PATH_MAX];
    generate_datafilepath(pgc_page_data(open_page), path, sizeof(path));
    struct extent_io_data *xio = (struct extent_io_data *)pgc_page_custom_data(open_cache, open_page);
    unsigned fileno = xio->fileno;
    uint32_t block = xio->block;
    // the last payload byte: covered by the CRC, and the header stays valid
    uint64_t offset = BLOCK_TO_OFFSET(block) + xio->bytes - sizeof(struct rrdeng_df_extent_trailer) - 1;
    pgc_page_release(open_cache, open_page);

    // drop the clean page from the main cache (unless already evicted), so that the query reads the extent; a
    // background flusher drops its reference to the page just after the open cache entry appears, so retry
    bool evicted = false;
    for(size_t i = 0; i < 100 && !evicted; i++) {
        if(i)
            sleep_usec(10 * USEC_PER_MS);

        PGC_PAGE *page = pgc_page_get_and_acquire(main_cache, (Word_t)ctx, metric_id, t + 1, PGC_SEARCH_EXACT);
        evicted = !page || pgc_page_to_clean_evict_or_release(main_cache, page);
    }
    if(!evicted) {
        fprintf(stderr, " >>> DBENGINE: corrupt-extent page could not be evicted from the main cache\n");
        return 1;
    }

    size_t errors = 0;
    if(!dbengine_crc_test_flip_byte(path, offset)) {
        fprintf(stderr, " >>> DBENGINE: corrupt-extent cannot modify '%s'\n", path);
        return 1;
    }

    rrdeng_stats_t io_errors_before = __atomic_load_n(&ctx->stats.io_errors, __ATOMIC_RELAXED);
    size_t points = dbengine_crc_test_valid_points(rd, t + 1, t + 5);
    rrdeng_stats_t io_errors_after = __atomic_load_n(&ctx->stats.io_errors, __ATOMIC_RELAXED);
    if(points || io_errors_after != io_errors_before + 1) {
        fprintf(stderr, " >>> DBENGINE: corrupt extent returned %zu points and %zu io errors, expected 0 and 1\n",
                points, (size_t)(io_errors_after - io_errors_before));
        errors++;
    }

    PGC_PAGE *extent_page = pgc_page_get_and_acquire(extent_cache, (Word_t)ctx, fileno, (time_t)block, PGC_SEARCH_EXACT);
    if(extent_page) {
        pgc_page_release(extent_cache, extent_page);
        fprintf(stderr, " >>> DBENGINE: a CRC-failing extent was added to the extent cache\n");
        errors++;
    }

    if(!dbengine_crc_test_flip_byte(path, offset)) {
        fprintf(stderr, " >>> DBENGINE: corrupt-extent cannot restore '%s'\n", path);
        return errors + 1;
    }

    errors += dbengine_cadence_test_query_points(
        rd, t + 1, t + 5, expected, _countof(expected), "corrupt-extent-restored");

    if(__atomic_load_n(&ctx->stats.io_errors, __ATOMIC_RELAXED) != io_errors_after) {
        fprintf(stderr, " >>> DBENGINE: restored extent reported io errors\n");
        errors++;
    }

    return errors;
}

static size_t test_dbengine_datafile_names(void) {
    static const struct {
        const char *name;
        bool valid;
        unsigned fileno;
    } cases[] = {
        { "datafile-1-0000000001.ndf", true, 1 },
        { "datafile-1-4294967295.ndf", true, 4294967295U },
        { "datafile-1-0000000001.ndf.bak", false, 0 },
        { "datafile-1-0000000001.ndf~", false, 0 },
        { "datafile-1-0000000001.ndfx", false, 0 },
        { "datafile-1-0000000001.xyz", false, 0 },
        { "datafile-1-0000000001", false, 0 },
        { "datafile-1-1.ndf", false, 0 },
        { "datafile-2-0000000001.ndf", false, 0 },
        { "journalfile-1-0000000001.njf", false, 0 },
    };

    size_t errors = 0;
    for (size_t i = 0; i < _countof(cases); i++) {
        unsigned fileno = 0;
        bool valid = datafile_name_parse(cases[i].name, &fileno);
        if (valid != cases[i].valid || (valid && fileno != cases[i].fileno)) {
            fprintf(stderr, " >>> DBENGINE: datafile name '%s' parsed as %s (fileno %u), expected %s (fileno %u)\n",
                    cases[i].name, valid ? "valid" : "invalid", fileno,
                    cases[i].valid ? "valid" : "invalid", cases[i].fileno);
            errors++;
        }
    }

    return errors;
}

#define DBENGINE_INTERRUPT_WHEN_ALL_QUERIED ((size_t)-1)

struct dbengine_interrupt_test {
    size_t calls;
    size_t interrupt_at_call; // 0 = never, DBENGINE_INTERRUPT_WHEN_ALL_QUERIED = once every metric has run
    QUERY_TARGET *qt;
};

static size_t dbengine_interrupt_test_queried(QUERY_TARGET *qt) {
    size_t queried = 0;
    for(size_t i = 0; i < qt->query.used; i++)
        if(query_metric(qt, i)->status & RRDR_DIMENSION_QUERIED)
            queried++;
    return queried;
}

static bool dbengine_interrupt_test_callback(void *data) {
    struct dbengine_interrupt_test *t = data;
    t->calls++;

    if(t->interrupt_at_call == DBENGINE_INTERRUPT_WHEN_ALL_QUERIED)
        return t->qt && t->qt->query.used && dbengine_interrupt_test_queried(t->qt) == t->qt->query.used;

    return t->interrupt_at_call && t->calls >= t->interrupt_at_call;
}

// fixed_calls: the checks made whatever the timing; rrd2rrdr() may add one more per QUERY_INTERRUPT_CHECK_EVERY_UT
static size_t dbengine_interrupt_test_run(
    RRDSET *st, time_t after, time_t before, size_t interrupt_at_call, const char *name,
    size_t fixed_calls, size_t expected_queried, bool expect_cancel) {

    struct dbengine_interrupt_test t = { .interrupt_at_call = interrupt_at_call };
    QUERY_TARGET_REQUEST qtr = {
        .version = 1,
        .st = st,
        .points = 2,
        .after = after,
        .before = before,
        .time_group_method = RRDR_GROUPING_AVERAGE,
        .query_source = QUERY_SOURCE_UNITTEST,
        .priority = STORAGE_PRIORITY_NORMAL,
        .interrupt_callback = dbengine_interrupt_test_callback,
        .interrupt_callback_data = &t,
    };

    ONEWAYALLOC *owa = onewayalloc_create(0);
    QUERY_TARGET *qt = query_target_create(&qtr);
    if(!qt) {
        fprintf(stderr, " >>> DBENGINE: interrupt check '%s': cannot create the query target\n", name);
        onewayalloc_destroy(owa);
        return 1;
    }
    t.qt = qt;

    usec_t started_ut = now_monotonic_usec();
    RRDR *r = rrd2rrdr(owa, qt);
    size_t max_calls = fixed_calls + (now_monotonic_usec() - started_ut) / QUERY_INTERRUPT_CHECK_EVERY_UT;
    bool cancelled = r && (r->view.flags & RRDR_RESULT_FLAG_CANCEL);
    size_t queried = dbengine_interrupt_test_queried(qt);

    if(r) {
        r->internal.release_with_rrdr_qt = qt;
        rrdr_free(owa, r);
    }
    else
        query_target_release(qt);
    onewayalloc_destroy(owa);

    size_t errors = 0;
    if(queried != expected_queried) {
        fprintf(stderr, " >>> DBENGINE: interrupt check '%s': %zu of %d metrics queried, expected %zu\n",
                name, queried, DIMS, expected_queried);
        errors++;
    }
    if(!t.calls || t.calls > max_calls) {
        fprintf(stderr, " >>> DBENGINE: interrupt check '%s': %zu callback calls for %d metrics, expected 1 to %zu\n",
                name, t.calls, DIMS, max_calls);
        errors++;
    }
    if(cancelled != expect_cancel) {
        fprintf(stderr, " >>> DBENGINE: interrupt check '%s': query %s cancelled\n",
                name, cancelled ? "was" : "was not");
        errors++;
    }

    fprintf(stderr, "DBENGINE interrupt check '%s': %zu callback calls, %zu of %d metrics queried, %s\n",
            name, t.calls, queried, DIMS, cancelled ? "cancelled" : "completed");
    return errors;
}

// rrd2rrdr() calls the interrupt callback at most every few ms and once more after the last metric,
// not once per metric; an interrupt seen at any of these checks still cancels the query
static size_t test_dbengine_query_interrupt_checks(RRDSET *st, time_t after, time_t before) {
    fprintf(stderr, "DBENGINE Testing query interrupt checks on %d metrics...\n", DIMS);

    // check 1 is made while the query target is built, once per node, and check 2 at the first metric;
    // an interrupt that appears only once every metric has run is caught by the check after the loop
    size_t errors = 0;
    errors += dbengine_interrupt_test_run(st, after, before, 0, "never interrupted", 3, DIMS, false);
    errors += dbengine_interrupt_test_run(st, after, before, 1, "interrupted while building the target", 1, 0, true);
    errors += dbengine_interrupt_test_run(st, after, before, 2, "interrupted at the first metric", 2, 1, true);
    errors += dbengine_interrupt_test_run(st, after, before, DBENGINE_INTERRUPT_WHEN_ALL_QUERIED,
                                          "interrupted after the last metric", 3, DIMS, true);
    return errors;
}

static int test_dbengine_run(bool full) {
    region_charts = full ? CHARTS : 8;

    // provide enough threads to dbengine
    setenv("UV_THREADPOOL_SIZE", "48", 1);

    size_t errors = 0, value_errors = 0, time_errors = 0;

    nd_log_limits_unlimited();
    fprintf(stderr, "\nRunning DB-engine test\n");

    // the host is created in dbengine mode explicitly; do not change the global default, the engine is shut down
    // below and later suites create hosts with the default mode
    fprintf(stderr, "Initializing localhost with hostname 'unittest-dbengine'");
    // small datafiles when there are few metrics, so that the regions still span several indexed datafiles
    int saved_disk_quota_mb = default_rrdeng_disk_quota_mb;
    default_rrdeng_disk_quota_mb = full ? 256 : RRDENG_MIN_DISK_SPACE_MB;
    RRDHOST *host = dbengine_rrdhost_find_or_create("unittest-dbengine");
    default_rrdeng_disk_quota_mb = saved_disk_quota_mb;
    if(!host)
        fatal("Failed to initialize host");

    errors += test_dbengine_datafile_names();
    errors += test_dbengine_burst_retention(host);
    errors += test_dbengine_page_close_time(host);
    errors += test_dbengine_page_phase_seed(host);

    RRDSET *st[CHARTS] = { 0 };
    RRDDIM *rd[CHARTS][DIMS] = { 0 };
    time_t time_start[REGIONS] = { 0 }, time_end[REGIONS] = { 0 };

    // create the charts and dimensions we need
    test_dbengine_create_charts(host, st, rd, REGION_UPDATE_EVERY[0]);

    time_t now = START_TIMESTAMP;
    time_t update_every_old = REGION_UPDATE_EVERY[0];
    for(size_t current_region = 0; current_region < REGIONS ;current_region++) {
        time_t update_every = REGION_UPDATE_EVERY[current_region];

        if(update_every != update_every_old) {
            for (size_t c = 0 ; c < region_charts ; ++c)
                rrdset_set_update_every_s(st[c], update_every);
        }

        time_start[current_region] = region_start_time(now, update_every);
        now = time_end[current_region] = test_dbengine_create_metrics(st,rd, current_region, time_start[current_region]);

        errors += test_dbengine_check_metrics(st, rd, current_region, time_start[current_region], time_end[current_region]);
    }

    // check everything again
    for(size_t current_region = 0; current_region < REGIONS ;current_region++)
        errors += test_dbengine_check_metrics(st, rd, current_region, time_start[current_region], time_end[current_region]);

    // check again in reverse order
    for(size_t current_region = 0; full && current_region < REGIONS ;current_region++) {
        size_t region = REGIONS - 1 - current_region;
        errors += test_dbengine_check_metrics(st, rd, region, time_start[region], time_end[region]);
    }

    // check all the regions using RRDR
    // this also checks the query planner and the query engine of Netdata
    for (size_t current_region = 0 ; current_region < REGIONS ; current_region++) {
        errors += dbengine_test_rrdr_single_region(st, rd, current_region, time_start[current_region], time_end[current_region]);
    }

    errors += test_dbengine_query_interrupt_checks(st[0], time_start[0], time_start[0] + 2);

    errors += test_dbengine_long_collection_cadence(host);
    errors += test_dbengine_zero_page_cadence_is_repaired(host);

#ifdef ENABLE_ML
    // the ML training scheduler's page-close ordering, driven against this host's dbengine-backed charts;
    // it takes the RRD read lock and stores points, so it must run before the quiesce/exit sequence below
    errors += (size_t)ml_queue_host_order_unittest(host);
#endif

    errors += test_dbengine_single_missing_sample_reuse(host);
    errors += test_dbengine_corrupt_extent_is_not_cached(host);

    // free the host first: its charts use the ctx, and later suites run the maintenance that frees charts on all hosts
    struct rrdengine_instance *ctx = (struct rrdengine_instance *)host->db[0].si;
    rrd_wrlock();
    rrdhost_free___while_having_rrd_wrlock(host);
    rrdeng_quiesce(ctx);
    rrdeng_flush_all(ctx);
    rrdeng_exit(ctx);
    rrd_wrunlock();

    // free the ctx only after the event loop finished its work: after-work callbacks use it
    if(dbengine_shutdown()) {
        // close the data files too, or they leak with the ctx
        // hot pages in the open cache keep them in use: make them clean, so that they can be evicted
        pgc_flush_all_hot_and_dirty_pages(open_cache, (Word_t)ctx);
        finalize_rrd_files(ctx);
        rrdeng_ctx_free(ctx);
    }
    else
        errors++;

    // not the count: it can become the exit code of the process
    return (errors + value_errors + time_errors) ? 1 : 0;
}

int test_dbengine(void) {
    return test_dbengine_run(false);
}

// the region test with all the charts and an extra read in reverse order: several minutes under ASAN
int test_dbengine_full(void) {
    return test_dbengine_run(true);
}

#define DBENGINE_PLATFORM_TEST_TIERS 2
#define DBENGINE_PLATFORM_TEST_TIMEOUT_S 30

struct dbengine_platform_test_init {
    uv_thread_t thread;
    struct completion completed;
    char path[RRDENG_PATH_MAX];
    size_t tier;
    int ret;
    volatile bool *start;
};

struct dbengine_platform_test_watchdog {
    volatile bool finished;
};

static void dbengine_platform_test_init_tier(void *arg)
{
    struct dbengine_platform_test_init *init = arg;

    while (!__atomic_load_n(init->start, __ATOMIC_ACQUIRE))
        yield_the_processor();

    init->ret = rrdeng_init(NULL, init->path, RRDENG_MIN_DISK_SPACE_MB, init->tier, 0);
    completion_mark_complete(&init->completed);
}

static void dbengine_platform_test_watchdog(void *arg)
{
    struct dbengine_platform_test_watchdog *watchdog = arg;
    uint64_t deadline = uv_hrtime() + DBENGINE_PLATFORM_TEST_TIMEOUT_S * NSEC_PER_SEC;

    while (!__atomic_load_n(&watchdog->finished, __ATOMIC_ACQUIRE)) {
        if (uv_hrtime() >= deadline) {
            fprintf(stderr, "DBENGINE platform unittest: timed out after %d seconds; terminating the test process\n",
                    DBENGINE_PLATFORM_TEST_TIMEOUT_S);
            fflush(stderr);
            exit(EXIT_FAILURE);
        }

        sleep_usec(100 * USEC_PER_MS);
    }
}

static int dbengine_platform_test_empty_directory(const char *path, size_t tier)
{
    uv_fs_t scandir_req;
    int ret = uv_fs_scandir(NULL, &scandir_req, path, 0, NULL);
    if (ret < 0) {
        fprintf(stderr, "DBENGINE platform unittest: cannot scan tier %zu test directory: %s\n",
                tier, uv_strerror(ret));
        uv_fs_req_cleanup(&scandir_req);
        return 1;
    }

    int errors = 0;
    uv_dirent_t entry;
    while ((ret = uv_fs_scandir_next(&scandir_req, &entry)) != UV_EOF) {
        if (ret < 0) {
            fprintf(stderr, "DBENGINE platform unittest: cannot read tier %zu test directory: %s\n",
                    tier, uv_strerror(ret));
            errors++;
            break;
        }

        if (entry.type == UV_DIRENT_DIR) {
            fprintf(stderr, "DBENGINE platform unittest: unexpected directory in tier %zu test directory\n", tier);
            errors++;
            continue;
        }

        char child_path[RRDENG_PATH_MAX];
        char filename[RRDENG_PATH_MAX];
        snprintfz(child_path, sizeof(child_path), "%s/%s", path, entry.name);
        os_translate_path(filename, child_path, sizeof(filename));

        uv_fs_t unlink_req;
        ret = uv_fs_unlink(NULL, &unlink_req, filename, NULL);
        uv_fs_req_cleanup(&unlink_req);
        if (ret < 0) {
            fprintf(stderr, "DBENGINE platform unittest: cannot remove a file from tier %zu test directory: %s\n",
                    tier, uv_strerror(ret));
            errors++;
        }
    }
    uv_fs_req_cleanup(&scandir_req);

    return errors;
}

int dbengine_platform_unittest(void)
{
    struct dbengine_platform_test_init init[DBENGINE_PLATFORM_TEST_TIERS] = { 0 };
    struct dbengine_platform_test_watchdog watchdog = { 0 };
    char test_root[RRDENG_PATH_MAX];
    char test_template[RRDENG_PATH_MAX];
    char native_test_root[RRDENG_PATH_MAX];
    size_t test_root_length = sizeof(test_root);
    uv_thread_t watchdog_thread;
    bool watchdog_started = false;
    bool init_completion_initialized[DBENGINE_PLATFORM_TEST_TIERS] = { 0 };
    bool init_thread_created[DBENGINE_PLATFORM_TEST_TIERS] = { 0 };
    bool init_thread_joined[DBENGINE_PLATFORM_TEST_TIERS] = { 0 };
    bool dbengine_initialized[DBENGINE_PLATFORM_TEST_TIERS] = { 0 };
    bool dbengine_spawned = false;
    bool start = false;  // synchronization is via __atomic_load_n / __atomic_store_n; volatile is redundant.
    int errors = 0;

    if (uv_os_tmpdir(test_root, &test_root_length) != 0 || !test_root_length) {
        fprintf(stderr, "DBENGINE platform unittest: cannot determine the temporary directory\n");
        return 1;
    }

    snprintfz(test_template, sizeof(test_template), "%s/netdata-dbengine-platform-XXXXXX", test_root);
    uv_fs_t mkdtemp_req;
    if (uv_fs_mkdtemp(NULL, &mkdtemp_req, test_template, NULL) < 0) {
        fprintf(stderr, "DBENGINE platform unittest: cannot create a temporary test directory\n");
        return 1;
    }

    strncpyz(test_root, mkdtemp_req.path, sizeof(test_root) - 1);
    uv_fs_req_cleanup(&mkdtemp_req);
    os_translate_path(native_test_root, test_root, sizeof(native_test_root));

    nd_profile.storage_tiers = DBENGINE_PLATFORM_TEST_TIERS;
    for (size_t tier = 0; tier < DBENGINE_PLATFORM_TEST_TIERS; tier++) {
        char tier_path[RRDENG_PATH_MAX];

        snprintfz(tier_path, sizeof(tier_path), "%s/tier%zu", test_root, tier);
        os_translate_path(init[tier].path, tier_path, sizeof(init[tier].path));
        if (mkdir(init[tier].path, 0775) != 0) {
            fprintf(stderr, "DBENGINE platform unittest: cannot create tier %zu directory\n", tier);
            errors++;
            goto cleanup_directories;
        }

        init[tier].tier = tier;
    }

    if (uv_thread_create(&watchdog_thread, dbengine_platform_test_watchdog, &watchdog) != 0) {
        fprintf(stderr, "DBENGINE platform unittest: cannot create timeout watchdog\n");
        errors++;
        goto cleanup_directories;
    }
    watchdog_started = true;

    // Spawn the shared engine before tier initialization so it is also
    // cleaned up when every tier fails during setup.
    dbengine_spawned = rrdeng_dbengine_spawn(NULL);
    if (!dbengine_spawned) {
        fprintf(stderr, "DBENGINE platform unittest: cannot start shared DBENGINE thread\n");
        errors++;
        goto cleanup_watchdog;
    }

    for (size_t tier = 0; tier < DBENGINE_PLATFORM_TEST_TIERS; tier++) {
        completion_init(&init[tier].completed);
        init_completion_initialized[tier] = true;
        init[tier].start = &start;
        if (uv_thread_create(&init[tier].thread, dbengine_platform_test_init_tier, &init[tier]) != 0) {
            fprintf(stderr, "DBENGINE platform unittest: cannot create tier %zu initialization thread\n", tier);
            completion_destroy(&init[tier].completed);
            init_completion_initialized[tier] = false;
            errors++;
            goto cleanup_watchdog;
        }
        init_thread_created[tier] = true;
    }
    __atomic_store_n(&start, true, __ATOMIC_RELEASE);

    for (size_t tier = 0; tier < DBENGINE_PLATFORM_TEST_TIERS; tier++) {
        if (!completion_timedwait_for(&init[tier].completed, DBENGINE_PLATFORM_TEST_TIMEOUT_S)) {
            fprintf(stderr, "DBENGINE platform unittest: tier %zu initialization timed out\n", tier);
            errors++;
            goto cleanup_watchdog;
        }

        if (uv_thread_join(&init[tier].thread) != 0) {
            fprintf(stderr, "DBENGINE platform unittest: cannot join tier %zu initialization thread\n", tier);
            errors++;
            goto cleanup_watchdog;
        }
        init_thread_joined[tier] = true;
        completion_destroy(&init[tier].completed);
        init_completion_initialized[tier] = false;

        if (init[tier].ret != 0) {
            fprintf(stderr, "DBENGINE platform unittest: tier %zu initialization failed (%d)\n", tier, init[tier].ret);
            errors++;
            goto cleanup_watchdog;
        }
        dbengine_initialized[tier] = true;

        if (!completion_timedwait_for(&multidb_ctx[tier]->loading.load_mrg, DBENGINE_PLATFORM_TEST_TIMEOUT_S)) {
            fprintf(stderr, "DBENGINE platform unittest: tier %zu MRG startup timed out\n", tier);
            errors++;
            goto cleanup_watchdog;
        }
        completion_destroy(&multidb_ctx[tier]->loading.load_mrg);
    }

cleanup_watchdog:
    __atomic_store_n(&start, true, __ATOMIC_RELEASE);
    for (size_t tier = 0; tier < DBENGINE_PLATFORM_TEST_TIERS; tier++) {
        if (!init_thread_created[tier]) {
            if (init_completion_initialized[tier]) {
                completion_destroy(&init[tier].completed);
                init_completion_initialized[tier] = false;
            }
            continue;
        }

        if (init_thread_joined[tier])
            continue;

        if (uv_thread_join(&init[tier].thread) != 0)
            errors++;
        else {
            if (init_completion_initialized[tier]) {
                completion_destroy(&init[tier].completed);
                init_completion_initialized[tier] = false;
            }
            init_thread_joined[tier] = true;
            dbengine_initialized[tier] = init[tier].ret == 0;
        }
    }

    bool dbengine_shutdown_required = dbengine_spawned;
    for (size_t tier = 0; tier < DBENGINE_PLATFORM_TEST_TIERS; tier++) {
        if (!dbengine_initialized[tier])
            continue;

        (void)rrdeng_exit(multidb_ctx[tier]);
        dbengine_shutdown_required = true;
    }
    if (dbengine_shutdown_required && !dbengine_shutdown())
        errors++;

    for (size_t tier = 0; tier < DBENGINE_PLATFORM_TEST_TIERS; tier++) {
        if (dbengine_initialized[tier])
            finalize_rrd_files(multidb_ctx[tier]);
    }

    if (watchdog_started) {
        __atomic_store_n(&watchdog.finished, true, __ATOMIC_RELEASE);
        (void)uv_thread_join(&watchdog_thread);
    }

cleanup_directories:
    for (size_t tier = 0; tier < DBENGINE_PLATFORM_TEST_TIERS; tier++) {
        if (init[tier].path[0])
            errors += dbengine_platform_test_empty_directory(init[tier].path, tier);

        if (init[tier].path[0] && rmdir(init[tier].path) != 0 && errno != ENOENT) {
            fprintf(stderr, "DBENGINE platform unittest: cannot remove tier %zu test directory\n", tier);
            errors++;
        }
    }
    if (rmdir(native_test_root) != 0 && errno != ENOENT) {
        fprintf(stderr, "DBENGINE platform unittest: cannot remove test directory\n");
        errors++;
    }

    if (!errors)
        fprintf(stderr, "DBENGINE platform unittest: OK\n");
    return errors ? 1 : 0;
}

#endif

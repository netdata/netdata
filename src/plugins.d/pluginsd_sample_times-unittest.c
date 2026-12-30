// SPDX-License-Identifier: GPL-3.0-or-later

#include "pluginsd_internals.h"
#include "database/rrdset-collection.h"
#include "daemon/unit_test_bridge.h"

// Charts fed through the plugin protocol with their collection times (`END <seconds> <microseconds> 1`), as Go
// plugins send every sample. A sample whose time is not after the chart's last collection time must leave the chart
// as if it had not been sent: no point is stored, the chart's clock and counter baseline stay where the last newer
// sample left them, and the next newer sample is placed at its own time with its own rate. Each case feeds such
// samples to one chart and the same feed without them to a control chart, and checks both against the points the
// Agent must store.
//
// The times count from a base second, a whole multiple of every update_every used below. It is far behind the wall
// clock, so the Agent's own clock is always after the charts; a case with ahead_of_wall_clock moves it ahead, so the
// Agent sees its own clock behind the chart, as after a backward wall-clock step. dbengine (also the engine of
// db = ram / alloc) records no retention for points dated in the future, so a query does not return them: such a case
// checks the values the chart stores, as it stores them, instead of reading them back.
#define SAMPLE_TIMES_PAST_BASE_S 200000000LL
static int64_t sample_times_base_s = SAMPLE_TIMES_PAST_BASE_S;

struct sample_times_sample {
    int64_t at_us;              // collection time, microseconds after sample_times_base_s (may be negative)
    collected_number value;     // counter value of dimension 'events'
    bool behind;                // not after the chart's clock: the control chart does not receive it
    bool restart;               // the plugin restarts before this sample; the Agent keeps the chart
    bool add_late;              // the plugin adds dimension 'late' before this sample (both charts)
    bool set_late;              // the sample sets dimension 'late' to late_value
    collected_number late_value;
};

struct sample_times_point {
    int64_t at_s;               // slot time, seconds after sample_times_base_s
    NETDATA_DOUBLE value;       // NAN for a gap
};

struct sample_times_case {
    const char *name;
    int update_every;
    bool store_first;
    const struct sample_times_sample *samples;
    size_t samples_count;
    const struct sample_times_point *points;    // 'events': every slot from the first stored point to the last one
    size_t points_count;
    const struct sample_times_point *late_points;   // 'late', when the case adds it
    size_t late_points_count;
    bool late_float;            // 'late' is a `type=float` dimension
    const char *algorithm;      // of both dimensions; NULL for incremental
    bool ahead_of_wall_clock;   // the times are after the Agent's own clock
    const struct sample_times_point *control_points;    // 'events' of the control chart, when they differ
    size_t control_points_count;
};

// the values of dimension 'events' the chart stored, one per slot, as it stored them
#define SAMPLE_TIMES_STORED_MAX 32
struct sample_times_stored {
    struct sample_times_point points[SAMPLE_TIMES_STORED_MAX];
    size_t count;
    bool incomplete;            // a sample stored more than one slot, or there were more than SAMPLE_TIMES_STORED_MAX
};

struct sample_times_plugin {
    struct plugind cd;
    PARSER *parser;
};

static void sample_times_plugin_start(struct sample_times_plugin *p, int update_every) {
    *p = (struct sample_times_plugin){ .cd = { .update_every = update_every } };
    p->cd.filename = string_strdupz("sample-times-unittest");

    struct parser_user_object user = { .host = localhost, .enabled = 1, .cd = &p->cd };
    p->parser = parser_init(&user, -1, -1, PARSER_INPUT_SPLIT, NULL);
    pluginsd_keywords_init(p->parser, PARSER_INIT_PLUGINSD);
}

// what the Agent does when a plugin exits: its charts become obsolete, its parser goes away
static void sample_times_plugin_stop(struct sample_times_plugin *p, RRDSET *st) {
    if(st)
        rrdset_is_obsolete___safe_from_collector_thread(st);

    pluginsd_process_cleanup(p->parser);
    string_freez(p->cd.filename);
    *p = (struct sample_times_plugin){ 0 };
}

static bool sample_times_command(struct sample_times_plugin *p, const char *fmt, ...) PRINTFLIKE(2, 3);
static bool sample_times_command(struct sample_times_plugin *p, const char *fmt, ...) {
    char line[512];
    va_list args;
    va_start(args, fmt);
    vsnprintfz(line, sizeof(line), fmt, args);
    va_end(args);

    char *input = strdupz(line);
    int rc = parser_action(p->parser, input);
    freez(input);

    if(rc)
        fprintf(stderr, "SAMPLE TIMES unittest: command failed: %s\n", line);

    return rc == 0;
}

static RRDSET *sample_times_define(struct sample_times_plugin *p, const char *id, const struct sample_times_case *tc,
                                   bool with_late) {
    const char *algorithm = tc->algorithm ? tc->algorithm : "incremental";
    if(!sample_times_command(p, "CHART sample_times.%s '' 'Sample times' events/s sample_times sample_times.events "
                                "line 1000 %d '%s'", id, tc->update_every, tc->store_first ? "store_first" : "") ||
       !sample_times_command(p, "DIMENSION events '' %s 1 1", algorithm) ||
       (with_late && !sample_times_command(p, "DIMENSION late '' %s 1 1 '%s'", algorithm,
                                           tc->late_float ? "type=float" : "")))
        return NULL;

    char full_id[RRD_ID_LENGTH_MAX + 1];
    snprintfz(full_id, sizeof(full_id), "sample_times.%s", id);
    return rrdset_find(localhost, full_id, false);
}

static usec_t sample_times_abs_ut(int64_t at_us) {
    return (usec_t)(sample_times_base_s * (int64_t)USEC_PER_SEC + at_us);
}

static bool sample_times_send(struct sample_times_plugin *p, const char *id, const struct sample_times_sample *s) {
    usec_t at_ut = sample_times_abs_ut(s->at_us);

    return sample_times_command(p, "BEGIN sample_times.%s", id) &&
           sample_times_command(p, "SET 'events' = %lld", (long long)s->value) &&
           (!s->set_late || sample_times_command(p, "SET 'late' = %lld", (long long)s->late_value)) &&
           sample_times_command(p, "END %llu %llu 1",
                                (unsigned long long)(at_ut / USEC_PER_SEC), (unsigned long long)(at_ut % USEC_PER_SEC));
}

// Feeds the case to one chart, the samples behind the chart's clock only when with_behind is set. After every
// sample, no stored point and no chart clock may be past the newest collection time sent so far (the first sample's
// clock is aligned to its update_every boundary, plus half a second without store_first). The values 'events' stores
// are recorded in stored.
static RRDSET *sample_times_feed(const struct sample_times_case *tc, const char *id, bool with_behind,
                                 struct sample_times_stored *stored, int *errors) {
    *stored = (struct sample_times_stored){ 0 };

    struct sample_times_plugin p;
    sample_times_plugin_start(&p, tc->update_every);

    bool late = false;
    RRDSET *st = sample_times_define(&p, id, tc, late);
    if(!st) {
        (*errors)++;
        sample_times_plugin_stop(&p, NULL);
        return NULL;
    }

    time_t last_slot_s = st->last_updated.tv_sec;

    usec_t newest_ut = 0, first_clock_ut = 0;
    for(size_t i = 0; i < tc->samples_count; i++) {
        const struct sample_times_sample *s = &tc->samples[i];

        if(s->restart) {
            sample_times_plugin_stop(&p, st);
            sample_times_plugin_start(&p, tc->update_every);
        }

        if(s->restart || s->add_late) {
            late = late || s->add_late;
            if(sample_times_define(&p, id, tc, late) != st) {
                fprintf(stderr, "SAMPLE TIMES unittest '%s': the chart definition did not reach the same chart\n", id);
                (*errors)++;
                break;
            }
        }

        if(s->behind && !with_behind)
            continue;

        if(!sample_times_send(&p, id, s)) {
            (*errors)++;
            break;
        }

        if(st->last_updated.tv_sec != last_slot_s) {
            RRDDIM *rd = rrddim_find(st, "events", false);
            if(!rd || (last_slot_s && st->last_updated.tv_sec - last_slot_s != tc->update_every) ||
               stored->count >= SAMPLE_TIMES_STORED_MAX)
                stored->incomplete = true;
            else
                stored->points[stored->count++] = (struct sample_times_point){
                    .at_s = st->last_updated.tv_sec - sample_times_base_s,
                    .value = rd->collector.last_stored_value,
                };
            last_slot_s = st->last_updated.tv_sec;
        }

        newest_ut = MAX(newest_ut, sample_times_abs_ut(s->at_us));
        usec_t clock_ut = timeval_usec(&st->last_collected_time);
        if(!first_clock_ut)
            first_clock_ut = clock_ut;

        usec_t last_stored_ut = (usec_t)st->last_updated.tv_sec * USEC_PER_SEC;
        if(clock_ut > MAX(newest_ut, first_clock_ut) || last_stored_ut > newest_ut) {
            fprintf(stderr,
                    "SAMPLE TIMES unittest '%s': after the sample at %+.6f s the chart clock is at %+.6f s and its "
                    "last point at %+lld s, past the newest collection time %+.6f s\n",
                    id, (double)s->at_us / USEC_PER_SEC,
                    (double)((int64_t)clock_ut - sample_times_base_s * (int64_t)USEC_PER_SEC) / USEC_PER_SEC,
                    (long long)(st->last_updated.tv_sec - sample_times_base_s),
                    (double)((int64_t)newest_ut - sample_times_base_s * (int64_t)USEC_PER_SEC) / USEC_PER_SEC);
            (*errors)++;
        }
    }

    sample_times_plugin_stop(&p, NULL);
    return st;
}

static bool sample_times_point_matches(const char *id, const char *dimension, time_t end_time_s, NETDATA_DOUBLE value,
                                      const struct sample_times_point *want) {
    bool ok = end_time_s == (time_t)(sample_times_base_s + want->at_s) &&
              (isnan(want->value) ? isnan(value) : (!isnan(value) && fabsndd(value - want->value) < 0.0005));
    if(!ok)
        fprintf(stderr, "SAMPLE TIMES unittest '%s': '%s' point at %+lld s holds " NETDATA_DOUBLE_FORMAT
                ", expected " NETDATA_DOUBLE_FORMAT " at %+lld s\n",
                id, dimension, (long long)(end_time_s - sample_times_base_s), value, want->value,
                (long long)want->at_s);
    return ok;
}

// Checks the dimension's points over the expected slots: each must be at its slot with its value, and the chart's
// last point must be the last expected one. The points are read back from tier 0, or, when stored is given, taken
// from the values the chart stored.
static int sample_times_check_points(const char *id, RRDSET *st, const char *dimension,
                                     const struct sample_times_point *points, size_t points_count,
                                     const struct sample_times_stored *stored) {
    RRDDIM *rd = rrddim_find(st, dimension, false);
    if(!rd) {
        fprintf(stderr, "SAMPLE TIMES unittest '%s': no dimension '%s'\n", id, dimension);
        return 1;
    }

    int errors = 0;
    time_t first_s = (time_t)(sample_times_base_s + points[0].at_s);
    time_t last_s = (time_t)(sample_times_base_s + points[points_count - 1].at_s);

    if(st->last_updated.tv_sec != last_s) {
        fprintf(stderr, "SAMPLE TIMES unittest '%s': last point at %+lld s, expected %+lld s\n",
                id, (long long)(st->last_updated.tv_sec - sample_times_base_s),
                (long long)points[points_count - 1].at_s);
        errors++;
    }

    size_t found = 0;
    if(stored) {
        if(stored->incomplete) {
            fprintf(stderr, "SAMPLE TIMES unittest '%s': '%s' did not store one slot per sample\n", id, dimension);
            errors++;
        }

        for(size_t i = 0; i < stored->count; i++) {
            time_t end_time_s = (time_t)(sample_times_base_s + stored->points[i].at_s);
            if(end_time_s < first_s || end_time_s > last_s)
                continue;

            if(found < points_count &&
               !sample_times_point_matches(id, dimension, end_time_s, stored->points[i].value, &points[found]))
                errors++;
            found++;
        }
    }
    else {
        struct storage_engine_query_handle seqh;
        unittest_storage_engine_query_init(rd->tiers[0].seb, rd->tiers[0].smh, &seqh, first_s, last_s,
                                           STORAGE_PRIORITY_SYNCHRONOUS);

        while(!unittest_storage_engine_query_is_finished(&seqh)) {
            STORAGE_POINT sp = unittest_storage_engine_query_next_metric(&seqh);
            if(found < points_count && !sample_times_point_matches(id, dimension, sp.end_time_s, sp.sum, &points[found]))
                errors++;
            found++;
        }
        unittest_storage_engine_query_finalize(&seqh);
    }

    if(found != points_count) {
        fprintf(stderr, "SAMPLE TIMES unittest '%s': '%s' read %zu points, expected %zu\n",
                id, dimension, found, points_count);
        errors++;
    }

    return errors;
}

static int sample_times_check_chart(const struct sample_times_case *tc, const char *id, RRDSET *st, bool control,
                                   const struct sample_times_stored *stored) {
    // points dated in the future cannot be read back from dbengine: check them as the chart stored them
    const struct sample_times_stored *events_stored = tc->ahead_of_wall_clock ? stored : NULL;

    int errors = (control && tc->control_points_count) ?
        sample_times_check_points(id, st, "events", tc->control_points, tc->control_points_count, events_stored) :
        sample_times_check_points(id, st, "events", tc->points, tc->points_count, events_stored);
    if(tc->late_points_count) {
        if(tc->ahead_of_wall_clock) {
            fprintf(stderr, "SAMPLE TIMES unittest '%s': 'late' cannot be checked ahead of the wall clock\n", id);
            errors++;
        }
        else
            errors += sample_times_check_points(id, st, "late", tc->late_points, tc->late_points_count, NULL);

        RRDDIM *late = rrddim_find(st, "late", false);
        if(late && (rrddim_is_float(late) ? true : false) != tc->late_float) {
            fprintf(stderr, "SAMPLE TIMES unittest '%s': 'late' is %s, expected %s\n",
                    id, rrddim_is_float(late) ? "float" : "int", tc->late_float ? "float" : "int");
            errors++;
        }
    }
    return errors;
}

static int sample_times_run_case(const struct sample_times_case *tc) {
    fprintf(stderr, "SAMPLE TIMES unittest: %s\n", tc->name);

    char test_id[RRD_ID_LENGTH_MAX + 1], control_id[RRD_ID_LENGTH_MAX + 1];
    snprintfz(test_id, sizeof(test_id), "%s_behind", tc->name);
    snprintfz(control_id, sizeof(control_id), "%s_control", tc->name);

    // ahead of the wall clock: an hour after the current time, at a whole multiple of every update_every used here
    if(tc->ahead_of_wall_clock)
        sample_times_base_s = (now_realtime_sec() + 3600) / 60 * 60;

    int errors = 0;
    struct sample_times_stored stored, control_stored;
    RRDSET *st = sample_times_feed(tc, test_id, true, &stored, &errors);
    RRDSET *control = sample_times_feed(tc, control_id, false, &control_stored, &errors);

    if(st && control) {
        errors += sample_times_check_chart(tc, test_id, st, false, &stored);
        errors += sample_times_check_chart(tc, control_id, control, true, &control_stored);

        if(timeval_usec(&st->last_collected_time) != timeval_usec(&control->last_collected_time)) {
            fprintf(stderr, "SAMPLE TIMES unittest '%s': chart clock %llu us, control %llu us\n", tc->name,
                    (unsigned long long)timeval_usec(&st->last_collected_time),
                    (unsigned long long)timeval_usec(&control->last_collected_time));
            errors++;
        }
    }

    rrdset_free(st);
    rrdset_free(control);
    sample_times_base_s = SAMPLE_TIMES_PAST_BASE_S;
    return errors;
}

// A time that reaches a chart without its own collection time (BEGIN without microseconds, or SYNC_CLOCK) is the
// Agent's receipt time. When the chart's clock is ahead of it, the chart must wait, not jump ahead by the difference.
static int sample_times_receipt_time_behind_clock(void) {
    fprintf(stderr, "SAMPLE TIMES unittest: receipt time behind the chart clock\n");

    const struct sample_times_case tc = { .name = "receipt", .update_every = 1 };
    struct sample_times_plugin p;
    sample_times_plugin_start(&p, tc.update_every);

    int errors = 0;
    RRDSET *st = sample_times_define(&p, "receipt", &tc, false);
    const struct sample_times_sample first = { .at_us = 10 * USEC_PER_SEC + 200000, .value = 1 };
    const struct sample_times_sample second = { .at_us = 11 * USEC_PER_SEC + 200000, .value = 2 };
    if(!st || !sample_times_send(&p, "receipt", &first) || !sample_times_send(&p, "receipt", &second)) {
        sample_times_plugin_stop(&p, NULL);
        rrdset_free(st);
        return 1;
    }

    usec_t clock_ut = timeval_usec(&st->last_collected_time);
    struct {
        const char *name;
        int64_t receipt_from_clock_us;
        usec_t duration_ut;
        bool sync_clock;
        usec_t expected_ut;
    } cases[] = {
        { "no interval, 5 s behind", -5 * (int64_t)USEC_PER_SEC, 0, false, 0 },
        { "no interval, at the clock", 0, 0, false, 0 },
        { "no interval, 1 s ahead", (int64_t)USEC_PER_SEC, 0, false, USEC_PER_SEC },
        { "SYNC_CLOCK, 5 s behind", -5 * (int64_t)USEC_PER_SEC, USEC_PER_SEC, true, 0 },
        { "SYNC_CLOCK, 2 s ahead", 2 * (int64_t)USEC_PER_SEC, USEC_PER_SEC, true, 2 * USEC_PER_SEC },
    };

    for(size_t i = 0; i < _countof(cases); i++) {
        usec_t receipt_ut = (usec_t)((int64_t)clock_ut + cases[i].receipt_from_clock_us);
        struct timeval receipt = { .tv_sec = (time_t)(receipt_ut / USEC_PER_SEC),
                                   .tv_usec = (suseconds_t)(receipt_ut % USEC_PER_SEC) };
        if(cases[i].sync_clock)
            rrdset_flag_set(st, RRDSET_FLAG_SYNC_CLOCK);

        rrdset_timed_next(st, receipt, cases[i].duration_ut);
        if(st->usec_since_last_update != cases[i].expected_ut) {
            fprintf(stderr, "SAMPLE TIMES unittest 'receipt': %s: interval %llu us, expected %llu us\n",
                    cases[i].name, (unsigned long long)st->usec_since_last_update,
                    (unsigned long long)cases[i].expected_ut);
            errors++;
        }
    }

    sample_times_plugin_stop(&p, NULL);
    rrdset_free(st);
    return errors;
}

// A child's RBEGIN carries the replayed interval. Its timestamps are decoded as unsigned 64-bit numbers, so a value
// beyond the time_t range wraps negative (on 32-bit time_t from 2^31 on). Such an interval must be refused like any
// other invalid one: the chart keeps its clock and the RSETs that follow store nothing. A valid interval before it
// shows the same chart accepting replay.
static int sample_times_replay_begin_timestamps(void) {
    fprintf(stderr, "SAMPLE TIMES unittest: replay begin timestamps\n");

    const struct sample_times_case tc = { .name = "replay", .update_every = 1 };
    struct sample_times_plugin p;
    sample_times_plugin_start(&p, tc.update_every);
    parser_init_repertoire(p.parser, PARSER_INIT_PLUGINSD | PARSER_INIT_STREAMING);   // RBEGIN is streaming-only

    int errors = 0;
    RRDSET *st = sample_times_define(&p, "replay", &tc, false);
    if(!st) {
        sample_times_plugin_stop(&p, NULL);
        return 1;
    }

    const long long now_s = (long long)now_realtime_sec();
    struct {
        const char *name;
        const char *start, *end;
        bool accepted;
    } cases[] = {
        { "valid interval", NULL, NULL, true },
        // 2^64 - 6 and 2^64 - 1: -6 and -1 as time_t
        { "wrapped negative interval", "18446744073709551610", "18446744073709551615", false },
    };

    char valid_start[30], valid_end[30];
    snprintfz(valid_start, sizeof(valid_start), "%lld", now_s - 10);
    snprintfz(valid_end, sizeof(valid_end), "%lld", now_s - 9);
    cases[0].start = valid_start;
    cases[0].end = valid_end;

    for(size_t i = 0; i < _countof(cases); i++) {
        time_t clock_before_s = st->last_collected_time.tv_sec;
        if(!sample_times_command(&p, "RBEGIN sample_times.replay %s %s %lld", cases[i].start, cases[i].end, now_s)) {
            errors++;
            continue;
        }

        bool accepted = p.parser->user.replay.rset_enabled;
        time_t expected_clock_s = cases[i].accepted ? (time_t)(now_s - 9) : clock_before_s;
        if(accepted != cases[i].accepted || st->last_collected_time.tv_sec != expected_clock_s) {
            fprintf(stderr, "SAMPLE TIMES unittest 'replay': %s: %s, chart clock %lld, expected %s and clock %lld\n",
                    cases[i].name, accepted ? "accepted" : "refused", (long long)st->last_collected_time.tv_sec,
                    cases[i].accepted ? "accepted" : "refused", (long long)expected_clock_s);
            errors++;
        }
    }

    sample_times_plugin_stop(&p, NULL);
    rrdset_free(st);
    return errors;
}

#define SAMPLE_TIMES_CASE(case_name, ue, first, samples_array, points_array) {  \
    .name = (case_name), .update_every = (ue), .store_first = (first),         \
    .samples = (samples_array), .samples_count = _countof(samples_array),      \
    .points = (points_array), .points_count = _countof(points_array) }

#define S(seconds) ((int64_t)((seconds) * 1000000.0 + ((seconds) < 0 ? -0.5 : 0.5)))

// NULL omits the dimension. An empty string sends an explicit empty SET.
static bool sample_times_send_values(struct sample_times_plugin *p, const char *id, int64_t at_us,
                                     const char *events, const char *late) {
    usec_t at_ut = sample_times_abs_ut(at_us);
    return sample_times_command(p, "BEGIN sample_times.%s", id) &&
           (!events || sample_times_command(p, "SET events = %s", events)) &&
           (!late || sample_times_command(p, "SET late = %s", late)) &&
           sample_times_command(p, "END %llu %llu 1",
                                (unsigned long long)(at_ut / USEC_PER_SEC), (unsigned long long)(at_ut % USEC_PER_SEC));
}

// An empty update can advance the chart clock without crossing a storage boundary. The last accepted update
// determines independently for each dimension whether there is a reading to interpolate from.
static int sample_times_absolute_gaps(void) {
    const struct {
        const char *id;
        struct {
            int64_t at_us;
            const char *events, *late;
        } between[3];
        NETDATA_DOUBLE events_at_11, late_at_11;
        bool exact;
    } cases[] = {
        { "empty_before_boundary", {{ S(10.990), "", NULL }}, NAN, NAN },
        { "empty_after_boundary",  {{ S(11.010), "", NULL }}, NAN, NAN },
        { "silent", .events_at_11 = 12.485, .late_at_11 = 12.485 },
        // Same counts and values, but only 'late' has a reading at the last accepted time.
        { "alternating", {{ S(10.500), "11", "" }, { S(10.990), "", "11" }}, NAN, 11.029412 },
        { "rejected_after_empty", {{ S(10.990), "", "11" }, { S(10.990), "12", "" }, { S(10.900), "13", "" }},
          NAN, 11.029412 },
        { "empty_exact", {{ S(10.990), "", "11" }}, NAN, 11.029703, true },
    };

    int errors = 0;
    int saved_gap = gap_when_lost_iterations_above;
    for(size_t i = 0; i < _countof(cases); i++) {
        const char *id = cases[i].id;
        const struct sample_times_case tc = { .update_every = 1, .algorithm = "absolute" };
        struct sample_times_plugin p;
        sample_times_plugin_start(&p, tc.update_every);
        RRDSET *st = sample_times_define(&p, id, &tc, true);

        // At an exact boundary the default threshold would mask an interpolated point at +11.
        gap_when_lost_iterations_above = cases[i].exact ? 5 : saved_gap;
        bool sent = st &&
                    sample_times_send_values(&p, id, S(8.010), "9", "9") &&
                    sample_times_send_values(&p, id, S(9.010), "10", "10") &&
                    sample_times_send_values(&p, id, S(10.010), "11", "11");
        for(size_t j = 0; sent && j < _countof(cases[i].between) && cases[i].between[j].at_us; j++)
            sent = sample_times_send_values(&p, id, cases[i].between[j].at_us,
                                            cases[i].between[j].events, cases[i].between[j].late);

        if(sent && sample_times_send_values(&p, id, cases[i].exact ? S(12) : S(12.010), "14", "14")) {
            const struct sample_times_point events[] = {{ 10, 11 }, { 11, cases[i].events_at_11 }, { 12, 14 }};
            const struct sample_times_point late[] = {{ 10, 11 }, { 11, cases[i].late_at_11 }, { 12, 14 }};
            errors += sample_times_check_points(id, st, "events", events, _countof(events), NULL);
            errors += sample_times_check_points(id, st, "late", late, _countof(late), NULL);
        }
        else
            errors++;

        sample_times_plugin_stop(&p, NULL);
        rrdset_free(st);
    }
    gap_when_lost_iterations_above = saved_gap;
    return errors;
}

// Only 'events' reports in the partial row, so its share is 100%. It can interpolate towards its
// next share, but 'late' has no share to interpolate from. On recovery 'late' contributes 14 of
// 105 in the absolute row and 3 of the 4 new events in the incremental row.
static int sample_times_percentage_gaps(void) {
    const struct {
        const char *id, *algorithm;
        int64_t partial_at_us;
        const char *late;
        NETDATA_DOUBLE events_at_11, late_at_12;
    } cases[] = {
        { "pcent_row_empty",    "percentage-of-absolute-row",    S(10.990), "",    99.86928, 13.333333 },
        { "pcent_row_omitted",  "percentage-of-absolute-row",    S(10.990), NULL,  99.86928, 13.333333 },
        { "pcent_row_after",    "percentage-of-absolute-row",    S(11.010), "",   100,        13.333333 },
        { "pcent_diff_empty",   "percentage-of-incremental-row", S(10.990), "",    99.26471, 75 },
        { "pcent_diff_omitted", "percentage-of-incremental-row", S(10.990), NULL,  99.26471, 75 },
        { "pcent_diff_after",   "percentage-of-incremental-row", S(11.010), "",   100,        75 },
    };

    int errors = 0;
    for(size_t i = 0; i < _countof(cases); i++) {
        const char *id = cases[i].id;
        const struct sample_times_case tc = { .update_every = 1, .algorithm = cases[i].algorithm };
        struct sample_times_plugin p;
        sample_times_plugin_start(&p, tc.update_every);
        RRDSET *st = sample_times_define(&p, id, &tc, true);

        if(st &&
           sample_times_send_values(&p, id, S(8.010), "83", "9") &&
           sample_times_send_values(&p, id, S(9.010), "86", "10") &&
           sample_times_send_values(&p, id, S(10.010), "89", "11") &&
           sample_times_send_values(&p, id, cases[i].partial_at_us, "90", cases[i].late) &&
           sample_times_send_values(&p, id, S(12.010), "91", "14")) {
            const struct sample_times_point events[] = {
                { 11, cases[i].events_at_11 }, { 12, 100 - cases[i].late_at_12 },
            };
            const struct sample_times_point late[] = {{ 11, NAN }, { 12, cases[i].late_at_12 }};
            errors += sample_times_check_points(id, st, "events", events, _countof(events), NULL);
            errors += sample_times_check_points(id, st, "late", late, _countof(late), NULL);
        }
        else
            errors++;

        sample_times_plugin_stop(&p, NULL);
        rrdset_free(st);
    }
    return errors;
}

// A streamed point or replayed collection state replaces the missing reading. A subsequent raw update
// must interpolate from the replacement baseline, even if the last raw update was empty.
static int sample_times_replaced_baseline(bool replay) {
    const char *id = replay ? "baseline_replay" : "baseline_set2";
    const struct sample_times_case tc = { .update_every = 1, .algorithm = "absolute" };
    struct sample_times_plugin p;
    sample_times_plugin_start(&p, tc.update_every);
    parser_init_repertoire(p.parser, PARSER_INIT_PLUGINSD | PARSER_INIT_STREAMING);
    RRDSET *st = sample_times_define(&p, id, &tc, false);

    bool sent = st &&
                sample_times_send_values(&p, id, S(8.010), "9", NULL) &&
                sample_times_send_values(&p, id, S(9.010), "10", NULL) &&
                sample_times_send_values(&p, id, S(9.990), "", NULL);

    const unsigned long long at = sample_times_base_s + 10;
    if(replay) {
        const unsigned long long collected_ut = sample_times_abs_ut(S(10.010));
        sent = sent && rrdhost_receiver_replication_claim(st) &&
               sample_times_command(&p, "RBEGIN sample_times.%s %llu %llu %llu", id, at - 1, at, at) &&
               sample_times_command(&p, "RSET events 11 A") &&
               sample_times_command(&p, "RDSTATE events %llu 11 11 11", collected_ut) &&
               sample_times_command(&p, "RSSTATE %llu %llu", collected_ut, at * USEC_PER_SEC) &&
               sample_times_command(&p, "REND 1 %llu %llu true %llu %llu %llu", at - 2, at, at - 1, at, at);
    }
    else
        sent = sent && sample_times_command(&p, "BEGIN2 sample_times.%s 1 %llu #", id, at) &&
               sample_times_command(&p, "SET2 events 11 # A") &&
               sample_times_command(&p, "END2");

    int errors = 1;
    if(sent && sample_times_send_values(&p, id, S(12.010), "14", NULL)) {
        const struct sample_times_point points[] = {{ 10, 11 }, { 11, replay ? 12.485 : 12.492537 }, { 12, 14 }};
        errors = sample_times_check_points(id, st, "events", points, _countof(points), NULL);
    }

    sample_times_plugin_stop(&p, NULL);
    rrdset_free(st);
    return errors;
}

// A chart silent for longer than the Agent keeps a collection going: rrdset_timed_done() resets it, the long-gap
// branch when it was not updated for more than MAX(entries, 60) iterations, the "too old data" branch when its clock
// is more than `entries` iterations past its last stored point. The first sample after the gap is the new baseline
// and stores no rate; the next one measures its increase from it. Nothing is estimated for the silent interval and
// nothing collected before the gap leaks after it.
#define SAMPLE_TIMES_GAP_UPDATE_EVERY 2
#define SAMPLE_TIMES_GAP_POST 4

struct sample_times_gap_case {
    const char *name;
    bool store_first;
    bool too_old;               // return at exactly `entries` iterations: the "too old data" branch
    const char *algorithm;      // of both dimensions; NULL for incremental
    collected_number pre[3];    // 'events' at +0.2, +2.2 and +4.2 s
    collected_number post[SAMPLE_TIMES_GAP_POST];   // 'events' after the gap, one per update_every
    bool late;                  // 'late' is set before the gap, omitted from the returning sample, set after it
    collected_number late_post[SAMPLE_TIMES_GAP_POST];  // 'late' after the gap (the first one is not sent)
    NETDATA_DOUBLE events;      // increase the post-gap samples of 'events' must store
    NETDATA_DOUBLE late_events; // increase the post-gap samples of 'late' must store
    bool percentages;           // events/late_events are the value of every point stored, not their sum
};

// Reads the points stored for the dimension after the gap: none may be stored at or before baseline_s (the slot of
// the dimension's first value after the gap), every slot after it up to last_s must hold a rate, and those rates must
// sum to the increase measured from that baseline (or, for percentages, each be that value).
static int sample_times_gap_check(const char *id, RRDSET *st, const char *dimension, time_t baseline_s, time_t last_s,
                                  NETDATA_DOUBLE want, bool percentages) {
    RRDDIM *rd = rrddim_find(st, dimension, false);
    if(!rd) {
        fprintf(stderr, "SAMPLE TIMES unittest '%s': no dimension '%s'\n", id, dimension);
        return 1;
    }

    int errors = 0;
    struct storage_engine_query_handle seqh;
    unittest_storage_engine_query_init(rd->tiers[0].seb, rd->tiers[0].smh, &seqh,
                                       baseline_s - 2 * st->update_every, last_s, STORAGE_PRIORITY_SYNCHRONOUS);

    size_t rates = 0;
    NETDATA_DOUBLE sum = 0;
    while(!unittest_storage_engine_query_is_finished(&seqh)) {
        STORAGE_POINT sp = unittest_storage_engine_query_next_metric(&seqh);
        if(isnan(sp.sum))
            continue;

        const char *wrong = NULL;
        if(sp.end_time_s <= baseline_s)
            wrong = "at or before its baseline";
        else if(sp.end_time_s > last_s || (sp.end_time_s - baseline_s) % st->update_every)
            wrong = "not at a slot of the samples after the gap";
        else if(percentages && fabsndd(sp.sum - want) >= 0.0005)
            wrong = "expected the same as the others";

        if(wrong) {
            fprintf(stderr, "SAMPLE TIMES unittest '%s': '%s' stored " NETDATA_DOUBLE_FORMAT " at %+lld s, %s\n",
                    id, dimension, sp.sum, (long long)(sp.end_time_s - sample_times_base_s), wrong);
            errors++;
        }

        sum += sp.sum * st->update_every;
        rates++;
    }
    unittest_storage_engine_query_finalize(&seqh);

    // the points are distinct slots, so with none misplaced this count means none is missing
    size_t slots = (size_t)((last_s - baseline_s) / st->update_every);
    if(rates != slots || (!percentages && fabsndd(sum - want) >= 0.0005)) {
        fprintf(stderr, "SAMPLE TIMES unittest '%s': '%s' stored " NETDATA_DOUBLE_FORMAT " events in %zu points after "
                "its baseline, expected " NETDATA_DOUBLE_FORMAT " in %zu\n", id, dimension, sum, rates, want, slots);
        errors++;
    }

    return errors;
}

static int sample_times_gap_run(const struct sample_times_gap_case *gc) {
    fprintf(stderr, "SAMPLE TIMES unittest: %s\n", gc->name);

    const struct sample_times_case tc = {
        .name = gc->name, .update_every = SAMPLE_TIMES_GAP_UPDATE_EVERY, .store_first = gc->store_first,
        .algorithm = gc->algorithm };
    struct sample_times_plugin p;
    sample_times_plugin_start(&p, tc.update_every);

    RRDSET *st = sample_times_define(&p, gc->name, &tc, gc->late);
    if(!st) {
        sample_times_plugin_stop(&p, NULL);
        return 1;
    }

    int errors = 0;
    bool sent = true;
    const int64_t ue = tc.update_every;
    for(size_t i = 0; i < _countof(gc->pre) && sent; i++) {
        const struct sample_times_sample s = {
            .at_us = S(0.2) + (int64_t)i * ue * USEC_PER_SEC, .value = gc->pre[i],
            .set_late = gc->late, .late_value = 100 + (i ? 1 : 0) };
        sent = sample_times_send(&p, gc->name, &s);
    }

    // the last pre-gap sample is at +4.2 s, the chart's last point at +4 s
    int64_t gap_s = gc->too_old ? (int64_t)st->db.entries * ue : (int64_t)(MAX(st->db.entries, 60) + 10) * ue;
    int64_t returned_s = 4 + gap_s;
    time_t returned_abs_s = (time_t)(sample_times_base_s + returned_s);

    RRDDIM *events = rrddim_find(st, "events", false);
    RRDDIM *late = gc->late ? rrddim_find(st, "late", false) : NULL;
    for(size_t i = 0; i < SAMPLE_TIMES_GAP_POST && sent; i++) {
        const struct sample_times_sample s = {
            .at_us = (returned_s + (int64_t)i * ue) * (int64_t)USEC_PER_SEC + S(0.2), .value = gc->post[i],
            .set_late = gc->late && i > 0, .late_value = gc->late_post[i] };
        usec_t set_after_ut = now_realtime_usec();  // SET stamps a dimension with the Agent's own clock
        if(!(sent = sample_times_send(&p, gc->name, &s)))
            break;

        if(i == 0) {
            // the chart was reset by this sample, which stays its first: the value /api/v1/allmetrics serves is not
            // one from before the gap, and exporters see when this sample was set
            if(st->counter_done != 1) {
                fprintf(stderr, "SAMPLE TIMES unittest '%s': the returning sample did not reset the chart "
                        "(%u collections)\n", gc->name, st->counter_done);
                errors++;
            }
            if(events->collector.counter != 1 || !isnan(events->collector.last_stored_value) ||
               timeval_usec(&events->collector.last_collected_time) < set_after_ut) {
                fprintf(stderr, "SAMPLE TIMES unittest '%s': after the returning sample 'events' has %u "
                        "collections, last stored value " NETDATA_DOUBLE_FORMAT " and set time %llu us, "
                        "expected 1, nan and at least %llu us\n",
                        gc->name, (unsigned)events->collector.counter, events->collector.last_stored_value,
                        (unsigned long long)timeval_usec(&events->collector.last_collected_time),
                        (unsigned long long)set_after_ut);
                errors++;
            }
            if(late && late->collector.counter != 0) {
                fprintf(stderr, "SAMPLE TIMES unittest '%s': 'late', omitted from the returning sample, has %u "
                        "collections, expected 0\n", gc->name, (unsigned)late->collector.counter);
                errors++;
            }
        }
        else if(i == 1 && !netdata_double_isnumber(events->collector.last_stored_value)) {
            fprintf(stderr, "SAMPLE TIMES unittest '%s': the sample after the returning one stored no value\n",
                    gc->name);
            errors++;
        }
    }

    if(!sent)
        errors++;
    else {
        // one slot per sample after the returning one, the chart's last point at the last of them
        time_t last_s = returned_abs_s + (time_t)((SAMPLE_TIMES_GAP_POST - 1) * ue);
        if(st->last_updated.tv_sec != last_s) {
            fprintf(stderr, "SAMPLE TIMES unittest '%s': last point at %+lld s, expected %+lld s\n", gc->name,
                    (long long)(st->last_updated.tv_sec - sample_times_base_s),
                    (long long)(last_s - sample_times_base_s));
            errors++;
        }

        errors += sample_times_gap_check(gc->name, st, "events", returned_abs_s, last_s, gc->events,
                                         gc->percentages);
        if(gc->late)
            errors += sample_times_gap_check(gc->name, st, "late", returned_abs_s + (time_t)ue, last_s,
                                             gc->late_events, gc->percentages);
    }

    sample_times_plugin_stop(&p, NULL);
    rrdset_free(st);
    return errors;
}

static int sample_times_gap_cases(void) {
    static const struct sample_times_gap_case cases[] = {
        // the returning counter is not zero: 5000 is the baseline, 5001 one event (issue #25215 returned 0, 1, 1)
        { .name = "gap", .pre = { 0, 1, 1 }, .post = { 5000, 5001, 5001, 5001 }, .events = 1 },
        { .name = "gap_store_first", .store_first = true,
          .pre = { 0, 1, 1 }, .post = { 5000, 5001, 5001, 5001 }, .events = 1 },
        { .name = "gap_too_old", .too_old = true,
          .pre = { 0, 1, 1 }, .post = { 5000, 5001, 5001, 5001 }, .events = 1 },
        { .name = "gap_too_old_store_first", .too_old = true, .store_first = true,
          .pre = { 0, 1, 1 }, .post = { 5000, 5001, 5001, 5001 }, .events = 1 },
        // the increase up to +4.2 s is not all stored by the slot of +4 s: the remainder belongs before the gap, and
        // the flat counter after it stores nothing
        { .name = "gap_remainder", .pre = { 0, 0, 10 }, .post = { 7000, 7000, 7000, 7000 }, .events = 0 },
        // 'late' misses the returning sample: its first value after the gap is its baseline, the next one an event
        { .name = "gap_late_dimension", .late = true,
          .pre = { 0, 1, 1 }, .post = { 5000, 5001, 5001, 5001 }, .late_post = { 0, 300, 301, 301 },
          .events = 1, .late_events = 1 },
        // percentages of the row's increase: 'late' rejoins 199 above its value before the gap, while only 'events'
        // grows; that jump is no increase, so 'events' is 100% of every increase after the gap
        { .name = "gap_pcent_late_dimension", .algorithm = "percentage-of-incremental-row", .late = true,
          .pre = { 0, 1, 2 }, .post = { 5000, 5001, 5002, 5003 }, .late_post = { 0, 300, 300, 300 },
          .events = 100, .late_events = 0, .percentages = true },
    };

    int errors = 0;
    for(size_t i = 0; i < _countof(cases); i++)
        errors += sample_times_gap_run(&cases[i]);

    return errors;
}

int pluginsd_sample_times_unittest(void) {
    int saved_gap = gap_when_lost_iterations_above;
    // the Agent's effective default: the configured 1 plus the 2 it always adds
    gap_when_lost_iterations_above = 3;

    // The first sample at +0.1 s puts the chart clock at +0.5 s. The plugin's own clock then hands out +0.100001 s
    // and +0.100002 s (as a per-process clock does when its wall clock is behind), and two more samples arrive at
    // +0.3 s and at the clock itself. Counters grow 100/s with the collection time. The Agent's own clock is not
    // behind the chart (the times are far in the past), so the counter baseline carries over.
    static const struct sample_times_sample aligned[] = {
        { S(0.1), 10 },
        { S(0.100001), 10, true }, { S(0.100002), 10, true }, { S(0.3), 30, true }, { S(0.5), 50, true },
        { S(1.1), 110 }, { S(2.1), 210 }, { S(3.1), 310 }, { S(4.1), 410 },
    };
    // the first sample is half a second off its slot: 100 * 0.5/0.6 (and the remainder into the next slot)
    static const struct sample_times_point aligned_points[] = {
        { 1, 250.0 / 3.0 }, { 2, 90.0 + 50.0 / 3.0 }, { 3, 100 }, { 4, 100 },
    };

    // With store_first the first sample's clock is its whole second, and it is stored there (as a counter seen from
    // zero). Samples behind that second, and one at it, follow.
    static const struct sample_times_sample aligned_store_first[] = {
        { S(0.1), 1010 },
        { S(-0.9), 910, true }, { S(-0.5), 950, true }, { S(0.0), 1000, true },
        { S(1.1), 1110 }, { S(2.1), 1210 }, { S(3.1), 1310 }, { S(4.1), 1410 },
    };
    static const struct sample_times_point aligned_store_first_points[] = {
        { 0, 1010 }, { 1, 1000.0 / 11.0 }, { 2, 90.0 + 100.0 / 11.0 }, { 3, 100 }, { 4, 100 },
    };

    // The plugin restarts and the Agent keeps the chart: the new process sends times 30 s behind the chart before
    // its own clock catches up. The times are far in the past, so the Agent's own clock is not behind the chart and
    // the counter baseline carries over (clock_step covers the Agent seeing the step). The control chart restarts at
    // the same point (the restart is checked before the sample is skipped).
    static const struct sample_times_sample retained[] = {
        { S(96.2), 9620 }, { S(97.2), 9720 }, { S(98.2), 9820 }, { S(99.2), 9920 }, { S(100.2), 10020 },
        { S(70.2), 7020, true, true }, { S(71.2), 7120, true }, { S(72.2), 7220, true },
        { S(101.2), 10120 }, { S(102.2), 10220 }, { S(103.2), 10320 },
    };
    static const struct sample_times_point retained_points[] = {
        { 97, 500.0 / 7.0 }, { 98, 80.0 + 200.0 / 7.0 }, { 99, 100 }, { 100, 100 },
        { 101, 100 }, { 102, 100 }, { 103, 100 },
    };

    // Two jobs feed one chart: a slow scrape collected at +2.3 s arrives after the sample of +5.2 s, and a second
    // sample of +5.2 s repeats that time.
    static const struct sample_times_sample out_of_order[] = {
        { S(0.2), 20 }, { S(1.2), 120 }, { S(2.2), 220 }, { S(3.2), 320 }, { S(4.2), 420 }, { S(5.2), 520 },
        { S(2.3), 230, true }, { S(5.2), 530, true },
        { S(6.2), 620 }, { S(7.2), 720 }, { S(8.2), 820 }, { S(9.2), 920 },
    };
    static const struct sample_times_point out_of_order_points[] = {
        { 1, 500.0 / 7.0 }, { 2, 80.0 + 200.0 / 7.0 }, { 3, 100 }, { 4, 100 }, { 5, 100 },
        { 6, 100 }, { 7, 100 }, { 8, 100 }, { 9, 100 },
    };

    // A 10 s job: the scrape of +10.2 s is slow, the tick of +20.2 s is dropped, the scrape of +30.2 s omits the
    // chart. The next sample is placed at +40.2 s; the oldest missed slot is a gap (gap when lost iterations above).
    static const struct sample_times_sample slow_scrape[] = {
        { S(0.2), 20 }, { S(10.2), 1020 }, { S(40.2), 4020 }, { S(50.2), 5020 }, { S(60.2), 6020 },
    };
    static const struct sample_times_point slow_scrape_points[] = {
        { 10, 95.0 / 0.97 }, { 20, NAN }, { 30, 100 }, { 40, 100 }, { 50, 100 }, { 60, 100 },
    };

    // The plugin adds dimension 'late', and its first value arrives in a sample behind the chart. That value must not
    // become the dimension's baseline: its first accepted value (+3.2 s) has no rate yet, the next one has.
    static const struct sample_times_sample late_dimension[] = {
        { S(0.2), 20 }, { S(1.2), 120 }, { S(2.2), 220 },
        { .at_us = S(1.5), .value = 150, .behind = true, .add_late = true, .set_late = true, .late_value = 5000 },
        { .at_us = S(3.2), .value = 320, .set_late = true, .late_value = 5100 },
        { .at_us = S(4.2), .value = 420, .set_late = true, .late_value = 5200 },
        { .at_us = S(5.2), .value = 520, .set_late = true, .late_value = 5300 },
    };
    static const struct sample_times_point late_dimension_points[] = {
        { 1, 500.0 / 7.0 }, { 2, 80.0 + 200.0 / 7.0 }, { 3, 100 }, { 4, 100 }, { 5, 100 },
    };
    static const struct sample_times_point late_dimension_late_points[] = {
        { 3, NAN }, { 4, 80 }, { 5, 100 },
    };

    struct sample_times_case late_dimension_case =
        SAMPLE_TIMES_CASE("late_dimension", 1, false, late_dimension, late_dimension_points);
    late_dimension_case.late_points = late_dimension_late_points;
    late_dimension_case.late_points_count = _countof(late_dimension_late_points);

    // the same with a `type=float` dimension, which takes the float SET path
    struct sample_times_case late_float_dimension_case = late_dimension_case;
    late_float_dimension_case.name = "late_float_dimension";
    late_float_dimension_case.late_float = true;

    // The wall clock steps back 3 s after +3.2 s: the next three samples are stamped +1.2 s to +3.2 s again while the
    // counter keeps growing, and the Agent's own clock is behind the chart too. The first newer sample (+4.2 s) restarts
    // the rate: its value is the new baseline and its slot is a gap, instead of carrying the 400 the counter grew in
    // those 4 s into one point (the control chart, fed without the ignored samples, stores that 340 + 160).
    static const struct sample_times_sample clock_step[] = {
        { S(0.2), 20 }, { S(1.2), 120 }, { S(2.2), 220 }, { S(3.2), 320 },
        { S(1.2), 420, true }, { S(2.2), 520, true }, { S(3.2), 620, true },
        { S(4.2), 720 }, { S(5.2), 820 }, { S(6.2), 920 },
    };
    static const struct sample_times_point clock_step_points[] = {
        { 1, 500.0 / 7.0 }, { 2, 80.0 + 200.0 / 7.0 }, { 3, 100 }, { 4, NAN }, { 5, 80 }, { 6, 100 },
    };
    static const struct sample_times_point clock_step_control_points[] = {
        { 1, 500.0 / 7.0 }, { 2, 80.0 + 200.0 / 7.0 }, { 3, 100 }, { 4, 340 }, { 5, 160 }, { 6, 100 },
    };
    struct sample_times_case clock_step_case = SAMPLE_TIMES_CASE("clock_step", 1, false, clock_step, clock_step_points);
    clock_step_case.ahead_of_wall_clock = true;
    clock_step_case.control_points = clock_step_control_points;
    clock_step_case.control_points_count = _countof(clock_step_control_points);

    const struct sample_times_case cases[] = {
        SAMPLE_TIMES_CASE("aligned", 1, false, aligned, aligned_points),
        SAMPLE_TIMES_CASE("aligned_store_first", 1, true, aligned_store_first, aligned_store_first_points),
        SAMPLE_TIMES_CASE("retained", 1, false, retained, retained_points),
        SAMPLE_TIMES_CASE("out_of_order", 1, false, out_of_order, out_of_order_points),
        SAMPLE_TIMES_CASE("slow_scrape", 10, false, slow_scrape, slow_scrape_points),
        late_dimension_case,
        late_float_dimension_case,
        clock_step_case,
    };

    int errors = 0;
    for(size_t i = 0; i < _countof(cases); i++)
        errors += sample_times_run_case(&cases[i]);

    errors += sample_times_receipt_time_behind_clock();
    errors += sample_times_replay_begin_timestamps();
    errors += sample_times_absolute_gaps();
    errors += sample_times_percentage_gaps();
    errors += sample_times_replaced_baseline(false);
    errors += sample_times_replaced_baseline(true);
    errors += sample_times_gap_cases();

    gap_when_lost_iterations_above = saved_gap;

    fprintf(stderr, "SAMPLE TIMES unittest: %s\n", errors ? "FAILED" : "OK");
    return errors;
}

// SPDX-License-Identifier: GPL-3.0-or-later

#include "stream-sender-internals.h"
#include "stream-replication-sender.h"

#define MAX_REPLICATION_MESSAGE_PERCENT_SENDER_BUFFER 25ULL
#define MAX_SENDER_BUFFER_PERCENTAGE_ALLOWED 50ULL
#define MIN_SENDER_BUFFER_PERCENTAGE_ALLOWED 10ULL

#define WORKER_JOB_FIND_NEXT                            1
#define WORKER_JOB_QUERYING                             2
#define WORKER_JOB_DELETE_ENTRY                         3
#define WORKER_JOB_FIND_CHART                           4
#define WORKER_JOB_PREPARE_QUERY                        5
#define WORKER_JOB_CHECK_CONSISTENCY                    6
#define WORKER_JOB_BUFFER_COMMIT                        7
#define WORKER_JOB_CLEANUP                              8
#define WORKER_JOB_WAIT                                 9

// master thread worker jobs
#define WORKER_JOB_STATISTICS                           10
#define WORKER_JOB_CUSTOM_METRIC_PENDING_REQUESTS       11
#define WORKER_JOB_CUSTOM_METRIC_SKIPPED_NO_ROOM        12
#define WORKER_JOB_CUSTOM_METRIC_COMPLETION             13
#define WORKER_JOB_CUSTOM_METRIC_ADDED                  14
#define WORKER_JOB_CUSTOM_METRIC_DONE                   15
#define WORKER_JOB_CUSTOM_METRIC_SENDER_RESETS          16
#define WORKER_JOB_CUSTOM_METRIC_SENDER_FULL            17

#define ITERATIONS_IDLE_WITHOUT_PENDING_TO_RUN_SENDER_VERIFICATION 30

// requests are served in the order they arrive, in slots of this duration
#define REPLICATION_ARRIVAL_SLOT_SECONDS 30

// requests without data go first, but after this many in a row, a request with data is served
#define REPLICATION_MAX_EMPTY_REQUESTS_IN_A_ROW 10

static struct replication_query_statistics replication_queries = {
        .spinlock = SPINLOCK_INITIALIZER,
        .queries_started = 0,
        .queries_finished = 0,
        .points_read = 0,
        .points_generated = 0,
};

struct replication_query_statistics replication_get_query_statistics(void) {
    spinlock_lock(&replication_queries.spinlock);
    struct replication_query_statistics ret = replication_queries;
    spinlock_unlock(&replication_queries.spinlock);
    return ret;
}

static size_t replication_buffers_allocated = 0;

size_t replication_sender_allocated_buffers(void) {
    return __atomic_load_n(&replication_buffers_allocated, __ATOMIC_RELAXED);
}

// ----------------------------------------------------------------------------
// sending replication replies

struct replication_dimension {
    STORAGE_POINT sp;
    struct storage_engine_query_handle handle;
    bool enabled;
    bool skip;

    DICTIONARY *dict;
    const DICTIONARY_ITEM *rda;
    RRDDIM *rd;
};

struct replication_query {
    RRDSET *st;

    struct {
        time_t first_entry_t;
        time_t last_entry_t;
    } db;

    struct {                         // what the parent requested
        time_t after;
        time_t before;
        bool enable_streaming;
    } request;

    struct {                         // what the child will do
        time_t after;
        time_t before;
        bool enable_streaming;

        bool locked_data_collection;
        bool execute;
        bool interrupted;
        STREAM_CAPABILITIES capabilities;
    } query;

    time_t wall_clock_time;

    size_t points_read;
    size_t points_generated;

    STORAGE_ENGINE_BACKEND backend;
    struct replication_request *rq;

    size_t alloc_size;              // bytes accounted in replication_buffers_allocated for this query
    size_t dimensions;
    struct replication_dimension data[];
};

ALWAYS_INLINE
static struct replication_query *replication_query_prepare(
        RRDSET *st,
        time_t db_first_entry,
        time_t db_last_entry,
        time_t requested_after,
        time_t requested_before,
        bool requested_enable_streaming,
        time_t query_after,
        time_t query_before,
        bool query_enable_streaming,
        time_t wall_clock_time,
        STREAM_CAPABILITIES capabilities,
        bool synchronous
) {
    size_t dimensions = rrdset_number_of_dimensions(st);
    size_t alloc_size = sizeof(struct replication_query) + dimensions * sizeof(struct replication_dimension);
    struct replication_query *q = callocz(1, alloc_size);
    __atomic_add_fetch(&replication_buffers_allocated, alloc_size, __ATOMIC_RELAXED);

    q->alloc_size = alloc_size;
    q->dimensions = dimensions;
    q->st = st;

    q->db.first_entry_t = db_first_entry;
    q->db.last_entry_t = db_last_entry;

    q->request.after = requested_after,
    q->request.before = requested_before,
    q->request.enable_streaming = requested_enable_streaming,

    q->query.after = query_after;
    q->query.before = query_before;
    q->query.enable_streaming = query_enable_streaming;
    q->query.capabilities = capabilities;

    q->wall_clock_time = wall_clock_time;

    if (!q->dimensions || !q->query.after || !q->query.before) {
        q->query.execute = false;
        q->dimensions = 0;
        return q;
    }

    if(q->query.enable_streaming) {
        spinlock_lock(&st->data_collection_lock);
        q->query.locked_data_collection = true;

        if (st->last_updated.tv_sec > q->query.before) {
#ifdef NETDATA_LOG_REPLICATION_REQUESTS
            internal_error(true,
                           "STREAM SND REPLAY: 'host:%s/chart:%s' "
                           "has start_streaming = true, "
                           "adjusting replication before timestamp from %llu to %llu",
                           rrdhost_hostname(st->rrdhost), rrdset_id(st),
                           (unsigned long long) q->query.before,
                           (unsigned long long) st->last_updated.tv_sec
            );
#endif
            q->query.before = MIN(st->last_updated.tv_sec, wall_clock_time);
        }
    }

    q->backend = st->rrdhost->db[0].eng->seb;

    // prepare our array of dimensions
    size_t count = 0;
    RRDDIM *rd;
    rrddim_foreach_read(rd, st) {
        if (unlikely(!rd || !rd_dfe.item || !rrddim_check_upstream_exposed(rd)))
            continue;

        if (unlikely(rd_dfe.counter >= q->dimensions)) {
            internal_error(true,
                           "STREAM SND REPLAY ERROR: 'host:%s/chart:%s' has more dimensions than the replicated ones",
                           rrdhost_hostname(st->rrdhost), rrdset_id(st));
            break;
        }

        struct replication_dimension *d = &q->data[rd_dfe.counter];

        d->dict = rd_dfe.dict;
        d->rda = dictionary_acquired_item_dup(rd_dfe.dict, rd_dfe.item);
        d->rd = rd;

        STORAGE_PRIORITY priority = (synchronous) ? STORAGE_PRIORITY_SYNCHRONOUS_FIRST : STORAGE_PRIORITY_LOW;

        stream_control_replication_query_started();
        storage_engine_query_init(q->backend, rd->tiers[0].smh, &d->handle,
                                  q->query.after, q->query.before, priority);
        d->enabled = true;
        d->skip = false;
        count++;
    }
    rrddim_foreach_done(rd);

    if(!count) {
        // no data for this chart

        q->query.execute = false;

        if(q->query.locked_data_collection) {
            spinlock_unlock(&st->data_collection_lock);
            q->query.locked_data_collection = false;
        }

    }
    else {
        // we have data for this chart

        q->query.execute = true;
    }

    return q;
}

static void replication_send_chart_collection_state(BUFFER *wb, RRDSET *st, STREAM_CAPABILITIES capabilities) {
    bool with_slots = (capabilities & STREAM_CAP_SLOTS) ? true : false;
    NUMBER_ENCODING integer_encoding = (capabilities & STREAM_CAP_IEEE754) ? NUMBER_ENCODING_BASE64 : NUMBER_ENCODING_DECIMAL;
    RRDDIM *rd;
    rrddim_foreach_read(rd, st){
        if (!rrddim_check_upstream_exposed(rd)) continue;

        buffer_fast_strcat(wb, PLUGINSD_KEYWORD_REPLAY_RRDDIM_STATE, sizeof(PLUGINSD_KEYWORD_REPLAY_RRDDIM_STATE) - 1);

        if(with_slots) {
            buffer_fast_strcat(wb, " "PLUGINSD_KEYWORD_SLOT":", sizeof(PLUGINSD_KEYWORD_SLOT) - 1 + 2);
            buffer_print_uint64_encoded(wb, integer_encoding, rd->stream.snd.dim_slot);
        }

        buffer_fast_strcat(wb, " '", 2);
        buffer_fast_strcat(wb, rrddim_id(rd), string_strlen(rd->id));
        buffer_fast_strcat(wb, "' ", 2);
        buffer_print_uint64_encoded(wb, integer_encoding, (usec_t) rd->collector.last_collected_time.tv_sec * USEC_PER_SEC +
                                                          (usec_t) rd->collector.last_collected_time.tv_usec);
        buffer_fast_strcat(wb, " ", 1);

        bool send_double_baseline = rrddim_is_float(rd) && (capabilities & STREAM_CAP_FLOAT_BASELINE);
        if(send_double_baseline)
            buffer_print_netdata_double_encoded(wb, integer_encoding, rrddim_last_collected_as_double(rd));
        else
            buffer_print_int64_encoded(wb, integer_encoding, rrddim_last_collected_raw_int(rd));

        buffer_fast_strcat(wb, " ", 1);
        buffer_print_netdata_double_encoded(wb, integer_encoding, rd->collector.last_calculated_value);
        buffer_fast_strcat(wb, " ", 1);
        buffer_print_netdata_double_encoded(wb, integer_encoding, rd->collector.last_stored_value);
        buffer_fast_strcat(wb, "\n", 1);
    }
    rrddim_foreach_done(rd);

    buffer_fast_strcat(wb, PLUGINSD_KEYWORD_REPLAY_RRDSET_STATE " ", sizeof(PLUGINSD_KEYWORD_REPLAY_RRDSET_STATE) - 1 + 1);
    buffer_print_uint64_encoded(wb, integer_encoding, (usec_t) st->last_collected_time.tv_sec * USEC_PER_SEC + (usec_t) st->last_collected_time.tv_usec);
    buffer_fast_strcat(wb, " ", 1);
    buffer_print_uint64_encoded(wb, integer_encoding, (usec_t) st->last_updated.tv_sec * USEC_PER_SEC + (usec_t) st->last_updated.tv_usec);
    buffer_fast_strcat(wb, "\n", 1);
}

static void replication_query_finalize(BUFFER *wb, struct replication_query *q, bool executed) {
    size_t dimensions = q->dimensions;

    if(wb && q->query.enable_streaming)
        replication_send_chart_collection_state(wb, q->st, q->query.capabilities);

    if(q->query.locked_data_collection) {
        spinlock_unlock(&q->st->data_collection_lock);
        q->query.locked_data_collection = false;
    }

    // release all the dictionary items acquired
    // finalize the queries
    size_t queries = 0;

    for (size_t i = 0; i < dimensions; i++) {
        struct replication_dimension *d = &q->data[i];
        if (unlikely(!d->enabled)) continue;

        storage_engine_query_finalize(&d->handle);
        stream_control_replication_query_finished();

        dictionary_acquired_item_release(d->dict, d->rda);

        // update global statistics
        queries++;
    }

    if(executed) {
        spinlock_lock(&replication_queries.spinlock);
        replication_queries.queries_started += queries;
        replication_queries.queries_finished += queries;
        replication_queries.points_read += q->points_read;
        replication_queries.points_generated += q->points_generated;

        if(q->st && q->st->rrdhost->sender) {
            struct sender_state *s = q->st->rrdhost->sender;
            s->replication.latest_completed_before_t = q->query.before;
        }

        spinlock_unlock(&replication_queries.spinlock);
    }

    __atomic_sub_fetch(&replication_buffers_allocated, q->alloc_size, __ATOMIC_RELAXED);
    freez(q);
}

static void replication_query_align_to_optimal_before(struct replication_query *q) {
    if(!q->query.execute || q->query.enable_streaming)
        return;

    size_t dimensions = q->dimensions;
    time_t expanded_before = 0;

    for (size_t i = 0; i < dimensions; i++) {
        struct replication_dimension *d = &q->data[i];
        if(unlikely(!d->enabled)) continue;

        time_t new_before = storage_engine_align_to_optimal_before(&d->handle);
        if (!expanded_before || new_before < expanded_before)
            expanded_before = new_before;
    }

    if(expanded_before > q->query.before                                 && // it is later than the original
        (expanded_before - q->query.before) / q->st->update_every < 1024 && // it is reasonable (up to a page)
        expanded_before < q->st->last_updated.tv_sec                     && // it is not the chart's last updated time
        expanded_before < q->wall_clock_time)                               // it is not later than the wall clock time
        q->query.before = expanded_before;
}

static bool replication_query_execute(BUFFER *wb, struct replication_query *q, size_t max_msg_size) {
    replication_query_align_to_optimal_before(q);

    bool with_slots = (q->query.capabilities & STREAM_CAP_SLOTS) ? true : false;
    NUMBER_ENCODING integer_encoding = (q->query.capabilities & STREAM_CAP_IEEE754) ? NUMBER_ENCODING_BASE64 : NUMBER_ENCODING_DECIMAL;
    time_t after = q->query.after;
    time_t before = q->query.before;
    size_t dimensions = q->dimensions;
    time_t wall_clock_time = q->wall_clock_time;

    bool finished_with_gap = false;
    size_t points_read = 0, points_generated = 0;

#ifdef NETDATA_LOG_REPLICATION_REQUESTS
    time_t actual_after = 0, actual_before = 0;
#endif

    time_t now = after + 1;
    time_t last_end_time_in_buffer = 0;
    while(now <= before) {
        time_t min_start_time = 0, max_start_time = 0, min_end_time = 0, max_end_time = 0, min_update_every = 0, max_update_every = 0;
        for (size_t i = 0; i < dimensions ;i++) {
            struct replication_dimension *d = &q->data[i];
            if(unlikely(!d->enabled || d->skip)) continue;

            // fetch the first valid point for the dimension
            int max_skip = 1000;
            while(d->sp.end_time_s < now && !storage_engine_query_is_finished(&d->handle) && max_skip-- >= 0) {
                d->sp = storage_engine_query_next_metric(&d->handle);
                points_read++;
            }

            if(max_skip <= 0) {
                d->skip = true;

                nd_log_limit_static_global_var(erl, 1, 0);
                nd_log_limit(&erl, NDLS_DAEMON, NDLP_ERR,
                            "STREAM SND REPLAY: 'host:%s/chart:%s/dim:%s': db does not advance the query "
                            "beyond time %llu (tried 1000 times to get the next point and always got back a point in the past)",
                            rrdhost_hostname(q->st->rrdhost), rrdset_id(q->st), rrddim_id(d->rd),
                            (unsigned long long) now);

                continue;
            }

            if(unlikely(d->sp.end_time_s < now || d->sp.end_time_s < d->sp.start_time_s))
                // this dimension does not provide any data
                continue;

            time_t update_every = d->sp.end_time_s - d->sp.start_time_s;
            if(unlikely(!update_every))
                update_every = q->st->update_every;

            if(unlikely(!min_update_every))
                min_update_every = update_every;

            if(unlikely(!min_start_time))
                min_start_time = d->sp.start_time_s;

            if(unlikely(!min_end_time))
                min_end_time = d->sp.end_time_s;

            min_update_every = MIN(min_update_every, update_every);
            max_update_every = MAX(max_update_every, update_every);

            min_start_time = MIN(min_start_time, d->sp.start_time_s);
            max_start_time = MAX(max_start_time, d->sp.start_time_s);

            min_end_time = MIN(min_end_time, d->sp.end_time_s);
            max_end_time = MAX(max_end_time, d->sp.end_time_s);
        }

        if (unlikely(min_update_every != max_update_every ||
                     min_start_time != max_start_time)) {

            time_t fix_min_start_time;
            if(last_end_time_in_buffer &&
                last_end_time_in_buffer >= min_start_time &&
                last_end_time_in_buffer <= max_start_time) {
                fix_min_start_time = last_end_time_in_buffer;
            }
            else
                fix_min_start_time = min_end_time - min_update_every;

#ifdef NETDATA_INTERNAL_CHECKS
            nd_log_limit_static_global_var(erl, 1, 0);
            nd_log_limit(&erl,  NDLS_DAEMON, NDLP_WARNING,
                         "STREAM SND REPLAY WARNING: 'host:%s/chart:%s' misaligned dimensions, "
                         "update every (min: %" PRId64 ", max: %" PRId64 "), "
                         "start time (min: %" PRId64 ", max: %" PRId64 "), "
                         "end time (min %" PRId64 ", max %" PRId64 "), "
                         "now %" PRId64 ", last end time sent %" PRId64 ", "
                         "min start time is fixed to %" PRId64,
                        rrdhost_hostname(q->st->rrdhost), rrdset_id(q->st),
                        (int64_t)min_update_every, (int64_t)max_update_every,
                        (int64_t)min_start_time, (int64_t)max_start_time,
                        (int64_t)min_end_time, (int64_t)max_end_time,
                        (int64_t)now, (int64_t)last_end_time_in_buffer,
                        (int64_t)fix_min_start_time
                        );
#endif

            min_start_time = fix_min_start_time;
        }

        if(likely(min_start_time <= now && min_end_time >= now)) {
            // we have a valid point

            if (unlikely(min_end_time == min_start_time))
                min_start_time = min_end_time - q->st->update_every;

#ifdef NETDATA_LOG_REPLICATION_REQUESTS
            if (unlikely(!actual_after))
                actual_after = min_end_time;

            actual_before = min_end_time;
#endif

            if(buffer_strlen(wb) > max_msg_size && last_end_time_in_buffer) {
                q->query.before = last_end_time_in_buffer;

                // CRITICAL: When splitting a response due to buffer overflow, we MUST set
                // enable_streaming=false to prevent data loss. If we send start_streaming=true
                // with partial data, the parent will think replication is complete when we've
                // actually truncated the requested interval, causing permanent data loss.
                //
                // The parent-side stuck detection will handle infinite loops differently by:
                // 1. Detecting when no progress is made after multiple rounds
                // 2. Explicitly marking replication as FINISHED before sending final request
                // 3. Handling the child's response appropriately whether it says true or false
                q->query.enable_streaming = false;

                internal_error(
                    true,
                    "STREAM SND REPLAY: current remaining sender buffer of %zu bytes cannot fit the "
                    "message size %zu bytes for chart '%s' of host '%s'. "
                    "Sending partial replication response %" PRId64 " to %" PRId64 ", %s "
                    "(original: %" PRId64 " to %" PRId64 ", %s).",
                    buffer_strlen(wb), max_msg_size, rrdset_id(q->st), rrdhost_hostname(q->st->rrdhost),
                    (int64_t)q->query.after, (int64_t)q->query.before, q->query.enable_streaming?"true":"false",
                    (int64_t)q->request.after, (int64_t)q->request.before, q->request.enable_streaming?"true":"false");

                q->query.interrupted = true;

                break;
            }
            last_end_time_in_buffer = min_end_time;

            buffer_fast_strcat(wb, PLUGINSD_KEYWORD_REPLAY_BEGIN, sizeof(PLUGINSD_KEYWORD_REPLAY_BEGIN) - 1);

            if(with_slots) {
                buffer_fast_strcat(wb, " "PLUGINSD_KEYWORD_SLOT":", sizeof(PLUGINSD_KEYWORD_SLOT) - 1 + 2);
                buffer_print_uint64_encoded(wb, integer_encoding, q->st->stream.snd.chart_slot);
            }

            buffer_fast_strcat(wb, " '' ", 4);
            buffer_print_uint64_encoded(wb, integer_encoding, min_start_time);
            buffer_fast_strcat(wb, " ", 1);
            buffer_print_uint64_encoded(wb, integer_encoding, min_end_time);
            buffer_fast_strcat(wb, " ", 1);
            buffer_print_uint64_encoded(wb, integer_encoding, wall_clock_time);
            buffer_fast_strcat(wb, "\n", 1);

            // output the replay values for this time
            for (size_t i = 0; i < dimensions; i++) {
                struct replication_dimension *d = &q->data[i];
                if (unlikely(!d->enabled)) continue;

                if (likely( d->sp.start_time_s <= min_end_time &&
                            d->sp.end_time_s >= min_end_time &&
                            !storage_point_is_unset(d->sp) &&
                            !storage_point_is_gap(d->sp))) {

                    buffer_fast_strcat(wb, PLUGINSD_KEYWORD_REPLAY_SET, sizeof(PLUGINSD_KEYWORD_REPLAY_SET) - 1);

                    if(with_slots) {
                        buffer_fast_strcat(wb, " "PLUGINSD_KEYWORD_SLOT":", sizeof(PLUGINSD_KEYWORD_SLOT) - 1 + 2);
                        buffer_print_uint64_encoded(wb, integer_encoding, d->rd->stream.snd.dim_slot);
                    }

                    buffer_fast_strcat(wb, " \"", 2);
                    buffer_fast_strcat(wb, rrddim_id(d->rd), string_strlen(d->rd->id));
                    buffer_fast_strcat(wb, "\" ", 2);
                    buffer_print_netdata_double_encoded(wb, integer_encoding, d->sp.sum);
                    buffer_fast_strcat(wb, " ", 1);
                    buffer_print_sn_flags(wb, d->sp.flags, q->query.capabilities & STREAM_CAP_INTERPOLATED);
                    buffer_fast_strcat(wb, "\n", 1);

                    points_generated++;
                }
            }

            now = min_end_time + 1;
        }
        else if(unlikely(min_end_time < now))
            // the query does not progress
            break;
        else {
            // we have gap - all points are in the future
            now = min_start_time;

            if(min_start_time > before && !points_generated) {
                before = q->query.before = min_start_time - 1;
                finished_with_gap = true;
                break;
            }
        }
    }

#ifdef NETDATA_LOG_REPLICATION_REQUESTS
    if(actual_after) {
        char actual_after_buf[LOG_DATE_LENGTH + 1], actual_before_buf[LOG_DATE_LENGTH + 1];
        log_date(actual_after_buf, LOG_DATE_LENGTH, actual_after);
        log_date(actual_before_buf, LOG_DATE_LENGTH, actual_before);
        internal_error(true,
                       "STREAM SND REPLAY: 'host:%s/chart:%s': sending data %llu [%s] to %llu [%s] (requested %llu [delta %lld] to %llu [delta %lld])",
                       rrdhost_hostname(q->st->rrdhost), rrdset_id(q->st),
                       (unsigned long long)actual_after, actual_after_buf, (unsigned long long)actual_before, actual_before_buf,
                       (unsigned long long)after, (long long)(actual_after - after), (unsigned long long)before, (long long)(actual_before - before));
    }
    else
        internal_error(true,
                       "STREAM SND REPLAY: 'host:%s/chart:%s': nothing to send (requested %llu to %llu)",
                       rrdhost_hostname(q->st->rrdhost), rrdset_id(q->st),
                       (unsigned long long)after, (unsigned long long)before);
#endif // NETDATA_LOG_REPLICATION_REQUESTS

    q->points_read += points_read;
    q->points_generated += points_generated;

    if(last_end_time_in_buffer < before - q->st->update_every)
        finished_with_gap = true;

    return finished_with_gap;
}

ALWAYS_INLINE
static struct replication_query *replication_response_prepare(
        RRDSET *st,
        bool requested_enable_streaming,
        time_t requested_after,
        time_t requested_before,
        STREAM_CAPABILITIES capabilities,
        bool synchronous,
        bool defer_streaming
        ) {

    bool query_enable_streaming = requested_enable_streaming;
    time_t query_after = requested_after;
    time_t query_before = requested_before;

    time_t wall_clock_time = now_realtime_sec();

    if(query_after > query_before)
        SWAP(query_before, query_after);

    if(!query_after || !query_before || query_after > wall_clock_time) {
        query_after = 0;
        query_before = 0;
        query_enable_streaming = true;
    }
    else if(query_before >= nd_time_t_add_saturating(wall_clock_time, -((intmax_t)st->update_every * 100))) {
        query_before = wall_clock_time;
        query_enable_streaming = true;
    }

    time_t db_first_entry = 0, db_last_entry = 0;
    rrdset_get_retention_of_tier_for_collected_chart(
        st, &db_first_entry, &db_last_entry, wall_clock_time, 0);

    if(query_after && query_before) {
        if (query_after < db_first_entry)
            query_after = db_first_entry;

        if (query_before > db_last_entry)
            query_before = db_last_entry;

        if (query_after > query_before)
            SWAP(query_after, query_before);

        if (query_enable_streaming || query_before >= db_last_entry) {
            query_before = db_last_entry;
            query_enable_streaming = true;
        }
    }

    // A query that enables streaming takes the chart's data collection lock
    // and holds it until the reply is sent. Prefetch must not prepare it:
    // the slot may wait behind other queries and replication throttling,
    // stalling the chart's collection. Return NULL, so that it is prepared
    // when it is executed.
    if(defer_streaming && query_enable_streaming)
        return NULL;

    return replication_query_prepare(
            st,
            db_first_entry, db_last_entry,
            requested_after, requested_before, requested_enable_streaming,
            query_after, query_before, query_enable_streaming,
            wall_clock_time, capabilities, synchronous);
}

static inline void replication_response_cancel_and_finalize(struct replication_query *q) {
    if(!q) return;
    replication_query_finalize(NULL, q, false);
}

static bool sender_is_still_connected_for_this_request(struct replication_request *rq);
static void replication_replied_add(void);

bool replication_response_execute_finalize_and_send(struct replication_query *q, size_t max_msg_size, bool workers) {
    bool with_slots = (q->query.capabilities & STREAM_CAP_SLOTS) ? true : false;
    NUMBER_ENCODING integer_encoding = (q->query.capabilities & STREAM_CAP_IEEE754) ? NUMBER_ENCODING_BASE64 : NUMBER_ENCODING_DECIMAL;
    struct replication_request *rq = q->rq;
    RRDSET *st = q->st;
    RRDHOST *host = st->rrdhost;

    // we might want to optimize this by filling a temporary buffer
    // and copying the result to the host's buffer in order to avoid
    // holding the host's buffer lock for too long
    BUFFER *wb = sender_thread_buffer(host->sender, REPLICATION_THREAD_BUFFER_INITIAL_SIZE);

    buffer_fast_strcat(wb, PLUGINSD_KEYWORD_REPLAY_BEGIN, sizeof(PLUGINSD_KEYWORD_REPLAY_BEGIN) - 1);

    if(with_slots) {
        buffer_fast_strcat(wb, " "PLUGINSD_KEYWORD_SLOT":", sizeof(PLUGINSD_KEYWORD_SLOT) - 1 + 2);
        buffer_print_uint64_encoded(wb, integer_encoding, q->st->stream.snd.chart_slot);
    }

    buffer_fast_strcat(wb, " '", 2);
    buffer_fast_strcat(wb, rrdset_id(st), string_strlen(st->id));
    buffer_fast_strcat(wb, "'\n", 2);

    bool locked_data_collection = q->query.locked_data_collection;
    q->query.locked_data_collection = false;

    bool finished_with_gap = false;
    if(q->query.execute)
        finished_with_gap = replication_query_execute(wb, q, max_msg_size);

    time_t after = q->query.after;
    time_t before = q->query.before;
    bool enable_streaming = q->query.enable_streaming;

    replication_query_finalize(wb, q, q->query.execute);
    q = NULL; // IMPORTANT: q is invalid now

    // get a fresh retention to send to the parent
    time_t wall_clock_time = now_realtime_sec();
    time_t db_first_entry, db_last_entry;
    rrdset_get_retention_of_tier_for_collected_chart(st, &db_first_entry, &db_last_entry, wall_clock_time, 0);

    // end with first/last entries we have, and the first start time and
    // last end time of the data we sent

    buffer_fast_strcat(wb, PLUGINSD_KEYWORD_REPLAY_END " ", sizeof(PLUGINSD_KEYWORD_REPLAY_END) - 1 + 1);
    buffer_print_int64_encoded(wb, integer_encoding, st->update_every);
    buffer_fast_strcat(wb, " ", 1);
    buffer_print_uint64_encoded(wb, integer_encoding, db_first_entry);
    buffer_fast_strcat(wb, " ", 1);
    buffer_print_uint64_encoded(wb, integer_encoding, db_last_entry);

    buffer_fast_strcat(wb, enable_streaming ? " true  " : " false ", 7);

    buffer_print_uint64_encoded(wb, integer_encoding, after);
    buffer_fast_strcat(wb, " ", 1);
    buffer_print_uint64_encoded(wb, integer_encoding, before);
    buffer_fast_strcat(wb, " ", 1);
    buffer_print_uint64_encoded(wb, integer_encoding, wall_clock_time);
    buffer_fast_strcat(wb, "\n", 1);

    if(workers) worker_is_busy(WORKER_JOB_BUFFER_COMMIT);
    sender_commit(host->sender, wb, STREAM_TRAFFIC_TYPE_REPLICATION);
    if(workers) worker_is_busy(WORKER_JOB_CLEANUP);
    __atomic_add_fetch(&host->stream.snd.status.replication.counter_out, 1, __ATOMIC_RELAXED);
    replication_replied_add();

    if(enable_streaming) {
#ifdef REPLICATION_TRACKING
        st->stream.snd.who = REPLAY_WHO_FINISHED;
#endif

        if(sender_is_still_connected_for_this_request(rq)) {
            // enable normal streaming if we have to
            // but only if the sender buffer has not been flushed since we started

            RRDSET_FLAGS old = rrdset_flag_set_and_clear(st, RRDSET_FLAG_SENDER_REPLICATION_FINISHED, RRDSET_FLAG_SENDER_REPLICATION_IN_PROGRESS);
            if(!(old & RRDSET_FLAG_SENDER_REPLICATION_FINISHED)) {
                if(rrdhost_sender_replicating_charts_minus_one(st->rrdhost) == 0)
                    pulse_host_status(st->rrdhost, PULSE_HOST_STATUS_SND_RUNNING, 0);

                if(!finished_with_gap)
                    st->stream.snd.resync_time_s = 0;

#ifdef NETDATA_LOG_REPLICATION_REQUESTS
                internal_error(true, "STREAM SND REPLAY: 'host:%s/chart:%s' streaming starts",
                           rrdhost_hostname(st->rrdhost), rrdset_id(st));
#endif
            }
            else
                internal_error(
                    true,
                    "STREAM SND REPLAY ERROR: 'host:%s/chart:%s' "
                    "received start streaming command, but the chart was not in progress replicating",
                    rrdhost_hostname(st->rrdhost), rrdset_id(st));
        }
    }
    else {
#ifdef REPLICATION_TRACKING
        st->stream.snd.who = REPLAY_WHO_THEM;
#endif
    }

    if(locked_data_collection)
        spinlock_unlock(&st->data_collection_lock);

    return enable_streaming;
}

// ----------------------------------------------------------------------------
// replication thread

// replication request in sender DICTIONARY
// used for de-duplicating the requests
struct replication_request {
    struct sender_state *sender;        // the sender we should put the reply at
    STRING *chart_id;                   // the chart of the request
    time_t after;                       // the start time of the query (maybe zero) - part of the sorting key
    time_t before;                      // the end time of the query (maybe zero)

    usec_t sender_circular_buffer_last_flush_ut;        // the timestamp of the sender, at the time we indexed this request
    Word_t arrival_slot;                // when the request was received - it does not change while the request waits
    Word_t unique_id;                   // auto-increment, later requests have bigger

    bool start_streaming;               // true, when the parent wants to send the rest of the data (before is overwritten) and enable normal streaming
    bool indexed_in_judy;               // true when the request is indexed in judy
    bool not_indexed_buffer_full;       // true when the request is not indexed because the sender is full
    bool not_indexed_preprocessing;     // true when the request is not indexed, but it is pending in preprocessing

    // prepare ahead members - preprocessing
    bool found;                         // used as a result boolean for the find call
    bool executed;                      // used to detect if we have skipped requests while preprocessing
    RRDSET *st;                         // caching of the chart during preprocessing
    struct replication_query *q;        // the preprocessing query initialization
};

// replication sort entry in JudyL array
// used for sorting all requests, across all nodes, by arrival slot, then 'after', then unique id:
//  - the arrival slot limits how long a request can be overtaken by the ones that come after it
//  - 'after' keeps together the queries that are likely to load the same extents
struct replication_sort_entry {
    struct replication_request *rq;

    size_t unique_id;              // used as a key to identify the sort entry - we never access its contents
};

// the global variables for the replication thread
static struct replication_thread {
    ARAL *aral_rse;

    SPINLOCK spinlock;

    struct {
        size_t pending;                 // number of requests pending in the queue

        // statistics
        size_t added;                   // number of requests added to the queue
        size_t removed;                 // number of requests removed from the queue
        size_t pending_no_room;         // number of requests skipped, because the sender has no room for responses
        size_t senders_full;             // number of times a sender reset our last position in the queue
        size_t sender_resets;           // number of times a sender reset our last position in the queue

        struct {
            Pvoid_t with_data;          // arrival slot -> after -> unique id -> replication_sort_entry
            Pvoid_t empty;              // the same, for requests with after = 0: there is no data to send, but
                                        // the chart is not streamed until they are answered
            size_t empty_in_a_row;      // number of empty requests served since the last one with data
        } queue;

    } unsafe;                           // protected from replication_recursive_lock()

    struct {
        Word_t unique_id;               // the last unique id we gave to a request (auto-increment, starting from 1)
        size_t received;                // the number of replication requests received
        size_t executed;                // the number of replication requests executed
        size_t replied;
        size_t in_flight;               // the number of requests picked from the queue, but not finished yet
        size_t error_not_found;         // the number of replication requests ignored because the chart was not found
        size_t error_duplicate;         // the number of replication requests found duplicate (same chart)
        size_t error_flushed;           // the number of replication requests deleted due to disconnections
        int64_t memory;                 // the total memory allocated by replication
    } atomic;                           // access should be with atomic operations

    struct {
        // same as the atomic versions, for finding the delta over time
        size_t last_received;
        size_t last_executed;
        size_t last_replied;
        size_t last_error_flushed;
        size_t last_error_duplicate;
        size_t last_error_not_found;

        ND_THREAD **threads_ptrs;
        size_t threads;
    } main_thread;                      // access is allowed only by the main thread

} replication_globals = {
        .aral_rse = NULL,
        .spinlock = SPINLOCK_INITIALIZER,
        .unsafe = {
                .pending = 0,

                .added = 0,
                .removed = 0,
                .pending_no_room = 0,
                .sender_resets = 0,
                .senders_full = 0,

                .queue = {
                        .with_data = NULL,
                        .empty = NULL,
                        .empty_in_a_row = 0,
                },
        },
        .atomic = {
                .unique_id = 0,
                .executed = 0,
                .in_flight = 0,
                .memory = 0,
        },
        .main_thread = {
                .last_executed = 0,
                .threads = 0,
                .threads_ptrs = NULL,
        },
};

int64_t replication_sender_allocated_memory(void) {
    return __atomic_load_n(&replication_globals.atomic.memory, __ATOMIC_RELAXED);
}

static inline bool replication_recursive_lock_mode(char mode) {
    static __thread int recursions = 0;

    if(mode == 'L') { // (L)ock
        if(++recursions == 1)
            spinlock_lock(&replication_globals.spinlock);
    }
    else if(mode == 'U') { // (U)nlock
        if(--recursions == 0)
            spinlock_unlock(&replication_globals.spinlock);
    }
    else if(mode == 'C') { // (C)heck
        if(recursions > 0)
            return true;
        else
            return false;
    }
    else
        fatal("REPLICATION: unknown lock mode '%c'", mode);

#ifdef NETDATA_INTERNAL_CHECKS
    if(recursions < 0)
        fatal("REPLICATION: recursions is %d", recursions);
#endif

    return true;
}

#define replication_recursive_lock() replication_recursive_lock_mode('L')
#define replication_recursive_unlock() replication_recursive_lock_mode('U')
#define fatal_when_replication_is_not_locked_for_me() do { \
    if(!replication_recursive_lock_mode('C')) \
        fatal("REPLICATION: reached %s, but replication is not locked by this thread.", __FUNCTION__); \
} while(0)

// ----------------------------------------------------------------------------
// replication sort entry management

static inline struct replication_sort_entry *replication_sort_entry_create(struct replication_request *rq) {
    struct replication_sort_entry *rse = aral_mallocz(replication_globals.aral_rse);
    __atomic_add_fetch(&replication_globals.atomic.memory, sizeof(struct replication_sort_entry), __ATOMIC_RELAXED);

    stream_sender_pending_replication_requests_plus_one(rq->sender);

    // copy the request
    rse->rq = rq;
    rse->unique_id = __atomic_add_fetch(&replication_globals.atomic.unique_id, 1, __ATOMIC_SEQ_CST);

    // save the unique id into the request, to be able to delete it later
    rq->unique_id = rse->unique_id;
    rq->indexed_in_judy = false;
    rq->not_indexed_buffer_full = false;
    rq->not_indexed_preprocessing = false;
    return rse;
}

static void replication_sort_entry_destroy(struct replication_sort_entry *rse) {
    aral_freez(replication_globals.aral_rse, rse);
    __atomic_sub_fetch(&replication_globals.atomic.memory, sizeof(struct replication_sort_entry), __ATOMIC_RELAXED);
}

// the position of an entry in the queue
struct replication_queue_position {
    Pvoid_t *slots;                     // the root: arrival slot -> afters
    Pvoid_t *afters;                    // in slots: after -> ids
    Pvoid_t *ids;                       // in afters: unique id -> replication_sort_entry
};

static inline Pvoid_t *replication_queue_of_request(struct replication_request *rq) {
    return rq->after ? &replication_globals.unsafe.queue.with_data : &replication_globals.unsafe.queue.empty;
}

static inline Pvoid_t *replication_queue_insert_unsafe(Pvoid_t *judy, Word_t key) {
    Pvoid_t *value = JudyLIns(judy, key, PJE0);
    if(unlikely(!value || value == PJERR))
        fatal("REPLICATION: corrupted queue judyL");
    return value;
}

static void replication_sort_entry_add(struct replication_request *rq) {
    if(unlikely(stream_sender_replication_buffer_full_get(rq->sender))) {
        rq->indexed_in_judy = false;
        rq->not_indexed_buffer_full = true;
        rq->not_indexed_preprocessing = false;
        replication_recursive_lock();
        replication_globals.unsafe.pending_no_room++;
        replication_recursive_unlock();
        return;
    }

    // cache this, because it will be changed
    bool decrement_no_room = rq->not_indexed_buffer_full;

    struct replication_sort_entry *rse = replication_sort_entry_create(rq);

    replication_recursive_lock();

    if(decrement_no_room)
        replication_globals.unsafe.pending_no_room--;

    replication_globals.unsafe.added++;
    replication_globals.unsafe.pending++;

    JudyAllocThreadPulseReset();

    Pvoid_t *afters = replication_queue_insert_unsafe(replication_queue_of_request(rq), rq->arrival_slot);
    Pvoid_t *ids = replication_queue_insert_unsafe(afters, (Word_t)rq->after);
    *replication_queue_insert_unsafe(ids, rq->unique_id) = rse;

    rq->indexed_in_judy = true;
    rq->not_indexed_buffer_full = false;
    rq->not_indexed_preprocessing = false;

    replication_recursive_unlock();

    __atomic_add_fetch(&replication_globals.atomic.memory, JudyAllocThreadPulseGetAndReset(), __ATOMIC_RELAXED);
}

static void replication_sort_entry_unlink_and_free_unsafe(struct replication_sort_entry *rse, struct replication_queue_position *pos, bool preprocessing) {
    fatal_when_replication_is_not_locked_for_me();

    replication_globals.unsafe.removed++;
    replication_globals.unsafe.pending--;

    stream_sender_pending_replication_requests_minus_one(rse->rq->sender);

    rse->rq->indexed_in_judy = false;
    rse->rq->not_indexed_preprocessing = preprocessing;

    JudyAllocThreadPulseReset();

    // delete it, together with the levels it leaves empty
    JudyLDel(pos->ids, rse->rq->unique_id, PJE0);
    if(!*pos->ids) {
        JudyLDel(pos->afters, (Word_t)rse->rq->after, PJE0);
        if(!*pos->afters)
            JudyLDel(pos->slots, rse->rq->arrival_slot, PJE0);
    }

    // free memory
    replication_sort_entry_destroy(rse);

    __atomic_add_fetch(&replication_globals.atomic.memory, JudyAllocThreadPulseGetAndReset(), __ATOMIC_RELAXED);
}

static void replication_sort_entry_del(struct replication_request *rq, bool buffer_full) {
    struct replication_sort_entry *rse_to_delete = NULL;

    replication_recursive_lock();
    if(rq->indexed_in_judy) {

        struct replication_queue_position pos = { .slots = replication_queue_of_request(rq) };
        pos.afters = JudyLGet(*pos.slots, rq->arrival_slot, PJE0);
        pos.ids = pos.afters ? JudyLGet(*pos.afters, (Word_t)rq->after, PJE0) : NULL;
        Pvoid_t *our_item_pptr = pos.ids ? JudyLGet(*pos.ids, rq->unique_id, PJE0) : NULL;
        if (our_item_pptr) {
            rse_to_delete = *our_item_pptr;
            replication_sort_entry_unlink_and_free_unsafe(rse_to_delete, &pos, false);

            if(buffer_full) {
                replication_globals.unsafe.pending_no_room++;
                rq->not_indexed_buffer_full = true;
            }
        }

        if (!rse_to_delete)
            fatal("STREAM SND REPLAY: 'host:%s/chart:%s' Cannot find sort entry to delete for time %" PRId64 ".",
                  rrdhost_hostname(rq->sender->host), string2str(rq->chart_id), (int64_t)rq->after);

    }

    replication_recursive_unlock();
}

// the queue to serve next: requests without data go first, but not without a limit
static inline Pvoid_t *replication_queue_next_unsafe(void) {
    Pvoid_t *with_data = &replication_globals.unsafe.queue.with_data;
    Pvoid_t *empty = &replication_globals.unsafe.queue.empty;

    if(*empty && (!*with_data ||
        replication_globals.unsafe.queue.empty_in_a_row < REPLICATION_MAX_EMPTY_REQUESTS_IN_A_ROW)) {
        replication_globals.unsafe.queue.empty_in_a_row++;
        return empty;
    }

    replication_globals.unsafe.queue.empty_in_a_row = 0;
    return with_data;
}

ALWAYS_INLINE_HOT
static struct replication_request replication_request_get_first_available() {
    struct replication_request rq_to_return = (struct replication_request){ .found = false };

    replication_recursive_lock();

    struct replication_queue_position pos = { .slots = replication_queue_next_unsafe() };
    if(*pos.slots) {
        // levels that become empty are deleted, so the first entry of each level always leads to a request
        Word_t slot = 0, after = 0, unique_id = 0;
        pos.afters = JudyLFirst(*pos.slots, &slot, PJE0);
        pos.ids = JudyLFirst(*pos.afters, &after, PJE0);
        struct replication_sort_entry *rse = *JudyLFirst(*pos.ids, &unique_id, PJE0);

        // copy the request to return it
        rq_to_return = *rse->rq;
        rq_to_return.chart_id = string_dup(rq_to_return.chart_id);
        rq_to_return.found = true;

        replication_sort_entry_unlink_and_free_unsafe(rse, &pos, true);
        __atomic_add_fetch(&replication_globals.atomic.in_flight, 1, __ATOMIC_RELAXED);
    }

    replication_recursive_unlock();
    return rq_to_return;
}

// ----------------------------------------------------------------------------
// replication request management

static void replication_request_react_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value __maybe_unused, void *sender_state __maybe_unused) {
    struct sender_state *s = sender_state; (void)s;
    struct replication_request *rq = value;

    // IMPORTANT:
    // We use the react instead of the insert callback
    // because we want the item to be atomically visible
    // to our replication thread, immediately after.

    // If we put this at the insert callback, the item is not guaranteed
    // to be atomically visible to others, so the replication thread
    // may see the replication sort entry, but fail to find the dictionary item
    // related to it.

    replication_sort_entry_add(rq);

    // this request is about a unique chart for this sender
    stream_sender_replicating_charts_plus_one(s);
}

static bool replication_request_conflict_callback(const DICTIONARY_ITEM *item __maybe_unused, void *old_value, void *new_value, void *sender_state) {
    struct sender_state *s = sender_state; (void)s;
    struct replication_request *rq = old_value; (void)rq;
    struct replication_request *rq_new = new_value;

    __atomic_add_fetch(&replication_globals.atomic.error_duplicate, 1, __ATOMIC_RELAXED);

    replication_recursive_lock();

    if(!rq->indexed_in_judy && rq->not_indexed_buffer_full && !rq->not_indexed_preprocessing) {
        // we can replace this command
        internal_error(
                true,
                "STREAM SND '%s' [to %s]: REPLAY: 'host:%s/chart:%s' replacing duplicate replication command received (existing from %llu to %llu [%s], new from %llu to %llu [%s])",
                rrdhost_hostname(s->host), s->remote_ip, rrdhost_hostname(s->host), dictionary_acquired_item_name(item),
                (unsigned long long)rq->after, (unsigned long long)rq->before, rq->start_streaming ? "true" : "false",
                (unsigned long long)rq_new->after, (unsigned long long)rq_new->before, rq_new->start_streaming ? "true" : "false");

        // it keeps its arrival slot, so that duplicates do not make it wait more
        rq->after = rq_new->after;
        rq->before = rq_new->before;
        rq->start_streaming = rq_new->start_streaming;
    }
    else if(!rq->indexed_in_judy && !rq->not_indexed_preprocessing) {
        replication_sort_entry_add(rq);
        internal_error(
                true,
                "STREAM SND '%s' [to %s]: REPLAY: 'host:%s/chart:%s' adding duplicate replication command received (existing from %llu to %llu [%s], new from %llu to %llu [%s])",
                rrdhost_hostname(s->host), s->remote_ip, rrdhost_hostname(s->host), dictionary_acquired_item_name(item),
                (unsigned long long)rq->after, (unsigned long long)rq->before, rq->start_streaming ? "true" : "false",
                (unsigned long long)rq_new->after, (unsigned long long)rq_new->before, rq_new->start_streaming ? "true" : "false");
    }
    else {
        internal_error(
                true,
                "STREAM SND '%s' [to %s]: REPLAY: 'host:%s/chart:%s' ignoring duplicate replication command received (existing from %llu to %llu [%s], new from %llu to %llu [%s])",
                rrdhost_hostname(s->host), s->remote_ip, rrdhost_hostname(s->host),
                dictionary_acquired_item_name(item),
                (unsigned long long) rq->after, (unsigned long long) rq->before, rq->start_streaming ? "true" : "false",
                (unsigned long long) rq_new->after, (unsigned long long) rq_new->before, rq_new->start_streaming ? "true" : "false");
    }

    replication_recursive_unlock();

    string_freez(rq_new->chart_id);
    return false;
}

static void replication_request_delete_callback(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *sender_state __maybe_unused) {
    struct replication_request *rq = value;

    // this request is about a unique chart for this sender
    stream_sender_replicating_charts_minus_one(rq->sender);

    if(rq->indexed_in_judy)
        replication_sort_entry_del(rq, false);

    else if(rq->not_indexed_buffer_full) {
        replication_recursive_lock();
        replication_globals.unsafe.pending_no_room--;
        replication_recursive_unlock();
    }

    string_freez(rq->chart_id);
}

static bool sender_is_still_connected_for_this_request(struct replication_request *rq) {
    return rq->sender_circular_buffer_last_flush_ut == stream_circular_buffer_last_flush_ut(rq->sender->scb);
}

ALWAYS_INLINE_HOT
static bool replication_execute_request(struct replication_request *rq, bool workers) {
    bool ret = false;

    if(!rq->st) {
        if(likely(workers)) worker_is_busy(WORKER_JOB_FIND_CHART);
        rq->st = rrdset_find(rq->sender->host, string2str(rq->chart_id), true);
        if(!rq->st) {
            __atomic_add_fetch(&replication_globals.atomic.error_not_found, 1, __ATOMIC_RELAXED);
            nd_log(NDLS_DAEMON, NDLP_ERR,
                   "STREAM SND REPLAY ERROR: 'host:%s/chart:%s' not found, sending empty response to unblock parent",
                   rrdhost_hostname(rq->sender->host), string2str(rq->chart_id));

            // CRITICAL: Parent is waiting for a response! We MUST send REPLAY_END even if chart not found
            // Otherwise parent will wait forever with chart stuck in replicating state.
            // Send empty response with start_streaming=true to finish replication for this non-existent chart.
            BUFFER *wb = sender_thread_buffer(rq->sender, REPLICATION_THREAD_BUFFER_INITIAL_SIZE);

            bool with_slots = (rq->sender->capabilities & STREAM_CAP_SLOTS) ? true : false;
            NUMBER_ENCODING integer_encoding = (rq->sender->capabilities & STREAM_CAP_IEEE754) ?
                                               NUMBER_ENCODING_BASE64 : NUMBER_ENCODING_DECIMAL;

            buffer_fast_strcat(wb, PLUGINSD_KEYWORD_REPLAY_BEGIN, sizeof(PLUGINSD_KEYWORD_REPLAY_BEGIN) - 1);
            if(with_slots) {
                buffer_fast_strcat(wb, " "PLUGINSD_KEYWORD_SLOT":", sizeof(PLUGINSD_KEYWORD_SLOT) - 1 + 2);
                buffer_print_uint64_encoded(wb, integer_encoding, 0);  // slot 0 for unknown chart
            }
            buffer_fast_strcat(wb, " '", 2);
            buffer_fast_strcat(wb, string2str(rq->chart_id), string_strlen(rq->chart_id));
            buffer_fast_strcat(wb, "'\n", 2);

            // Send REPLAY_END with empty data and start_streaming=true to unblock parent
            buffer_fast_strcat(wb, PLUGINSD_KEYWORD_REPLAY_END " ", sizeof(PLUGINSD_KEYWORD_REPLAY_END) - 1 + 1);
            buffer_print_int64_encoded(wb, integer_encoding, 0);  // update_every
            buffer_fast_strcat(wb, " ", 1);
            buffer_print_uint64_encoded(wb, integer_encoding, 0);  // db_first_entry
            buffer_fast_strcat(wb, " ", 1);
            buffer_print_uint64_encoded(wb, integer_encoding, 0);  // db_last_entry
            buffer_fast_strcat(wb, " true  ", 7);  // start_streaming=true (force finish)
            buffer_print_uint64_encoded(wb, integer_encoding, 0);  // after
            buffer_fast_strcat(wb, " ", 1);
            buffer_print_uint64_encoded(wb, integer_encoding, 0);  // before
            buffer_fast_strcat(wb, " ", 1);
            buffer_print_uint64_encoded(wb, integer_encoding, now_realtime_sec());  // wall_clock_time
            buffer_fast_strcat(wb, "\n", 1);

            sender_commit(rq->sender, wb, STREAM_TRAFFIC_TYPE_REPLICATION);
            __atomic_add_fetch(&rq->sender->host->stream.snd.status.replication.counter_out, 1, __ATOMIC_RELAXED);
            replication_replied_add();

            ret = true;  // Consider this a successful response
            goto cleanup;
        }
    }

    if(!rq->q) {
        if(likely(workers)) worker_is_busy(WORKER_JOB_PREPARE_QUERY);
        rq->q = replication_response_prepare(
                rq->st,
                rq->start_streaming,
                rq->after,
                rq->before,
                rq->sender->capabilities, true, false);
    }

    if(likely(workers)) worker_is_busy(WORKER_JOB_QUERYING);

    // send the replication data
    size_t max_msg_size = (size_t)((unsigned long long)stream_circular_buffer_get_max_size(rq->sender->scb) * MAX_REPLICATION_MESSAGE_PERCENT_SENDER_BUFFER / 100ULL);
    rq->q->rq = rq;
    replication_response_execute_finalize_and_send(rq->q, max_msg_size, workers);
    rq->q = NULL;

    __atomic_add_fetch(&replication_globals.atomic.executed, 1, __ATOMIC_RELAXED);
    ret = true;

cleanup:
    worker_is_idle();
    return ret;
}

// ----------------------------------------------------------------------------
// public API

static void replication_sender_request_add_to_slot(struct sender_state *sender, const char *chart_id, time_t after, time_t before, bool start_streaming, Word_t arrival_slot) {
    struct replication_request rq = {
            .sender = sender,
            .chart_id = string_strdupz(chart_id),
            .after = after,
            .before = before,
            .start_streaming = start_streaming,
            .sender_circular_buffer_last_flush_ut = stream_circular_buffer_last_flush_ut(sender->scb),
            .arrival_slot = arrival_slot,
            .indexed_in_judy = false,
            .not_indexed_buffer_full = false,
            .not_indexed_preprocessing = false,
    };

    if(!sender->replication.oldest_request_after_t || rq.after < sender->replication.oldest_request_after_t)
        sender->replication.oldest_request_after_t = rq.after;

    dictionary_set(sender->replication.requests, chart_id, &rq, sizeof(struct replication_request));
    __atomic_add_fetch(&replication_globals.atomic.received, 1, __ATOMIC_RELAXED);
}

void replication_sender_request_add(struct sender_state *sender, const char *chart_id, time_t after, time_t before, bool start_streaming) {
    Word_t arrival_slot = (Word_t)(now_monotonic_sec() / REPLICATION_ARRIVAL_SLOT_SECONDS);
    replication_sender_request_add_to_slot(sender, chart_id, after, before, start_streaming, arrival_slot);
}

void replication_sender_delete_pending_requests(struct sender_state *sender) {
    // allow the dictionary destructor to go faster on locks
    __atomic_add_fetch(&replication_globals.atomic.error_flushed, dictionary_entries(sender->replication.requests), __ATOMIC_RELAXED);
    dictionary_flush(sender->replication.requests);
    sender->replication.oldest_request_after_t = 0;
}

void replication_sender_init(struct sender_state *sender) {
    sender->replication.requests = dictionary_create_advanced(DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE,
                                                              &dictionary_stats_category_replication, sizeof(struct replication_request));

    dictionary_register_react_callback(sender->replication.requests, replication_request_react_callback, sender);
    dictionary_register_conflict_callback(sender->replication.requests, replication_request_conflict_callback, sender);
    dictionary_register_delete_callback(sender->replication.requests, replication_request_delete_callback, sender);
}

void replication_sender_cleanup(struct sender_state *sender) {
    // allow the dictionary destructor to go faster on locks
    replication_recursive_lock();
    dictionary_destroy(sender->replication.requests);
    replication_recursive_unlock();
}

static void replication_replied_add(void) {
    __atomic_add_fetch(&replication_globals.atomic.replied, 1, __ATOMIC_RELAXED);
}

void replication_sender_recalculate_buffer_used_ratio_unsafe(struct sender_state *s) {
    size_t percentage = stream_sender_get_buffer_used_percent(s->scb);

    if(unlikely(percentage > MAX_SENDER_BUFFER_PERCENTAGE_ALLOWED && !stream_sender_replication_buffer_full_get(s))) {
        stream_sender_replication_buffer_full_set(s, true);

        struct replication_request *rq;
        dfe_start_read(s->replication.requests, rq) {
            if(rq->indexed_in_judy)
                replication_sort_entry_del(rq, true);
        }
        dfe_done(rq);

        replication_recursive_lock();
        replication_globals.unsafe.senders_full++;
        replication_recursive_unlock();
    }
    else if(unlikely(percentage < MIN_SENDER_BUFFER_PERCENTAGE_ALLOWED && stream_sender_replication_buffer_full_get(s))) {
        stream_sender_replication_buffer_full_set(s, false);

        struct replication_request *rq;
        dfe_start_read(s->replication.requests, rq) {
            if(!rq->indexed_in_judy && (rq->not_indexed_buffer_full || rq->not_indexed_preprocessing))
                replication_sort_entry_add(rq);
        }
        dfe_done(rq);

        replication_recursive_lock();
        replication_globals.unsafe.senders_full--;
        replication_globals.unsafe.sender_resets++;
        replication_recursive_unlock();
    }
}

// ----------------------------------------------------------------------------
// replication thread

static size_t verify_host_charts_are_streaming_now(RRDHOST *host) {
    internal_error(
        host->sender &&
        !stream_sender_pending_replication_requests(host->sender) &&
        dictionary_entries(host->sender->replication.requests) != 0,
        "STREAM SND REPLAY SUMMARY: 'host:%s' reports %zu pending replication requests, "
        "but its chart replication index says there are %zu charts pending replication",
        rrdhost_hostname(host),
        stream_sender_pending_replication_requests(host->sender),
        dictionary_entries(host->sender->replication.requests)
        );

    size_t ok = 0;
    size_t errors = 0;
    size_t ignored = 0;

    RRDSET *st;
    rrdset_foreach_read(st, host) {
        RRDSET_FLAGS flags = rrdset_flag_check(
            st, RRDSET_FLAG_OBSOLETE | RRDSET_FLAG_UPSTREAM_IGNORE |
                    RRDSET_FLAG_SENDER_REPLICATION_IN_PROGRESS | RRDSET_FLAG_SENDER_REPLICATION_FINISHED);

        if(flags & (RRDSET_FLAG_OBSOLETE | RRDSET_FLAG_UPSTREAM_IGNORE)) {
            ignored++;
            continue;
        }

        bool is_error = false;

        if(!flags) {
            internal_error(
                    true,
                    "STREAM SND REPLAY SUMMARY: 'host:%s/chart:%s' is neither IN PROGRESS nor FINISHED",
                    rrdhost_hostname(host), rrdset_id(st)
            );
            is_error = true;
        }

        if(!(flags & RRDSET_FLAG_SENDER_REPLICATION_FINISHED) || (flags & RRDSET_FLAG_SENDER_REPLICATION_IN_PROGRESS)) {
            internal_error(
                    true,
                    "STREAM SND REPLAY SUMMARY: 'host:%s/chart:%s' is IN PROGRESS although replication is finished",
                    rrdhost_hostname(host), rrdset_id(st)
            );
            is_error = true;
        }

        if(is_error)
            errors++;
        else
            ok++;
    }
    rrdset_foreach_done(st);

    internal_error(errors,
                   "STREAM SND REPLAY SUMMARY: 'host:%s' finished replicating %zu charts, "
                   "but %zu charts are still in progress although replication finished "
                   "(%zu charts are not streamed - obsolete or excluded)",
                   rrdhost_hostname(host), ok, errors, ignored);

    return errors;
}

static void verify_all_hosts_charts_are_streaming_now(void) {
    worker_is_busy(WORKER_JOB_CHECK_CONSISTENCY);

    size_t charts_flagged_pending = 0, entries_in_dictionaries = 0;
    RRDHOST *host;
    dfe_start_read(rrdhost_root_index, host) {
        charts_flagged_pending += verify_host_charts_are_streaming_now(host);

        if(host->sender)
            entries_in_dictionaries += dictionary_entries(host->sender->replication.requests);
    }
    dfe_done(host);

    size_t flushed = __atomic_load_n(&replication_globals.atomic.error_flushed, __ATOMIC_RELAXED);
    size_t duplicate = __atomic_load_n(&replication_globals.atomic.error_duplicate, __ATOMIC_RELAXED);
    size_t not_found = __atomic_load_n(&replication_globals.atomic.error_not_found, __ATOMIC_RELAXED);
    size_t received = __atomic_load_n(&replication_globals.atomic.received, __ATOMIC_RELAXED);
    size_t executed = __atomic_load_n(&replication_globals.atomic.executed, __ATOMIC_RELAXED);
    size_t replied = __atomic_load_n(&replication_globals.atomic.replied, __ATOMIC_RELAXED);

    CLEAN_BUFFER *wb = buffer_create(0, NULL);

    if(entries_in_dictionaries) {
        if(buffer_strlen(wb)) buffer_strcat(wb, ", ");
        buffer_sprintf(wb, "%zu requests pending",
                       entries_in_dictionaries);
    }
    if(charts_flagged_pending) {
        if(buffer_strlen(wb)) buffer_strcat(wb, ", ");
        buffer_sprintf(wb, "%zu instances waiting parent",
                       charts_flagged_pending);
    }
    if(not_found - replication_globals.main_thread.last_error_not_found) {
        if(buffer_strlen(wb)) buffer_strcat(wb, ", ");
        buffer_sprintf(wb, "%zu ignored-not-found",
                       not_found - replication_globals.main_thread.last_error_not_found);
    }
    if(duplicate - replication_globals.main_thread.last_error_duplicate) {
        if(buffer_strlen(wb)) buffer_strcat(wb, ", ");
        buffer_sprintf(wb, "%zu ignored-merged",
                       duplicate - replication_globals.main_thread.last_error_duplicate);
    }
    if(flushed - replication_globals.main_thread.last_error_flushed) {
        if(buffer_strlen(wb)) buffer_strcat(wb, ", ");
        buffer_sprintf(wb, "%zu were flushed",
                       flushed - replication_globals.main_thread.last_error_flushed);
    }

    nd_log(NDLS_DAEMON, NDLP_NOTICE,
           "REPLICATION SEND SUMMARY: all senders finished replication. "
           "Received %zu, executed %zu and replied to %zu requests. %s",
           received - replication_globals.main_thread.last_received,
           executed - replication_globals.main_thread.last_executed,
           replied - replication_globals.main_thread.last_replied,
           buffer_tostring(wb));

    replication_globals.main_thread.last_error_flushed = flushed;
    replication_globals.main_thread.last_error_duplicate = duplicate;
    replication_globals.main_thread.last_error_not_found = not_found;
    replication_globals.main_thread.last_received = received;
    replication_globals.main_thread.last_executed = executed;
    replication_globals.main_thread.last_replied = replied;
}

static void replication_initialize_workers(bool master) {
    worker_register("REPLICATION");
    worker_register_job_name(WORKER_JOB_FIND_NEXT, "find next");
    worker_register_job_name(WORKER_JOB_QUERYING, "querying");
    worker_register_job_name(WORKER_JOB_DELETE_ENTRY, "dict delete");
    worker_register_job_name(WORKER_JOB_FIND_CHART, "find chart");
    worker_register_job_name(WORKER_JOB_PREPARE_QUERY, "prepare query");
    worker_register_job_name(WORKER_JOB_CHECK_CONSISTENCY, "check consistency");
    worker_register_job_name(WORKER_JOB_BUFFER_COMMIT, "commit");
    worker_register_job_name(WORKER_JOB_CLEANUP, "cleanup");
    worker_register_job_name(WORKER_JOB_WAIT, "wait");

    if(master) {
        worker_register_job_name(WORKER_JOB_STATISTICS, "statistics");
        worker_register_job_custom_metric(WORKER_JOB_CUSTOM_METRIC_PENDING_REQUESTS, "pending requests", "requests", WORKER_METRIC_ABSOLUTE);
        worker_register_job_custom_metric(WORKER_JOB_CUSTOM_METRIC_SKIPPED_NO_ROOM, "no room requests", "requests", WORKER_METRIC_ABSOLUTE);
        worker_register_job_custom_metric(WORKER_JOB_CUSTOM_METRIC_COMPLETION, "completion", "%", WORKER_METRIC_ABSOLUTE);
        worker_register_job_custom_metric(WORKER_JOB_CUSTOM_METRIC_ADDED, "added requests", "requests/s", WORKER_METRIC_INCREMENTAL_TOTAL);
        worker_register_job_custom_metric(WORKER_JOB_CUSTOM_METRIC_DONE, "finished requests", "requests/s", WORKER_METRIC_INCREMENTAL_TOTAL);
        worker_register_job_custom_metric(WORKER_JOB_CUSTOM_METRIC_SENDER_RESETS, "sender resets", "resets/s", WORKER_METRIC_INCREMENTAL_TOTAL);
        worker_register_job_custom_metric(WORKER_JOB_CUSTOM_METRIC_SENDER_FULL, "senders full", "senders", WORKER_METRIC_ABSOLUTE);
    }
}

#define REQUEST_OK (0)
#define REQUEST_QUEUE_EMPTY (-1)
#define REQUEST_CHART_NOT_FOUND (-2)

static __thread struct replication_thread_pipeline {
    int max_requests_ahead;
    struct replication_request *rqs;
    int rqs_last_executed, rqs_last_prepared;
    size_t queue_rounds;
} rtp = {
        .max_requests_ahead = 0,
        .rqs = NULL,
        .rqs_last_executed = 0,
        .rqs_last_prepared = 0,
        .queue_rounds = 0,
};

// end the life of a pipeline slot: cancel its query (if any) and release what
// replication_request_get_first_available() took: the chart_id reference and the in-flight count
static void replication_pipeline_slot_release(struct replication_request *rq) {
    // release, so that whoever sees the request finished, sees its reply counted too
    if(rq->found)
        __atomic_sub_fetch(&replication_globals.atomic.in_flight, 1, __ATOMIC_RELEASE);

    replication_response_cancel_and_finalize(rq->q);
    rq->q = NULL;

    string_freez(rq->chart_id);
    rq->chart_id = NULL;

    rq->executed = true;
    rq->found = false;
}

// the percentage of the known requests that have been replied, since nothing was waiting for the last time
static NETDATA_DOUBLE replication_completion_unsafe(size_t *replied_when_idle, size_t *waiting) {
    fatal_when_replication_is_not_locked_for_me();

    // in_flight has to be read before replied: a request that finishes between the two is then counted twice for a
    // moment, instead of being missed by the baseline
    *waiting = replication_globals.unsafe.pending + replication_globals.unsafe.pending_no_room +
               __atomic_load_n(&replication_globals.atomic.in_flight, __ATOMIC_ACQUIRE);
    size_t replied = __atomic_load_n(&replication_globals.atomic.replied, __ATOMIC_RELAXED);

    if(!*waiting) {
        *replied_when_idle = replied;
        return 100.0;
    }

    size_t done = replied - *replied_when_idle;
    return (NETDATA_DOUBLE)done * 100.0 / (NETDATA_DOUBLE)(done + *waiting);
}

static void replication_pipeline_cancel_and_cleanup(void) {
    if(!rtp.rqs)
        return;

    struct replication_request *rq;
    size_t cancelled = 0;

    do {
        if (++rtp.rqs_last_executed >= rtp.max_requests_ahead)
            rtp.rqs_last_executed = 0;

        rq = &rtp.rqs[rtp.rqs_last_executed];

        if (rq->q) {
            internal_fatal(rq->executed, "REPLAY FATAL: query has already been executed!");
            internal_fatal(!rq->found, "REPLAY FATAL: orphan q in rq");
            cancelled++;
        }

        replication_pipeline_slot_release(rq);

    } while (rtp.rqs_last_executed != rtp.rqs_last_prepared);

    internal_error(true, "REPLICATION: cancelled %zu inflight queries", cancelled);

    __atomic_sub_fetch(&replication_buffers_allocated, rtp.max_requests_ahead * sizeof(struct replication_request), __ATOMIC_RELAXED);
    freez(rtp.rqs);
    rtp.rqs = NULL;
    rtp.max_requests_ahead = 0;
    rtp.rqs_last_executed = 0;
    rtp.rqs_last_prepared = 0;
    rtp.queue_rounds = 0;
}

static int replication_pipeline_execute_next(void) {
    struct replication_request *rq;

    if(unlikely(!rtp.rqs)) {
        rtp.max_requests_ahead = stream_send.replication.prefetch;
        rtp.rqs = callocz(rtp.max_requests_ahead, sizeof(struct replication_request));
        __atomic_add_fetch(&replication_buffers_allocated, rtp.max_requests_ahead * sizeof(struct replication_request), __ATOMIC_RELAXED);
    }

    // fill the queue
    do {
        if(++rtp.rqs_last_prepared >= rtp.max_requests_ahead) {
            rtp.rqs_last_prepared = 0;
            rtp.queue_rounds++;
        }

        internal_fatal(rtp.rqs[rtp.rqs_last_prepared].q,
                       "REPLAY FATAL: slot is used by query that has not been executed!");

        worker_is_busy(WORKER_JOB_FIND_NEXT);
        rtp.rqs[rtp.rqs_last_prepared] = replication_request_get_first_available();
        rq = &rtp.rqs[rtp.rqs_last_prepared];

        if(rq->found) {
            if(!rq->start_streaming) {
                if (!rq->st) {
                    worker_is_busy(WORKER_JOB_FIND_CHART);
                    rq->st = rrdset_find(rq->sender->host, string2str(rq->chart_id), true);
                }

                if (rq->st && !rq->q) {
                    worker_is_busy(WORKER_JOB_PREPARE_QUERY);
                    rq->q = replication_response_prepare(
                        rq->st,
                        rq->start_streaming,
                        rq->after,
                        rq->before,
                        rq->sender->capabilities,
                        rtp.max_requests_ahead == 1,
                        true);

                    if(!rq->q) {
                        // deferred to execution: keep the decision to start
                        // streaming (the window may stop qualifying by then),
                        // and do not keep the chart pointer while the slot
                        // waits, it is looked up again then
                        rq->start_streaming = true;
                        rq->st = NULL;
                    }
                }
            }

            rq->executed = false;
        }

    } while(rq->found && rtp.rqs_last_prepared != rtp.rqs_last_executed);

    // pick the first usable
    do {
        if (++rtp.rqs_last_executed >= rtp.max_requests_ahead)
            rtp.rqs_last_executed = 0;

        rq = &rtp.rqs[rtp.rqs_last_executed];

        if(rq->found) {
            internal_fatal(rq->executed, "REPLAY FATAL: query has already been executed!");

            if (rq->sender_circular_buffer_last_flush_ut != stream_circular_buffer_last_flush_ut(rq->sender->scb)) {
                // the sender has reconnected since this request was queued,
                // we can safely throw it away, since the parent will resend it
                replication_pipeline_slot_release(rq);
            }
            else if (stream_sender_replication_buffer_full_get(rq->sender)) {
                // the sender buffer is full, so we can ignore this request,
                // it has already been marked as 'preprocessed' in the dictionary,
                // and the sender will put it back in when there is
                // enough room in the buffer for processing replication requests
                replication_pipeline_slot_release(rq);
            }
            else {
                // we can execute this,
                // delete it from the dictionary
                worker_is_busy(WORKER_JOB_DELETE_ENTRY);
                dictionary_del(rq->sender->replication.requests, string2str(rq->chart_id));
            }
        }
        else
            internal_fatal(rq->q, "REPLAY FATAL: slot status says slot is empty, but it has a pending query!");

    } while(!rq->found && rtp.rqs_last_executed != rtp.rqs_last_prepared);

    if(unlikely(!rq->found)) {
        worker_is_idle();
        return REQUEST_QUEUE_EMPTY;
    }

    bool chart_found = replication_execute_request(rq, true);
    replication_pipeline_slot_release(rq);

    if(unlikely(!chart_found)) {
        worker_is_idle();
        return REQUEST_CHART_NOT_FOUND;
    }

    worker_is_idle();
    return REQUEST_OK;
}

static void replication_worker_cleanup(void *pptr) {
    if(CLEANUP_FUNCTION_GET_PTR(pptr) != (void *)0x01) return;
    replication_pipeline_cancel_and_cleanup();
    worker_unregister();
}

static void replication_worker_thread(void *ptr __maybe_unused) {
    CLEANUP_FUNCTION_REGISTER(replication_worker_cleanup) cleanup_ptr = (void *)0x1;
    replication_initialize_workers(false);

    while (service_running(SERVICE_REPLICATION)) {
        if(!stream_control_replication_should_be_running()) {
            worker_is_idle();
            stream_control_throttle();
            continue;
        }

        if (unlikely(replication_pipeline_execute_next() == REQUEST_QUEUE_EMPTY)) {
            sender_thread_buffer_free();
            worker_is_busy(WORKER_JOB_WAIT);
            worker_is_idle();
            sleep_usec(1 * USEC_PER_SEC);
        }
    }
}

static void replication_main_cleanup(void *pptr) {
    struct netdata_static_thread *static_thread = CLEANUP_FUNCTION_GET_PTR(pptr);
    if(!static_thread) return;

    static_thread->enabled = NETDATA_MAIN_THREAD_EXITING;

    replication_pipeline_cancel_and_cleanup();

    int threads = (int)replication_globals.main_thread.threads;
    for(int i = 0; i < threads ;i++) {
        nd_thread_join(replication_globals.main_thread.threads_ptrs[i]);
        __atomic_sub_fetch(&replication_buffers_allocated, sizeof(ND_THREAD *), __ATOMIC_RELAXED);
    }
    freez(replication_globals.main_thread.threads_ptrs);
    replication_globals.main_thread.threads_ptrs = NULL;
    __atomic_sub_fetch(&replication_buffers_allocated, threads * sizeof(ND_THREAD *), __ATOMIC_RELAXED);

    // we should not destroy aral on exit
    // the sender threads may still be working on flushing senders replication requests
    //aral_destroy(replication_globals.aral_rse);
    //replication_globals.aral_rse = NULL;

    // custom code
    worker_unregister();

    static_thread->enabled = NETDATA_MAIN_THREAD_EXITED;
}

struct aral_statistics aral_replication_stats = { 0 };
void replication_initialize(void) {
    replication_globals.aral_rse = aral_create(
        "replication",
        sizeof(struct replication_sort_entry),
        0,
        128 * 1024, // limit it so that when replication finishes, we will not have a lot of memory lost
        &aral_replication_stats,
        NULL, NULL, false, false, false);

    pulse_aral_register_statistics(&aral_replication_stats, "replication");
}

void *replication_thread_main(void *ptr) {
    CLEANUP_FUNCTION_REGISTER(replication_main_cleanup) cleanup_ptr = ptr;

    replication_initialize_workers(true);

    size_t threads = stream_send.replication.threads;
    if(--threads) {
        replication_globals.main_thread.threads = threads;
        replication_globals.main_thread.threads_ptrs = mallocz(threads * sizeof(ND_THREAD *));
        __atomic_add_fetch(&replication_buffers_allocated, threads * sizeof(ND_THREAD *), __ATOMIC_RELAXED);

        for(size_t i = 0; i < threads ;i++) {
            char tag[NETDATA_THREAD_TAG_MAX + 1];
            snprintfz(tag, NETDATA_THREAD_TAG_MAX, "REPLAY[%zu]", i + 2);
            __atomic_add_fetch(&replication_buffers_allocated, sizeof(ND_THREAD *), __ATOMIC_RELAXED);
            replication_globals.main_thread.threads_ptrs[i] = nd_thread_create(tag, NETDATA_THREAD_OPTION_DEFAULT,
                                                                               replication_worker_thread, NULL);
        }
    }

    // start from 100% completed
    worker_set_metric(WORKER_JOB_CUSTOM_METRIC_COMPLETION, 100.0);

    long run_verification_countdown = LONG_MAX; // LONG_MAX to prevent an initial verification when no replication ever took place
    bool slow = true; // control the time we sleep - it has to start with true!
    usec_t last_now_mono_ut = now_monotonic_usec();

    size_t last_executed = 0;
    size_t replied_when_idle = 0; // the requests replied when nothing was waiting for the last time
    size_t last_sender_resets = 0;

    while(service_running(SERVICE_REPLICATION)) {

        if(!stream_control_replication_should_be_running()) {
            worker_is_idle();
            stream_control_throttle();
            continue;
        }

        // statistics
        usec_t now_mono_ut = now_monotonic_usec();
        if(unlikely(clocks_usec_delta_or_zero_with_rebase(now_mono_ut, &last_now_mono_ut) >
                    nd_profile.update_every * USEC_PER_SEC)) {
            last_now_mono_ut = now_mono_ut;

            worker_is_busy(WORKER_JOB_STATISTICS);
            replication_recursive_lock();

            size_t current_executed = __atomic_load_n(&replication_globals.atomic.executed, __ATOMIC_RELAXED);
            if(last_executed != current_executed) {
                run_verification_countdown = ITERATIONS_IDLE_WITHOUT_PENDING_TO_RUN_SENDER_VERIFICATION;
                last_executed = current_executed;
                slow = false;
            }

            size_t waiting;
            NETDATA_DOUBLE completion = replication_completion_unsafe(&replied_when_idle, &waiting);

            if(--run_verification_countdown == 0) {
                if (!waiting) {
                    verify_all_hosts_charts_are_streaming_now();

                    run_verification_countdown = LONG_MAX;
                    slow = true;
                }
                else
                    run_verification_countdown = ITERATIONS_IDLE_WITHOUT_PENDING_TO_RUN_SENDER_VERIFICATION;
            }

            worker_set_metric(WORKER_JOB_CUSTOM_METRIC_COMPLETION, completion);
            worker_set_metric(WORKER_JOB_CUSTOM_METRIC_PENDING_REQUESTS, (NETDATA_DOUBLE)replication_globals.unsafe.pending);
            worker_set_metric(WORKER_JOB_CUSTOM_METRIC_ADDED, (NETDATA_DOUBLE)replication_globals.unsafe.added);
            worker_set_metric(WORKER_JOB_CUSTOM_METRIC_DONE, (NETDATA_DOUBLE)__atomic_load_n(&replication_globals.atomic.executed, __ATOMIC_RELAXED));
            worker_set_metric(WORKER_JOB_CUSTOM_METRIC_SKIPPED_NO_ROOM, (NETDATA_DOUBLE)replication_globals.unsafe.pending_no_room);
            worker_set_metric(WORKER_JOB_CUSTOM_METRIC_SENDER_RESETS, (NETDATA_DOUBLE)replication_globals.unsafe.sender_resets);
            worker_set_metric(WORKER_JOB_CUSTOM_METRIC_SENDER_FULL, (NETDATA_DOUBLE)replication_globals.unsafe.senders_full);

            replication_recursive_unlock();
            worker_is_idle();
        }

        if(unlikely(replication_pipeline_execute_next() == REQUEST_QUEUE_EMPTY)) {
            worker_is_busy(WORKER_JOB_WAIT);
            replication_recursive_lock();

            // the timeout also defines now frequently we will traverse all the pending requests
            // when the outbound buffers of all senders is full
            usec_t timeout;
            if(slow) {
                // no work to be done, wait for a request to come in
                timeout = 1000 * USEC_PER_MS;
                sender_thread_buffer_free();
            }

            else if(replication_globals.unsafe.pending > 0) {
                if(replication_globals.unsafe.sender_resets == last_sender_resets)
                    timeout = 1000 * USEC_PER_MS;

                else {
                    // there are pending requests waiting to be executed,
                    // but none could be executed at this time.
                    // try again after this time.
                    timeout = 100 * USEC_PER_MS;
                }

                last_sender_resets = replication_globals.unsafe.sender_resets;
            }
            else {
                // no requests pending, but there were requests recently (run_verification_countdown)
                // so, try in a short time.
                // if this is big, one chart replicating will be slow to finish (ping - pong just one chart)
                timeout = 10 * USEC_PER_MS;
                last_sender_resets = replication_globals.unsafe.sender_resets;
            }

            replication_recursive_unlock();

            worker_is_idle();
            sleep_usec(timeout);
            continue;
        }
    }

    return NULL;
}

int replication_threads_default(void) {
    int threads = netdata_conf_is_parent() ? (int)MAX(netdata_conf_cpus() / 3, 4) : 1;
    threads = FIT_IN_RANGE(threads, 1, MAX_REPLICATION_THREADS);
    return threads;
}

int replication_prefetch_default(void) {
    // Our goal is to feed the pipeline with enough requests,
    // since this will allow dbengine to merge the requests that load the same extents,
    // providing the best performance and minimizing disk I/O.
    int target = MAX(libuv_worker_threads / 2, (int)stream_send.replication.threads * 10);

    int prefetch = (int)HOWMANY(target, stream_send.replication.threads);
    prefetch = FIT_IN_RANGE(prefetch, 1, MAX_REPLICATION_PREFETCH);
    return prefetch;
}

// ----------------------------------------------------------------------------
// unittest: every way a pipeline slot ends must release its chart_id reference

#define REPLICATION_UNITTEST_REQUESTS 4

static size_t replication_unittest_string_entries(void) {
    size_t entries = 0;
    string_statistics(NULL, NULL, NULL, &entries, NULL, NULL, NULL, NULL, NULL);
    return entries;
}

static size_t replication_unittest_removed_from_queue(void) {
    replication_recursive_lock();
    size_t removed = replication_globals.unsafe.removed;
    replication_recursive_unlock();
    return removed;
}

static void replication_unittest_add_requests(struct sender_state *s, const char *prefix) {
    for(size_t i = 0; i < REPLICATION_UNITTEST_REQUESTS; i++) {
        char chart_id[64];
        snprintfz(chart_id, sizeof(chart_id), "replication-unittest.%s.%zu", prefix, i);

        // start_streaming requests are not prefetched, so no chart lookup is needed
        replication_sender_request_add(s, chart_id, (time_t)(i + 1), (time_t)(i + 2), true);
    }
}

// the pipeline must have taken all the requests of the case into its slots,
// and every chart_id string must be gone once the sender drops its requests
static int replication_unittest_check(struct sender_state *s, const char *name, size_t baseline, size_t removed_before) {
    int errors = 0;

    size_t picked = replication_unittest_removed_from_queue() - removed_before;
    if(picked != REPLICATION_UNITTEST_REQUESTS) {
        fprintf(stderr, "REPLICATION UNITTEST: %s: FAILED, the pipeline picked %zu of %d requests\n",
                name, picked, REPLICATION_UNITTEST_REQUESTS);
        errors++;
    }

    size_t in_flight = __atomic_load_n(&replication_globals.atomic.in_flight, __ATOMIC_RELAXED);
    if(in_flight) {
        fprintf(stderr, "REPLICATION UNITTEST: %s: FAILED, %zu requests are still in flight\n", name, in_flight);
        errors++;
    }

    replication_sender_delete_pending_requests(s);

    size_t entries = replication_unittest_string_entries();
    if(entries != baseline) {
        fprintf(stderr, "REPLICATION UNITTEST: %s: FAILED, %zd chart_id strings leaked\n",
                name, (ssize_t)entries - (ssize_t)baseline);
        errors++;
    }

    if(!errors)
        fprintf(stderr, "REPLICATION UNITTEST: %s: OK\n", name);

    return errors;
}

// ----------------------------------------------------------------------------
// unittest: the order requests are served

static void replication_unittest_queue_add(struct sender_state *s, const char *chart_id, time_t after, Word_t arrival_slot) {
    replication_sender_request_add_to_slot(s, chart_id, after, after + 1, true, arrival_slot);
}

// take the next request from the queue, as a worker does, and check it is the expected one
static int replication_unittest_queue_expect(struct sender_state *s, const char *name, const char *expected) {
    struct replication_request rq = replication_request_get_first_available();
    const char *got = rq.found ? string2str(rq.chart_id) : "nothing";

    int errors = strcmp(got, expected) != 0;
    if(errors)
        fprintf(stderr, "REPLICATION UNITTEST: %s: FAILED, expected %s, got %s\n", name, expected, got);

    if(rq.found) {
        dictionary_del(s->replication.requests, string2str(rq.chart_id));
        replication_pipeline_slot_release(&rq);
    }

    return errors;
}

// add a new request before each pick, and check the waiting one is served after exactly 'overtaken' others
static int replication_unittest_queue_overtaken(struct sender_state *s, const char *name, time_t after, size_t overtaken) {
    for(size_t i = 0; i < 1000; i++) {
        char chart_id[64];
        snprintfz(chart_id, sizeof(chart_id), "newer.%zu", i);
        replication_unittest_queue_add(s, chart_id, after, 2 + i / 100);

        struct replication_request rq = replication_request_get_first_available();
        if(!rq.found) {
            fprintf(stderr, "REPLICATION UNITTEST: %s: FAILED, no request found\n", name);
            return 1;
        }

        bool is_waiting = strcmp(string2str(rq.chart_id), "waiting") == 0;
        dictionary_del(s->replication.requests, string2str(rq.chart_id));
        replication_pipeline_slot_release(&rq);

        if(is_waiting) {
            if(i == overtaken)
                return 0;

            fprintf(stderr, "REPLICATION UNITTEST: %s: FAILED, served after %zu newer requests, expected %zu\n",
                    name, i, overtaken);
            return 1;
        }
    }

    fprintf(stderr, "REPLICATION UNITTEST: %s: FAILED, the request starves\n", name);
    return 1;
}

// fill or drain the sender buffer, to park or release its requests
static void replication_unittest_sender_buffer(struct sender_state *s, bool fill) {
    if(fill) {
        size_t size = stream_circular_buffer_get_max_size(s->scb) * 6 / 10;
        char *data = callocz(1, size);
        stream_circular_buffer_add_unsafe(s->scb, data, size, size, STREAM_TRAFFIC_TYPE_REPLICATION, true);
        freez(data);
    }
    else {
        char *chunk;
        size_t bytes;
        while((bytes = stream_circular_buffer_get_unsafe(s->scb, &chunk)))
            stream_circular_buffer_del_unsafe(s->scb, bytes, now_monotonic_usec());
    }

    replication_sender_recalculate_buffer_used_ratio_unsafe(s);
}

static int replication_unittest_queue_order(struct sender_state *s) {
    int errors = 0;
    const char *name;

    name = "order in a slot";
    replication_unittest_queue_add(s, "c", 300, 1);
    replication_unittest_queue_add(s, "a", 100, 1);
    replication_unittest_queue_add(s, "b1", 200, 1);
    replication_unittest_queue_add(s, "b2", 200, 1);
    errors += replication_unittest_queue_expect(s, name, "a");
    errors += replication_unittest_queue_expect(s, name, "b1");
    errors += replication_unittest_queue_expect(s, name, "b2");
    errors += replication_unittest_queue_expect(s, name, "c");
    errors += replication_unittest_queue_expect(s, name, "nothing");

    // the newest 'after', while requests for older data keep coming in later slots
    replication_unittest_queue_add(s, "waiting", 1000000, 1);
    errors += replication_unittest_queue_overtaken(s, "older data requested later", 100, 0);
    replication_sender_delete_pending_requests(s);

    // empty requests go first, but not forever
    replication_globals.unsafe.queue.empty_in_a_row = 0;
    replication_unittest_queue_add(s, "waiting", 1000000, 1);
    errors += replication_unittest_queue_overtaken(s, "empty requests", 0, REPLICATION_MAX_EMPTY_REQUESTS_IN_A_ROW);
    replication_sender_delete_pending_requests(s);

    // after a request with data, the empty ones go first again
    name = "empty requests take turns";
    replication_globals.unsafe.queue.empty_in_a_row = 0;
    replication_unittest_queue_add(s, "data1", 100, 1);
    replication_unittest_queue_add(s, "data2", 200, 1);
    replication_unittest_queue_add(s, "empty", 0, 2);
    for(size_t turn = 0; turn < 2; turn++) {
        for(size_t i = 0; i < REPLICATION_MAX_EMPTY_REQUESTS_IN_A_ROW; i++) {
            errors += replication_unittest_queue_expect(s, name, "empty");
            replication_unittest_queue_add(s, "empty", 0, 2);
        }
        errors += replication_unittest_queue_expect(s, name, turn ? "data2" : "data1");
    }
    errors += replication_unittest_queue_expect(s, name, "empty");

    // without requests with data, the empty ones have no limit
    name = "only empty requests";
    for(size_t i = 0; i < REPLICATION_MAX_EMPTY_REQUESTS_IN_A_ROW * 2; i++) {
        replication_unittest_queue_add(s, "empty", 0, 1);
        errors += replication_unittest_queue_expect(s, name, "empty");
    }
    errors += replication_unittest_queue_expect(s, name, "nothing");

    // each answer makes the parent ask for the next part of the chart: this is a new request
    name = "next request of the same chart";
    replication_unittest_queue_add(s, "x", 100, 1);
    replication_unittest_queue_add(s, "y", 500, 2);
    errors += replication_unittest_queue_expect(s, name, "x");
    replication_unittest_queue_add(s, "x", 200, 3);
    errors += replication_unittest_queue_expect(s, name, "y");
    errors += replication_unittest_queue_expect(s, name, "x");

    // requests get the slot of the time they arrive
    Word_t slot_before = now_monotonic_sec() / REPLICATION_ARRIVAL_SLOT_SECONDS;
    replication_sender_request_add(s, "now", 100, 101, true);
    Word_t slot_after = now_monotonic_sec() / REPLICATION_ARRIVAL_SLOT_SECONDS;
    struct replication_request rq = replication_request_get_first_available();
    if(!rq.found || rq.arrival_slot < slot_before || rq.arrival_slot > slot_after) {
        fprintf(stderr, "REPLICATION UNITTEST: arrival slot: FAILED, got %zu, expected %zu to %zu\n",
                (size_t)rq.arrival_slot, (size_t)slot_before, (size_t)slot_after);
        errors++;
    }
    if(rq.found) {
        dictionary_del(s->replication.requests, string2str(rq.chart_id));
        replication_pipeline_slot_release(&rq);
    }

    // parked requests keep their slot, even when a duplicate changes them
    name = "full sender buffer";
    replication_globals.unsafe.queue.empty_in_a_row = 0;
    replication_unittest_queue_add(s, "same", 900, 1);
    replication_unittest_queue_add(s, "to-empty", 800, 1);
    replication_unittest_queue_add(s, "to-data", 0, 1);
    replication_unittest_sender_buffer(s, true);
    errors += replication_unittest_queue_expect(s, name, "nothing");
    replication_unittest_queue_add(s, "to-empty", 0, 5);
    replication_unittest_queue_add(s, "to-data", 700, 5);
    replication_unittest_queue_add(s, "later", 100, 2);
    replication_unittest_queue_add(s, "later-empty", 0, 2);
    replication_unittest_sender_buffer(s, false);
    errors += replication_unittest_queue_expect(s, name, "to-empty");
    errors += replication_unittest_queue_expect(s, name, "later-empty");
    errors += replication_unittest_queue_expect(s, name, "to-data");
    errors += replication_unittest_queue_expect(s, name, "same");
    errors += replication_unittest_queue_expect(s, name, "later");
    errors += replication_unittest_queue_expect(s, name, "nothing");

    if(replication_globals.unsafe.pending || replication_globals.unsafe.pending_no_room ||
        __atomic_load_n(&replication_globals.atomic.in_flight, __ATOMIC_RELAXED) ||
        replication_globals.unsafe.queue.with_data || replication_globals.unsafe.queue.empty) {
        fprintf(stderr, "REPLICATION UNITTEST: queue order: FAILED, the queue is not empty at the end\n");
        errors++;
    }

    if(!errors)
        fprintf(stderr, "REPLICATION UNITTEST: queue order: OK\n");

    return errors;
}

// ----------------------------------------------------------------------------
// unittest: requests for charts that do not exist are replied, so they count as completed

static int replication_unittest_completion_expect(const char *when, size_t *replied_when_idle, size_t waiting, NETDATA_DOUBLE completion) {
    replication_recursive_lock();
    size_t got_waiting;
    NETDATA_DOUBLE got = replication_completion_unsafe(replied_when_idle, &got_waiting);
    replication_recursive_unlock();

    if(got_waiting == waiting && fabsndd(got - completion) < 0.01)
        return 0;

    fprintf(stderr, "REPLICATION UNITTEST: completion: FAILED, %s: got %.2f%% with %zu waiting, expected %.2f%% with %zu\n",
            when, (double)got, got_waiting, (double)completion, waiting);
    return 1;
}

static int replication_unittest_completion(struct sender_state *s) {
    int errors = 0;
    size_t replied_when_idle = 0;

    // a live session without a stream thread, so that the replies are queued
    s->thread.msg.session = 1;

    errors += replication_unittest_completion_expect("idle", &replied_when_idle, 0, 100.0);

    replication_unittest_queue_add(s, "missing1", 100, 1);
    replication_unittest_queue_add(s, "missing2", 200, 1);
    errors += replication_unittest_completion_expect("queued", &replied_when_idle, 2, 0.0);

    for(size_t i = 0; i < 2; i++) {
        struct replication_request rq = replication_request_get_first_available();
        if(!rq.found) {
            fprintf(stderr, "REPLICATION UNITTEST: completion: FAILED, no request found\n");
            return errors + 1;
        }
        errors += replication_unittest_completion_expect("picked", &replied_when_idle, 2 - i, i ? 50.0 : 0.0);

        dictionary_del(s->replication.requests, string2str(rq.chart_id));
        if(!replication_execute_request(&rq, false)) {
            fprintf(stderr, "REPLICATION UNITTEST: completion: FAILED, no reply for a missing chart\n");
            errors++;
        }
        replication_pipeline_slot_release(&rq);
        errors += replication_unittest_completion_expect("replied", &replied_when_idle, 1 - i, i ? 100.0 : 50.0);
    }

    // the replies of the previous backlog do not count for the next one
    replication_unittest_queue_add(s, "missing3", 100, 1);
    errors += replication_unittest_completion_expect("next backlog", &replied_when_idle, 1, 0.0);
    replication_sender_delete_pending_requests(s);

    if(!stream_circular_buffer_stats_unsafe(s->scb)->bytes_outstanding) {
        fprintf(stderr, "REPLICATION UNITTEST: completion: FAILED, the replies are not in the sender buffer\n");
        errors++;
    }
    s->thread.msg.session = 0;

    if(!errors)
        fprintf(stderr, "REPLICATION UNITTEST: completion: OK\n");

    return errors;
}

int replication_sender_unittest(void) {
    int errors = 0;

    if(!replication_globals.aral_rse)
        replication_initialize();

    int old_prefetch = stream_send.replication.prefetch;
    stream_send.replication.prefetch = REPLICATION_UNITTEST_REQUESTS;

    struct sender_state *s = callocz(1, sizeof(*s));
    s->scb = stream_circular_buffer_create();
    s->host = callocz(1, sizeof(*s->host)); // it has no charts
    s->host->sender = s;
    spinlock_init(&s->spinlock);
    waitq_init(&s->waitq);
    s->host->hostname = string_strdupz("replication-unittest");
    replication_sender_init(s);

    size_t baseline, removed;

    // the sender reconnected after the requests were queued
    baseline = replication_unittest_string_entries();
    removed = replication_unittest_removed_from_queue();
    replication_unittest_add_requests(s, "reconnect");
    stream_circular_buffer_flush_unsafe(s->scb, CBUFFER_INITIAL_MAX_SIZE); // what a reconnect does
    if(replication_pipeline_execute_next() != REQUEST_QUEUE_EMPTY) {
        fprintf(stderr, "REPLICATION UNITTEST: reconnect: FAILED, a request was executed\n");
        errors++;
    }
    errors += replication_unittest_check(s, "discard after reconnect", baseline, removed);

    // the sender buffer filled up after the requests were queued
    baseline = replication_unittest_string_entries();
    removed = replication_unittest_removed_from_queue();
    replication_unittest_add_requests(s, "buffer-full");
    stream_sender_replication_buffer_full_set(s, true);
    if(replication_pipeline_execute_next() != REQUEST_QUEUE_EMPTY) {
        fprintf(stderr, "REPLICATION UNITTEST: buffer full: FAILED, a request was executed\n");
        errors++;
    }
    stream_sender_replication_buffer_full_set(s, false);
    errors += replication_unittest_check(s, "discard on full sender buffer", baseline, removed);

    // the worker exits with prefetched slots that were never executed
    baseline = replication_unittest_string_entries();
    removed = replication_unittest_removed_from_queue();
    replication_unittest_add_requests(s, "worker-exit");
    if(!rtp.rqs) {
        fprintf(stderr, "REPLICATION UNITTEST: worker exit: FAILED, the pipeline is not allocated\n");
        errors++;
    }
    else for(size_t i = 0; i < REPLICATION_UNITTEST_REQUESTS; i++) {
        if(++rtp.rqs_last_prepared >= rtp.max_requests_ahead)
            rtp.rqs_last_prepared = 0;

        struct replication_request *rq = &rtp.rqs[rtp.rqs_last_prepared];
        *rq = replication_request_get_first_available();
        if(!rq->found) {
            fprintf(stderr, "REPLICATION UNITTEST: worker exit: FAILED, request %zu was not found\n", i);
            errors++;
        }
        rq->executed = false;
    }
    size_t in_flight = __atomic_load_n(&replication_globals.atomic.in_flight, __ATOMIC_RELAXED);
    if(in_flight != REPLICATION_UNITTEST_REQUESTS) {
        fprintf(stderr, "REPLICATION UNITTEST: worker exit: FAILED, %zu of %d requests are in flight\n",
                in_flight, REPLICATION_UNITTEST_REQUESTS);
        errors++;
    }
    replication_pipeline_cancel_and_cleanup();
    errors += replication_unittest_check(s, "discard on worker exit", baseline, removed);

    errors += replication_unittest_queue_order(s);
    errors += replication_unittest_completion(s);

    replication_sender_cleanup(s);
    sender_thread_buffer_free();
    waitq_destroy(&s->waitq);
    stream_circular_buffer_destroy(s->scb);
    string_freez(s->host->hostname);
    freez(s->host);
    freez(s);

    stream_send.replication.prefetch = old_prefetch;
    return errors;
}

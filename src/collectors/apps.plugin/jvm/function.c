// SPDX-License-Identifier: GPL-3.0-or-later
#include "publisher.h"
#include <poll.h>

static const char *const admission[] = {
    [JVM_ADMITTED] = "Admitted",
    [JVM_OBSERVING] = "Observing",
    [JVM_UNCERTAIN] = "Uncertain owner",
    [JVM_LIMITED] = "History limit",
    [JVM_UNCONFIRMED] = "Unconfirmed",
    [JVM_OUTPUT_LOST] = "Output lost",
    [JVM_AWAITING_READ] = "Awaiting read",
};

static const char *const attempts[] = {
    [JVM_WAITING] = "Waiting",
    [JVM_ACCEPTED] = "Read",
    [JVM_DECODE_FAILED] = "Decode failed",
    [JVM_EXPIRED] = "Timed out",
    [JVM_NO_FILE] = "No file",
    [JVM_DENIED] = "Denied",
    [JVM_AMBIGUOUS] = "Ambiguous source",
    [JVM_BUDGET] = "Read limit",
    [JVM_CANCELLED] = "Cancelled",
    [JVM_WORKER_EXIT] = "Reader exited",
    [JVM_CHANNEL_ERROR] = "Channel error",
    [JVM_BAD_RESULT] = "Invalid response",
};

static const char *const failures[] = {
    [JVM_PERFDATA_OK] = "OK",
    [JVM_PERFDATA_MALFORMED] = "Malformed",
    [JVM_PERFDATA_UNSUPPORTED] = "Unsupported format",
    [JVM_PERFDATA_INCOMPLETE] = "Incomplete",
    [JVM_PERFDATA_CHANGED] = "Changing",
    [JVM_PERFDATA_LIMIT] = "Decode limit",
    [JVM_PERFDATA_DUPLICATE] = "Duplicate field",
};

static const char *const progress[] = {
    [JVM_PROGRESS_UNKNOWN] = "Unknown",
    [JVM_PROGRESS_ADVANCED] = "Advancing",
    [JVM_PROGRESS_REPEATED] = "Repeated",
    [JVM_PROGRESS_STALLED] = "Stalled",
};

static const char *const readers[] = {
    [JVM_READER_OFFLINE] = "Offline",
    [JVM_READER_ONLINE] = "Online",
    [JVM_READER_LOST] = "Lost",
    [JVM_READER_INCOMPATIBLE] = "Incompatible",
    [JVM_READER_STOPPED] = "Stopped",
};

static const char *const signals[] = {
    [JVM_SIGNAL_MISSING] = "Missing",
    [JVM_SIGNAL_PRESENT] = "Available",
    [JVM_SIGNAL_INVALID] = "Invalid",
    [JVM_SIGNAL_UNSUPPORTED] = "Unsupported",
};

typedef struct {
    uint64_t heap, rss, threads;
} COLUMN_MAX;

static void columns(BUFFER *wb, COLUMN_MAX maxima) {
    const struct {
        const char *key, *name;
        RRDF_FIELD_TYPE type;
        const char *units;
        RRDF_FIELD_OPTIONS options;
        uint64_t peak;
    } fields[] = {
        {"Workload", "Workload", RRDF_FIELD_TYPE_STRING, NULL, RRDF_FIELD_OPTS_VISIBLE | RRDF_FIELD_OPTS_STICKY, 0},
        {"PID", "PID", RRDF_FIELD_TYPE_INTEGER, NULL, RRDF_FIELD_OPTS_VISIBLE | RRDF_FIELD_OPTS_UNIQUE_KEY, 0},
        {"Status", "Status", RRDF_FIELD_TYPE_STRING, NULL, RRDF_FIELD_OPTS_VISIBLE, 0},
        {"HeapUsed", "Heap", RRDF_FIELD_TYPE_BAR_WITH_INTEGER, "bytes", RRDF_FIELD_OPTS_VISIBLE, maxima.heap},
        {"RSS", "RSS", RRDF_FIELD_TYPE_BAR_WITH_INTEGER, "bytes", RRDF_FIELD_OPTS_VISIBLE, maxima.rss},
        {"LiveThreads", "Threads", RRDF_FIELD_TYPE_BAR_WITH_INTEGER, NULL, RRDF_FIELD_OPTS_VISIBLE, maxima.threads},
        {"Started", "Started", RRDF_FIELD_TYPE_TIMESTAMP, "ms", RRDF_FIELD_OPTS_VISIBLE, 0},
        {"ID", "ID", RRDF_FIELD_TYPE_STRING, NULL, RRDF_FIELD_OPTS_WRAP, 0},
        {"Admission", "Admission", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"Read", "Read", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"Age", "Sample age", RRDF_FIELD_TYPE_INTEGER, "ms", 0, 0},
        {"LastRead", "Last read", RRDF_FIELD_TYPE_TIMESTAMP, "ms", 0, 0},
        {"Progress", "Progress", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"Heap", "Heap status", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"Young", "Young GC status", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"Full", "Full GC status", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"G1Phases", "G1 phases status", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"Threads", "Thread status", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"Classes", "Class status", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"Rates", "Rates", RRDF_FIELD_TYPE_STRING, NULL, 0, 0},
        {"ChartContexts", "Chart contexts", RRDF_FIELD_TYPE_ARRAY, NULL, RRDF_FIELD_OPTS_DUMMY, 0},
    };
    buffer_json_member_add_object(wb, "columns");
    for (size_t i = 0; i < sizeof(fields) / sizeof(fields[0]); i++) {
        bool bar = fields[i].type == RRDF_FIELD_TYPE_BAR_WITH_INTEGER;
        bool numeric = bar || fields[i].type == RRDF_FIELD_TYPE_INTEGER;
        bool timestamp = fields[i].type == RRDF_FIELD_TYPE_TIMESTAMP;
        RRDF_FIELD_TRANSFORM transform = timestamp ? RRDF_FIELD_TRANSFORM_DATETIME_MS :
                                         numeric ? RRDF_FIELD_TRANSFORM_NUMBER : RRDF_FIELD_TRANSFORM_NONE;
        RRDF_FIELD_FILTER filter = timestamp || (fields[i].options & RRDF_FIELD_OPTS_DUMMY) ? RRDF_FIELD_FILTER_NONE :
                                   bar ? RRDF_FIELD_FILTER_RANGE : RRDF_FIELD_FILTER_MULTISELECT;
        buffer_rrdf_table_add_field(wb, i, fields[i].key, fields[i].name, fields[i].type,
            bar ? RRDF_FIELD_VISUAL_BAR : RRDF_FIELD_VISUAL_VALUE, transform, bar && fields[i].units ? 1 : 0,
            fields[i].units, bar ? (NETDATA_DOUBLE)MAX(fields[i].peak, 1) : NAN,
            bar ? RRDF_FIELD_SORT_DESCENDING : RRDF_FIELD_SORT_ASCENDING, NULL,
            bar || timestamp ? RRDF_FIELD_SUMMARY_MAX : RRDF_FIELD_SUMMARY_COUNT, filter,
            fields[i].options, "—");
    }
    buffer_json_object_close(wb);
}

static void add_measurement(BUFFER *wb, bool current, JVM_SIGNAL signal, uint64_t *peak) {
    if (current && signal.state == JVM_SIGNAL_PRESENT) {
        *peak = MAX(*peak, signal.value);
        buffer_json_add_array_item_uint64(wb, signal.value);
    }
    else
        buffer_json_add_array_item_string(wb, NULL);
}

static const char *read_status(const JVM_ROW *row, JVM_READER_STATE reader, bool confirmed, bool fresh, bool aged) {
    if (!confirmed)
        return "Unconfirmed";
    if (reader != JVM_READER_ONLINE)
        return readers[reader];
    if (row->attempt == JVM_DECODE_FAILED)
        return failures[row->failure];
    if (row->attempt == JVM_ACCEPTED && !fresh)
        return aged ? "Expired" : row->sample_invalidated ? "Invalidated" : "Stalled";
    return attempts[row->attempt];
}

static void table_row(BUFFER *wb, const JVM_REPORT *r, size_t i, uint64_t now, uint64_t lifetime,
                      bool stale, COLUMN_MAX *maxima) {
    const JVM_ROW *row = &r->discovery.view.rows[i];
    const JVM_ROLE *role = &r->discovery.roles[i];
    const JVM_PERFDATA *d = &row->sample.data;
    const JVM_PUBLICATION *out = &r->owners[i];
    uint64_t start = row->sample.job.started.boot_us;
    bool aged = row->sequence && (now < start || now - start > lifetime);
    bool confirmed = !stale && row->confirmed;
    bool fresh = confirmed && !aged && row->eligible;
    const char *reason = read_status(row, r->discovery.view.reader_state, confirmed, fresh, aged);
    const char *status = reason;
    if (fresh) {
        if (out->state != JVM_ADMITTED)
            status = admission[out->state];
        else
            status = jvm_signals_complete(d) ? "Collecting" : "Partial";
    }

    char fallback[40];
    snprintfz(fallback, sizeof(fallback), "java (%" PRIu64 ")", row->owner.pid);
    const char *workload = *role->service ? role->service : *role->container ? role->container :
                           *role->image ? role->image : *role->name ? role->name : fallback;

    buffer_json_add_array_item_array(wb);
    buffer_json_add_array_item_string(wb, workload);
    buffer_json_add_array_item_uint64(wb, row->owner.pid);
    buffer_json_add_array_item_string(wb, status);
    add_measurement(wb, fresh, d->heap_used_bytes, &maxima->heap);
    add_measurement(wb, confirmed, role->rss, &maxima->rss);
    add_measurement(wb, fresh, d->live_threads, &maxima->threads);
    if (r->boot_s && system_hz)
        buffer_json_add_array_item_uint64(wb, r->boot_s * 1000 + row->owner.start_ticks * 1000 / system_hz);
    else
        buffer_json_add_array_item_string(wb, NULL);

    buffer_json_add_array_item_string(wb, *out->key ? out->key : NULL);
    buffer_json_add_array_item_string(wb, admission[out->state]);
    buffer_json_add_array_item_string(wb, reason);
    if (row->sequence && now >= start) {
        buffer_json_add_array_item_uint64(wb, (now - start) / 1000);
        buffer_json_add_array_item_uint64(wb, row->sample.observed.wall_us / 1000);
    }
    else {
        buffer_json_add_array_item_string(wb, NULL);
        buffer_json_add_array_item_string(wb, NULL);
    }
    buffer_json_add_array_item_string(wb, progress[row->progress]);
    const JVM_SIGNAL fields[] = {d->heap_used_bytes, d->young_collections, d->full_collections,
                                 d->g1_concurrent_phases, d->live_threads, d->loaded_classes};
    for (size_t j = 0; j < sizeof(fields) / sizeof(fields[0]); j++)
        buffer_json_add_array_item_string(wb, fresh ? signals[fields[j].state] : "Unavailable");
    bool rates = fresh && out->state == JVM_ADMITTED && jvm_rate_mask(d);
    buffer_json_add_array_item_string(wb, !rates ? "Unavailable" : out->baseline ? "Baseline" : "Incremental");
    jvm_chart_contexts_json(wb, confirmed ? out->defined : 0);
    buffer_json_array_close(wb);
}

static void table(BUFFER *wb, const JVM_REPORT *r, uint64_t now) {
    const JVM_VIEW *v = &r->discovery.view;
    uint64_t lifetime = jvm_lifetime_us((uint64_t)update_every * USEC_PER_SEC);
    bool stale = v->scan_expired || v->scan.state == JVM_SCAN_FAILED || !now || !v->scan.boot_us ||
                 now < v->scan.boot_us || now - v->scan.boot_us > lifetime;
    const char *discovery = stale ? "Unavailable" :
                            v->scan.state == JVM_SCAN_PARTIAL ? "Partial" :
                            v->capacity_loss ? "Clipped" : "Complete";
    buffer_json_member_add_string(wb, "discovery", discovery);
    buffer_json_member_add_string(wb, "reader", readers[v->reader_state]);
    buffer_json_member_add_uint64(wb, "excluded", r->discovery.excluded);
    buffer_json_member_add_uint64(wb, "omitted", v->capacity_loss);
    buffer_json_member_add_uint64(wb, "output_drops", r->dropped);
    buffer_json_member_add_object(wb, "row_charts");
    buffer_json_member_add_string(wb, "column", "ID");
    buffer_json_member_add_string(wb, "label", "jvm_id");
    buffer_json_member_add_string(wb, "contexts_column", "ChartContexts");
    buffer_json_member_add_string(wb, "title_column", "Workload");
    buffer_json_object_close(wb);
    COLUMN_MAX maxima = {0};
    buffer_json_member_add_array(wb, "data");
    for (size_t i = 0; i < v->count; i++)
        table_row(wb, r, i, now, lifetime, stale, &maxima);
    buffer_json_array_close(wb);
    columns(wb, maxima);
    buffer_json_member_add_string(wb, "default_sort_column", "HeapUsed");
}

static bool request_active(const usec_t *stop, const bool *cancelled) {
    return !__atomic_load_n(cancelled, __ATOMIC_RELAXED) &&
           now_monotonic_usec() < __atomic_load_n(stop, __ATOMIC_RELAXED);
}

static bool lock_output(const usec_t *stop, const bool *cancelled) {
    while (request_active(stop, cancelled)) {
        if (!netdata_mutex_trylock(&apps_and_stdout_mutex)) {
            if (request_active(stop, cancelled))
                return true;
            netdata_mutex_unlock(&apps_and_stdout_mutex);
            break;
        }
        poll(NULL, 0, 10);
    }
    return false;
}

void function_jvm(const char *transaction, char *function, usec_t *stop, bool *cancelled,
                  BUFFER *payload, HTTP_ACCESS access, const char *source __maybe_unused, void *data __maybe_unused) {
    if (!request_active(stop, cancelled))
        return;

    bool allowed = http_access_user_has_enough_access_level_for_endpoint(access, JVM_ACCESS);
    bool info = !strcmp(function, "jvm info");
    if (!allowed || (payload && buffer_strlen(payload)) || (!info && strcmp(function, "jvm"))) {
        if (!lock_output(stop, cancelled))
            return;
        pluginsd_function_json_error_to_stdout(transaction, allowed ? HTTP_RESP_BAD_REQUEST : HTTP_RESP_FORBIDDEN,
                                               allowed ? "Expected jvm or jvm info" : "Access denied");
        netdata_mutex_unlock(&apps_and_stdout_mutex);
        return;
    }

    BUFFER *wb = buffer_create(4096, NULL);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    buffer_rrdf_table_begin(wb, NULL, update_every, JVM_DESCRIPTION);
    buffer_json_member_add_uint64(wb, "v", 1);
    buffer_json_member_add_boolean(wb, "show_ids", false);
    buffer_json_member_add_array(wb, "accepted_params");
    buffer_json_array_close(wb);
    buffer_json_member_add_array(wb, "required_params");
    buffer_json_array_close(wb);
    if (!info) {
        JVM_REPORT *r = mallocz(sizeof(*r));
        jvm_report_copy(r);
        JVM_TIME now;
        table(wb, r, jvm_time_now(&now) ? now.boot_us : 0);
        freez(r);
    }
    buffer_json_finalize_function_result_ok(wb, now_realtime_sec());
    if (lock_output(stop, cancelled)) {
        pluginsd_function_result_to_stdout(transaction, wb);
        netdata_mutex_unlock(&apps_and_stdout_mutex);
    }
    buffer_free(wb);
}

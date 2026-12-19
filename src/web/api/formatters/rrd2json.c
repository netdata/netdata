// SPDX-License-Identifier: GPL-3.0-or-later

#include "web/api/web_api_v1.h"
#include "database/storage-engine.h"
#include "web/api/queries/query-memory-budget.h"

void rrd_stats_api_v1_chart(RRDSET *st, BUFFER *wb)
{
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_DEFAULT);
    rrdset2json(st, wb, NULL, NULL);
    buffer_json_finalize(wb);
}

int rrdset2value_api_v1_with_owa(
        ONEWAYALLOC *owa
        , RRDSET *st
        , BUFFER *wb
        , NETDATA_DOUBLE *n
        , const char *dimensions
        , size_t points
        , time_t after
        , time_t before
        , RRDR_TIME_GROUPING group_method
        , const char *group_options
        , time_t resampling_time
        , uint32_t options
        , time_t *db_after
        , time_t *db_before
        , size_t *db_points_read
        , size_t *db_points_per_tier
        , size_t *result_points_generated
        , int *value_is_null
        , NETDATA_DOUBLE *anomaly_rate
        , time_t timeout
        , size_t tier
        , QUERY_SOURCE query_source
        , STORAGE_PRIORITY priority
) {
    internal_fatal(!owa, "rrdset2value_api_v1_with_owa(): owa must be non-NULL");

    int ret = HTTP_RESP_INTERNAL_SERVER_ERROR;

    RRDR *r = rrd2rrdr_legacy(
            owa,
            st,
            points,
            after,
            before,
            group_method,
            resampling_time,
            options,
            dimensions,
            group_options,
            timeout,
            tier,
            query_source,
            priority);

    if(!r) {
        if(value_is_null) *value_is_null = 1;
        ret = HTTP_RESP_INTERNAL_SERVER_ERROR;
        goto cleanup;
    }

    if(r->view.flags & RRDR_RESULT_FLAG_OUT_OF_MEMORY) {
        // we refused the query to protect the agent: a temporary condition, not a bad request
        if(value_is_null) *value_is_null = 1;
        ret = HTTP_RESP_SERVICE_UNAVAILABLE;
        goto cleanup;
    }

    if(db_points_read)
        *db_points_read += r->stats.db_points_read;

    if(db_points_per_tier) {
        for(size_t t = 0; t < nd_profile.storage_tiers;t++)
            db_points_per_tier[t] += r->internal.qt->db.tiers[t].points;
    }

    if(result_points_generated)
        *result_points_generated += r->stats.result_points_generated;

    if(rrdr_rows(r) == 0) {
        if(db_after)  *db_after  = 0;
        if(db_before) *db_before = 0;
        if(value_is_null) *value_is_null = 1;

        ret = HTTP_RESP_BAD_REQUEST;
        goto cleanup;
    }

    if(wb) {
        if (r->view.flags & RRDR_RESULT_FLAG_RELATIVE)
            buffer_no_cacheable(wb);
        else if (r->view.flags & RRDR_RESULT_FLAG_ABSOLUTE)
            buffer_cacheable(wb);
    }

    if(db_after)  *db_after  = r->view.after;
    if(db_before) *db_before = r->view.before;

    long i = (!(options & RRDR_OPTION_REVERSED))?(long)rrdr_rows(r) - 1:0;
    *n = rrdr2value(r, i, options, value_is_null, anomaly_rate);
    ret = HTTP_RESP_OK;

cleanup:
    rrdr_free(owa, r);
    return ret;
}

int rrdset2value_api_v1(
        RRDSET *st
        , BUFFER *wb
        , NETDATA_DOUBLE *n
        , const char *dimensions
        , size_t points
        , time_t after
        , time_t before
        , RRDR_TIME_GROUPING group_method
        , const char *group_options
        , time_t resampling_time
        , uint32_t options
        , time_t *db_after
        , time_t *db_before
        , size_t *db_points_read
        , size_t *db_points_per_tier
        , size_t *result_points_generated
        , int *value_is_null
        , NETDATA_DOUBLE *anomaly_rate
        , time_t timeout
        , size_t tier
        , QUERY_SOURCE query_source
        , STORAGE_PRIORITY priority
) {
    // Back-compat wrapper for callers that don't need to reuse the arena
    // across calls (e.g. the badge code path). Creates a throwaway owa.
    ONEWAYALLOC *owa = onewayalloc_create(0);
    int ret = rrdset2value_api_v1_with_owa(
            owa, st, wb, n, dimensions, points, after, before,
            group_method, group_options, resampling_time, options,
            db_after, db_before, db_points_read, db_points_per_tier,
            result_points_generated, value_is_null, anomaly_rate,
            timeout, tier, query_source, priority);
    onewayalloc_destroy(owa);
    return ret;
}

static inline void buffer_json_member_add_string_open(BUFFER *wb, const char *key) {
    buffer_json_member_add_key_only(wb, key);
    buffer_strcat(wb, wb->json.value_quote);
}

static inline void buffer_json_member_add_string_close(BUFFER *wb) {
    buffer_strcat(wb, wb->json.value_quote);
}

#define QUERY_OUT_OF_MEMORY_MESSAGE \
    "Insufficient memory available to run this query. " \
    "Narrow the time-frame or the number of dimensions requested, or retry later."

// Write why a query did not complete and return its HTTP code.
static int query_cancel_response(BUFFER *wb, bool out_of_memory, bool timeout) {
    buffer_flush(wb);

    if(out_of_memory) {
        // we refused the query to protect the agent: a temporary condition, not a bad request
        buffer_strcat(wb, QUERY_OUT_OF_MEMORY_MESSAGE);
        return HTTP_RESP_SERVICE_UNAVAILABLE;
    }

    buffer_strcat(wb, timeout ? "Query timeout exceeded" : "Query interrupted");
    return timeout ? HTTP_RESP_GATEWAY_TIMEOUT : HTTP_RESP_CLIENT_CLOSED_REQUEST;
}

// When building the query target stopped early, write the error and return its HTTP code; 0 otherwise.
int query_target_cancelled_response(QUERY_TARGET *qt, BUFFER *wb) {
    if(!qt || !qt->internal.cancelled)
        return 0;

    return query_cancel_response(wb,
                                 qt->internal.cancelled == QUERY_TARGET_CANCEL_OUT_OF_MEMORY,
                                 qt->internal.cancelled == QUERY_TARGET_CANCEL_TIMEOUT);
}

// Before writing one row of a formatted response: make sure the row fits what the query
// reserved for its response (growing the reservation when the estimate fell short), and that
// the buffer has room for it without a fatal allocation. row_bytes MUST be an upper bound of
// what the row writes, so nothing inside the row has to grow the buffer.
// On false the row must not be written: the RRDR is marked, data_query_execute() answers 503.
bool rrdr_output_reserve(RRDR *r, BUFFER *wb, size_t row_bytes) {
    // once refused, the response is discarded: stop every later row too
    if(unlikely(r->view.flags & RRDR_RESULT_FLAG_OUT_OF_MEMORY))
        return false;

    QUERY_TARGET *qt = r->internal.qt;
    QUERY_MEMORY_ADMISSION *adm = qt ? qt->internal.admission : NULL;

    if(adm && adm->admitted) {
        // what the buffer will hold, not what it will contain (growth adds up to half its size),
        // counting only what this query added: a reused buffer may already be large
        // +1: buffer_try_need_bytes() also keeps room for the terminator
        const uint64_t capacity = buffer_capacity_for(wb, row_bytes + 1);
        const uint64_t needed = (capacity > adm->output_base_bytes) ? capacity - adm->output_base_bytes : 0;
        if(needed > adm->output_bytes) {
            // grow by half the response so far, not by one row, to keep reservations rare
            uint64_t more = needed - adm->output_bytes;
            if(more < adm->output_bytes / 2) more = adm->output_bytes / 2;

            if(!query_memory_admission_grow_output(adm, more, NULL))
                goto refused;
        }
    }

    if(likely(buffer_try_need_bytes(wb, row_bytes)))
        return true;

    // the allocation itself failed (query_memory_admission_grow_output() counts its own)
    query_memory_count_rejection();

refused:
    {
        nd_log_limit_static_global_var(erl, 10, 0);
        nd_log_limit(&erl, NDLS_DAEMON, NDLP_WARNING,
                     "QUERY '%s' CANCELED WHILE FORMATTING: the response has reached %zu bytes and "
                     "there is not enough memory for more. Reduce the time-frame or the number of "
                     "dimensions requested.", qt ? qt->id : "", (size_t)wb->len);
    }

    r->view.flags |= RRDR_RESULT_FLAG_CANCEL | RRDR_RESULT_FLAG_OUT_OF_MEMORY;
    return false;
}

// The JSON-escaped size (buffer_json_escaped_length_max(), plus quotes and a separator) of
// the exposed dimensions' ids, names and units, and how many dimensions are exposed.
struct rrdr_exposed_strings {
    size_t exposed;
    uint64_t ids, names, units;
};

static struct rrdr_exposed_strings rrdr_exposed_strings(RRDR *r, RRDR_OPTIONS options) {
    struct rrdr_exposed_strings e = { 0 };
    for(size_t c = 0; c < r->d; c++) {
        if(!rrdr_dimension_should_be_exposed(r->od[c], options))
            continue;

        e.exposed++;
        e.ids   += buffer_json_escaped_length_max(string2str(r->di[c])) + 3;
        e.names += buffer_json_escaped_length_max(string2str(r->dn[c])) + 3;
        e.units += (r->du ? buffer_json_escaped_length_max(string2str(r->du[c])) : 0) + 3;
    }
    return e;
}

static size_t rrdr_output_bytes_clamp(uint64_t bytes) {
    // rrdr_output_reserve() refuses what the budget cannot hold; just keep it representable
    return (bytes > SIZE_MAX / 2) ? SIZE_MAX / 2 : (size_t)bytes;
}

// The most rrdr_json_wrapper_end2() writes, written after the last row and so not covered
// by any row reservation. Per exposed dimension: the ids twice, the units three times, the names,
// and up to RRDR_WRAPPER_END2_NUMBERS numbers (two sets of point statistics, priority,
// aggregated), each with a separator and, unless minified, a new indented line. Per source
// context its id (the combined title) and its units. Plus the fixed sections (per-tier,
// view, agents, timings). Group-by labels are not included: they are protected by the
// metadata estimate only (known).
#define RRDR_WRAPPER_END2_NUMBERS 14
#define RRDR_WRAPPER_END2_STRINGS 5
#define RRDR_WRAPPER_END2_FIXED   (32 * 1024)

static size_t rrdr_wrapper_end2_bytes(RRDR *r, BUFFER *wb, RRDR_OPTIONS options) {
    const struct rrdr_exposed_strings e = rrdr_exposed_strings(r, options);

    // buffer_print_spaces() writes 4 spaces per level; the arrays sit up to 5 levels below
    const uint64_t indent = (wb->json.options & BUFFER_JSON_OPTIONS_MINIFY) ? 0 : 1 + 4 * ((uint64_t)wb->json.depth + 5);

    uint64_t bytes = RRDR_WRAPPER_END2_FIXED + DOUBLE_MAX_LENGTH;
    bytes += (uint64_t)e.exposed * (RRDR_WRAPPER_END2_NUMBERS * (NETDATA_DOUBLE_MAX_PRINTED_LENGTH + 1 + indent) +
                                    RRDR_WRAPPER_END2_STRINGS * (1 + indent));
    // units three times: the db and view dimension arrays, and the view's combined units,
    // which lists the distinct units of the exposed dimensions (they can differ per instance)
    bytes += 2 * e.ids + e.names + 3 * e.units;

    // Per source context: its id in the combined title, and its units in the two combined
    // units entries (db and view; rate-adjusted units are formatted into 64 bytes).
    // A single context titles the chart with its own title instead.
    QUERY_TARGET *qt = r->internal.qt;
    if(qt) {
        for(size_t c = 0; c < qt->contexts.used; c++) {
            const size_t units = buffer_json_escaped_length_max(string2str(qt->contexts.array[c].units));
            bytes += buffer_json_escaped_length_max(rrdcontext_acquired_id(qt->contexts.array[c].rca)) + 2;
            bytes += 2 * ((uint64_t)MAX(units, 6 * 64) + 3 + indent);
        }

        if(qt->contexts.used)
            bytes += buffer_json_escaped_length_max(string2str(qt->contexts.array[0].title)) + 3;
    }

    // the agents section names this agent; the hostname is configurable and has no length limit
    if(localhost)
        bytes += buffer_json_escaped_length_max(rrdhost_hostname(localhost)) + 3;

    return rrdr_output_bytes_clamp(bytes);
}

// The header rrdr2json() writes before its rows (the second, anomaly-rates pass of
// return-jwar): the dimension names as labels.
static size_t rrdr_json_header_bytes(RRDR *r, RRDR_OPTIONS options) {
    const struct rrdr_exposed_strings e = rrdr_exposed_strings(r, options);
    return rrdr_output_bytes_clamp(4096 + DOUBLE_MAX_LENGTH + 2 * e.names + 16 * (uint64_t)e.exposed);
}

// Once a formatter refused a row the response is discarded (data_query_execute() answers
// 503), so do not write its tail. The json2 tail is reserved like a row, because it is
// written after the last row's reservation; the v1 tail is a few fixed fields that the
// last row's slack covers.
static void rrdr_wrapper_end_if_kept(wrapper_end_t wrapper_end, RRDR *r, BUFFER *wb) {
    if(r->view.flags & RRDR_RESULT_FLAG_OUT_OF_MEMORY)
        return;

    if(wrapper_end == rrdr_json_wrapper_end2 &&
       !rrdr_output_reserve(r, wb, rrdr_wrapper_end2_bytes(r, wb, r->internal.qt->window.options)))
        return;

    wrapper_end(r, wb);
}

int data_query_execute(ONEWAYALLOC *owa, BUFFER *wb, QUERY_TARGET *qt, time_t *latest_timestamp) {
    wrapper_begin_t wrapper_begin = rrdr_json_wrapper_begin;
    wrapper_end_t wrapper_end = rrdr_json_wrapper_end;

    if(qt->request.version >= 2) {
        wrapper_begin = rrdr_json_wrapper_begin2;
        wrapper_end = rrdr_json_wrapper_end2;
    }

    // One reservation for the query AND the response it formats: the RRDR is still
    // allocated while the response is written, so both must fit at the same time.
    // It is held until the response is complete, and released on every exit below.
    // It grows as the query sizes up (group-by passes, cardinality fold, the response).
    QUERY_MEMORY_ADMISSION adm = QUERY_MEMORY_ADMISSION_EMPTY;
    if(!qt->internal.cancelled && !query_memory_admit(qt, &adm))
        qt->internal.cancelled = QUERY_TARGET_CANCEL_OUT_OF_MEMORY;  // rrd2rrdr_admitted() returns it cancelled
    adm.output_base_bytes = wb->size;
    qt->internal.admission = &adm;

    int ret = HTTP_RESP_OK;

    stream_control_user_data_query_started();
    RRDR *r = rrd2rrdr_admitted(owa, qt);
    stream_control_user_data_query_finished();

    if(!r) {
        buffer_strcat(wb, "Cannot generate output with these parameters on this chart.");
        ret = HTTP_RESP_INTERNAL_SERVER_ERROR;
        goto cleanup;
    }

    if (r->view.flags & RRDR_RESULT_FLAG_CANCEL) {
        RRDR_RESULT_FLAGS flags = r->view.flags;
        rrdr_free(owa, r);
        ret = query_cancel_response(wb, flags & RRDR_RESULT_FLAG_OUT_OF_MEMORY, flags & RRDR_RESULT_FLAG_TIMEOUT);
        goto cleanup;
    }

    if(r->view.flags & RRDR_RESULT_FLAG_RELATIVE)
        buffer_no_cacheable(wb);
    else if(r->view.flags & RRDR_RESULT_FLAG_ABSOLUTE)
        buffer_cacheable(wb);

    if(latest_timestamp && rrdr_rows(r) > 0)
        *latest_timestamp = r->view.before;

    DATASOURCE_FORMAT format = qt->request.format;
    RRDR_OPTIONS options = qt->window.options;

    // the response, now that the size of the result is known: refuse it before writing
    // anything rather than part-way through
    if(unlikely(!query_memory_admission_grow_output(&adm, query_memory_output_estimate(qt, rrdr_rows(r), r->d), qt->id))) {
        rrdr_free(owa, r);
        ret = query_cancel_response(wb, true, false);
        goto cleanup;
    }

    // the wrapper and the headers write per-dimension metadata before any row: make room for
    // the expected amount now, so that it does not have to grow the buffer fatally
    if(unlikely(!rrdr_output_reserve(r, wb, query_memory_output_metadata_bytes(qt)))) {
        rrdr_free(owa, r);
        ret = query_cancel_response(wb, true, false);
        goto cleanup;
    }

    switch(format) {
    case DATASOURCE_SSV:
        if(options & RRDR_OPTION_JSON_WRAP) {
            wb->content_type = CT_APPLICATION_JSON;
            wrapper_begin(r, wb);
            buffer_json_member_add_string_open(wb, "result");
            rrdr2ssv(r, wb, options, "", " ", "");
            buffer_json_member_add_string_close(wb);
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        }
        else {
            wb->content_type = CT_TEXT_PLAIN;
            rrdr2ssv(r, wb, options, "", " ", "");
        }
        break;

    case DATASOURCE_SSV_COMMA:
        if(options & RRDR_OPTION_JSON_WRAP) {
            wb->content_type = CT_APPLICATION_JSON;
            wrapper_begin(r, wb);
            buffer_json_member_add_string_open(wb, "result");
            rrdr2ssv(r, wb, options, "", ",", "");
            buffer_json_member_add_string_close(wb);
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        }
        else {
            wb->content_type = CT_TEXT_PLAIN;
            rrdr2ssv(r, wb, options, "", ",", "");
        }
        break;

    case DATASOURCE_JS_ARRAY:
        if(options & RRDR_OPTION_JSON_WRAP) {
            wb->content_type = CT_APPLICATION_JSON;
            wrapper_begin(r, wb);
            buffer_json_member_add_array(wb, "result");
            rrdr2ssv(r, wb, options, "", ",", "");
            buffer_json_array_close(wb);
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        }
        else {
            wb->content_type = CT_APPLICATION_JSON;
            rrdr2ssv(r, wb, options, "[", ",", "]");
        }
        break;

    case DATASOURCE_CSV:
        if(options & RRDR_OPTION_JSON_WRAP) {
            wb->content_type = CT_APPLICATION_JSON;
            wrapper_begin(r, wb);
            buffer_json_member_add_string_open(wb, "result");
            rrdr2csv(r, wb, format, options, "", ",", "\\n", "");
            buffer_json_member_add_string_close(wb);
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        }
        else {
            wb->content_type = CT_TEXT_PLAIN;
            rrdr2csv(r, wb, format, options, "", ",", "\r\n", "");
        }
        break;

    case DATASOURCE_CSV_MARKDOWN:
        if(options & RRDR_OPTION_JSON_WRAP) {
            wb->content_type = CT_APPLICATION_JSON;
            wrapper_begin(r, wb);
            buffer_json_member_add_string_open(wb, "result");
            rrdr2csv(r, wb, format, options, "", "|", "\\n", "");
            buffer_json_member_add_string_close(wb);
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        }
        else {
            wb->content_type = CT_TEXT_PLAIN;
            rrdr2csv(r, wb, format, options, "", "|", "\r\n", "");
        }
        break;

    case DATASOURCE_CSV_JSON_ARRAY: {
        // JSON has no date type: without a numeric timestamp option the csv
        // renderer emits an unquoted local-time date string, making the
        // whole response invalid JSON - this format is always numeric
        RRDR_OPTIONS csv_options = options | RRDR_OPTION_LABEL_QUOTES;
        if(!(csv_options & RRDR_OPTION_MILLISECONDS))
            csv_options |= RRDR_OPTION_SECONDS;

        wb->content_type = CT_APPLICATION_JSON;
        if(options & RRDR_OPTION_JSON_WRAP) {
            wrapper_begin(r, wb);
            buffer_json_member_add_array(wb, "result");
            rrdr2csv(r, wb, format, csv_options, "[", ",", "]", ",\n");
            buffer_json_array_close(wb);
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        }
        else {
            wb->content_type = CT_APPLICATION_JSON;
            buffer_strcat(wb, "[\n");
            rrdr2csv(r, wb, format, csv_options, "[", ",", "]", ",\n");
            buffer_strcat(wb, "\n]");
        }
        break;
    }

    case DATASOURCE_TSV:
        if(options & RRDR_OPTION_JSON_WRAP) {
            wb->content_type = CT_APPLICATION_JSON;
            wrapper_begin(r, wb);
            buffer_json_member_add_string_open(wb, "result");
            rrdr2csv(r, wb, format, options, "", "\t", "\\n", "");
            buffer_json_member_add_string_close(wb);
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        }
        else {
            wb->content_type = CT_TEXT_PLAIN;
            rrdr2csv(r, wb, format, options, "", "\t", "\r\n", "");
        }
        break;

    case DATASOURCE_HTML:
        if(options & RRDR_OPTION_JSON_WRAP) {
            wb->content_type = CT_APPLICATION_JSON;
            wrapper_begin(r, wb);
            buffer_json_member_add_string_open(wb, "result");
            buffer_strcat(wb, "<html>\\n<center>\\n<table border=\\\"0\\\" cellpadding=\\\"5\\\" cellspacing=\\\"5\\\">\\n");
            rrdr2csv(r, wb, format, options, "<tr><td>", "</td><td>", "</td></tr>\\n", "");
            buffer_strcat(wb, "</table>\\n</center>\\n</html>\\n");
            buffer_json_member_add_string_close(wb);
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        }
        else {
            wb->content_type = CT_TEXT_HTML;
            buffer_strcat(wb, "<html>\n<center>\n<table border=\"0\" cellpadding=\"5\" cellspacing=\"5\">\n");
            rrdr2csv(r, wb, format, options, "<tr><td>", "</td><td>", "</td></tr>\n", "");
            buffer_strcat(wb, "</table>\n</center>\n</html>\n");
        }
        break;

    case DATASOURCE_DATATABLE_JSONP:
        wb->content_type = CT_APPLICATION_X_JAVASCRIPT;

        if(options & RRDR_OPTION_JSON_WRAP) {
            wrapper_begin(r, wb);
            buffer_json_member_add_key_only(wb, "result");
        }

        rrdr2json(r, wb, options, 1);

        if(options & RRDR_OPTION_JSON_WRAP)
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);

        break;

    case DATASOURCE_DATATABLE_JSON:
        wb->content_type = CT_APPLICATION_JSON;

        if(options & RRDR_OPTION_JSON_WRAP) {
            wrapper_begin(r, wb);
            buffer_json_member_add_key_only(wb, "result");
        }

        rrdr2json(r, wb, options, 1);

        if(options & RRDR_OPTION_JSON_WRAP)
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);

        break;

    case DATASOURCE_JSONP:
        wb->content_type = CT_APPLICATION_X_JAVASCRIPT;
        if(options & RRDR_OPTION_JSON_WRAP) {
            wrapper_begin(r, wb);
            buffer_json_member_add_key_only(wb, "result");
        }

        rrdr2json(r, wb, options, 0);

        if(options & RRDR_OPTION_JSON_WRAP)
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);

        break;

    case DATASOURCE_JSON:
    default:
        wb->content_type = CT_APPLICATION_JSON;

        if(options & RRDR_OPTION_JSON_WRAP) {
            wrapper_begin(r, wb);
            buffer_json_member_add_key_only(wb, "result");
        }

        rrdr2json(r, wb, options, 0);

        if(options & RRDR_OPTION_JSON_WRAP) {
            if ((options & RRDR_OPTION_RETURN_JWAR) && !(r->view.flags & RRDR_RESULT_FLAG_OUT_OF_MEMORY) &&
                rrdr_output_reserve(r, wb, rrdr_json_header_bytes(r, options))) {
                buffer_json_member_add_key_only(wb, "anomaly_rates");
                rrdr2json(r, wb, options | RRDR_OPTION_INTERNAL_AR, false);
            }
            rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        }
        break;

    case DATASOURCE_JSON2:
        wb->content_type = CT_APPLICATION_JSON;
        wrapper_begin(r, wb);
        rrdr2json_v2(r, wb);
        rrdr_wrapper_end_if_kept(wrapper_end, r, wb);
        break;
    }

    // a formatter stopped because the response did not fit: discard the partial body
    if(unlikely(r->view.flags & RRDR_RESULT_FLAG_OUT_OF_MEMORY)) {
        wb->content_type = CT_TEXT_PLAIN;
        ret = query_cancel_response(wb, true, false);
    }

    rrdr_free(owa, r);

cleanup:
    qt->internal.admission = NULL;
    query_memory_admission_done(&adm);
    return ret;
}

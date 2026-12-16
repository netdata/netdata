// SPDX-License-Identifier: GPL-3.0-or-later

#include "output.h"
#include "provider.h"
#include "database/rrd.h"
#include "daemon/config/netdata-conf-directories.h"
#include "web/server/web_client.h"
#include <zlib.h>

#define OUTPUT_BASE INT64_C(1700002800)

typedef struct { PROMQL_OUTPUT *output; bool gzip; int error; } OUTPUT_PREPARATION;

static void prepare_output(void *context, void *handle __maybe_unused,
                             const netdata_promql_accounting_context_t *account) {
    OUTPUT_PREPARATION *preparation = context;
    preparation->output = promql_output_create(account, 0, false,
                                               preparation->gzip, &preparation->error);
}

typedef struct {
    const char *literal;
    unsigned stage, series, row;
    uint64_t points, index;
    char fragment[192];
    size_t length, consumed;
} EXPECTED_BODY;

static bool expected_next(EXPECTED_BODY *expected) {
    expected->consumed = 0;
    if(expected->literal) {
        if(expected->stage++) return false;
        expected->length = strlen(expected->literal);
        return true;
    }
    if(!expected->stage) {
        expected->stage = 1;
        snprintfz(expected->fragment, sizeof(expected->fragment) - 1,
            "{\"status\":\"success\",\"data\":{\"resultType\":\"matrix\",\"result\":[");
    }
    else if(expected->stage == 1) {
        expected->stage = 2;
        if(expected->series > 1)
            snprintfz(expected->fragment, sizeof(expected->fragment) - 1, "%s{\"metric\":{\"row\":\"%02u\"},\"values\":[",
                expected->row ? "," : "", expected->row);
        else snprintfz(expected->fragment, sizeof(expected->fragment) - 1, "{\"metric\":{},\"values\":[");
    }
    else if(expected->stage == 2 && expected->index < expected->points) {
        snprintfz(expected->fragment, sizeof(expected->fragment) - 1, "%s[%"PRIu64",\"1\"]",
                  expected->index ? "," : "", (uint64_t)OUTPUT_BASE + expected->index);
        expected->index++;
    }
    else if(expected->stage == 2 && ++expected->row < expected->series) {
        expected->index = 0;
        expected->stage = 1;
        snprintfz(expected->fragment, sizeof(expected->fragment) - 1, "]}");
    }
    else if(expected->stage == 2) {
        expected->stage = 3;
        snprintfz(expected->fragment, sizeof(expected->fragment) - 1, "]}]}}");
    }
    else return false;
    expected->length = strlen(expected->fragment);
    return true;
}

static bool expected_consume(EXPECTED_BODY *expected, const uint8_t *bytes, size_t length) {
    while(length) {
        if(expected->consumed == expected->length && !expected_next(expected)) return false;
        size_t count = MIN(length, expected->length - expected->consumed);
        const char *fragment = expected->literal ? expected->literal : expected->fragment;
        if(memcmp(bytes, fragment + expected->consumed, count)) return false;
        bytes += count; length -= count; expected->consumed += count;
    }
    return true;
}

static bool expected_end(EXPECTED_BODY *expected) {
    return expected->consumed == expected->length && !expected_next(expected);
}

static int compare_body(PROMQL_BODY *body, EXPECTED_BODY *expected) {
    uint8_t input[PROMQL_BODY_WINDOW], decoded[PROMQL_BODY_WINDOW];
    uint64_t offset = 0, length = promql_body_length(body);
    int error = 0;
    if(!promql_body_is_gzip(body)) {
        while(offset < length) {
            size_t count = (size_t)MIN(length - offset, (uint64_t)sizeof(input));
            if(!promql_body_read(body, offset, input, count, NULL, &error) || !expected_consume(expected, input, count)) return 1;
            offset += count;
        }
        return !expected_end(expected);
    }
    z_stream stream = {0};
    if(inflateInit2(&stream, 15 + 16) != Z_OK) return 1;
    bool valid = true, finished = false;
    while(valid && !finished) {
        if(!stream.avail_in && offset < length) {
            size_t count = (size_t)MIN(length - offset, (uint64_t)sizeof(input));
            if(!promql_body_read(body, offset, input, count, NULL, &error)) { valid = false; break; }
            offset += count;
            stream.next_in = input; stream.avail_in = (uInt)count;
        }
        stream.next_out = decoded; stream.avail_out = sizeof(decoded);
        int status = inflate(&stream, Z_NO_FLUSH);
        valid = (status == Z_OK || status == Z_STREAM_END) &&
            expected_consume(expected, decoded, sizeof(decoded) - stream.avail_out);
        finished = status == Z_STREAM_END;
        if(!finished && !stream.avail_in && offset == length && stream.avail_out == sizeof(decoded)) valid = false;
    }
    valid = valid && finished && offset == length && !stream.avail_in && expected_end(expected);
    inflateEnd(&stream);
    return !valid;
}

static int identity_case(const netdata_promql_callback_control_t *control,
                         const netdata_promql_accounting_context_t *account, unsigned type,
                         bool histogram, bool overlap, bool reverse, const char *expected) {
    int error = 0;
    PROMQL_OUTPUT *owner = promql_output_create(account, 1, false, false, &error);
    if(!owner) return 1;
    netdata_promql_output_t output = promql_output_callbacks(owner);
    netdata_promql_output_header_t header = {.value_type = type};
    netdata_promql_bytes_t message = {0};
    uint32_t status = output.begin(owner, &header, control, &message);
    const int64_t times[][4] = {
        {INT64_MIN, 0, INT64_C(9007199254740993), INT64_MAX},
        {-1, 1, INT64_C(9007199254740992)},
    };
    const netdata_promql_float_histogram_t empty = {0};
    netdata_promql_label_t final_label = {.name = promql_bytes("job"), .value = promql_bytes("api")};
    netdata_promql_labels_t final_labels = {.data = &final_label, .len = 1};
    const uint64_t ids[] = {41, 101};
    if(overlap && status == NETDATA_PROMQL_OK) {
        // This distinct first key fits the result limit. The later key must still reject overlap.
        netdata_promql_sample_t first = {.time_ms = 0, .value.kind = NETDATA_PROMQL_VALUE_FLOAT};
        netdata_promql_chunk_t extra = {.kind = NETDATA_PROMQL_CHUNK_SERIES,
            .payload.series = {.series_id = 5, .points = {.data = &first, .len = 1}}};
        status = output.chunk(owner, &extra, control, &message);
    }
    for(size_t source = 0; source < 2 && status == NETDATA_PROMQL_OK; source++) {
        size_t count = histogram || overlap ? 1 : (source == 0 ? 4 : 3);
        netdata_promql_sample_t points[4] = {0};
        for(size_t i = 0; i < count; i++) {
            points[i].time_ms = histogram || overlap ? 0 : times[source][i];
            if(histogram && (overlap || source)) {
                points[i].value.kind = NETDATA_PROMQL_VALUE_FLOAT_HISTOGRAM;
                points[i].value.payload.float_histogram = &empty;
            }
            else {
                points[i].value.kind = NETDATA_PROMQL_VALUE_FLOAT;
                points[i].value.payload.float_bits = netdata_promql_double_bits(1);
            }
        }
        netdata_promql_chunk_t chunk = {.kind = NETDATA_PROMQL_CHUNK_SERIES,
            .payload.series = {.series_id = ids[source], .points = {.data = points, .len = count}}};
        status = output.chunk(owner, &chunk, control, &message);
    }
    const uint64_t canonical = ids[reverse];
    if(status == NETDATA_PROMQL_OK) status = output.final_identity(owner, canonical, canonical, final_labels, control, &message);
    if(status == NETDATA_PROMQL_OK) status = output.final_identity(owner, ids[!reverse], canonical, final_labels, control, &message);
    netdata_promql_query_observations_t observations = {0};
    if(status == NETDATA_PROMQL_OK) status = output.commit(owner, &observations, control, &message);
    int errors = status != (overlap ? NETDATA_PROMQL_EVALUATION_ERROR : NETDATA_PROMQL_OK);
    if(status != NETDATA_PROMQL_OK) {
        const char *duplicate = "vector cannot contain metrics with the same labelset";
        errors += !overlap || message.len != strlen(duplicate) || memcmp(message.data, duplicate, message.len);
        output.abort(owner, account);
    }
    PROMQL_BODY *body = promql_output_take_body(owner);
    if(expected && body) {
        EXPECTED_BODY want = {.literal = expected};
        errors += compare_body(body, &want);
    }
    else errors += (body != NULL) != (expected != NULL);
    promql_body_release(body);
    promql_output_destroy(owner);
    return errors;
}

static int body_allocation_refusal(const netdata_promql_callback_control_t *control,
                                   const netdata_promql_accounting_context_t *account) {
    PROMQL_READ_FRAME frame = {.account = account, .control = control};
    int error = 0;
    PROMQL_BODY *body = promql_body_create(account, NETDATA_PROMQL_MEMORY_RESULT, &error);
    if(!body) return 1;
    uint8_t bytes[PROMQL_BODY_WINDOW] = {0};
    bool valid = promql_body_append(body, bytes, sizeof(bytes), &frame, &error);
    if(valid) {
        // Keep polling a valid control while the account refuses the next block.
        frame.account = NULL;
        valid = !promql_body_append(body, "x", 1, &frame, &error) && error == ENOMEM &&
            promql_body_length(body) == sizeof(bytes);
    }
    if(valid) {
        frame.account = account;
        valid = promql_body_append(body, "y", 1, &frame, &error) &&
            promql_body_read(body, sizeof(bytes), bytes, 1, &frame, &error) && bytes[0] == 'y' &&
            promql_body_seal(body, &frame, &error);
    }
    if(valid) {
        frame.interrupted = NETDATA_PROMQL_CANCELLED;
        PROMQL_BODY *encoded = promql_body_gzip(body, &frame, Z_DEFAULT_COMPRESSION, Z_DEFAULT_STRATEGY, &error);
        valid = !encoded && error == ECANCELED;
        promql_body_release(encoded);
    }
    promql_body_release(body);
    return !valid;
}

static uint32_t begin_with_identity_cases(void *context, const netdata_promql_output_header_t *header,
                                          const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    const netdata_promql_accounting_context_t *account = NULL;
    if(netdata_promql_callback_accounting(control, &account) != NETDATA_PROMQL_OK) return NETDATA_PROMQL_OUTPUT_ERROR;
    int errors = body_allocation_refusal(control, account);
    for(unsigned reverse = 0; reverse < 2; reverse++) {
        // The existing timestamp formatter preserves milliseconds beyond double precision,
        // including the pinned signed overflow spelling at INT64_MIN.
        errors += identity_case(control, account, NETDATA_PROMQL_TYPE_MATRIX, false, false, reverse,
            "{\"status\":\"success\",\"data\":{\"resultType\":\"matrix\",\"result\":[{\"metric\":{\"job\":\"api\"},\"values\":["
            "[--9223372036854775.00-808,\"1\"],[-0.001,\"1\"],[0,\"1\"],[0.001,\"1\"],"
            "[9007199254740.992,\"1\"],[9007199254740.993,\"1\"],[9223372036854775.807,\"1\"]]}]}}");
        errors += identity_case(control, account, NETDATA_PROMQL_TYPE_MATRIX, false, true, reverse, NULL);
        errors += identity_case(control, account, NETDATA_PROMQL_TYPE_MATRIX, true, true, reverse, NULL);
        errors += identity_case(control, account, NETDATA_PROMQL_TYPE_MATRIX, true, false, reverse,
            "{\"status\":\"success\",\"data\":{\"resultType\":\"matrix\",\"result\":[{\"metric\":{\"job\":\"api\"},"
            "\"values\":[[0,\"1\"]],\"histograms\":[[0,{\"count\":\"0\",\"sum\":\"0\"}]]}]}}");
        errors += identity_case(control, account, NETDATA_PROMQL_TYPE_VECTOR, true, false, reverse,
            "{\"status\":\"success\",\"data\":{\"resultType\":\"vector\",\"result\":[{\"metric\":{\"job\":\"api\"},"
            "\"histogram\":[0,{\"count\":\"0\",\"sum\":\"0\"}]}]}}");
    }
    if(errors) { *error = promql_bytes("final series identity fixture failed"); return NETDATA_PROMQL_OUTPUT_ERROR; }
    return promql_output_callbacks(context).begin(context, header, control, error);
}

// Deliver the existing constant-one fixture through two sparse IDs, one per alternating tick.
static uint32_t alternating_ids(void *context, const netdata_promql_chunk_t *chunk,
                                const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    netdata_promql_output_t output = promql_output_callbacks(context);
    if(chunk->kind != NETDATA_PROMQL_CHUNK_SERIES) return output.chunk(context, chunk, control, error);
    netdata_promql_chunk_t one = *chunk;
    for(uint64_t i = 0; i < chunk->payload.series.points.len; i++) {
        const netdata_promql_sample_t *sample = &chunk->payload.series.points.data[i];
        one.payload.series.series_id = (sample->time_ms / 1000 - OUTPUT_BASE) % 2;
        one.payload.series.points = (netdata_promql_samples_t){.data = sample, .len = 1};
        uint32_t status = output.chunk(context, &one, control, error);
        if(status != NETDATA_PROMQL_OK) return status;
    }
    return NETDATA_PROMQL_OK;
}

static uint32_t commit_alternating_ids(void *context, const netdata_promql_query_observations_t *observations,
                                        const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    netdata_promql_output_t output = promql_output_callbacks(context);
    for(uint64_t id = 0; id < 2; id++) {
        uint32_t status = output.final_identity(context, id, 0, (netdata_promql_labels_t){0}, control, error);
        if(status != NETDATA_PROMQL_OK) return status;
    }
    return output.commit(context, observations, control, error);
}

static uint32_t identity_long_label(void *context, const netdata_promql_query_observations_t *observations,
                                     const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    uint8_t bytes[2 * PROMQL_BODY_WINDOW];
    memset(bytes, 'x', sizeof(bytes));
    netdata_promql_label_t label = {.name = promql_bytes("id"), .value = {.data = bytes, .len = sizeof(bytes)}};
    netdata_promql_output_t output = promql_output_callbacks(context);
    uint32_t status = output.final_identity(context, 0, 0, (netdata_promql_labels_t){.data = &label, .len = 1}, control, error);
    return status == NETDATA_PROMQL_OK ? output.commit(context, observations, control, error) : status;
}

static uint32_t duplicate_vector_row(void *context, const netdata_promql_query_observations_t *observations,
                                       const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    netdata_promql_output_t output = promql_output_callbacks(context);
    // The genuine row writes successfully. The second row is malformed for an instant vector.
    const netdata_promql_sample_t points[] = {
        {.time_ms = 1, .value.kind = NETDATA_PROMQL_VALUE_FLOAT},
        {.time_ms = 2, .value.kind = NETDATA_PROMQL_VALUE_FLOAT},
    };
    netdata_promql_chunk_t chunk = {.kind = NETDATA_PROMQL_CHUNK_SERIES,
        .payload.series = {.series_id = UINT64_MAX, .points = {.data = points, .len = 2}}};
    uint32_t status = output.chunk(context, &chunk, control, error);
    return status == NETDATA_PROMQL_OK ? output.commit(context, observations, control, error) : status;
}

static uint32_t dense_rows(void *context, const netdata_promql_chunk_t *chunk,
                            const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    netdata_promql_output_t output = promql_output_callbacks(context);
    if(chunk->kind != NETDATA_PROMQL_CHUNK_SERIES) return output.chunk(context, chunk, control, error);
    netdata_promql_chunk_t row = *chunk;
    for(unsigned i = 0; i < 20; i++) {
        char label[3];
        snprintf(label, sizeof(label), "%02u", i);
        netdata_promql_label_t labels[] = {{promql_bytes("row"), promql_bytes(label)}};
        row.payload.series.series_id = i;
        row.payload.series.labels = (netdata_promql_labels_t){.data = labels, .len = 1};
        uint32_t status = output.chunk(context, &row, control, error);
        if(status != NETDATA_PROMQL_OK) return status;
    }
    return NETDATA_PROMQL_OK;
}

static uint32_t precision_row(void *context, const netdata_promql_chunk_t *chunk,
                               const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    netdata_promql_output_t output = promql_output_callbacks(context);
    if(chunk->kind != NETDATA_PROMQL_CHUNK_SERIES) return output.chunk(context, chunk, control, error);
    // The original Go formatter fixture pins IEEE specials, negative zero and the least subnormal.
    const netdata_promql_sample_t points[] = {
        {.time_ms = -1, .value = {.kind = NETDATA_PROMQL_VALUE_FLOAT, .payload.float_bits = UINT64_C(0x8000000000000000)}},
        {.time_ms = 0, .value = {.kind = NETDATA_PROMQL_VALUE_FLOAT, .payload.float_bits = UINT64_C(0x7ff0000000000000)}},
        {.time_ms = 1, .value = {.kind = NETDATA_PROMQL_VALUE_FLOAT, .payload.float_bits = UINT64_C(0xfff0000000000000)}},
        {.time_ms = 2, .value = {.kind = NETDATA_PROMQL_VALUE_FLOAT, .payload.float_bits = UINT64_C(0x7ff8000000000010)}},
        {.time_ms = 3, .value = {.kind = NETDATA_PROMQL_VALUE_FLOAT, .payload.float_bits = 1}},
    };
    netdata_promql_chunk_t row = *chunk;
    row.payload.series.points = (netdata_promql_samples_t){.data = points, .len = sizeof(points) / sizeof(*points)};
    return output.chunk(context, &row, control, error);
}

static int native_delivery(PROMQL_BODY *body, uint64_t points) {
    int pair[2] = {-1, -1}, errors = 0, size = 1024;
    size_t native_memory = 0;
    bool short_write = false, keepalive = points == 2049;
    uint64_t offset = 0, length = promql_body_length(body), iterations = 0, sent = 0;
    uint8_t received[997], expected[997];
    struct web_client *client = NULL;
    if(socketpair(AF_UNIX, SOCK_STREAM, 0, pair)) return 1;
    if(fcntl(pair[0], F_SETFL, O_NONBLOCK) || fcntl(pair[1], F_SETFL, O_NONBLOCK) ||
       setsockopt(pair[0], SOL_SOCKET, SO_SNDBUF, &size, sizeof(size))) { errors++; goto done; }
    client = web_client_create(&native_memory);
    client->fd = pair[0];
    web_client_set_conn_unix(client);
    if(keepalive) web_client_enable_keepalive(client);
    client->response.code = HTTP_RESP_OK;
    client->response.data->content_type = CT_APPLICATION_JSON;
    client->response.zinitialized = deflateInit(&client->response.zstream, Z_DEFAULT_COMPRESSION) == Z_OK;
    client->response.zoutput = client->response.zinitialized;
    web_client_flag_set(client, WEB_CLIENT_CHUNKED_TRANSFER);
    if(!promql_body_acquire(body)) { errors++; goto done; }
    if(!web_client_attach_promql_body(client, body)) {
        promql_body_release(body); errors++; goto done;
    }
    errors += client->response.zinitialized || client->response.zoutput ||
        web_client_flag_check(client, WEB_CLIENT_CHUNKED_TRANSFER);
    char expected_header[80];
    snprintfz(expected_header, sizeof(expected_header) - 1, "Content-Length: %"PRIu64"\r\n", length);
    web_client_build_http_header(client);
    const char *header = buffer_tostring(client->response.header_output);
    errors += !strstr(header, expected_header) || strstr(header, "Transfer-Encoding:") != NULL ||
        (strstr(header, "Content-Encoding: gzip\r\n") != NULL) != promql_body_is_gzip(body);
    while(!errors && offset < length) {
        if(++iterations > length + 1024) { errors++; break; }
        if(client->response.promql_body) {
            size_t available;
            const uint8_t *span = promql_body_span(body, sent, &available);
            ssize_t written = web_client_send(client);
            if(written < 0 || (size_t)written > available) { errors++; break; }
            short_write |= written > 0 && (size_t)written < available;
            if(!written && available) {
                size_t retry;
                errors += promql_body_span(body, client->response.promql_sent, &retry) != span || retry != available;
            }
            sent += (uint64_t)written;
            if(client->response.promql_body) errors += sent != client->response.promql_sent;
        }
        ssize_t bytes = recv(pair[1], received, sizeof(received), MSG_DONTWAIT);
        if(bytes < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) continue;
        int error = 0;
        if(bytes <= 0 || !promql_body_read(body, offset, expected, (size_t)bytes, NULL, &error) ||
           memcmp(received, expected, (size_t)bytes)) { errors++; break; }
        offset += (uint64_t)bytes;
        errors += client->response.data->len != 0 || client->response.sent != 0 || client->response.promql_sent > length;
    }
    errors += !short_write || offset != length || sent != length;
    if(!errors) {
        if(client->response.promql_body) errors += web_client_send(client) != 0;
        if(keepalive) errors += client->response.promql_body != NULL;
        else errors += !web_client_flag_check(client, WEB_CLIENT_FLAG_DEAD);
    }
done:
    if(client) web_client_free(client);
    if(pair[0] >= 0) close(pair[0]);
    if(pair[1] >= 0) close(pair[1]);
    errors += native_memory != 0;
    // An unfinished response must also release its body.
    client = web_client_create(&native_memory);
    if(promql_body_acquire(body)) {
        if(!web_client_attach_promql_body(client, body)) { promql_body_release(body); errors++; }
    }
    else errors++;
    web_client_free(client);
    errors += native_memory != 0;
    printf("{\"native_case\":\"%s-%"PRIu64"\",\"errors\":%d,\"bytes\":%"PRIu64
           ",\"received\":%"PRIu64",\"short_write\":%s,\"keepalive\":%s}\n",
           promql_body_is_gzip(body) ? "gzip" : "plain", points, errors, length, offset,
           short_write ? "true" : "false", keepalive ? "true" : "false");
    return errors;
}

static int output_case(netdata_promql_engine_t *engine, const char *name, const char *expression,
                         uint64_t points, bool gzip, uint32_t wanted, const char *literal) {
    netdata_promql_query_t *query = NULL;
    netdata_promql_report_t *report = NULL;
    netdata_promql_engine_observations_t before = {0};
    int errors = wanted != NETDATA_PROMQL_OK && netdata_promql_engine_observations(engine, &before) != NETDATA_PROMQL_OK;
    uint32_t status = netdata_promql_compile(engine, promql_bytes(expression), NULL, &query, &report);
    errors += status != NETDATA_PROMQL_OK || !report;
    netdata_promql_query_observations_t compiled = {0};
    if(wanted != NETDATA_PROMQL_OK && report)
        errors += netdata_promql_report_live_observations(report, &compiled) != NETDATA_PROMQL_OK;
    OUTPUT_PREPARATION preparation = {.gzip = gzip};
    bool dense = strcmp(name, "dense-20x360") == 0;
    if(!errors) errors += netdata_promql_report_accounted(report, prepare_output, &preparation, NULL) != NETDATA_PROMQL_OK;
    if(report) { netdata_promql_report_release(report); report = NULL; }
    errors += !preparation.output;
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
        .backing_directory = netdata_configured_cache_dir};
    netdata_promql_provider_t provider = promql_provider(&context);
    netdata_promql_precise_request_t request = {.header = {NETDATA_PROMQL_ABI_VERSION, sizeof(request)},
        .kind = points ? NETDATA_PROMQL_REQUEST_RANGE : NETDATA_PROMQL_REQUEST_INSTANT,
        .start = {.unix_seconds = OUTPUT_BASE}, .end = {.unix_seconds = OUTPUT_BASE + (points ? (int64_t)points - 1 : 0)},
        .interval_ns = INT64_C(1000000000), .lookback_ns = INT64_C(300000000000)};
    if(!errors) {
        netdata_promql_output_t output = promql_output_callbacks(preparation.output);
        if(strcmp(name, "final-series-identity") == 0) output.begin = begin_with_identity_cases;
        if(strcmp(name, "identity-long-label") == 0) output.commit = identity_long_label;
        if(strcmp(name, "rollback-during-assembly") == 0) output.commit = duplicate_vector_row;
        if(strcmp(name, "float-precision") == 0) output.chunk = precision_row;
        if(dense) output.chunk = dense_rows;
        if(strncmp(name, "alternating-ids-", sizeof("alternating-ids-") - 1) == 0) {
            output.chunk = alternating_ids;
            output.commit = commit_alternating_ids;
        }
        status = netdata_promql_execute_precise(query, &provider, &request, NULL, &output, &report);
    }
    errors += status != wanted || !report;
    netdata_promql_query_observations_t observations = {0};
    if(report) netdata_promql_report_observations(report, &observations);
    // 20 × 512 float slots × 16 bytes, plus four blocks for labels, tables and the
    // response bytes written while retiring the first row. Keeping every lane until
    // the whole 122+ kB JSON has been assembled would exceed this bound.
    if(dense) errors += observations.memory[NETDATA_PROMQL_MEMORY_RESULT].peak > 20 * 512 * 16 + 4 * PROMQL_BODY_WINDOW;
    PROMQL_BODY *body = promql_output_take_body(preparation.output);
    uint64_t body_bytes = promql_body_length(body);
    if(wanted == NETDATA_PROMQL_OK) {
        errors += !body || !promql_body_is_sealed(body) || promql_body_is_gzip(body) != gzip;
        if(body) {
            EXPECTED_BODY expected = {.literal = literal, .points = points, .series = dense ? 20 : 1};
            errors += compare_body(body, &expected);
            if(report && promql_body_attach_report(body, report)) report = NULL;
            else errors++;
            if(points > 1 && !errors) errors += native_delivery(body, points);
        }
    }
    else {
        errors += body != NULL;
        // Both successful compilation and failed execution keep one Rust Report in Result.
        // Sample compilation before creating the sink so the comparison excludes C output.
        if(report && netdata_promql_report_live_observations(report, &observations) == NETDATA_PROMQL_OK)
            errors += observations.memory[NETDATA_PROMQL_MEMORY_RESULT].current != compiled.memory[NETDATA_PROMQL_MEMORY_RESULT].current;
        else errors++;
    }
    if(errors && report) {
        netdata_promql_error_t failure;
        if(netdata_promql_report_error(report, 0, &failure) == NETDATA_PROMQL_OK)
            fprintf(stderr, "output failure: %s status%u %.*s\n", name, status, (int)failure.message.len, (const char *)failure.message.data);
    }
    promql_body_release(body);
    promql_output_destroy(preparation.output);
    if(report) netdata_promql_report_release(report);
    if(query) netdata_promql_query_release(query);
    if(wanted != NETDATA_PROMQL_OK) {
        netdata_promql_engine_observations_t after = {0};
        errors += netdata_promql_engine_observations(engine, &after) != NETDATA_PROMQL_OK ||
            after.memory[NETDATA_PROMQL_MEMORY_RESULT].current != before.memory[NETDATA_PROMQL_MEMORY_RESULT].current;
    }
    printf("{\"output_case\":\"%s\",\"status\":%u,\"errors\":%d,\"points\":%"PRIu64
           ",\"body_bytes\":%"PRIu64",\"result_peak\":%"PRIu64",\"workspace_peak\":%"PRIu64"}\n",
           name, status, errors, points, body_bytes,
           observations.memory[NETDATA_PROMQL_MEMORY_RESULT].peak, observations.memory[NETDATA_PROMQL_MEMORY_WORKSPACE].peak);
    return errors;
}

int promql_output_fixture(netdata_promql_engine_t *engine) {
    int errors = 0;
    errors += output_case(engine, "scalar", "1", 0, false, NETDATA_PROMQL_OK,
        "{\"status\":\"success\",\"data\":{\"resultType\":\"scalar\",\"result\":[1700002800,\"1\"]}}");
    errors += output_case(engine, "string-escaping", "\"\\x08\\x0c<&\\xff\"", 0, false, NETDATA_PROMQL_OK,
        "{\"status\":\"success\",\"data\":{\"resultType\":\"string\",\"result\":[1700002800,\"\\b\\f\\u003c\\u0026\\ufffd\"]}}");
    const char *vector = "{\"status\":\"success\",\"data\":{\"resultType\":\"vector\",\"result\":[{\"metric\":{},\"value\":[1700002800,\"1\"]}]}}";
    errors += output_case(engine, "vector", "vector(1)", 0, false, NETDATA_PROMQL_OK, vector);
    errors += output_case(engine, "final-series-identity", "vector(1)", 0, false, NETDATA_PROMQL_OK, vector);
    errors += output_case(engine, "rollback-during-assembly", "vector(1)", 0, false, NETDATA_PROMQL_OUTPUT_ERROR, NULL);
    BUFFER *expected = buffer_create(2 * PROMQL_BODY_WINDOW + 128, NULL);
    buffer_strcat(expected, "{\"status\":\"success\",\"data\":{\"resultType\":\"vector\",\"result\":[{\"metric\":{\"id\":\"");
    char label[2 * PROMQL_BODY_WINDOW + 1];
    memset(label, 'x', sizeof(label) - 1); label[sizeof(label) - 1] = 0;
    buffer_strcat(expected, label);
    buffer_strcat(expected, "\"},\"value\":[1700002800,\"1\"]}]}}");
    errors += output_case(engine, "identity-long-label", "vector(1)", 0, false, NETDATA_PROMQL_OK, buffer_tostring(expected));
    buffer_free(expected);
    errors += output_case(engine, "float-precision", "vector(1)", 1, false, NETDATA_PROMQL_OK,
        "{\"status\":\"success\",\"data\":{\"resultType\":\"matrix\",\"result\":[{\"metric\":{},\"values\":["
        "[-0.001,\"-0\"],[0,\"+Inf\"],[0.001,\"-Inf\"],[0.002,\"NaN\"],[0.003,\"5e-324\"]]}]}}");
    errors += output_case(engine, "dense-20x360", "vector(1)", 360, false, NETDATA_PROMQL_OK, NULL);
    errors += output_case(engine, "alternating-ids-2049", "vector(1)", 2049, false, NETDATA_PROMQL_OK, NULL);
    errors += output_case(engine, "alternating-ids-100000", "vector(1)", 100000, false, NETDATA_PROMQL_OK, NULL);
    for(unsigned gzip = 0; gzip < 2; gzip++) {
        errors += output_case(engine, gzip ? "gzip-2049" : "plain-2049", "vector(1)", 2049, gzip, NETDATA_PROMQL_OK, NULL);
        errors += output_case(engine, gzip ? "gzip-100000" : "plain-100000", "vector(1)", 100000, gzip, NETDATA_PROMQL_OK, NULL);
    }
    return errors;
}

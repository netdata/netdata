// SPDX-License-Identifier: GPL-3.0-or-later

#include "aclk-source.h"
#include "web/server/web_client.h"
#include <json-c/json.h>
#include <zlib.h>

// Bytes that do not compress, so a gzip body is also long.
static uint8_t pattern(uint64_t position) {
    uint64_t mixed = (position + 1) * UINT64_C(0x9e3779b97f4a7c15);
    return (uint8_t)(((mixed ^ (mixed >> 32)) * UINT64_C(0xd6e8feb86659fd93)) >> 56);
}

// Counts down the rounds that may follow.
static bool rounds_left(void *context) {
    int *left = context;
    return (*left)-- > 0;
}

static PROMQL_BODY *pattern_body(size_t length, bool gzip) {
    uint8_t *bytes = mallocz(length + 1);
    for(size_t i = 0; i < length; i++) bytes[i] = pattern(i);
    int rounds = INT_MAX;
    PROMQL_BODY *body = gzip ? promql_body_create_gzip(bytes, length, Z_DEFAULT_COMPRESSION, Z_DEFAULT_STRATEGY,
                                                       rounds_left, &rounds) :
                               promql_body_create(bytes, length);
    freez(bytes);
    if(!body) fatal("PromQL fixture: cannot create a body");
    return body;
}

static json_object *native_envelope(const PROMQL_ACLK_ENVELOPE *envelope) {
    json_object *object = json_object_new_object();
    json_object_object_add(object, "type", json_object_new_string("http"));
    json_object_object_add(object, "msg-id", json_object_new_string(envelope->message_id));
    json_object_object_add(object, "timestamp", json_object_new_int64(envelope->timestamp / USEC_PER_SEC));
    json_object_object_add(object, "timestamp-offset-usec", json_object_new_int64(envelope->timestamp % USEC_PER_SEC));
    json_object_object_add(object, "connect", json_object_new_int64(envelope->session / USEC_PER_SEC));
    json_object_object_add(object, "connect-offset-usec", json_object_new_int64(envelope->session % USEC_PER_SEC));
    json_object_object_add(object, "version", json_object_new_int(envelope->version));
    json_object_object_add(object, "t-exec", json_object_new_int64(envelope->execution_time));
    json_object_object_add(object, "t-rx", json_object_new_int64(envelope->received_time));
    json_object_object_add(object, "http-code", json_object_new_int(envelope->code));
    return object;
}

static int compare_source(struct mqtt_payload_source *source, json_object *object, const char *headers,
                          size_t headers_length, uint64_t original_length, bool gzip) {
    size_t json_length;
    const char *json = json_object_to_json_string_length(object, JSON_C_TO_STRING_PLAIN, &json_length);
    const uint64_t prefix = json_length + 4 + headers_length;
    z_stream stream = {0};
    int errors = 0;
    bool finished = false;
    uint64_t decoded = 0;
    uint8_t output[8192];
    if(gzip && inflateInit2(&stream, 15 + 16) != Z_OK) return 1;
    for(uint64_t offset = 0; !errors && offset < source->length;) {
        size_t count = (size_t)MIN(source->length - offset, (uint64_t)source->window_size);
        if(!source->read(source->context, offset, source->window, count)) { errors++; break; }
        size_t used = 0;
        while(used < count && offset + used < prefix) {
            uint64_t position = offset + used;
            uint8_t expected = position < json_length ? (uint8_t)json[position] :
                position < json_length + 4 ? (uint8_t)"\r\n\r\n"[position - json_length] :
                (uint8_t)headers[position - json_length - 4];
            errors += source->window[used++] != expected;
        }
        if(gzip && used < count) {
            stream.next_in = source->window + used;
            stream.avail_in = (uInt)(count - used);
            do {
                stream.next_out = output;
                stream.avail_out = sizeof(output);
                int status = finished ? Z_DATA_ERROR : inflate(&stream, Z_NO_FLUSH);
                size_t produced = sizeof(output) - stream.avail_out;
                for(size_t i = 0; i < produced; i++) errors += output[i] != pattern(decoded++);
                finished = status == Z_STREAM_END;
                if(status == Z_BUF_ERROR) break;
                if(status != Z_OK && !finished) { errors++; break; }
            } while(stream.avail_in || (!finished && !stream.avail_out));
        }
        else while(used < count) errors += source->window[used++] != pattern(decoded++);
        offset += count;
    }
    if(gzip) {
        errors += !finished;
        inflateEnd(&stream);
    }
    errors += decoded != original_length;
    errors += source->read(source->context, UINT64_MAX, output, 1) ||
        source->read(source->context, source->length, output, 1) ||
        !source->read(source->context, source->length, NULL, 0);
    return errors;
}

static int source_case(const char *name, size_t length, bool gzip, size_t id_length) {
    char *id = mallocz(id_length + 1);
    const char special[] = "a/<> &\b\f\n\r\t\\\"\x01\x7f\xff\xe2\x80\xa8\xe2\x80\xa9";
    for(size_t i = 0; i < id_length; i++) id[i] = special[i % (sizeof(special) - 1)];
    id[id_length] = 0;
    char headers[160];
    snprintfz(headers, sizeof(headers), "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n%s\r\n",
              gzip ? "Content-Encoding: gzip\r\n" : "");
    PROMQL_ACLK_ENVELOPE envelope = {.message_id = id, .headers = headers, .headers_length = strlen(headers),
        .timestamp = UINT64_C(1700002800123456), .session = UINT64_C(1700000000765432),
        .execution_time = UINT64_MAX, .received_time = UINT64_C(9223372036854775808), .version = 2, .code = 200};
    json_object *expected = native_envelope(&envelope);
    char expected_headers[sizeof(headers)];
    memcpy(expected_headers, headers, sizeof(headers));

    PROMQL_BODY *body = pattern_body(length, gzip);
    int errors = promql_body_plain_length(body) != length || (!gzip && promql_body_length(body) != length) ||
        promql_body_is_gzip(body) != gzip;
    size_t native_memory = 0;
    struct web_client *client = web_client_create(&native_memory);
    web_client_attach_promql_body(client, body);
    struct mqtt_payload_source *source = promql_aclk_source(client->response.promql_body, &envelope);
    web_client_reuse_from_cache(client);
    web_client_free(client);
    errors += native_memory != 0;
    uint64_t bytes = 0;
    if(source) {
        bytes = source->length;
        // The source owns a copy of the envelope, and the body after the web client released it.
        // `volatile`, because LTO drops writes that nobody reads.
        for(size_t i = 0; i < id_length; i++) ((volatile char *)id)[i] = 'z';
        for(size_t i = 0; i < envelope.headers_length; i++) ((volatile char *)headers)[i] = 'x';
        errors += compare_source(source, expected, expected_headers, envelope.headers_length, length, gzip);
        source->release(source->context);
    }
    else errors++;
    json_object_put(expected);
    freez(id);
    printf("{\"aclk_source_case\":\"%s\",\"errors\":%d,\"bytes\":%" PRIu64 "}\n", name, errors, bytes);
    return errors;
}

static int native_delivery(const char *name, bool gzip, bool keepalive) {
    int pair[2], errors = 0, size = 1024;
    if(socketpair(AF_UNIX, SOCK_STREAM, 0, pair)) return 1;
    if(fcntl(pair[0], F_SETFL, O_NONBLOCK) || fcntl(pair[1], F_SETFL, O_NONBLOCK) ||
       setsockopt(pair[0], SOL_SOCKET, SO_SNDBUF, &size, sizeof(size))) errors++;
    PROMQL_BODY *body = pattern_body(100000, gzip);
    size_t native_memory = 0;
    struct web_client *client = web_client_create(&native_memory);
    client->fd = pair[0];
    web_client_set_conn_unix(client);
    if(keepalive) web_client_enable_keepalive(client);
    client->response.code = HTTP_RESP_OK;
    client->response.data->content_type = CT_APPLICATION_JSON;
    client->response.zinitialized = deflateInit(&client->response.zstream, Z_DEFAULT_COMPRESSION) == Z_OK;
    client->response.zoutput = client->response.zinitialized;
    web_client_flag_set(client, WEB_CLIENT_CHUNKED_TRANSFER);
    // One reference for the client, one for the comparison below.
    errors += !promql_body_acquire(body);
    web_client_attach_promql_body(client, body);
    errors += client->response.zinitialized || client->response.zoutput ||
        web_client_flag_check(client, WEB_CLIENT_CHUNKED_TRANSFER);
    uint64_t offset = 0, length = promql_body_length(body), iterations = 0, sent = 0;
    char expected_header[80];
    snprintfz(expected_header, sizeof(expected_header), "Content-Length: %" PRIu64 "\r\n", length);
    web_client_build_http_header(client);
    const char *header = buffer_tostring(client->response.header_output);
    errors += !strstr(header, expected_header) || strstr(header, "Transfer-Encoding:") != NULL ||
        (strstr(header, "Content-Encoding: gzip\r\n") != NULL) != gzip;
    bool short_write = false;
    uint8_t received[997];
    while(!errors && offset < length) {
        if(++iterations > length + 1024) { errors++; break; }
        if(client->response.promql_body) {
            ssize_t written = web_client_send(client);
            if(written < 0 || (uint64_t)written > length - sent) { errors++; break; }
            sent += (uint64_t)written;
            short_write |= written > 0 && sent < length;
            if(client->response.promql_body) errors += sent != client->response.promql_sent;
        }
        ssize_t bytes = recv(pair[1], received, sizeof(received), MSG_DONTWAIT);
        if(bytes < 0 && (errno == EAGAIN || errno == EWOULDBLOCK)) continue;
        if(bytes <= 0 || (uint64_t)bytes > length - offset ||
           memcmp(received, promql_body_bytes(body) + offset, (size_t)bytes)) { errors++; break; }
        offset += (uint64_t)bytes;
        errors += client->response.data->len != 0 || client->response.sent != 0 || client->response.promql_sent > length;
    }
    errors += !short_write || offset != length || sent != length;
    if(!errors) {
        if(client->response.promql_body) errors += web_client_send(client) != 0;
        errors += keepalive ? client->response.promql_body != NULL : !web_client_flag_check(client, WEB_CLIENT_FLAG_DEAD);
    }
    web_client_free(client);
    close(pair[0]);
    close(pair[1]);
    // An unfinished response also releases its body.
    client = web_client_create(&native_memory);
    web_client_attach_promql_body(client, body);
    web_client_free(client);
    errors += native_memory != 0;
    printf("{\"native_case\":\"%s\",\"errors\":%d,\"bytes\":%" PRIu64 "}\n", name, errors, length);
    return errors;
}

// Two rounds follow the first one. A text of one round is short enough to ignore an end of the request.
static int interrupted_gzip(void) {
    const size_t length = 2 * PROMQL_BODY_ROUND + 1;
    char *text = mallocz(length);
    memset(text, 'x', length);
    int errors = 0;
    for(int rounds = 0; rounds <= 2; rounds++) {
        int left = rounds;
        PROMQL_BODY *body = promql_body_create_gzip(text, length, Z_BEST_SPEED, Z_DEFAULT_STRATEGY, rounds_left, &left);
        errors += (body != NULL) != (rounds == 2) || promql_body_plain_length(body) != (body ? length : 0);
        promql_body_release(body);
    }
    int none = 0;
    PROMQL_BODY *body = promql_body_create_gzip(text, PROMQL_BODY_ROUND, Z_BEST_SPEED, Z_DEFAULT_STRATEGY, rounds_left, &none);
    errors += !body || none;
    promql_body_release(body);
    freez(text);
    printf("{\"gzip_case\":\"interrupted\",\"errors\":%d}\n", errors);
    return errors;
}

int promql_body_fixture(void) {
    const struct { const char *name; size_t length; bool gzip; size_t id_length; } sources[] = {
        {"plain-0", 0, false, 64}, {"plain-8191", 8191, false, 64}, {"plain-8192", 8192, false, 64},
        {"plain-8193", 8193, false, 64}, {"plain-1000000", 1000000, false, 64},
        {"gzip-0", 0, true, 64}, {"gzip-8193", 8193, true, 64}, {"gzip-1000000", 1000000, true, 64},
        {"long-prefix", 8193, false, 20000},
    };
    int errors = interrupted_gzip();
    for(size_t i = 0; i < _countof(sources); i++)
        errors += source_case(sources[i].name, sources[i].length, sources[i].gzip, sources[i].id_length);
    errors += native_delivery("plain-close", false, false);
    errors += native_delivery("plain-keepalive", false, true);
    errors += native_delivery("gzip-close", true, false);
    errors += native_delivery("gzip-keepalive", true, true);
    return errors;
}

// SPDX-License-Identifier: GPL-3.0-or-later

#include "aclk-source.h"
#include "json.h"

typedef struct {
    struct mqtt_payload_source source;
    PROMQL_BODY *prefix, *body;
    uint8_t window[PROMQL_BODY_WINDOW];
} ACLK_SOURCE;

static void source_release(void *context) {
    ACLK_SOURCE *source = context;
    PROMQL_BODY *body = source->body;
    promql_body_release(source->prefix);
    free(source);
    promql_body_release(body);
}

static bool source_read(void *context, uint64_t offset, void *bytes, size_t length) {
    ACLK_SOURCE *source = context;
    if(offset > source->source.length || length > source->source.length - offset || (length && !bytes)) return false;
    uint64_t prefix = promql_body_length(source->prefix);
    int error = 0;
    if(offset < prefix) {
        size_t count = (size_t)MIN((uint64_t)length, prefix - offset);
        if(!promql_body_read(source->prefix, offset, bytes, count, NULL, &error)) return false;
        offset += count; bytes = (uint8_t *)bytes + count; length -= count;
    }
    return !length || promql_body_read(source->body, offset - prefix, bytes, length, NULL, &error);
}

static bool unsigned_bits(PROMQL_BODY *body, usec_t value, PROMQL_READ_FRAME *frame, int *error) {
    // Existing json-c int64 fields preserve the signed interpretation of these bits.
    int64_t signed_value;
    static_assert(sizeof(value) == sizeof(signed_value), "ACLK timestamp width");
    memcpy(&signed_value, &value, sizeof(value));
    return promql_json_signed(body, signed_value, frame, error);
}

struct mqtt_payload_source *promql_aclk_source(PROMQL_BODY *body, const PROMQL_ACLK_ENVELOPE *envelope, int *error) {
    *error = 0;
    if(!promql_body_is_sealed(body) || !envelope || !envelope->message_id) { *error = EINVAL; return NULL; }
    ACLK_SOURCE *source = calloc(1, sizeof(*source));
    if(!source) { *error = ENOMEM; return NULL; }
    source->prefix = promql_body_create(error);
    if(!source->prefix || !promql_body_acquire(body)) {
        if(!*error) *error = EOVERFLOW;
        source_release(source); return NULL;
    }
    source->body = body;
    PROMQL_READ_FRAME frame = {0};
    PROMQL_BODY *prefix = source->prefix;
    bool valid =
        promql_json_text(prefix, "{\"type\":\"http\",\"msg-id\":", &frame, error) &&
        promql_json_string(prefix, promql_bytes(envelope->message_id), PROMQL_JSON_NATIVE, &frame, error) &&
        promql_json_text(prefix, ",\"timestamp\":", &frame, error) &&
        unsigned_bits(prefix, envelope->timestamp / USEC_PER_SEC, &frame, error) &&
        promql_json_text(prefix, ",\"timestamp-offset-usec\":", &frame, error) &&
        unsigned_bits(prefix, envelope->timestamp % USEC_PER_SEC, &frame, error) &&
        promql_json_text(prefix, ",\"connect\":", &frame, error) &&
        unsigned_bits(prefix, envelope->session / USEC_PER_SEC, &frame, error) &&
        promql_json_text(prefix, ",\"connect-offset-usec\":", &frame, error) &&
        unsigned_bits(prefix, envelope->session % USEC_PER_SEC, &frame, error) &&
        promql_json_text(prefix, ",\"version\":", &frame, error) &&
        promql_json_signed(prefix, envelope->version, &frame, error) &&
        promql_json_text(prefix, ",\"t-exec\":", &frame, error) &&
        unsigned_bits(prefix, envelope->execution_time, &frame, error) &&
        promql_json_text(prefix, ",\"t-rx\":", &frame, error) &&
        unsigned_bits(prefix, envelope->received_time, &frame, error) &&
        promql_json_text(prefix, ",\"http-code\":", &frame, error) &&
        promql_json_signed(prefix, envelope->code, &frame, error) &&
        promql_json_text(prefix, "}", &frame, error) &&
        (!(promql_body_length(source->body) || (envelope->headers && envelope->headers_length)) ||
         promql_json_text(prefix, "\r\n\r\n", &frame, error)) &&
        promql_body_append(prefix, envelope->headers, envelope->headers ? envelope->headers_length : 0,
                             &frame, error) && promql_body_seal(prefix, &frame, error);
    uint64_t prefix_length = promql_body_length(prefix), length = promql_body_length(source->body);
    if(valid && length > UINT64_MAX - prefix_length) { valid = false; *error = EOVERFLOW; }
    if(!valid) { source_release(source); return NULL; }
    source->source = (struct mqtt_payload_source){.context = source, .length = prefix_length + length,
        .window = source->window, .window_size = sizeof(source->window), .read = source_read,
        .release = source_release};
    return &source->source;
}

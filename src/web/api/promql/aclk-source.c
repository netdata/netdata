// SPDX-License-Identifier: GPL-3.0-or-later

#include "aclk-source.h"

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
    if(offset < prefix) {
        size_t count = (size_t)MIN((uint64_t)length, prefix - offset);
        if(!promql_body_read(source->prefix, offset, bytes, count)) return false;
        offset += count; bytes = (uint8_t *)bytes + count; length -= count;
    }
    return !length || promql_body_read(source->body, offset - prefix, bytes, length);
}

static bool append_text(PROMQL_BODY *body, const char *text) {
    return promql_body_append(body, text, strlen(text));
}

static bool append_signed(PROMQL_BODY *body, int64_t number) {
    char text[21];
    snprintfz(text, sizeof(text), "%" PRId64, number);
    return append_text(body, text);
}

static bool append_unsigned_bits(PROMQL_BODY *body, usec_t value) {
    // Existing json-c int64 fields preserve the signed interpretation of these bits.
    int64_t signed_value;
    static_assert(sizeof(value) == sizeof(signed_value), "ACLK timestamp width");
    memcpy(&signed_value, &value, sizeof(value));
    return append_signed(body, signed_value);
}

// Escapes like json-c, which writes the other envelopes.
static bool append_string(PROMQL_BODY *body, const char *text) {
    static const char escaped[] = "\"\\/\n\r\t\b\f", letters[] = "\"\\/nrtbf";
    if(!append_text(body, "\"")) return false;
    for(;;) {
        size_t plain = 0;
        while((uint8_t)text[plain] >= 0x20 && !strchr("\"\\/", text[plain])) plain++;
        if(!promql_body_append(body, text, plain)) return false;
        text += plain;
        if(!*text) return append_text(body, "\"");
        char escape[7];
        const char *known = strchr(escaped, *text);
        if(known) snprintfz(escape, sizeof(escape), "\\%c", letters[known - escaped]);
        else snprintfz(escape, sizeof(escape), "\\u%04x", (unsigned)(uint8_t)*text);
        if(!append_text(body, escape)) return false;
        text++;
    }
}

struct mqtt_payload_source *promql_aclk_source(PROMQL_BODY *body, const PROMQL_ACLK_ENVELOPE *envelope) {
    if(!promql_body_is_sealed(body) || !envelope || !envelope->message_id) return NULL;
    ACLK_SOURCE *source = calloc(1, sizeof(*source));
    if(!source) return NULL;
    PROMQL_BODY *prefix = source->prefix = promql_body_create();
    if(!prefix || !promql_body_acquire(body)) { source_release(source); return NULL; }
    source->body = body;
    uint64_t length = promql_body_length(body);
    size_t headers_length = envelope->headers ? envelope->headers_length : 0;
    bool valid =
        append_text(prefix, "{\"type\":\"http\",\"msg-id\":") &&
        append_string(prefix, envelope->message_id) &&
        append_text(prefix, ",\"timestamp\":") &&
        append_unsigned_bits(prefix, envelope->timestamp / USEC_PER_SEC) &&
        append_text(prefix, ",\"timestamp-offset-usec\":") &&
        append_unsigned_bits(prefix, envelope->timestamp % USEC_PER_SEC) &&
        append_text(prefix, ",\"connect\":") &&
        append_unsigned_bits(prefix, envelope->session / USEC_PER_SEC) &&
        append_text(prefix, ",\"connect-offset-usec\":") &&
        append_unsigned_bits(prefix, envelope->session % USEC_PER_SEC) &&
        append_text(prefix, ",\"version\":") &&
        append_signed(prefix, envelope->version) &&
        append_text(prefix, ",\"t-exec\":") &&
        append_unsigned_bits(prefix, envelope->execution_time) &&
        append_text(prefix, ",\"t-rx\":") &&
        append_unsigned_bits(prefix, envelope->received_time) &&
        append_text(prefix, ",\"http-code\":") &&
        append_signed(prefix, envelope->code) &&
        append_text(prefix, "}") &&
        ((!length && !headers_length) || append_text(prefix, "\r\n\r\n")) &&
        promql_body_append(prefix, envelope->headers, headers_length) &&
        promql_body_seal(prefix) &&
        length <= UINT64_MAX - promql_body_length(prefix);
    if(!valid) { source_release(source); return NULL; }
    source->source = (struct mqtt_payload_source){.context = source, .length = promql_body_length(prefix) + length,
        .window = source->window, .window_size = sizeof(source->window), .read = source_read,
        .release = source_release};
    return &source->source;
}

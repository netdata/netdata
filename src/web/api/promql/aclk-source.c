// SPDX-License-Identifier: GPL-3.0-or-later

#include "aclk-source.h"

typedef struct {
    struct mqtt_payload_source source;
    BUFFER *prefix;
    PROMQL_BODY *body;
    uint8_t window[8192];
} ACLK_SOURCE;

static void source_release(void *context) {
    ACLK_SOURCE *source = context;
    PROMQL_BODY *body = source->body;
    buffer_free(source->prefix);
    free(source);
    promql_body_release(body);
}

static bool source_read(void *context, uint64_t offset, void *bytes, size_t length) {
    ACLK_SOURCE *source = context;
    if(offset > source->source.length || length > source->source.length - offset || (length && !bytes)) return false;
    size_t prefix = buffer_strlen(source->prefix);
    if(offset < prefix) {
        size_t count = MIN(length, prefix - (size_t)offset);
        memcpy(bytes, buffer_tostring(source->prefix) + offset, count);
        offset += count; bytes = (uint8_t *)bytes + count; length -= count;
    }
    if(length) memcpy(bytes, promql_body_bytes(source->body) + (offset - prefix), length);
    return true;
}

// Existing json-c int64 fields preserve the signed interpretation of these bits.
static int64_t signed_bits(usec_t value) {
    int64_t signed_value;
    static_assert(sizeof(value) == sizeof(signed_value), "ACLK timestamp width");
    memcpy(&signed_value, &value, sizeof(value));
    return signed_value;
}

// Escapes like json-c, which writes the other envelopes.
static void append_string(BUFFER *out, const char *text) {
    static const char escaped[] = "\"\\/\n\r\t\b\f", letters[] = "\"\\/nrtbf";
    buffer_strcat(out, "\"");
    for(;;) {
        size_t plain = 0;
        while((uint8_t)text[plain] >= 0x20 && !strchr("\"\\/", text[plain])) plain++;
        buffer_memcat(out, text, plain);
        text += plain;
        if(!*text) break;
        const char *known = strchr(escaped, *text);
        if(known) buffer_sprintf(out, "\\%c", letters[known - escaped]);
        else buffer_sprintf(out, "\\u%04x", (unsigned)(uint8_t)*text);
        text++;
    }
    buffer_strcat(out, "\"");
}

struct mqtt_payload_source *promql_aclk_source(PROMQL_BODY *body, const PROMQL_ACLK_ENVELOPE *envelope) {
    if(!envelope || !envelope->message_id || !promql_body_acquire(body)) return NULL;
    ACLK_SOURCE *source = calloc(1, sizeof(*source));
    if(!source) { promql_body_release(body); return NULL; }
    source->body = body;
    size_t length = promql_body_length(body), headers_length = envelope->headers ? envelope->headers_length : 0;
    BUFFER *prefix = source->prefix = buffer_create(1024, NULL);
    buffer_strcat(prefix, "{\"type\":\"http\",\"msg-id\":");
    append_string(prefix, envelope->message_id);
    buffer_sprintf(prefix,
        ",\"timestamp\":%" PRId64 ",\"timestamp-offset-usec\":%" PRId64 ",\"connect\":%" PRId64
        ",\"connect-offset-usec\":%" PRId64 ",\"version\":%d,\"t-exec\":%" PRId64 ",\"t-rx\":%" PRId64
        ",\"http-code\":%d}",
        signed_bits(envelope->timestamp / USEC_PER_SEC), signed_bits(envelope->timestamp % USEC_PER_SEC),
        signed_bits(envelope->session / USEC_PER_SEC), signed_bits(envelope->session % USEC_PER_SEC),
        envelope->version, signed_bits(envelope->execution_time), signed_bits(envelope->received_time),
        envelope->code);
    if(length || headers_length) buffer_strcat(prefix, "\r\n\r\n");
    buffer_memcat(prefix, envelope->headers, headers_length);
    source->source = (struct mqtt_payload_source){.context = source, .length = (uint64_t)buffer_strlen(prefix) + length,
        .window = source->window, .window_size = sizeof(source->window), .read = source_read,
        .release = source_release};
    return &source->source;
}

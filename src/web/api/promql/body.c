// SPDX-License-Identifier: GPL-3.0-or-later

#include "body.h"
#include <zlib.h>

struct promql_body {
    uint32_t references;
    bool gzip;
    size_t length, plain_length;
    uint8_t bytes[];
};

static PROMQL_BODY *body_allocate(size_t capacity, size_t plain_length) {
    if(capacity > SIZE_MAX - sizeof(PROMQL_BODY)) return NULL;
    PROMQL_BODY *body = malloc(sizeof(*body) + capacity);
    if(body) *body = (PROMQL_BODY){.references = 1, .length = capacity, .plain_length = plain_length};
    return body;
}

PROMQL_BODY *promql_body_create(const void *text, size_t length) {
    PROMQL_BODY *body = body_allocate(length, length);
    if(body && length) memcpy(body->bytes, text, length);
    return body;
}

// Fills the body, whose length is its capacity.
static bool body_deflate(PROMQL_BODY *body, z_stream *stream, const uint8_t *text,
                         bool (*proceed)(void *context), void *context) {
    size_t left = body->plain_length, room = body->length;
    stream->next_in = (Bytef *)text;
    stream->next_out = body->bytes;
    int status;
    do {
        uInt in = (uInt)MIN(left, (size_t)PROMQL_BODY_ROUND), out = (uInt)MIN(room, (size_t)UINT32_MAX);
        stream->avail_in = in;
        stream->avail_out = out;
        status = deflate(stream, in == left ? Z_FINISH : Z_NO_FLUSH);
        left -= in - stream->avail_in;
        room -= out - stream->avail_out;
    } while(status == Z_OK && proceed(context));
    body->length -= room;
    return status == Z_STREAM_END;
}

PROMQL_BODY *promql_body_create_gzip(const void *text, size_t length, int level, int strategy,
                                     bool (*proceed)(void *context), void *context) {
    z_stream stream = {0};
    if((uLong)length != length || deflateInit2(&stream, level, Z_DEFLATED, 15 + 16, 8, strategy) != Z_OK) return NULL;
    PROMQL_BODY *body = body_allocate(deflateBound(&stream, (uLong)length), length);
    bool complete = body && body_deflate(body, &stream, text, proceed, context);
    deflateEnd(&stream);
    if(!complete) {
        free(body);
        return NULL;
    }
    body->gzip = true;
    // Gives back what the compression saved. The larger block stays valid when this fails.
    PROMQL_BODY *smaller = realloc(body, sizeof(*body) + body->length);
    return smaller ? smaller : body;
}

bool promql_body_acquire(PROMQL_BODY *body) {
    uint32_t references = __atomic_load_n(&body->references, __ATOMIC_RELAXED);
    do {
        if(!references || references == UINT32_MAX) return false;
    } while(!__atomic_compare_exchange_n(&body->references, &references, references + 1,
                                        false, __ATOMIC_RELAXED, __ATOMIC_RELAXED));
    return true;
}

void promql_body_release(PROMQL_BODY *body) {
    if(body && !__atomic_sub_fetch(&body->references, 1, __ATOMIC_ACQ_REL)) free(body);
}

const uint8_t *promql_body_bytes(const PROMQL_BODY *body) { return body->bytes; }

size_t promql_body_length(const PROMQL_BODY *body) { return body ? body->length : 0; }

size_t promql_body_plain_length(const PROMQL_BODY *body) { return body ? body->plain_length : 0; }

bool promql_body_is_gzip(const PROMQL_BODY *body) { return body && body->gzip; }

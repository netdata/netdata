// SPDX-License-Identifier: GPL-3.0-or-later

#include "body.h"
#include <zlib.h>

struct promql_body {
    uint32_t references;
    bool sealed, gzip;
    uint64_t length, plain_length;
    uint8_t **blocks;
    size_t count, capacity;
    // Of a gzip body, until the seal.
    z_stream stream;
};

PROMQL_BODY *promql_body_create(void) {
    PROMQL_BODY *body = calloc(1, sizeof(*body));
    if(body) body->references = 1;
    return body;
}

PROMQL_BODY *promql_body_create_gzip(int level, int strategy) {
    PROMQL_BODY *body = promql_body_create();
    if(!body) return NULL;
    if(deflateInit2(&body->stream, level, Z_DEFLATED, 15 + 16, 8, strategy) != Z_OK) {
        promql_body_release(body);
        return NULL;
    }
    body->gzip = true;
    return body;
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
    if(!body || __atomic_sub_fetch(&body->references, 1, __ATOMIC_ACQ_REL)) return;
    if(body->gzip && !body->sealed) deflateEnd(&body->stream);
    for(size_t i = 0; i < body->count; i++) free(body->blocks[i]);
    free(body->blocks);
    free(body);
}

uint64_t promql_body_length(const PROMQL_BODY *body) { return body ? body->length : 0; }

uint64_t promql_body_plain_length(const PROMQL_BODY *body) { return body ? body->plain_length : 0; }

bool promql_body_is_sealed(const PROMQL_BODY *body) { return body && body->sealed; }

bool promql_body_is_gzip(const PROMQL_BODY *body) { return body && body->gzip; }

// The unused end of the last block, never empty.
static uint8_t *body_end(PROMQL_BODY *body, size_t *room) {
    size_t used = body->length % PROMQL_BODY_WINDOW;
    // The compression can leave a new block empty, so its number decides and not the length alone.
    if(body->length / PROMQL_BODY_WINDOW == body->count) {
        if(body->count == body->capacity) {
            size_t capacity = body->capacity ? body->capacity * 2 : 4;
            void *blocks = realloc(body->blocks, capacity * sizeof(*body->blocks));
            if(!blocks) return NULL;
            body->blocks = blocks;
            body->capacity = capacity;
        }
        uint8_t *block = malloc(PROMQL_BODY_WINDOW);
        if(!block) return NULL;
        body->blocks[body->count++] = block;
    }
    *room = PROMQL_BODY_WINDOW - used;
    return body->blocks[body->count - 1] + used;
}

static int body_deflate(PROMQL_BODY *body, int flush) {
    size_t room;
    body->stream.next_out = body_end(body, &room);
    if(!body->stream.next_out) return Z_MEM_ERROR;
    body->stream.avail_out = (uInt)room;
    int status = deflate(&body->stream, flush);
    body->length += room - body->stream.avail_out;
    return status;
}

bool promql_body_append(PROMQL_BODY *body, const void *bytes, size_t length) {
    if(body->sealed) return false;
    body->plain_length += length;
    const uint8_t *source = bytes;
    while(length) {
        size_t count;
        if(body->gzip) {
            count = MIN(length, (size_t)UINT32_MAX);
            body->stream.next_in = (Bytef *)source;
            body->stream.avail_in = (uInt)count;
            if(body_deflate(body, Z_NO_FLUSH) != Z_OK) return false;
            count -= body->stream.avail_in;
        }
        else {
            uint8_t *end = body_end(body, &count);
            if(!end) return false;
            count = MIN(length, count);
            memcpy(end, source, count);
            body->length += count;
        }
        source += count;
        length -= count;
    }
    return true;
}

bool promql_body_seal(PROMQL_BODY *body) {
    if(body->gzip) {
        int status;
        do status = body_deflate(body, Z_FINISH); while(status == Z_OK);
        if(status != Z_STREAM_END) return false;
        deflateEnd(&body->stream);
    }
    body->sealed = true;
    return true;
}

const uint8_t *promql_body_span(const PROMQL_BODY *body, uint64_t offset, size_t *length) {
    *length = 0;
    if(offset >= body->length) return NULL;
    size_t start = offset % PROMQL_BODY_WINDOW;
    *length = (size_t)MIN(body->length - offset, PROMQL_BODY_WINDOW - start);
    return body->blocks[offset / PROMQL_BODY_WINDOW] + start;
}

bool promql_body_read(const PROMQL_BODY *body, uint64_t offset, void *bytes, size_t length) {
    if(offset > body->length || length > body->length - offset) return false;
    uint8_t *destination = bytes;
    while(length) {
        size_t count;
        const uint8_t *source = promql_body_span(body, offset, &count);
        count = MIN(length, count);
        memcpy(destination, source, count);
        offset += count;
        destination += count;
        length -= count;
    }
    return true;
}

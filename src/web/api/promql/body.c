// SPDX-License-Identifier: GPL-3.0-or-later

#include "body.h"
#include <zlib.h>

struct promql_body {
    uint32_t references, kind;
    uint64_t length, plain_length;
    bool sealed, gzip;
    netdata_promql_report_t *report;
    uint8_t *first, **blocks;
    size_t first_capacity, count, capacity;
};

PROMQL_BODY *promql_body_create(const netdata_promql_accounting_context_t *account, uint32_t kind, int *error) {
    *error = 0;
    PROMQL_BODY *body = promql_try_malloc(account, kind, sizeof(*body));
    if(!body) { *error = ENOMEM; return NULL; }
    body->references = 1;
    body->kind = kind;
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
    netdata_promql_report_t *report = body->report;
    promql_free(body->first);
    for(size_t i = 0; i < body->count; i++) promql_free(body->blocks[i]);
    promql_free(body->blocks);
    promql_free(body);
    if(report) netdata_promql_report_release(report);
}

uint64_t promql_body_length(const PROMQL_BODY *body) { return body ? body->length : 0; }

uint64_t promql_body_plain_length(const PROMQL_BODY *body) {
    return body ? (body->gzip ? body->plain_length : body->length) : 0;
}
bool promql_body_is_sealed(const PROMQL_BODY *body) { return body && body->sealed; }
bool promql_body_is_gzip(const PROMQL_BODY *body) { return body && body->gzip; }

static bool body_append_block(PROMQL_BODY *body, PROMQL_READ_FRAME *frame, int *error) {
    if(body->count == body->capacity) {
        size_t capacity = body->capacity ? body->capacity * 2 : 4;
        if(capacity < body->capacity || capacity > SIZE_MAX / sizeof(*body->blocks)) {
            *error = EOVERFLOW;
            return false;
        }
        size_t bytes = capacity * sizeof(*body->blocks);
        void *blocks = body->blocks ? promql_resize(frame->account, body->blocks, bytes) :
            promql_try_malloc(frame->account, body->kind, bytes);
        if(!blocks) { *error = ENOMEM; return false; }
        body->blocks = blocks;
        body->capacity = capacity;
    }
    uint8_t *block = promql_try_malloc(frame->account, body->kind, PROMQL_BODY_WINDOW);
    if(!block) { *error = ENOMEM; return false; }
    body->blocks[body->count++] = block;
    return true;
}

bool promql_body_append(PROMQL_BODY *body, const void *bytes, size_t length, PROMQL_READ_FRAME *frame, int *error) {
    *error = 0;
    if(body->sealed || length > UINT64_MAX - body->length) { *error = body->sealed ? EINVAL : EOVERFLOW; return false; }
    const uint8_t *source = bytes;
    while(length) {
        if(!promql_read_poll(frame)) { *error = ECANCELED; return false; }
        size_t offset = body->length % PROMQL_BODY_WINDOW;
        size_t count = MIN(length, PROMQL_BODY_WINDOW - offset);
        uint8_t *block;
        if(body->length < PROMQL_BODY_WINDOW) {
            // Small fragments (labels, notes and histogram JSON) need only a fraction of a block.
            if(offset + count > body->first_capacity) {
                size_t capacity = MAX(body->first_capacity, 64);
                while(capacity < offset + count) capacity *= 2;
                void *first = body->first ? promql_resize(frame->account, body->first, capacity) :
                    promql_try_malloc(frame->account, body->kind, capacity);
                if(!first) { *error = ENOMEM; return false; }
                body->first = first;
                body->first_capacity = capacity;
            }
            block = body->first;
        }
        else {
            if(!offset && !body_append_block(body, frame, error)) return false;
            block = body->blocks[body->count - 1];
        }
        memcpy(block + offset, source, count);
        body->length += count;
        source += count;
        length -= count;
    }
    return true;
}

const uint8_t *promql_body_span(const PROMQL_BODY *body, uint64_t offset, size_t *length) {
    *length = 0;
    if(offset >= body->length) return NULL;
    uint64_t index = offset / PROMQL_BODY_WINDOW;
    size_t start = offset % PROMQL_BODY_WINDOW;
    const uint8_t *block = index ? body->blocks[index - 1] : body->first;
    if(!block) return NULL;
    *length = (size_t)MIN(body->length - offset, PROMQL_BODY_WINDOW - start);
    return block + start;
}

bool promql_body_read(const PROMQL_BODY *body, uint64_t offset, void *bytes, size_t length,
                      PROMQL_READ_FRAME *frame, int *error) {
    *error = 0;
    if(offset > body->length || length > body->length - offset) { *error = EINVAL; return false; }
    uint8_t *destination = bytes;
    while(length) {
        if(frame && !promql_read_poll(frame)) { *error = ECANCELED; return false; }
        size_t available;
        const uint8_t *source = promql_body_span(body, offset, &available);
        if(!source) { *error = EINVAL; return false; }
        size_t count = MIN(length, available);
        memcpy(destination, source, count);
        offset += count;
        destination += count;
        length -= count;
    }
    return true;
}

bool promql_body_copy(const PROMQL_BODY *source, uint64_t offset, uint64_t length, PROMQL_BODY *target,
                      PROMQL_READ_FRAME *frame, int *error) {
    *error = 0;
    if(source == target || offset > source->length || length > source->length - offset) {
        *error = EINVAL;
        return false;
    }
    while(length) {
        size_t available;
        const uint8_t *bytes = promql_body_span(source, offset, &available);
        if(!bytes) { *error = EINVAL; return false; }
        size_t count = (size_t)MIN(length, available);
        if(!promql_body_append(target, bytes, count, frame, error)) return false;
        offset += count;
        length -= count;
    }
    return true;
}

bool promql_body_compare(const PROMQL_BODY *a, uint64_t left, uint64_t left_length,
                         const PROMQL_BODY *b, uint64_t right, uint64_t right_length,
                         PROMQL_READ_FRAME *frame, int *error, int32_t *ordering) {
    *error = 0;
    if(left > a->length || left_length > a->length - left || right > b->length || right_length > b->length - right) {
        *error = EINVAL;
        return false;
    }
    uint64_t length = MIN(left_length, right_length);
    while(length) {
        if(!promql_read_poll(frame)) { *error = ECANCELED; return false; }
        size_t left_count, right_count;
        const uint8_t *p = promql_body_span(a, left, &left_count), *q = promql_body_span(b, right, &right_count);
        if(!p || !q) { *error = EINVAL; return false; }
        size_t count = (size_t)MIN(length, MIN(left_count, right_count));
        int difference = memcmp(p, q, count);
        if(difference) { *ordering = difference < 0 ? -1 : 1; return true; }
        left += count;
        right += count;
        length -= count;
    }
    *ordering = left_length < right_length ? -1 : left_length > right_length;
    return true;
}

bool promql_body_seal(PROMQL_BODY *body, PROMQL_READ_FRAME *frame, int *error) {
    *error = 0;
    if(body->sealed) return true;
    if(frame && !promql_read_poll(frame)) { *error = ECANCELED; return false; }
    body->sealed = true;
    return true;
}

bool promql_body_attach_report(PROMQL_BODY *body, netdata_promql_report_t *report) {
    if(!body || !body->sealed || body->report || !report) return false;
    body->report = report;
    return true;
}

uint32_t promql_body_accounted(PROMQL_BODY *body, netdata_promql_close_t callback, void *context, void *handle) {
    if(!body || !body->report) return NETDATA_PROMQL_INVALID_ARGUMENT;
    return netdata_promql_report_accounted(body->report, callback, context, handle);
}

static voidpf gzip_allocate(voidpf opaque, uInt count, uInt width) {
    PROMQL_READ_FRAME *frame = opaque;
    if(width && count > SIZE_MAX / width) return NULL;
    return promql_try_malloc(frame->account, NETDATA_PROMQL_MEMORY_RESULT, (size_t)count * width);
}

static void gzip_free(voidpf opaque __maybe_unused, voidpf memory) { promql_free(memory); }

PROMQL_BODY *promql_body_gzip(PROMQL_BODY *plain, PROMQL_READ_FRAME *frame, int level, int strategy, int *error) {
    *error = 0;
    if(!plain || !plain->sealed || plain->gzip || plain->report || !frame || !frame->account ||
       __atomic_load_n(&plain->references, __ATOMIC_RELAXED) != 1) { *error = EINVAL; return NULL; }
    PROMQL_BODY *encoded = promql_body_create(frame->account, NETDATA_PROMQL_MEMORY_RESULT, error);
    if(!encoded) return NULL;
    uint8_t *window = promql_try_malloc(frame->account, NETDATA_PROMQL_MEMORY_RESULT, PROMQL_BODY_WINDOW);
    if(!window) { *error = ENOMEM; promql_body_release(encoded); return NULL; }
    z_stream stream = {.zalloc = gzip_allocate, .zfree = gzip_free, .opaque = frame};
    bool initialized = deflateInit2(&stream, level, Z_DEFLATED, 15 + 16, 8, strategy) == Z_OK;
    if(!initialized) *error = ENOMEM;
    uint64_t offset = 0;
    uint8_t **consuming = NULL;
    bool finished = false;
    while(initialized && !*error && !finished) {
        if(!promql_read_poll(frame)) { *error = ECANCELED; break; }
        if(!stream.avail_in && offset < plain->length) {
            size_t count;
            const uint8_t *bytes = promql_body_span(plain, offset, &count);
            if(!bytes) { *error = EINVAL; break; }
            uint64_t index = offset / PROMQL_BODY_WINDOW;
            consuming = index ? &plain->blocks[index - 1] : &plain->first;
            offset += count;
            stream.next_in = (Bytef *)bytes;
            stream.avail_in = (uInt)count;
        }
        stream.next_out = window;
        stream.avail_out = PROMQL_BODY_WINDOW;
        int status = deflate(&stream, offset == plain->length ? Z_FINISH : Z_NO_FLUSH);
        if(status != Z_OK && status != Z_STREAM_END) { *error = EIO; break; }
        if(consuming && !stream.avail_in) {
            promql_free(*consuming);
            *consuming = NULL;
            consuming = NULL;
        }
        size_t produced = PROMQL_BODY_WINDOW - stream.avail_out;
        if(!promql_body_append(encoded, window, produced, frame, error)) break;
        finished = status == Z_STREAM_END;
    }
    if(initialized) deflateEnd(&stream);
    promql_free(window);
    if(!*error && (!finished || !promql_body_seal(encoded, frame, error))) {
        if(!*error) *error = EIO;
    }
    if(*error) { promql_body_release(encoded); return NULL; }
    encoded->gzip = true;
    encoded->plain_length = plain->length;
    return encoded;
}

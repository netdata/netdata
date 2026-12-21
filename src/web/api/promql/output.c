// SPDX-License-Identifier: GPL-3.0-or-later

#include "output.h"
#include "provider.h"
#include "qualification.h"
#include "keys.h"
#include "notes.h"
#include "web/server/web_client.h"

typedef struct { int64_t time; uint64_t bits; } FLOAT_POINT;
typedef struct { int64_t time; PROMQL_BODY *json; } HISTOGRAM_POINT;
typedef struct { void *points; size_t count, capacity; } POINT_LANE;
typedef struct {
    uint64_t id, key_length;
    PROMQL_BODY *labels;
    POINT_LANE floats, histograms;
} OUTPUT_SERIES;

_Static_assert(sizeof(FLOAT_POINT) == 16, "float output entries must stay compact");

struct promql_output {
    uint64_t limit;
    bool stats, gzip, committed, merged;
    int gzip_level, gzip_strategy;
    netdata_promql_output_header_t header;
    PROMQL_BODY *scalar, *body;
    PROMQL_NOTES notes;
    netdata_promql_bytes_t stats_parameter;
    PROMQL_OUTPUT_STORAGE storage;
    OUTPUT_SERIES *series;
    size_t count, capacity, *slots, slot_count;
    netdata_promql_report_t *child_report;
    int failure;
    char error[192];
};

static uint32_t output_failure(PROMQL_OUTPUT *output, PROMQL_READ_FRAME *frame, netdata_promql_bytes_t *error) {
    if(output->failure == ECANCELED && frame->interrupted != NETDATA_PROMQL_OK) return frame->interrupted;
    snprintfz(output->error, sizeof(output->error) - 1, "PromQL response: %s", strerror(output->failure));
    *error = promql_bytes(output->error);
    return NETDATA_PROMQL_OUTPUT_ERROR;
}

static void lane_release(POINT_LANE *lane) {
    promql_free(lane->points);
    *lane = (POINT_LANE){0};
}

static void series_release(OUTPUT_SERIES *series) {
    HISTOGRAM_POINT *histograms = series->histograms.points;
    for(size_t i = 0; i < series->histograms.count; i++) promql_body_release(histograms[i].json);
    lane_release(&series->histograms);
    lane_release(&series->floats);
    promql_body_release(series->labels);
    series->labels = NULL;
}

static void provisional_release(PROMQL_OUTPUT *output) {
    promql_body_release(output->scalar); output->scalar = NULL;
    promql_notes_destroy(&output->notes);
    for(size_t i = 0; i < output->count; i++) series_release(&output->series[i]);
    promql_free(output->series); output->series = NULL; output->count = 0;
    promql_free(output->slots); output->slots = NULL;
    if(output->child_report) { netdata_promql_report_release(output->child_report); output->child_report = NULL; }
}

void promql_output_destroy(PROMQL_OUTPUT *output) {
    if(!output) return;
    provisional_release(output);
    promql_body_release(output->body);
    promql_free(output);
}

PROMQL_OUTPUT *promql_output_create(const netdata_promql_accounting_context_t *account,
                                    uint64_t limit, bool stats, bool gzip, int *error) {
    *error = 0;
    PROMQL_OUTPUT *output = promql_try_malloc(account, NETDATA_PROMQL_MEMORY_RESULT, sizeof(*output));
    if(!output) { *error = ENOMEM; return NULL; }
    output->limit = limit; output->stats = stats; output->gzip = gzip;
    output->gzip_level = web_gzip_level;
    output->gzip_strategy = web_gzip_strategy;
    return output;
}

PROMQL_BODY *promql_output_take_body(PROMQL_OUTPUT *output) {
    if(!output || !output->committed) return NULL;
    PROMQL_BODY *body = output->body;
    output->body = NULL;
    return body;
}

void promql_output_stats_parameter(PROMQL_OUTPUT *output, netdata_promql_bytes_t value) {
    // The decoded form remains alive until synchronous output commit or abort.
    output->stats_parameter = value;
}

void promql_output_storage(PROMQL_OUTPUT *output, PROMQL_OUTPUT_STORAGE storage) {
    output->storage = storage;
}

static bool resource_number(PROMQL_BODY *body, const char *name, uint64_t value,
                            PROMQL_READ_FRAME *frame, int *error) {
    return promql_json_text(body, name, frame, error) && promql_json_unsigned(body, value, frame, error);
}

static bool resource_memory(PROMQL_BODY *body, const netdata_promql_memory_observation_t *value,
                            PROMQL_READ_FRAME *frame, int *error) {
    return resource_number(body, "{\"current\":", value->current, frame, error) &&
        resource_number(body, ",\"peak\":", value->peak, frame, error) &&
        resource_number(body, ",\"acquired\":", value->acquired, frame, error) &&
        resource_number(body, ",\"released\":", value->released, frame, error) &&
        resource_number(body, ",\"overflowed\":", value->overflowed, frame, error) &&
        promql_json_text(body, "}", frame, error);
}

bool promql_output_resources(PROMQL_BODY *body, const netdata_promql_query_observations_t *o,
                             PROMQL_OUTPUT_STORAGE storage, const char *snapshot,
                             PROMQL_READ_FRAME *frame, int *error) {
    static const char *const names[NETDATA_PROMQL_MEMORY_KINDS] = {
        "compiled", "workspace", "result", "providerHeld", "borrowedView", "regexEstimate",
        "sharedCacheReference", "accounting"
    };
    if(!promql_json_text(body, ",\"netdata\":{\"snapshot\":", frame, error) ||
       !promql_json_string(body, promql_bytes(snapshot), PROMQL_JSON_ENVELOPE, frame, error) ||
       !resource_number(body, ",\"samplesRead\":", o->statistics.samples.samples_read, frame, error) ||
       !resource_number(body, ",\"providerCalls\":", o->provider_calls, frame, error) ||
       !resource_number(body, ",\"samplesFetched\":", o->samples_fetched, frame, error) ||
       !resource_number(body, ",\"work\":", o->work, frame, error) ||
       !resource_number(body, ",\"outputSamples\":", o->output_samples, frame, error) ||
       !resource_number(body, ",\"counterOverflowed\":", o->counter_overflowed, frame, error) ||
       !promql_json_text(body, ",\"memoryBytes\":{", frame, error)) return false;
    for(size_t i = 0; i < NETDATA_PROMQL_MEMORY_KINDS; i++) {
        if((i && !promql_json_text(body, ",", frame, error)) ||
           !promql_json_string(body, promql_bytes(names[i]), PROMQL_JSON_ENVELOPE, frame, error) ||
           !promql_json_text(body, ":", frame, error) || !resource_memory(body, &o->memory[i], frame, error)) return false;
    }
    if(!promql_json_text(body, "}", frame, error)) return false;
    if(storage.tiers) {
        if(!promql_json_text(body, ",\"storage\":{\"tiers\":[", frame, error)) return false;
        for(size_t i = 0; i < storage.tiers; i++) {
            if((i && !promql_json_text(body, ",", frame, error)) ||
               !resource_number(body, "{\"pageEncounters\":", storage.pages[i], frame, error) ||
               !resource_number(body, ",\"points\":", storage.points[i], frame, error) ||
               !promql_json_text(body, "}", frame, error)) return false;
        }
        if(!resource_number(body, "],\"reconstructionPoints\":", *storage.reconstruction_points, frame, error) ||
           !resource_number(body, ",\"counterOverflowed\":", *storage.overflowed, frame, error) ||
           !promql_json_text(body, "}", frame, error)) return false;
    }
    if(storage.selection) {
        const PROMQL_SELECTION_STATS *s = storage.selection;
        if(!promql_json_text(body, ",\"selection\":", frame, error) ||
           !resource_number(body, "{\"contextsVisited\":", s->contexts_visited, frame, error) ||
           !resource_number(body, ",\"contextsAdmitted\":", s->contexts_admitted, frame, error) ||
           !resource_number(body, ",\"candidateContexts\":", s->contexts_selected, frame, error) ||
           !resource_number(body, ",\"instancesVisited\":", s->instances_visited, frame, error) ||
           !resource_number(body, ",\"candidateInstances\":", s->instances_selected, frame, error) ||
           !resource_number(body, ",\"metricsVisited\":", s->metrics_visited, frame, error) ||
           !resource_number(body, ",\"candidateMetrics\":", s->metrics_selected, frame, error) ||
           !resource_number(body, ",\"aliasesEmitted\":", s->aliases_emitted, frame, error) ||
           !resource_number(body, ",\"mainCacheReferences\":", s->cache_lookups, frame, error) ||
           !resource_number(body, ",\"acquiredPages\":", s->acquired_pages, frame, error) ||
           !resource_number(body, ",\"pinnedReplayPoints\":", s->replay_points, frame, error) ||
           !resource_number(body, ",\"codecPrefixPoints\":", s->codec_prefix, frame, error) ||
           !resource_number(body, ",\"counterPrefixPoints\":", s->counter_prefix, frame, error) ||
           !resource_number(body, ",\"cursorsOpened\":", s->cursors_opened, frame, error) ||
           !resource_number(body, ",\"readersOpened\":", s->readers_opened, frame, error) ||
           !promql_json_text(body, "}", frame, error)) return false;
    }
    return promql_json_text(body, "}", frame, error);
}

static size_t id_hash(uint64_t id) {
    id ^= id >> 33; id *= UINT64_C(0xff51afd7ed558ccd); id ^= id >> 33;
    return (size_t)(id ^ (id >> 32));
}

static bool series_capacity(PROMQL_OUTPUT *output, PROMQL_READ_FRAME *frame) {
    if(output->count == output->capacity) {
        size_t capacity = output->capacity ? output->capacity * 2 : 16;
        if(capacity < output->capacity || capacity > SIZE_MAX / sizeof(*output->series)) goto overflow;
        void *series = output->series ? promql_resize(frame->account, output->series, capacity * sizeof(*output->series)) :
            promql_try_malloc(frame->account, NETDATA_PROMQL_MEMORY_RESULT, capacity * sizeof(*output->series));
        if(!series) { output->failure = ENOMEM; return false; }
        output->series = series; output->capacity = capacity;
    }
    if(output->count >= output->slot_count / 2) {
        size_t count = output->slot_count ? output->slot_count * 2 : 32;
        if(count < output->slot_count || count > SIZE_MAX / sizeof(*output->slots)) goto overflow;
        size_t *slots = promql_try_malloc(frame->account, NETDATA_PROMQL_MEMORY_RESULT, count * sizeof(*slots));
        if(!slots) { output->failure = ENOMEM; return false; }
        for(size_t i = 0; i < output->count; i++) {
            if(i % 1024 == 0 && !promql_read_poll(frame)) {
                promql_free(slots); output->failure = ECANCELED; return false;
            }
            size_t slot = id_hash(output->series[i].id) & (count - 1);
            while(slots[slot]) slot = (slot + 1) & (count - 1);
            slots[slot] = i + 1;
        }
        promql_free(output->slots); output->slots = slots; output->slot_count = count;
    }
    return true;
overflow:
    output->failure = EOVERFLOW;
    return false;
}

static OUTPUT_SERIES *find_series(PROMQL_OUTPUT *output, uint64_t id) {
    if(!output->slot_count) return NULL;
    size_t slot = id_hash(id) & (output->slot_count - 1);
    while(output->slots[slot]) {
        OUTPUT_SERIES *series = &output->series[output->slots[slot] - 1];
        if(series->id == id) return series;
        slot = (slot + 1) & (output->slot_count - 1);
    }
    return NULL;
}

static bool series_labels(PROMQL_OUTPUT *output, OUTPUT_SERIES *series,
                          netdata_promql_labels_t labels, PROMQL_READ_FRAME *frame) {
    PROMQL_BODY *body = promql_body_create(frame->account, NETDATA_PROMQL_MEMORY_RESULT, &output->failure);
    if(!body) return false;
    bool valid = promql_key_write(body, (PROMQL_KEY_VIEW){.labels = labels}, frame, &output->failure);
    uint64_t key_length = promql_body_length(body);
    if(!valid || !promql_json_labels(body, labels, PROMQL_JSON_METRIC, frame, &output->failure)) {
        promql_body_release(body);
        return false;
    }
    promql_body_release(series->labels);
    series->labels = body;
    series->key_length = key_length;
    return true;
}

static OUTPUT_SERIES *intern_series(PROMQL_OUTPUT *output, const netdata_promql_series_chunk_t *chunk,
                                    PROMQL_READ_FRAME *frame) {
    OUTPUT_SERIES *found = find_series(output, chunk->series_id);
    if(found) return found;
    if(!series_capacity(output, frame)) return NULL;
    size_t slot = id_hash(chunk->series_id) & (output->slot_count - 1);
    while(output->slots[slot]) slot = (slot + 1) & (output->slot_count - 1);
    OUTPUT_SERIES *series = &output->series[output->count];
    *series = (OUTPUT_SERIES){.id = chunk->series_id};
    if(!series_labels(output, series, chunk->labels, frame)) return NULL;
    output->slots[slot] = ++output->count;
    return series;
}

typedef struct { PROMQL_OUTPUT *output; PROMQL_READ_FRAME *frame; PROMQL_BODY *body; bool buckets; } HISTOGRAM_JSON;

static uint32_t histogram_bucket(void *context, const netdata_promql_histogram_bucket_t *bucket,
                                  const netdata_promql_callback_control_t *control __maybe_unused,
                                  netdata_promql_bytes_t *error) {
    HISTOGRAM_JSON *json = context;
    if(netdata_promql_double_from_bits(bucket->count_bits) == 0.0) return NETDATA_PROMQL_OK;
    PROMQL_OUTPUT *output = json->output;
    if(!promql_json_text(json->body, json->buckets ? ",[" : ",\"buckets\":[[", json->frame, &output->failure))
        return output_failure(output, json->frame, error);
    json->buckets = true;
    unsigned code = bucket->lower_inclusive ? (bucket->upper_inclusive ? 3 : 1) : (bucket->upper_inclusive ? 0 : 2);
    if(!promql_json_unsigned(json->body, code, json->frame, &output->failure) ||
       !promql_json_text(json->body, ",", json->frame, &output->failure) ||
       !promql_json_float(json->body, bucket->lower_bits, false, json->frame, &output->failure) ||
       !promql_json_text(json->body, ",", json->frame, &output->failure) ||
       !promql_json_float(json->body, bucket->upper_bits, false, json->frame, &output->failure) ||
       !promql_json_text(json->body, ",", json->frame, &output->failure) ||
       !promql_json_float(json->body, bucket->count_bits, false, json->frame, &output->failure) ||
       !promql_json_text(json->body, "]", json->frame, &output->failure)) return output_failure(output, json->frame, error);
    return NETDATA_PROMQL_OK;
}

static bool float_point_write(PROMQL_OUTPUT *output, const FLOAT_POINT *point, bool separator,
                              PROMQL_READ_FRAME *frame) {
    netdata_promql_numeric_text_t text;
    uint8_t bytes[2 * sizeof(text.bytes) + 6];
    size_t used = 0;
    if(separator) bytes[used++] = ',';
    bytes[used++] = '[';
    if(netdata_promql_api_timestamp_text(point->time, &text) != NETDATA_PROMQL_OK ||
       text.len > sizeof(text.bytes)) goto invalid;
    memcpy(bytes + used, text.bytes, text.len); used += text.len;
    bytes[used++] = ',';
    bytes[used++] = '"';
    if(netdata_promql_api_float_text(point->bits, &text) != NETDATA_PROMQL_OK ||
       text.len > sizeof(text.bytes)) goto invalid;
    memcpy(bytes + used, text.bytes, text.len); used += text.len;
    bytes[used++] = '"';
    bytes[used++] = ']';
    return promql_body_append(output->body, bytes, used, frame, &output->failure);
invalid:
    output->failure = EINVAL;
    return false;
}

static bool lane_reserve(POINT_LANE *lane, size_t width, PROMQL_READ_FRAME *frame, int *error) {
    if(lane->count < lane->capacity) return true;
    size_t capacity = lane->capacity ? lane->capacity * 2 : 4;
    if(capacity < lane->capacity || capacity > SIZE_MAX / width) { *error = EOVERFLOW; return false; }
    void *points = lane->points ? promql_resize(frame->account, lane->points, capacity * width) :
        promql_try_malloc(frame->account, NETDATA_PROMQL_MEMORY_RESULT, capacity * width);
    if(!points) { *error = ENOMEM; return false; }
    lane->points = points;
    lane->capacity = capacity;
    return true;
}

static uint32_t histogram_write(PROMQL_OUTPUT *output, PROMQL_BODY *body, const netdata_promql_sample_t *point,
                                PROMQL_READ_FRAME *frame, netdata_promql_bytes_t *error) {
    const netdata_promql_float_histogram_t *value = point->value.payload.float_histogram;
    if(!promql_json_text(body, "[", frame, &output->failure) ||
       !promql_json_time(body, point->time_ms, false, frame, &output->failure) ||
       !promql_json_text(body, ",{\"count\":", frame, &output->failure) ||
       !promql_json_float(body, value->count_bits, false, frame, &output->failure) ||
       !promql_json_text(body, ",\"sum\":", frame, &output->failure) ||
       !promql_json_float(body, value->sum_bits, false, frame, &output->failure))
        return output_failure(output, frame, error);
    HISTOGRAM_JSON json = {.output = output, .frame = frame, .body = body};
    uint32_t status = netdata_promql_callback_histogram_buckets(value, frame->control, histogram_bucket, &json,
                                                                &output->child_report);
    if(status != NETDATA_PROMQL_OK) {
        netdata_promql_error_t child;
        if(output->child_report && netdata_promql_report_error(output->child_report, 0, &child) == NETDATA_PROMQL_OK)
            *error = child.message;
        return status;
    }
    netdata_promql_report_release(output->child_report); output->child_report = NULL;
    if(!promql_json_text(body, json.buckets ? "]}]" : "}]", frame, &output->failure))
        return output_failure(output, frame, error);
    return NETDATA_PROMQL_OK;
}

static uint32_t point_append(PROMQL_OUTPUT *output, OUTPUT_SERIES *series, const netdata_promql_sample_t *point,
                              PROMQL_READ_FRAME *frame, netdata_promql_bytes_t *error) {
    bool histogram = point->value.kind == NETDATA_PROMQL_VALUE_FLOAT_HISTOGRAM;
    if(!histogram && point->value.kind != NETDATA_PROMQL_VALUE_FLOAT) {
        *error = promql_bytes("invalid normalized output value"); return NETDATA_PROMQL_OUTPUT_ERROR;
    }
    if(!promql_read_poll(frame)) { output->failure = ECANCELED; return output_failure(output, frame, error); }
    POINT_LANE *lane = histogram ? &series->histograms : &series->floats;
    if(!lane_reserve(lane, histogram ? sizeof(HISTOGRAM_POINT) : sizeof(FLOAT_POINT), frame, &output->failure))
        return output_failure(output, frame, error);
    if(histogram) {
        PROMQL_BODY *body = promql_body_create(frame->account, NETDATA_PROMQL_MEMORY_RESULT, &output->failure);
        if(!body) return output_failure(output, frame, error);
        uint32_t status = histogram_write(output, body, point, frame, error);
        if(status != NETDATA_PROMQL_OK) { promql_body_release(body); return status; }
        ((HISTOGRAM_POINT *)lane->points)[lane->count++] = (HISTOGRAM_POINT){point->time_ms, body};
    }
    else ((FLOAT_POINT *)lane->points)[lane->count++] = (FLOAT_POINT){point->time_ms, point->value.payload.float_bits};
    return NETDATA_PROMQL_OK;
}

static uint32_t begin(void *context, const netdata_promql_output_header_t *header,
                       const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROMQL_OUTPUT *output = context;
    PROMQL_READ_FRAME frame; promql_read_operation(&frame, control);
    output->header = *header;
    output->body = promql_body_create(frame.account, NETDATA_PROMQL_MEMORY_RESULT, &output->failure);
    if(!output->body) return output_failure(output, &frame, error);
    return NETDATA_PROMQL_OK;
}

static bool annotation_append(PROMQL_OUTPUT *output, unsigned severity, netdata_promql_bytes_t message,
                               PROMQL_READ_FRAME *frame) {
    return promql_notes_append(&output->notes, severity, message, frame, &output->failure);
}

static uint32_t chunk(void *context, const netdata_promql_chunk_t *chunk,
                       const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROMQL_OUTPUT *output = context;
    PROMQL_READ_FRAME frame; promql_read_operation(&frame, control);
    switch(chunk->kind) {
        case NETDATA_PROMQL_CHUNK_ANNOTATIONS:
            for(uint64_t i = 0; i < chunk->payload.annotations.len; i++) {
                const netdata_promql_annotation_t *annotation = &chunk->payload.annotations.data[i];
                if(!annotation_append(output, annotation->severity, annotation->message, &frame)) return output_failure(output, &frame, error);
            }
            return NETDATA_PROMQL_OK;
        case NETDATA_PROMQL_CHUNK_SCALAR:
            if(output->scalar) goto invalid_scalar;
            output->scalar = promql_body_create(frame.account, NETDATA_PROMQL_MEMORY_RESULT, &output->failure);
            if(!output->scalar || !promql_json_text(output->scalar, "[", &frame, &output->failure) ||
               !promql_json_time(output->scalar, chunk->payload.scalar.time_ms, true, &frame, &output->failure) ||
               !promql_json_text(output->scalar, ",", &frame, &output->failure) ||
               !promql_json_float(output->scalar, chunk->payload.scalar.value_bits, true, &frame, &output->failure) ||
               !promql_json_text(output->scalar, "]", &frame, &output->failure)) return output_failure(output, &frame, error);
            return NETDATA_PROMQL_OK;
        case NETDATA_PROMQL_CHUNK_STRING:
            if(output->scalar) goto invalid_scalar;
            output->scalar = promql_body_create(frame.account, NETDATA_PROMQL_MEMORY_RESULT, &output->failure);
            if(!output->scalar || !promql_json_text(output->scalar, "[", &frame, &output->failure) ||
               !promql_json_time(output->scalar, chunk->payload.string.time_ms, true, &frame, &output->failure) ||
               !promql_json_text(output->scalar, ",", &frame, &output->failure) ||
               !promql_json_string(output->scalar, chunk->payload.string.value, PROMQL_JSON_SCALAR, &frame, &output->failure) ||
               !promql_json_text(output->scalar, "]", &frame, &output->failure)) return output_failure(output, &frame, error);
            return NETDATA_PROMQL_OK;
        case NETDATA_PROMQL_CHUNK_SERIES: {
            OUTPUT_SERIES *series = intern_series(output, &chunk->payload.series, &frame);
            if(!series) return output_failure(output, &frame, error);
            for(uint64_t i = 0; i < chunk->payload.series.points.len; i++) {
                uint32_t status = point_append(output, series, &chunk->payload.series.points.data[i], &frame, error);
                if(status != NETDATA_PROMQL_OK) return status;
            }
            return NETDATA_PROMQL_OK;
        }
        default: *error = promql_bytes("invalid output chunk"); return NETDATA_PROMQL_OUTPUT_ERROR;
    }
invalid_scalar:
    *error = promql_bytes("duplicate scalar or string output");
    return NETDATA_PROMQL_OUTPUT_ERROR;
}

static uint32_t compare_series(void *context, uint64_t left, uint64_t right,
                                const netdata_promql_callback_control_t *control,
                                int32_t *ordering, netdata_promql_bytes_t *error) {
    PROMQL_OUTPUT *output = context;
    PROMQL_READ_FRAME frame; promql_read_operation(&frame, control);
    const OUTPUT_SERIES *a = &output->series[left], *b = &output->series[right];
    if(!promql_body_compare(a->labels, 0, a->key_length, b->labels, 0, b->key_length,
        &frame, &output->failure, ordering)) return output_failure(output, &frame, error);
    return NETDATA_PROMQL_OK;
}

static int64_t lane_time(const uint8_t *points, size_t index, size_t width) {
    int64_t time;
    memcpy(&time, points + index * width, sizeof(time));
    return time;
}

static uint32_t merge_lane(PROMQL_OUTPUT *output, POINT_LANE *target, POINT_LANE *source, size_t width,
                           PROMQL_READ_FRAME *frame, netdata_promql_bytes_t *error) {
    if(!source->count) return NETDATA_PROMQL_OK;
    if(!target->count) { *target = *source; *source = (POINT_LANE){0}; return NETDATA_PROMQL_OK; }
    const uint8_t *left = target->points, *right = source->points;
    size_t a = 0, b = 0;
    // Test the whole lane before allocating or transferring ownership.
    while(a < target->count && b < source->count) {
        if(!promql_read_poll(frame)) goto cancelled;
        int64_t x = lane_time(left, a, width), y = lane_time(right, b, width);
        if(x == y) {
            *error = promql_bytes("vector cannot contain metrics with the same labelset");
            return NETDATA_PROMQL_EVALUATION_ERROR;
        }
        a += x < y;
        b += y < x;
    }
    if(source->count > SIZE_MAX / width - target->count) {
        output->failure = EOVERFLOW;
        return output_failure(output, frame, error);
    }
    size_t count = target->count + source->count;
    uint8_t *merged = promql_try_malloc(frame->account, NETDATA_PROMQL_MEMORY_RESULT, count * width);
    if(!merged) { output->failure = ENOMEM; return output_failure(output, frame, error); }
    a = b = 0;
    for(size_t i = 0; i < count; i++) {
        if(!promql_read_poll(frame)) { promql_free(merged); goto cancelled; }
        if(b == source->count || (a < target->count && lane_time(left, a, width) < lane_time(right, b, width)))
            memcpy(merged + i * width, left + a++ * width, width);
        else memcpy(merged + i * width, right + b++ * width, width);
    }
    lane_release(target);
    lane_release(source);
    *target = (POINT_LANE){merged, count, count};
    return NETDATA_PROMQL_OK;
cancelled:
    output->failure = ECANCELED;
    return output_failure(output, frame, error);
}

static uint32_t final_identity(void *context, uint64_t id, uint64_t canonical,
                               netdata_promql_labels_t labels,
                               const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROMQL_OUTPUT *output = context;
    PROMQL_READ_FRAME frame;
    promql_read_operation(&frame, control);
    OUTPUT_SERIES *source = find_series(output, id), *target = find_series(output, canonical);
    if(!source || !target || !source->labels || !target->labels) {
        output->failure = EINVAL;
        return output_failure(output, &frame, error);
    }
    if(source == target)
        return series_labels(output, target, labels, &frame) ? NETDATA_PROMQL_OK : output_failure(output, &frame, error);
    uint32_t status = merge_lane(output, &target->floats, &source->floats, sizeof(FLOAT_POINT), &frame, error);
    if(status != NETDATA_PROMQL_OK) return status;
    status = merge_lane(output, &target->histograms, &source->histograms, sizeof(HISTOGRAM_POINT), &frame, error);
    if(status != NETDATA_PROMQL_OK) return status;
    series_release(source);
    output->merged = true;
    return NETDATA_PROMQL_OK;
}

static bool write_series(PROMQL_OUTPUT *output, OUTPUT_SERIES *series, bool matrix, PROMQL_READ_FRAME *frame) {
    if(!matrix && (series->floats.count > 1 || series->histograms.count > 1 ||
                  series->floats.count + series->histograms.count != 1)) {
        output->failure = EINVAL;
        return false;
    }
    if(!promql_json_text(output->body, "{\"metric\":", frame, &output->failure) ||
       !promql_body_copy(series->labels, series->key_length, promql_body_length(series->labels) - series->key_length,
                         output->body, frame, &output->failure)) return false;
    if(series->floats.count) {
        if(!promql_json_text(output->body, matrix ? ",\"values\":[" : ",\"value\":", frame, &output->failure)) return false;
        const FLOAT_POINT *points = series->floats.points;
        for(size_t i = 0; i < series->floats.count; i++)
            if(!float_point_write(output, &points[i], i != 0, frame)) return false;
        if(matrix && !promql_json_text(output->body, "]", frame, &output->failure)) return false;
    }
    if(series->histograms.count) {
        if(!promql_json_text(output->body, matrix ? ",\"histograms\":[" : ",\"histogram\":", frame, &output->failure)) return false;
        HISTOGRAM_POINT *points = series->histograms.points;
        for(size_t i = 0; i < series->histograms.count; i++) {
            PROMQL_BODY *json = points[i].json;
            if((i && !promql_json_text(output->body, ",", frame, &output->failure)) ||
               !promql_body_copy(json, 0, promql_body_length(json), output->body, frame, &output->failure)) return false;
            promql_body_release(json); points[i].json = NULL;
        }
        if(matrix && !promql_json_text(output->body, "]", frame, &output->failure)) return false;
    }
    return promql_json_text(output->body, "}", frame, &output->failure);
}

static netdata_promql_duration_t duration_sum(netdata_promql_duration_t a, netdata_promql_duration_t b) {
    uint64_t nanoseconds = (uint64_t)a.nanoseconds + b.nanoseconds;
    return (netdata_promql_duration_t){
        .seconds = a.seconds + b.seconds + nanoseconds / NSEC_PER_SEC,
        .nanoseconds = (uint32_t)(nanoseconds % NSEC_PER_SEC),
    };
}

static bool write_stats(PROMQL_OUTPUT *output, const netdata_promql_query_observations_t *observations,
                         netdata_promql_duration_t result_sort_time, PROMQL_READ_FRAME *frame) {
    if(!output->stats) return true;
    const netdata_promql_statistics_timings_t *times = &observations->statistics.timings;
    const char *names[] = {"evalTotalTime", "resultSortTime", "queryPreparationTime", "innerEvalTime", "execQueueTime", "execTotalTime"};
    // Prometheus's two totals contain its result sort; the engine's end before the Agent sorts, so add it.
    netdata_promql_duration_t values[] = {duration_sum(times->eval_total_time, result_sort_time), result_sort_time,
                                        times->query_preparation_time, times->inner_eval_time, times->exec_queue_time,
                                        duration_sum(times->exec_total_time, result_sort_time)};
    if(!promql_json_text(output->body, ",\"stats\":{\"timings\":{", frame, &output->failure)) return false;
    for(size_t i = 0; i < sizeof(values) / sizeof(values[0]); i++) {
        netdata_promql_numeric_text_t text;
        double seconds = (double)values[i].seconds + (double)values[i].nanoseconds / 1e9;
        if(netdata_promql_api_float_text(netdata_promql_double_bits(seconds), &text) != NETDATA_PROMQL_OK) { output->failure = EINVAL; return false; }
        if((i && !promql_json_text(output->body, ",", frame, &output->failure)) ||
           !promql_json_string(output->body, promql_bytes(names[i]), PROMQL_JSON_ENVELOPE, frame, &output->failure) ||
           !promql_json_text(output->body, ":", frame, &output->failure) ||
           !promql_body_append(output->body, text.bytes, text.len, frame, &output->failure)) return false;
    }
    return promql_json_text(output->body, "},\"samples\":{\"totalQueryableSamples\":", frame, &output->failure) &&
        promql_json_unsigned(output->body, observations->statistics.samples.total_queryable_samples, frame, &output->failure) &&
        promql_json_text(output->body, ",\"peakSamples\":", frame, &output->failure) &&
        promql_json_unsigned(output->body, observations->statistics.samples.peak_samples, frame, &output->failure) &&
        promql_json_text(output->body, "}", frame, &output->failure) &&
        (!(output->stats_parameter.len == 3 && !memcmp(output->stats_parameter.data, "all", 3)) ||
         promql_output_resources(output->body, observations, output->storage, "evaluation-before-output-commit", frame, &output->failure)) &&
        promql_json_text(output->body, "}", frame, &output->failure);
}

static uint32_t commit(void *context, const netdata_promql_query_observations_t *observations,
                        const netdata_promql_callback_control_t *control, netdata_promql_bytes_t *error) {
    PROMQL_OUTPUT *output = context;
    promql_qualification_phase(output->storage.qualification_engine, 3);
    PROMQL_READ_FRAME frame; promql_read_operation(&frame, control);
    static const char *const types[] = {NULL, "scalar", "vector", "matrix", "string"};
    uint32_t type = output->header.value_type;
    if(type < NETDATA_PROMQL_TYPE_SCALAR || type > NETDATA_PROMQL_TYPE_STRING) {
        *error = promql_bytes("invalid output type"); return NETDATA_PROMQL_OUTPUT_ERROR;
    }
    // Final identity callbacks use the original ID table until every merge is complete.
    if(output->merged) {
        size_t kept = 0;
        for(size_t i = 0; i < output->count; i++) {
            if(!promql_read_poll(&frame)) { output->failure = ECANCELED; return output_failure(output, &frame, error); }
            OUTPUT_SERIES *series = &output->series[i];
            if(series->labels) {
                if(type == NETDATA_PROMQL_TYPE_VECTOR && series->histograms.count)
                    lane_release(&series->floats);
                if(kept != i) {
                    output->series[kept] = *series;
                    *series = (OUTPUT_SERIES){0};
                }
                kept++;
            }
        }
        output->count = kept;
    }
    const size_t series_count = output->count;
    uint64_t *order = NULL;
    // Prometheus reports its sort of a matrix result as resultSortTime; the engine's timings end before commit.
    netdata_promql_duration_t sort_time = {0};
    if(type == NETDATA_PROMQL_TYPE_MATRIX && series_count) {
        if(series_count > SIZE_MAX / sizeof(*order)) { output->failure = EOVERFLOW; return output_failure(output, &frame, error); }
        order = promql_try_malloc(frame.account, NETDATA_PROMQL_MEMORY_WORKSPACE, series_count * sizeof(*order));
        if(!order) { output->failure = ENOMEM; return output_failure(output, &frame, error); }
        for(size_t i = 0; i < series_count; i++) order[i] = i;
        usec_t sort_started = now_monotonic_high_precision_usec();
        uint32_t status = netdata_promql_callback_sort_indices(order, series_count, control, compare_series, output, &output->child_report);
        usec_t sort_elapsed = now_monotonic_high_precision_usec() - sort_started;
        sort_time.seconds = sort_elapsed / USEC_PER_SEC;
        sort_time.nanoseconds = (uint32_t)(sort_elapsed % USEC_PER_SEC * NSEC_PER_USEC);
        if(status != NETDATA_PROMQL_OK) {
            netdata_promql_error_t child;
            if(output->child_report && netdata_promql_report_error(output->child_report, 0, &child) == NETDATA_PROMQL_OK) *error = child.message;
            promql_free(order); return status;
        }
        netdata_promql_report_release(output->child_report); output->child_report = NULL;
    }
    bool valid = promql_json_text(output->body, "{\"status\":\"success\",\"data\":{\"resultType\":", &frame, &output->failure) &&
        promql_json_string(output->body, promql_bytes(types[type]), PROMQL_JSON_ENVELOPE, &frame, &output->failure) &&
        promql_json_text(output->body, ",\"result\":", &frame, &output->failure);
    if(valid && (type == NETDATA_PROMQL_TYPE_SCALAR || type == NETDATA_PROMQL_TYPE_STRING)) {
        if(!output->scalar) output->failure = EINVAL;
        valid = output->scalar && promql_body_copy(output->scalar, 0, promql_body_length(output->scalar), output->body, &frame, &output->failure);
        promql_body_release(output->scalar); output->scalar = NULL;
    }
    else if(valid) {
        size_t count = output->limit && output->limit < series_count ? (size_t)output->limit : series_count;
        for(size_t i = count; i < series_count; i++)
            series_release(&output->series[order ? (size_t)order[i] : i]);
        valid = promql_json_text(output->body, "[", &frame, &output->failure);
        for(size_t i = 0; valid && i < count; i++) {
            OUTPUT_SERIES *series = &output->series[order ? (size_t)order[i] : i];
            valid = (!i || promql_json_text(output->body, ",", &frame, &output->failure)) &&
                write_series(output, series, type == NETDATA_PROMQL_TYPE_MATRIX, &frame);
            series_release(series);
        }
        valid = valid && promql_json_text(output->body, "]", &frame, &output->failure);
        if(valid && count < series_count)
            valid = annotation_append(output, 1, promql_bytes("results truncated due to limit"), &frame);
    }
    promql_free(order);
    valid = valid && promql_notes_stats(&output->notes, output->stats_parameter, &frame, &output->failure) &&
        write_stats(output, observations, sort_time, &frame) &&
        promql_json_text(output->body, "}", &frame, &output->failure) && promql_notes_write(&output->notes, output->body, &frame, &output->failure) &&
        promql_json_text(output->body, "}", &frame, &output->failure) && promql_body_seal(output->body, &frame, &output->failure);
    if(!valid) return output_failure(output, &frame, error);
    if(output->gzip) {
        PROMQL_BODY *encoded = promql_body_gzip(output->body, &frame, output->gzip_level,
                                                output->gzip_strategy, &output->failure);
        if(!encoded) return output_failure(output, &frame, error);
        promql_body_release(output->body); output->body = encoded;
    }
    provisional_release(output);
    output->committed = true;
    return NETDATA_PROMQL_OK;
}

static void abort_output(void *context, const netdata_promql_accounting_context_t *account __maybe_unused) {
    PROMQL_OUTPUT *output = context;
    provisional_release(output);
    promql_body_release(output->body); output->body = NULL;
}

netdata_promql_output_t promql_output_callbacks(PROMQL_OUTPUT *output) {
    return (netdata_promql_output_t){.header = {NETDATA_PROMQL_ABI_VERSION, sizeof(netdata_promql_output_t)},
        .context = output, .begin = begin, .chunk = chunk, .commit = commit, .abort = abort_output,
        .final_identity = final_identity};
}

/* SPDX-License-Identifier: GPL-3.0-or-later */
/* Exercise native rate endpoint ownership through actual C callbacks. The series is not linear, so every answer
 * depends on which samples are the window's endpoints. */
#define main retained_embedding_main
#include "c_embedding.c"
#undef main

typedef struct {
    fixture source;
    unsigned width;
    uint32_t reset_hint;
    netdata_promql_float_histogram_t histograms[4];
    netdata_promql_span_t spans[4];
    double buckets[4][8];
} native_fixture;

/* Sample index (0 to 3, at index + 1 seconds) has every bucket at this value, the count at width times it and the sum
 * at 5 times it. */
static double native_value(uint64_t index) {
    return (double)((index + 1) * (index + 1));
}

/* The provider contract requires the replay of a window (window_next) to return the bits that next returned, so
 * both callbacks serve the same histograms. */
static uint32_t native_point(native_fixture *source, uint32_t status, netdata_promql_point_t *out) {
    if (status != NETDATA_PROMQL_OK) return status;
    uint64_t index = (uint64_t)out->sample.time_ms / 1000 - 1;
    assert(index < 4);
    double value = native_value(index);
    netdata_promql_float_histogram_t *histogram = &source->histograms[index];
    memset(histogram, 0, sizeof(*histogram));
    histogram->reset_hint = source->reset_hint;
    histogram->count_bits = netdata_promql_double_bits(value * source->width);
    histogram->sum_bits = netdata_promql_double_bits(value * 5.0);
    source->spans[index].offset = 0;
    source->spans[index].length = source->width;
    histogram->positive_spans.data = &source->spans[index];
    histogram->positive_spans.len = histogram->positive_spans.present = 1;
    for (unsigned bucket = 0; bucket < source->width; bucket++)
        source->buckets[index][bucket] = value;
    histogram->positive_buckets.data = source->buckets[index];
    histogram->positive_buckets.len = source->width;
    histogram->positive_buckets.present = 1;
    out->sample.value.kind = NETDATA_PROMQL_VALUE_FLOAT_HISTOGRAM;
    out->sample.value.payload.float_histogram = histogram;
    return status;
}

/* The samples of the window (0 s, 4 s] of the query at 4 s: all four. */
#define NATIVE_FIRST 0
#define NATIVE_LAST 3

/* The factor by which extrapolatedRate (promql/functions.go at v0.315.0) multiplies the difference of the endpoint
 * histograms. A counter's zero point comes from the counts. */
static double native_factor(int counter, int rate, unsigned width) {
    const int64_t start_ms = 0, end_ms = 4000;
    const int64_t first_ms = (NATIVE_FIRST + 1) * 1000, last_ms = (NATIVE_LAST + 1) * 1000;
    double to_start = (double)(first_ms - start_ms) / 1000;
    double to_end = (double)(end_ms - last_ms) / 1000;
    double sampled = (double)(last_ms - first_ms) / 1000;
    double average = sampled / (double)(NATIVE_LAST - NATIVE_FIRST);
    double threshold = average * 1.1;
    if (to_start >= threshold) to_start = average / 2;
    if (counter) {
        double first = native_value(NATIVE_FIRST) * width;
        double result = native_value(NATIVE_LAST) * width - first;
        double to_zero = to_start;
        if (result > 0 && first >= 0) to_zero = sampled * (first / result);
        if (to_zero < to_start) to_start = to_zero;
    }
    if (to_end >= threshold) to_end = average / 2;
    double factor = (sampled + to_start + to_end) / sampled;
    if (rate) factor /= 4;
    return factor;
}

/* One component of the answer, where sample i holds scale * native_value(i): irate and idelta subtract the last two
 * samples (functions.go, instantValue), rate, increase and delta scale the difference of the endpoints
 * (extrapolatedRate). */
static double native_expected(unsigned expression, unsigned width, double scale) {
    if (expression < 2) {
        double difference = native_value(NATIVE_LAST) * scale - native_value(NATIVE_LAST - 1) * scale;
        return expression == 0 ? difference / ((double)1000 / 1000) : difference;
    }
    double difference = native_value(NATIVE_LAST) * scale - native_value(NATIVE_FIRST) * scale;
    return difference * native_factor(expression == 2 || expression == 3, expression == 2, width);
}

static uint32_t native_next(void *context, void *handle, int64_t until_ms,
                            const netdata_promql_callback_control_t *control,
                            netdata_promql_point_t *out, netdata_promql_bytes_t *error) {
    native_fixture *source = (native_fixture *)context;
    return native_point(source, cursor_next(&source->source, handle, until_ms, control, out, error), out);
}

static uint32_t native_window_next(void *context, void *handle, int64_t until_ms,
                                   const netdata_promql_callback_control_t *control,
                                   netdata_promql_point_t *out, netdata_promql_bytes_t *error) {
    native_fixture *source = (native_fixture *)context;
    return native_point(source, cursor_window_next(&source->source, handle, until_ms, control, out, error), out);
}

int main(void) {
    const char *expressions[] = {"irate(m_total[4s])", "idelta(m_total[4s])",
                                 "rate(m_total[4s])", "increase(m_total[4s])", "delta(m_total[4s])"};
    const uint64_t pages[] = {1, 17, 1024};
    unsigned cases = 0;
    for (unsigned delayed = 0; delayed < 2; delayed++) {
        netdata_promql_engine_options_t options;
        assert(netdata_promql_engine_options_default(&options) == NETDATA_PROMQL_OK);
        if (delayed) options.flags |= NETDATA_PROMQL_DELAYED_NAME_REMOVAL;
        netdata_promql_engine_t *engine = NULL;
        assert(netdata_promql_engine_create(&options, &engine) == NETDATA_PROMQL_OK);
        netdata_promql_engine_observations_t idle = engine_observations(engine);
        for (unsigned expression = 0; expression < 5; expression++) {
            for (unsigned two = 0; two < 2; two++) {
                for (unsigned page = 0; page < 3; page++) {
                    for (unsigned arm = 0; arm < 3; arm++) {
                        native_fixture source;
                        memset(&source, 0, sizeof(source));
                        init_fixture(&source.source, 4, pages[page]);
                        source.source.labels[0].value = text("m_total");
                        source.width = two ? 8 : 2;
                        source.reset_hint = (expression == 1 || expression == 4) ? 3 : 0;
                        source.source.failure = arm == 1 ? 6 : 0;
                        if (arm == 2) {
                            source.source.cancel_at = 6;
                            assert(netdata_promql_control_create(engine, NULL, &source.source.control) == NETDATA_PROMQL_OK);
                        }
                        netdata_promql_provider_t input = provider(&source.source);
                        input.context = &source;
                        input.cursor_next = native_next;
                        input.cursor_window_next = native_window_next;
                        netdata_promql_query_t *query = compile(engine, expressions[expression]);
                        netdata_promql_request_t request = instant(4000);
                        netdata_promql_result_t *result = NULL;
                        netdata_promql_report_t *report = NULL;
                        uint32_t status = netdata_promql_collect(query, &input, &request, source.source.control, &result, &report);
                        assert(status == (arm == 1 ? NETDATA_PROMQL_PROVIDER_ERROR : arm == 2 ? NETDATA_PROMQL_CANCELLED : NETDATA_PROMQL_OK));
                        assert(report && (arm ? !result : result != NULL));
                        released(&source.source);
                        netdata_promql_query_observations_t observed;
                        assert(netdata_promql_report_observations(report, &observed) == NETDATA_PROMQL_OK);
                        statistics_valid(&observed.statistics);
                        assert(observed.samples_fetched == source.source.samples_returned);
                        assert(observed.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current == 0);
                        assert(observed.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current == 0);
                        assert(netdata_promql_query_release(query) == NETDATA_PROMQL_OK);
                        if (!arm) {
                            netdata_promql_result_info_t info;
                            netdata_promql_series_info_t series;
                            netdata_promql_point_info_t point;
                            netdata_promql_label_t label;
                            assert(netdata_promql_result_info(result, &info) == NETDATA_PROMQL_OK);
                            assert(info.header.value_type == NETDATA_PROMQL_TYPE_VECTOR && info.series_count == 1 && info.annotation_count == 0);
                            assert(netdata_promql_result_series_info(result, 0, &series) == NETDATA_PROMQL_OK);
                            assert(series.label_count == 1 && series.point_count == 1);
                            assert(netdata_promql_result_label(result, 0, 0, &label) == NETDATA_PROMQL_OK);
                            assert(label.name.len == source.source.labels[1].name.len && label.value.len == source.source.labels[1].value.len);
                            assert(!memcmp(label.name.data, source.source.labels[1].name.data, (size_t)label.name.len));
                            assert(!memcmp(label.value.data, source.source.labels[1].value.data, (size_t)label.value.len));
                            assert(netdata_promql_result_point(result, 0, 0, &point) == NETDATA_PROMQL_OK);
                            assert(point.time_ms == 4000 && point.value_kind == NETDATA_PROMQL_VALUE_FLOAT_HISTOGRAM);
                            netdata_promql_float_histogram_t histogram;
                            assert(netdata_promql_result_histogram(result, 0, 0, &histogram) == NETDATA_PROMQL_OK);
                            double expected_bucket = native_expected(expression, source.width, 1.0);
                            assert(histogram.sum_bits == netdata_promql_double_bits(native_expected(expression, source.width, 5.0)));
                            assert(histogram.count_bits == netdata_promql_double_bits(native_expected(expression, source.width, source.width)));
                            assert(histogram.schema == 0 && histogram.reset_hint == 3);
                            assert(histogram.positive_spans.present && histogram.positive_spans.len == 1);
                            assert(histogram.positive_spans.data[0].offset == 0);
                            assert(histogram.positive_spans.data[0].length == source.width);
                            assert(histogram.positive_buckets.present && histogram.positive_buckets.len == source.width);
                            for (unsigned bucket = 0; bucket < source.width; bucket++)
                                assert(netdata_promql_double_bits(histogram.positive_buckets.data[bucket]) == netdata_promql_double_bits(expected_bucket));
                            assert(observed.statistics.samples.total_queryable_samples == 4 * ((176 + 8 + 8 * source.width) / 16));
                            assert(netdata_promql_result_release(result) == NETDATA_PROMQL_OK);
                        }
                        assert(netdata_promql_report_release(report) == NETDATA_PROMQL_OK);
                        if (source.source.control) assert(netdata_promql_control_release(source.source.control) == NETDATA_PROMQL_OK);
                        balanced(engine, &idle);
                        cases++;
                    }
                }
            }
        }
        assert(netdata_promql_engine_release(engine) == NETDATA_PROMQL_OK);
    }
    assert(cases == 180);
    printf("{\"native_endpoints\":\"pass\",\"cases\":%u}\n", cases);
    return 0;
}

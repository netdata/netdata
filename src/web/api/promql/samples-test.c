// SPDX-License-Identifier: GPL-3.0-or-later

#include "samples-test.h"
#include "netdata-promql.h"
#include "aclk/mqtt_websockets/mqtt_ng.h"

#define PAGE_POINTS 4
#define COUNTER_POINTS (2049 * PAGE_POINTS)

int promql_api_fixture(void);
int promql_body_fixture(void);

typedef struct {
    // Without a value, the result has no series.
    const char *name, *expression, *value;
    unsigned when, lookback;
    // With `only_ends` the setting "pin window pages" is off.
    bool absolute, only_ends;
    // A step gives a range query with two evaluations, which have the same value.
    unsigned step;
    // Checked when there are points.
    struct { uint64_t points, fetched, queryable, replayed; } reads;
} QUERY_CASE;

static bool answer_write(void *context, netdata_promql_bytes_t text, const nd_agent_poll_t *poll __maybe_unused) {
    buffer_memcat(context, text.data, text.len);
    return true;
}

static uint64_t answer_number(const char *answer, const char *key) {
    const char *found = strstr(answer, key);
    return found ? strtoull(found + strlen(key), NULL, 10) : UINT64_MAX;
}

static netdata_promql_bytes_t text_bytes(const char *text) {
    return (netdata_promql_bytes_t){(const uint8_t *)text, strlen(text)};
}

// The whole way from the URL to the JSON.
static int query_case(const QUERY_CASE *test) {
    char url[1024], expected[128];
    int64_t when = FIXTURE_BASE + test->when, before = when - test->step;
    char *query = url_encode(test->expression);
    int length = snprintfz(url, sizeof(url), "/api/v1/query?query=%s&lookback_delta=%u&stats=all%s",
                           query, test->lookback, test->absolute ? "&options=absolute" : "");
    freez(query);
    if(test->step)
        snprintfz(url + length, sizeof(url) - length, "&start=%" PRId64 "&end=%" PRId64 "&step=%u", before, when, test->step);
    else
        snprintfz(url + length, sizeof(url) - length, "&time=%" PRId64, when);
    if(!test->value)
        snprintfz(expected, sizeof(expected), "\"result\":[]");
    else if(test->step)
        snprintfz(expected, sizeof(expected), ",\"values\":[[%" PRId64 ",\"%s\"],[%" PRId64 ",\"%s\"]]}]",
                  before, test->value, when, test->value);
    else
        snprintfz(expected, sizeof(expected), ",\"value\":[%" PRId64 ",\"%s\"]}]", when, test->value);

    const bool stop = false;
    const netdata_promql_request_t request = {
        .endpoint = test->step ? NETDATA_PROMQL_ENDPOINT_QUERY_RANGE : NETDATA_PROMQL_ENDPOINT_QUERY, .method = NETDATA_PROMQL_METHOD_GET,
        .url = text_bytes(url), .host = text_bytes(localhost->machine_guid),
        .settings = {.lookback_ms = 1, .subquery_step_ms = 1, .pin_window_pages = !test->only_ends},
        .tiers = RRD_STORAGE_TIERS, .timeout_us = UINT64_MAX, .stop = &stop,
    };
    BUFFER *body = buffer_create(1024, NULL);
    const netdata_promql_response_t response = {.context = body, .write = answer_write};
    uint32_t code = netdata_promql_respond(&request, &response);
    const char *answer = buffer_tostring(body);
    const char *series = strstr(answer, "{\"metric\":");
    int errors = code != HTTP_RESP_OK || !strstr(answer, expected) || (series && strstr(series + 1, "{\"metric\":"));
    if(test->reads.points)
        // The first tier comes first.
        errors += answer_number(answer, "\"points\":") != test->reads.points ||
            answer_number(answer, "\"pinnedReplayPoints\":") != test->reads.replayed ||
            answer_number(answer, "\"samplesFetched\":") != test->reads.fetched ||
            answer_number(answer, "\"totalQueryableSamples\":") != test->reads.queryable;
    if(errors) fprintf(stderr, "query case %s: code %u, expected %s, got %s\n", test->name, code, expected, answer);
    buffer_free(body);
    printf("{\"query_case\":\"%s\",\"errors\":%d}\n", test->name, errors);
    return errors;
}

static int gauge_cadence_fixture(void) {
    RRDSET *chart = fixture_chart("cadence", "fixture.cadence", "Cadence fixture", "", 5);
    RRDDIM *gauge = rrddim_add(chart, "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    for(unsigned t = 5; t <= 30; t += 5)
        rrddim_store_metric(gauge, (FIXTURE_BASE + t) * USEC_PER_SEC, t, SN_FLAG_NOT_ANOMALOUS);
    rrddim_finalize_collection_and_check_retention(gauge);
    // (6,29] contains 10,15,20,25. The next slot at 30 must remain outside.
    // The scan delivers 10, and then the range borrows it again before 15, 20 and 25.
    const QUERY_CASE test = {"gauge-off-grid", "sum_over_time(fixture_cadence[23s])", .value = "70", 29, 30, .reads = {4, 5, 4, 1}};
    // PromQL treats a label without a value as absent.
    const QUERY_CASE units = {"empty-units", "count(fixture_cadence{netdata_units=\"\"})", .value = "1", 29, 30};
    int errors = query_case(&test) + query_case(&units);
    rrdset_free(chart);
    return errors;
}

static int checkpoint_pages_fixture(void) {
    const unsigned pages[] = {16, 17, 33, 129, 513, 2049};
    RRDSET *chart = fixture_chart("checkpoints", "fixture.checkpoints", "Checkpoint fixture", "events", 1);
    // The coarse slot 21-30 ends where the fine tier starts, and it owns that second.
    RRDDIM *coarse_fine = rrddim_add(chart, "coarse_fine", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    storage_engine_store_change_collection_frequency(coarse_fine->tiers[1].sch, 10);
    for(unsigned i = 10; i <= 30; i += 10) fixture_store(coarse_fine, 1, i, 10, 1, 10, SP_FLAG_COUNTER_SOURCE);
    for(unsigned i = 30; i <= 40; i++) fixture_store(coarse_fine, 0, i, 2, 2, 1, SP_FLAG_COUNTER_SOURCE);
    rrddim_finalize_collection_and_check_retention(coarse_fine);
    const char *names[] = {"native", "legacy", "reset_gap", "legacy_negative"};
    for(size_t d = 0; d < _countof(names); d++) {
        RRDDIM *dimension = rrddim_add(chart, names[d], NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
        const bool native = d == 0 || d == 2, reset_gap = d == 2;
        for(unsigned i = 1; i <= COUNTER_POINTS; i++) {
            const bool gap = reset_gap && i == 73, reset = gap || (reset_gap && i == 69);
            const double value = gap ? NAN : d == 3 ? -2 : 2;
            fixture_store(dimension, 0, i, value, value, gap ? 0 : 1,
                          (native ? SP_FLAG_COUNTER_SOURCE : SP_FLAG_ORDINARY_SOURCE) | (reset ? SN_FLAG_RESET : SN_FLAG_NONE));
            if(i % PAGE_POINTS == 0) storage_engine_store_flush(dimension->tiers[0].sch);
        }
        rrddim_finalize_collection_and_check_retention(dimension);
    }
    int errors = 0;
    for(unsigned d = 0; d < 2; d++) {
        for(size_t i = 0; i < _countof(pages); i++) {
            char name[96], expression[256], value[32];
            unsigned points = pages[i] * PAGE_POINTS;
            snprintfz(name, sizeof(name), "checkpoint-%s-%u", names[d], pages[i]);
            snprintfz(expression, sizeof(expression),
                      "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"%s\"}[%us])", names[d], points);
            snprintfz(value, sizeof(value), "%u", points * (points + 1));
            errors += query_case(&(QUERY_CASE){name, expression, .value = value, points, points});
        }
    }
    static const QUERY_CASE values[] = {
        {"coarse-fine", "fixture_checkpoints{netdata_dimension_id=\"coarse_fine\"}", .value = "50", 40, 40},
        {"checkpoint-short", "fixture_checkpoints{netdata_dimension_id=\"native\"}", .value = "128", 64, 64},
        {"checkpoint-long", "fixture_checkpoints{netdata_dimension_id=\"native\"}", .value = "136", 68, 68},
        // 68 increments of 2, 4 after the reset at 69, and 8123 after the one at 73: n(n+1) of each, added.
        {"checkpoint-reset-gap", "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"reset_gap\"}[8196s])", .value = "65995964",
         COUNTER_POINTS, COUNTER_POINTS},
        {"checkpoint-reset-gap-alias", "{__name__=\"fixture.checkpoints\",netdata_dimension_id=\"reset_gap\"}+"
         "fixture_checkpoints{netdata_dimension_id=\"reset_gap\"}", .value = "32492", COUNTER_POINTS, COUNTER_POINTS},
        {"checkpoint-negative", "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"legacy_negative\"}[8196s])", .value = "-67182612",
         COUNTER_POINTS, COUNTER_POINTS},
        {"checkpoint-absolute", "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"legacy_negative\"}[8196s])", .value = "67182612",
         COUNTER_POINTS, COUNTER_POINTS, .absolute = true},
    };
    for(size_t i = 0; i < _countof(values); i++) errors += query_case(&values[i]);
    rrdset_free(chart);
    return errors;
}

// A search at the ends of the clock.
static int discovery_case(const char *name, const char *bounds, unsigned expected) {
    char target[256];
    snprintfz(target, sizeof(target), "/api/v1/series?match[]=fixture_provider%s", bounds);
    char *answer = fixture_get(target);
    unsigned rows = fixture_count(answer, "\"__name__\":\"fixture_provider\"");
    int errors = rows != expected || !strstr(answer, "\"status\":\"success\"");
    if(errors) fprintf(stderr, "discovery case %s: expected %u rows, got %s\n", name, expected, answer);
    freez(answer);
    printf("{\"discovery_case\":\"%s\",\"errors\":%d,\"rows\":%u}\n", name, errors, rows);
    return errors;
}

int promql_samples_fixture(void) {
    RRDSET *chart = fixture_chart("provider", "fixture.provider", "Provider fixture", "KiB", 1);
    RRDDIM *mixed = rrddim_add(chart, "mixed", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDDIM *positive = rrddim_add(chart, "positive", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *negative = rrddim_add(chart, "negative", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *legacy = rrddim_add(chart, "legacy", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    RRDDIM *gauge = rrddim_add(chart, "gauge", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDDIM *reset_gap = rrddim_add(chart, "reset_gap", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    rrdlabels_add(chart->rrdlabels, "__name__", "chart-value", RRDLABEL_SRC_AUTO);
    rrdlabels_add(chart->rrdlabels, "netdata_units", "chart-units", RRDLABEL_SRC_AUTO);
    for(unsigned i = 1; i <= 4097; i++) {
        usec_t when = (usec_t)(FIXTURE_BASE + i) * USEC_PER_SEC;
        rrddim_set_algorithm(chart, mixed, i <= 4 ? RRD_ALGORITHM_ABSOLUTE : RRD_ALGORITHM_INCREMENTAL);
        rrddim_store_metric(mixed, when, i <= 4 ? 100 : i == 10 ? NAN : 1,
                            SN_FLAG_NOT_ANOMALOUS | (i == 12 ? SN_FLAG_RESET : SN_FLAG_NONE));
        rrddim_store_metric(positive, when, 2, SN_FLAG_NOT_ANOMALOUS | (i == 20 ? SN_FLAG_RESET : SN_FLAG_NONE));
        rrddim_store_metric(negative, when, -2, SN_FLAG_NOT_ANOMALOUS);
        fixture_store(legacy, 0, i, -2, -2, 1, SP_FLAG_ORDINARY_SOURCE);
        rrddim_store_metric(gauge, when, i >= 6 && i <= 8 ? NAN : 5, SN_FLAG_NOT_ANOMALOUS);
        if(i == 8) storage_engine_store_flush(gauge->tiers[0].sch);
        rrddim_store_metric(reset_gap, when, i == 1 ? 50 : i == 2 ? NAN : 2,
                            SN_FLAG_NOT_ANOMALOUS | (i == 2 ? SN_FLAG_RESET : SN_FLAG_NONE));
    }
    RRDDIM *collected[] = {mixed, positive, negative, legacy, gauge, reset_gap};
    for(size_t i = 0; i < _countof(collected); i++) rrddim_finalize_collection_and_check_retention(collected[i]);
    // Direct tier writers make the retained fine/coarse boundary independent of collection aggregation.
    const char *seams[] = {"seam", "seam_negative", "seam_native"};
    for(size_t d = 0; d < _countof(seams); d++) {
        RRDDIM *seam = rrddim_add(chart, seams[d], NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
        storage_engine_store_change_collection_frequency(seam->tiers[1].sch, 10);
        for(unsigned i = 1; i <= 20; i++) fixture_store(seam, 0, i, 2, 2, 1, SP_FLAG_COUNTER_SOURCE);
        for(unsigned i = 10; i <= 40; i += 10)
            fixture_store(seam, 1, i, d == 1 ? -10 : 10, d == 1 ? -1 : 1, 10, d == 2 ? SP_FLAG_COUNTER_SOURCE : SP_FLAG_ORDINARY_SOURCE);
        rrddim_finalize_collection_and_check_retention(seam);
    }
    static const QUERY_CASE cases[] = {
        {"legacy-start", "{__name__=\"fixture.provider\",netdata_dimension_id=\"mixed\"}", .value = "403.00000000000006", 7, 30},
        {"anchored-start", "fixture_provider{netdata_dimension_id=\"mixed\"}", .value = "3", 7, 1},
        {"gap-prefix", "fixture_provider{netdata_dimension_id=\"mixed\"}", .value = "6", 11, 1},
        {"reset-gap-prefix", "fixture_provider{netdata_dimension_id=\"reset_gap\"}", .value = "2", 3, 1},
        {"alias-common-basis", "{__name__=\"fixture.provider\",netdata_dimension_id=\"mixed\"}+fixture_provider{netdata_dimension_id=\"mixed\"}", .value = "806.0000000000001", 7, 30},
        {"aliases-logical", "sum({__name__=~\"fixture[._]provider\",netdata_dimension_id=\"positive\"})", .value = "16", 4, 30},
        {"empty-grid", "fixture_provider{netdata_dimension_id=\"mixed\"}", .value = NULL, 10, 30},
        {"reset", "fixture_provider{netdata_dimension_id=\"mixed\"}", .value = "1", 12, 30},
        {"positive-counter", "fixture_provider{netdata_dimension_id=\"negative\"}", .value = "8", 4, 30},
        {"legacy-negative", "fixture_provider{netdata_dimension_id=\"legacy\"}", .value = "-8", 4, 30},
        {"legacy-absolute", "fixture_provider{netdata_dimension_id=\"legacy\"}", .value = "8", 4, 30, .absolute = true},
        // Ticks 4 and 5 each admit four positions from seconds 1-5, and nothing is replayed.
        {"average-overlap", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "5", 5, 30, .step = 1, .reads = {5, 5, 8, 0}},
        {"average-overlap-anchor", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "5", 5, 30, .only_ends = true, .step = 1, .reads = {5, 5, 8, 0}},
        {"rate-overlap", "rate(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "0", 5, 30, .step = 1, .reads = {5, 5, 8, 0}},
        // The instant scan borrows its first point again from (0s, 4s].
        {"average-forward", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "5", 4, 30, .reads = {4, 5, 4, 1}},
        // Gauge seconds 6-8 are empty. The disjoint ticks read 1-8, the overlapping ticks 5-9.
        // Only the marker at the exact endpoint 8 crosses the cursor. Counter second 2 resets
        // in a hole, so the two minima of [50, _, 2, 4] and [_, 2, 4, 6] must both be 2.
        {"average-sparse", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "5", 8, 30, .step = 4, .reads = {8, 6, 5, 0}},
        {"average-sparse-overlap", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "5", 9, 30, .only_ends = true, .step = 1, .reads = {5, 3, 2, 0}},
        {"minimum-sparse-reset", "min_over_time(fixture_provider{netdata_dimension_id=\"reset_gap\"}[4s])", .value = "2", 5, 30, .step = 1, .reads = {5, 4, 6, 0}},
        {"stale-selector", "fixture_provider{netdata_dimension_id=\"gauge\"}", .value = NULL, 7, 30},
        // Look up 5.5s and 6.5s. The marker at 6s ends lookback before the latter lookup.
        {"before-stale", "fixture_provider{netdata_dimension_id=\"gauge\"} offset 500ms", .value = "5", 6, 30},
        {"after-stale", "fixture_provider{netdata_dimension_id=\"gauge\"} offset 500ms", .value = NULL, 7, 30},
        {"timestamp-before-stale", "timestamp(fixture_provider{netdata_dimension_id=\"gauge\"} offset 500ms)", .value = "1700002805", 6, 30},
        {"timestamp-after-stale", "timestamp(fixture_provider{netdata_dimension_id=\"gauge\"} offset 500ms)", .value = NULL, 7, 30},
        // The lookup is at 5s and the range of the first selector is (2s, 4s], inside the bounds of the query.
        {"timestamp-own-range", "timestamp(fixture_provider{netdata_dimension_id=\"gauge\"} @ 1700002805 offset 1s)+0*fixture_provider{netdata_dimension_id=\"gauge\"}", .value = "1700002804", 5, 2},
        // Two selectors of one legacy counter with ranges of their own, 10s apart, reconstruct from one basis.
        {"ranges-common-basis", "fixture_provider{netdata_dimension_id=\"legacy\"}-fixture_provider{netdata_dimension_id=\"legacy\"} offset 10s", .value = "-20", 20, 1},
        // The two windows share a cursor. It starts after the first sample of the counter and is read twice.
        // A legacy counter starts at the first point of the query, here second 5: -2, -4, -6, -8.
        {"legacy-window", "sum_over_time(fixture_provider{netdata_dimension_id=\"legacy\"}[4s])", .value = "-20", 8, 30},
        {"two-windows", "sum_over_time(fixture_provider{netdata_dimension_id=\"legacy\"}[2s])+sum_over_time(fixture_provider{netdata_dimension_id=\"legacy\"}[4s])", .value = "-34", 8, 30},
        {"two-windows-anchor", "sum_over_time(fixture_provider{netdata_dimension_id=\"negative\"}[4s])+sum_over_time(fixture_provider{netdata_dimension_id=\"negative\"}[2s])", .value = "82", 8, 30, .only_ends = true},
        {"two-windows-seam", "sum_over_time(fixture_provider{netdata_dimension_id=\"seam\"}[15s])+sum_over_time(fixture_provider{netdata_dimension_id=\"seam\"}[25s])", .value = "400", 40, 50},
        // (3s, 8s] still contains two live fives. Its last three seconds contain no live samples.
        {"last-across-stale", "last_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[5s])", .value = "5", 8, 30},
        {"timestamp-of-last", "timestamp(last_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[5s]))", .value = "1700002808", 8, 30},
        {"present-across-stale", "present_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[5s])", .value = "1", 8, 30},
        {"count-across-stale", "count_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[5s])", .value = "2", 8, 30},
        {"present-only-stale", "present_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[3s])", .value = NULL, 8, 30},
        {"count-only-stale", "count_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[3s])", .value = NULL, 8, 30},
        // The live sequence 50, 2, 4 spans the hole at 2s. Only 50 to 2 is a reset.
        {"changes-across-stale", "changes(fixture_provider{netdata_dimension_id=\"reset_gap\"}[4s])", .value = "2", 4, 30},
        {"resets-across-stale", "resets(fixture_provider{netdata_dimension_id=\"reset_gap\"}[4s])", .value = "1", 4, 30},
        {"gauge", "fixture_provider{netdata_dimension_id=\"gauge\"}", .value = "5", 4, 30},
        {"fine-coarse-fine", "fixture_provider{netdata_dimension_id=\"seam\"}", .value = "40", 20, 30},
        {"fine-coarse-first", "fixture_provider{netdata_dimension_id=\"seam\"}", .value = "50", 30, 40},
        {"fine-coarse-last", "fixture_provider{netdata_dimension_id=\"seam\"}", .value = "60", 40, 50},
        {"fine-coarse-negative", "fixture_provider{netdata_dimension_id=\"seam_negative\"}", .value = "20", 40, 50},
        {"fine-coarse-absolute", "fixture_provider{netdata_dimension_id=\"seam_negative\"}", .value = "60", 40, 50, .absolute = true},
        {"fine-coarse-native", "fixture_provider{netdata_dimension_id=\"seam_native\"}", .value = "60", 40, 50},
        {"fine-coarse-alias", "{__name__=\"fixture.provider\",netdata_dimension_id=\"seam\"}+fixture_provider{netdata_dimension_id=\"seam\"}", .value = "120", 40, 50},
        {"fine-coarse-replay", "sum_over_time(fixture_provider{netdata_dimension_id=\"seam\"}[40s])", .value = "530", 40, 50},
        // The middle two of the 22 live counter values 2, 4, ..., 40, 50, 60 are 22 and 24.
        {"fine-coarse-anchor-window", "quantile_over_time(.5,fixture_provider{netdata_dimension_id=\"seam\"}[40s])", .value = "23", 40, 50, .only_ends = true},
        {"reserved-chart-labels", "fixture_provider{netdata_dimension_id=\"gauge\",netdata_chart_label___name__=\"chart-value\",netdata_units=\"KiB\",netdata_chart_label_netdata_units=\"chart-units\"}", .value = "5", 4, 30},
        {"backed-quantile", "quantile_over_time(.5, fixture_provider{netdata_dimension_id=\"positive\"}[4096s])", .value = "4061", 4097, 30},
    };
    int errors = promql_metadata_reference_fixture(chart);
    for(size_t i = 0; i < _countof(cases); i++) errors += query_case(&cases[i]);
    // Nine dimensions.
    errors += discovery_case("negative", "&start=-2&end=-1", 0);
    errors += discovery_case("reversed", "&start=1700002802&end=1700002801", 0);
    errors += discovery_case("between-seconds", "&start=1700002801.001&end=1700002801.999", 0);
    errors += discovery_case("zero", "&start=0&end=0", 0);
    errors += discovery_case("positive-wide", "&start=0.001", 9);
    errors += discovery_case("full-clock", "", 9);
    errors += discovery_case("future-wide", "&start=9000000000000", 0);
    errors += gauge_cadence_fixture();
    errors += checkpoint_pages_fixture();
    errors += promql_body_fixture();
    errors += mqtt_ng_source_unittest();
    // Last, because it ends with the shutdown of the operations.
    errors += promql_api_fixture();
    rrdset_free(chart);
    return errors;
}

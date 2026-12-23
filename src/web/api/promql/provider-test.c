// SPDX-License-Identifier: GPL-3.0-or-later

#include "provider-test.h"
#include "aclk/mqtt_websockets/mqtt_ng.h"

#define STALE_BITS UINT64_C(0x7ff0000000000002)
#define CHECKPOINT_PAGE_POINTS 4
#define CHECKPOINT_POINTS (2049 * CHECKPOINT_PAGE_POINTS)

int promql_api_fixture(void);
int promql_body_fixture(void);

typedef struct {
    // Without a value, the result has no series.
    const char *name, *expression, *value;
    unsigned when, lookback;
    bool absolute, anchor_pins;
    // A step gives a range query with two evaluations, which have the same value.
    unsigned step;
    // Checked when there are points.
    struct { uint64_t points, fetched, queryable, replayed; } reads;
} PROVIDER_CASE;

static bool answer_write(void *context, netdata_promql_bytes_t text, uint64_t timeout_us __maybe_unused) {
    buffer_memcat(context, text.data, text.len);
    return true;
}

static uint64_t answer_number(const char *answer, const char *key) {
    const char *found = strstr(answer, key);
    return found ? strtoull(found + strlen(key), NULL, 10) : UINT64_MAX;
}

// The whole way from the URL to the JSON, with the reader's own counts next to it.
static int provider_case(const PROVIDER_CASE *test) {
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
    netdata_promql_request_t request = {
        .endpoint = test->step ? NETDATA_PROMQL_ENDPOINT_QUERY_RANGE : NETDATA_PROMQL_ENDPOINT_QUERY, .method = NETDATA_PROMQL_METHOD_GET,
        .url = promql_bytes(url), .settings = {.lookback_ms = 1, .subquery_step_ms = 1},
        .tiers = RRD_STORAGE_TIERS, .timeout_us = UINT64_MAX, .stop = &stop,
    };
    PROMQL_PROVIDER provider = {.host = localhost->machine_guid, .anchor_pins = test->anchor_pins, .frame = {.stop = &stop}};
    netdata_promql_reader_t reader = promql_provider(&provider);
    BUFFER *body = buffer_create(1024, NULL);
    netdata_promql_response_t response = {.context = body, .write = answer_write};
    uint32_t code = netdata_promql_respond(&request, &reader, &response);
    const char *answer = buffer_tostring(body);
    const char *series = strstr(answer, "{\"metric\":");
    int errors = code != HTTP_RESP_OK || !strstr(answer, expected) || (series && strstr(series + 1, "{\"metric\":"));
    const netdata_promql_usage_t *usage = &provider.usage;
    if(test->reads.points)
        errors += usage->points[0] != test->reads.points || usage->selection.replay_points != test->reads.replayed ||
            answer_number(answer, "\"samplesFetched\":") != test->reads.fetched ||
            answer_number(answer, "\"totalQueryableSamples\":") != test->reads.queryable;
    if(errors) fprintf(stderr, "provider case %s: code %u, expected %s, got %s\n", test->name, code, expected, answer);
    buffer_free(body);
    printf("{\"provider_case\":\"%s\",\"errors\":%d,\"cursor_points\":%" PRIu64 ",\"provider_folds\":%" PRIu64 "}\n",
           test->name, errors, usage->points[0], usage->reconstruction_points);
    return errors;
}

typedef enum { RISING, FALLING, RESET_GAP, CONSTANT } SHAPE;

// Every stored increment is 2. RESET_GAP restarts at 69 and in the empty slot 73.
static uint64_t shape_bits(SHAPE shape, unsigned tick) {
    if(shape == RESET_GAP && tick == 73) return STALE_BITS;
    unsigned increments = shape == CONSTANT ? 1 : shape != RESET_GAP || tick < 69 ? tick : tick < 73 ? tick - 68 : tick - 73;
    double value = (shape == FALLING ? -2.0 : 2.0) * increments;
    uint64_t bits;
    memcpy(&bits, &value, sizeof(bits));
    return bits;
}

typedef struct {
    const struct checkpoint_case *test;
    FIXTURE_READER fixture;
    const netdata_promql_reader_t *reader;
    netdata_promql_series_t series;
} CHECKPOINT;

typedef struct checkpoint_case {
    const char *name;
    int (*run)(CHECKPOINT *);
    const char *dimension;
    SHAPE shape;
    bool absolute, anchor_pins;
    // The series starts with a native page, which stores its counter.
    bool anchored;
} CHECKPOINT_CASE;

static netdata_promql_series_t open_series(FIXTURE_READER *fixture, const char *name, const char *dimension) {
    const netdata_promql_matcher_t matcher = fixture_matcher("__name__", "fixture_checkpoints");
    void *selection = fixture_select(fixture, &matcher, 1);
    netdata_promql_series_t series;
    for(;;) {
        if(fixture->reader.selection_next(selection, &series) != NETDATA_PROMQL_STATUS_OK)
            fatal("PromQL fixture: no series %s of %s", name, dimension);
        if(fixture_label_is(&series, "__name__", name) && fixture_label_is(&series, "netdata_dimension_id", dimension)) break;
        fixture->reader.series_close(series.handle);
    }
    fixture->reader.selection_close(selection);
    return series;
}

static void *open_cursor(const netdata_promql_reader_t *reader, netdata_promql_series_t series, int64_t start_ms, int64_t end_ms) {
    void *cursor = NULL;
    if(reader->cursor_open(series.handle, (netdata_promql_bounds_t){start_ms, end_ms}, &cursor) != NETDATA_PROMQL_STATUS_OK)
        fatal("PromQL fixture: cannot open a cursor");
    return cursor;
}

static void *checkpoint_cursor(CHECKPOINT *c, unsigned first) {
    return open_cursor(c->reader, c->series, fixture_ms(first), fixture_ms(CHECKPOINT_POINTS));
}

static int expect_status(netdata_promql_status_t status, netdata_promql_status_t expected, const char *what) {
    if(status != expected) fprintf(stderr, "%s: status %u, expected %u\n", what, status, expected);
    return status != expected;
}

// Every slot from first to last, from the cursor or from its open window.
static int expect_points(const netdata_promql_reader_t *reader, void *cursor, bool window, SHAPE shape, unsigned first, unsigned last) {
    for(unsigned tick = first; tick <= last; tick++) {
        netdata_promql_sample_t sample = {0};
        netdata_promql_status_t status = window ? reader->cursor_window_next(cursor, fixture_ms(last), &sample) :
                                                  reader->cursor_next(cursor, fixture_ms(last), NULL, &sample);
        if(status == NETDATA_PROMQL_STATUS_OK && sample.time_ms == fixture_ms(tick) && sample.value_bits == shape_bits(shape, tick)) continue;
        fprintf(stderr, "%s %u of %u-%u: status %u, time %" PRId64 ", bits %" PRIx64 "\n",
                window ? "window" : "cursor", tick, first, last, status, sample.time_ms, sample.value_bits);
        return 1;
    }
    return 0;
}

static int expect_next(const netdata_promql_reader_t *reader, void *cursor, int64_t until_ms, netdata_promql_status_t expected) {
    netdata_promql_sample_t sample;
    return expect_status(reader->cursor_next(cursor, until_ms, NULL, &sample), expected, "cursor_next");
}

static int expect_window_end(const netdata_promql_reader_t *reader, void *cursor, int64_t until_ms) {
    netdata_promql_sample_t sample;
    return expect_status(reader->cursor_window_next(cursor, until_ms, &sample), NETDATA_PROMQL_STATUS_END, "cursor_window_next");
}

static int expect_release(const netdata_promql_reader_t *reader, void *cursor, int64_t from_ms) {
    return expect_status(reader->cursor_release(cursor, from_ms), NETDATA_PROMQL_STATUS_OK, "cursor_release");
}

static int expect_window(const netdata_promql_reader_t *reader, void *cursor, int64_t first_ms, netdata_promql_status_t expected) {
    return expect_status(reader->cursor_window(cursor, first_ms), expected, "cursor_window");
}

static const PROMQL_PHYSICAL *physical_of(netdata_promql_series_t series) {
    return ((const PROMQL_SERIES *)series.handle)->physical;
}

static int expect_basis(const CHECKPOINT *c) {
    const PROMQL_PHYSICAL *physical = physical_of(c->series);
    return !physical->basis_selected || physical->anchored != c->test->anchored;
}

static int fresh_positions(CHECKPOINT *c) {
    void *cursor = checkpoint_cursor(c, 1);
    int errors = expect_points(c->reader, cursor, false, RISING, 1, CHECKPOINT_POINTS);
    errors += expect_next(c->reader, cursor, fixture_ms(CHECKPOINT_POINTS), NETDATA_PROMQL_STATUS_END);
    c->reader->cursor_close(cursor);
    const unsigned targets[] = {1, CHECKPOINT_POINTS / 2 + 1, 33, CHECKPOINT_POINTS - 3, 17};
    for(size_t i = 0; i < _countof(targets); i++) {
        cursor = checkpoint_cursor(c, targets[i]);
        errors += expect_points(c->reader, cursor, false, RISING, targets[i], targets[i]);
        c->reader->cursor_close(cursor);
    }
    return errors;
}

static int second_series(CHECKPOINT *c, const char *name, const char *dimension, bool shared) {
    void *cursor = checkpoint_cursor(c, 1);
    int errors = expect_points(c->reader, cursor, false, RISING, 1, CHECKPOINT_POINTS);
    netdata_promql_series_t other = open_series(&c->fixture, name, dimension);
    errors += (physical_of(other) == physical_of(c->series)) != shared;
    void *second = open_cursor(c->reader, other, fixture_ms(1), fixture_ms(CHECKPOINT_POINTS));
    errors += expect_points(c->reader, second, false, RISING, 1, CHECKPOINT_POINTS);
    c->reader->cursor_close(second);
    c->reader->cursor_close(cursor);
    c->reader->series_close(other.handle);
    return errors;
}

static int alias_basis(CHECKPOINT *c) {
    return second_series(c, "fixture.checkpoints", c->test->dimension, true);
}

static int two_metrics(CHECKPOINT *c) {
    return second_series(c, "fixture_checkpoints", "legacy", false);
}

// The skipped part, with its reset and gap, still counts for the values after it.
static int cold_seek(CHECKPOINT *c) {
    const unsigned target = CHECKPOINT_POINTS / 2 + 1;
    void *cursor = checkpoint_cursor(c, 1);
    int errors = expect_points(c->reader, cursor, false, c->test->shape, 1, 1024);
    errors += expect_release(c->reader, cursor, fixture_ms(target));
    errors += expect_points(c->reader, cursor, false, c->test->shape, target, target + 1);
    const netdata_promql_usage_t *usage = &c->fixture.provider.usage;
    errors += usage->reconstruction_points < target || usage->points[0] < usage->reconstruction_points;
    c->reader->cursor_close(cursor);
    return errors;
}

// A later cursor keeps the origin of the query, also through the other name of the metric.
static int late_open(CHECKPOINT *c) {
    const unsigned target = CHECKPOINT_POINTS / 2 + 1;
    const int64_t start_ms = fixture_ms(target) - 999, end_ms = fixture_ms(CHECKPOINT_POINTS);
    void *cursor = open_cursor(c->reader, c->series, start_ms, end_ms);
    int errors = expect_points(c->reader, cursor, false, c->test->shape, target, target) + expect_basis(c);
    netdata_promql_series_t alias = open_series(&c->fixture, "fixture.checkpoints", c->test->dimension);
    errors += physical_of(alias) != physical_of(c->series);
    void *second = open_cursor(c->reader, alias, start_ms, end_ms);
    errors += expect_points(c->reader, second, false, c->test->shape, target, target) + expect_basis(c);
    c->reader->cursor_close(second);
    c->reader->cursor_close(cursor);
    c->reader->series_close(alias.handle);
    return errors;
}

// Releases to each target, and reads from there to the end of its page.
static int recent(CHECKPOINT *c) {
    static const unsigned ordinary[] = {2, 3, 4, 1, 2, 4, 17, 18, 19, 16};
    static const unsigned resets[] = {2, 3, 4, 70, 71, 72, 74, 75, 76, 73, 69, 70};
    const bool reset_gap = c->test->shape == RESET_GAP;
    const unsigned *targets = reset_gap ? resets : ordinary;
    const size_t count = reset_gap ? _countof(resets) : _countof(ordinary);
    int errors = 0;
    for(size_t i = 0; i < count; i++) {
        const unsigned target = targets[i];
        const int64_t when = fixture_ms(target);
        // The three cursors so far each reconstructed only the first page.
        if(i == 3) errors += c->fixture.provider.usage.reconstruction_points != 3 * CHECKPOINT_PAGE_POINTS;
        void *cursor = checkpoint_cursor(c, 1);
        errors += expect_release(c->reader, cursor, when);
        const bool page_start = target == (reset_gap ? 73 : 17);
        if(page_start) {
            // The release leaves the point at its bound unread, even on a page that the cursor holds.
            errors += expect_window(c->reader, cursor, when, NETDATA_PROMQL_STATUS_OK);
            errors += expect_window_end(c->reader, cursor, when - 1) + expect_window_end(c->reader, cursor, when);
        }
        const unsigned page_end = (target + CHECKPOINT_PAGE_POINTS - 1) / CHECKPOINT_PAGE_POINTS * CHECKPOINT_PAGE_POINTS;
        errors += expect_points(c->reader, cursor, false, c->test->shape, target, page_end);
        if(page_start)
            errors += expect_window(c->reader, cursor, when, NETDATA_PROMQL_STATUS_OK) +
                expect_points(c->reader, cursor, true, c->test->shape, target, target);
        errors += expect_basis(c);
        c->reader->cursor_close(cursor);
    }
    return errors;
}

static int interleaved(CHECKPOINT *c) {
    void *cursor = checkpoint_cursor(c, 2);
    int errors = expect_release(c->reader, cursor, fixture_ms(2)) + expect_points(c->reader, cursor, false, RISING, 2, 2);
    c->reader->cursor_close(cursor);
    cursor = checkpoint_cursor(c, 3);
    errors += expect_release(c->reader, cursor, fixture_ms(3));
    void *second = checkpoint_cursor(c, 3);
    errors += expect_release(c->reader, second, fixture_ms(3));
    errors += expect_points(c->reader, second, false, RISING, 3, 4) + expect_points(c->reader, cursor, false, RISING, 3, 4);
    errors += c->fixture.provider.usage.reconstruction_points != 10;
    c->reader->cursor_close(second);
    c->reader->cursor_close(cursor);
    return errors;
}

// The stop flag is polled when a page loads, so the rest of a loaded page stays readable.
static int cancel_preserves_prefix(CHECKPOINT *c) {
    void *cursor = checkpoint_cursor(c, 2);
    int errors = expect_release(c->reader, cursor, fixture_ms(2)) + expect_points(c->reader, cursor, false, RISING, 2, 2);
    __atomic_store_n(&c->fixture.stop, true, __ATOMIC_RELAXED);
    for(unsigned tick = 3; tick <= 4; tick++)
        errors += expect_release(c->reader, cursor, fixture_ms(tick - 1) + 1) +
            expect_points(c->reader, cursor, false, RISING, tick, tick);
    // This lets the page go and does not try to load the next one.
    errors += expect_release(c->reader, cursor, fixture_ms(4) + 1);
    for(unsigned i = 0; i < 2; i++)
        errors += expect_next(c->reader, cursor, fixture_ms(CHECKPOINT_POINTS), NETDATA_PROMQL_STATUS_CANCELLED);
    c->reader->cursor_close(cursor);
    return errors;
}

// Tier 1 has the slots 10, 20, 30, and a damaged one at 40.
static int partial_failure(CHECKPOINT *c) {
    void *cursor = open_cursor(c->reader, c->series, fixture_ms(20), fixture_ms(20));
    int errors = expect_release(c->reader, cursor, fixture_ms(20)) + expect_release(c->reader, cursor, fixture_ms(19));
    errors += expect_points(c->reader, cursor, false, RISING, 20, 20);
    errors += expect_next(c->reader, cursor, fixture_ms(20), NETDATA_PROMQL_STATUS_END);
    void *second = checkpoint_cursor(c, 1);
    errors += expect_release(c->reader, second, fixture_ms(30));
    const uint64_t *folds = &c->fixture.provider.usage.reconstruction_points, before = *folds;
    errors += expect_points(c->reader, second, false, RISING, 30, 30);
    for(unsigned i = 0; i < 2; i++) {
        errors += expect_next(c->reader, second, fixture_ms(CHECKPOINT_POINTS), NETDATA_PROMQL_STATUS_FAILED);
        errors += !c->reader->failure(c->reader->context).len;
        // A native page starts from its stored counter, a legacy one needs the slot before. Slot 40 adds no fold.
        errors += *folds - before != (c->test->anchored ? 1 : 2);
    }
    c->reader->cursor_close(second);
    c->reader->cursor_close(cursor);
    return errors;
}

static int release_after_replay(CHECKPOINT *c, unsigned from, unsigned end) {
    void *cursor = checkpoint_cursor(c, 1);
    int errors = expect_points(c->reader, cursor, false, RISING, 1, 6);
    errors += expect_window(c->reader, cursor, fixture_ms(1), NETDATA_PROMQL_STATUS_OK);
    errors += expect_points(c->reader, cursor, true, RISING, 1, 1);
    // Equal and earlier releases change neither the place of the replay nor the lower bound.
    errors += expect_release(c->reader, cursor, fixture_ms(1)) + expect_release(c->reader, cursor, fixture_ms(0));
    errors += expect_points(c->reader, cursor, true, RISING, 2, 6) + expect_window_end(c->reader, cursor, fixture_ms(6));
    errors += expect_release(c->reader, cursor, fixture_ms(from));
    if(end > 6) errors += expect_points(c->reader, cursor, false, RISING, from, end);
    errors += expect_window(c->reader, cursor, fixture_ms(from), NETDATA_PROMQL_STATUS_OK);
    errors += expect_points(c->reader, cursor, true, RISING, from, end) + expect_window_end(c->reader, cursor, fixture_ms(end));
    errors += expect_points(c->reader, cursor, false, RISING, end + 1, end + 1);
    c->reader->cursor_close(cursor);
    return errors;
}

static int release_inside_window(CHECKPOINT *c) {
    return release_after_replay(c, 3, 6);
}

static int release_to_next_page(CHECKPOINT *c) {
    return release_after_replay(c, 7, 12);
}

// The cache evicts a clean page only when nobody else holds it.
static bool page_evicted(METRIC *metric, time_t first) {
    PGC_PAGE *page = pgc_page_get_and_acquire(main_cache, mrg_metric_section(main_mrg, metric),
                                              mrg_metric_id(main_mrg, metric), first, PGC_SEARCH_EXACT);
    return page && pgc_page_to_clean_evict_or_release(main_cache, page);
}

static int immediate_release(CHECKPOINT *c) {
    void *cursor = checkpoint_cursor(c, 1);
    int errors = 0;
    for(unsigned tick = 1; tick <= 4; tick++) {
        errors += expect_points(c->reader, cursor, false, RISING, tick, tick);
        if(tick == 3)
            errors += expect_window(c->reader, cursor, fixture_ms(2), NETDATA_PROMQL_STATUS_FAILED) +
                expect_window(c->reader, cursor, fixture_ms(2) + 1, NETDATA_PROMQL_STATUS_OK) +
                expect_points(c->reader, cursor, true, RISING, 3, 3);
        errors += expect_release(c->reader, cursor, fixture_ms(tick) + 1);
        // The fourth release lets the first page go and does not open the next one.
        errors += c->fixture.provider.usage.pages[0] != 1 ||
            page_evicted(physical_of(c->series)->metrics[0], FIXTURE_BASE + 1) != (tick == 4);
    }
    errors += expect_points(c->reader, cursor, false, RISING, 5, 5);
    c->reader->cursor_close(cursor);
    return errors;
}

// One call reads and releases. A page has four slots, and slot 73, the first of its page, has a stale marker.
static int release_while_reading(CHECKPOINT *c) {
    void *cursor = checkpoint_cursor(c, 1);
    int64_t released = 0;
    int errors = 0;
    for(unsigned tick = 1; tick <= 74; tick++) {
        if(tick == 73) continue;
        netdata_promql_sample_t sample = {0};
        const int64_t when = fixture_ms(tick);
        errors += expect_status(c->reader->cursor_next(cursor, when, &released, &sample), NETDATA_PROMQL_STATUS_OK, "cursor_next") ||
            sample.time_ms != when || sample.value_bits != shape_bits(RESET_GAP, tick) || released > when;
        if(tick == 3)
            // Slot 3 is gone, and an empty window does not take slot 4.
            errors += released != when || expect_window(c->reader, cursor, when, NETDATA_PROMQL_STATUS_FAILED) ||
                expect_window(c->reader, cursor, when + 1, NETDATA_PROMQL_STATUS_OK) ||
                expect_window_end(c->reader, cursor, fixture_ms(4));
        if(tick == 8)
            // The last slot of a page stays, on the basis that the release of slot 7 saved.
            errors += released != fixture_ms(7) || expect_window(c->reader, cursor, released + 1, NETDATA_PROMQL_STATUS_OK) ||
                expect_points(c->reader, cursor, true, RESET_GAP, 8, 8);
        if(tick == 74) errors += released < fixture_ms(73);
        if(released != when) errors += expect_release(c->reader, cursor, when + 1);
    }
    c->reader->cursor_close(cursor);
    return errors;
}

static int checkpoint_cases(void) {
    static const CHECKPOINT_CASE tests[] = {
        {"native-fresh-positions", .run = fresh_positions, "native"},
        {"legacy-fresh-positions", .run = fresh_positions, "legacy"},
        {"alias-basis", .run = alias_basis, "native"},
        {"two-metrics-one-provider", .run = two_metrics, "native"},
        {"native-cold-seek", .run = cold_seek, "native"},
        {"legacy-cold-seek", .run = cold_seek, "legacy"},
        {"reset-gap-cold-seek", .run = cold_seek, "reset_gap", RESET_GAP},
        {"native-late-open", .run = late_open, "native", .anchored = true},
        {"legacy-late-open", .run = late_open, "legacy"},
        {"reset-gap-late-open", .run = late_open, "reset_gap", RESET_GAP, .anchored = true},
        {"mixed-late-open", .run = late_open, "mixed"},
        {"adjacent-fresh-cursors", .run = recent, "native", .anchored = true},
        {"recent-legacy", .run = recent, "legacy"},
        {"recent-negative", .run = recent, "legacy_negative", FALLING},
        {"recent-absolute", .run = recent, "legacy_negative", .absolute = true},
        {"recent-mixed", .run = recent, "mixed"},
        {"recent-reset-gap", .run = recent, "reset_gap", RESET_GAP, .anchored = true},
        {"interleaved-fresh-cursors", .run = interleaved, "native"},
        {"recent-cancel-preserves-prefix", .run = cancel_preserves_prefix, "native"},
        {"recent-partial-native-failure", .run = partial_failure, "partial_native", .anchored = true},
        {"recent-partial-legacy-failure", .run = partial_failure, "partial_legacy"},
        {"release-inside-replayed-window", .run = release_inside_window, "native"},
        {"release-to-adjacent-page", .run = release_to_next_page, "native"},
        {"immediate-release-retained", .run = immediate_release, "native"},
        {"immediate-release-anchors", .run = immediate_release, "native", .anchor_pins = true},
        {"release-while-reading-retained", .run = release_while_reading, "reset_gap"},
        {"release-while-reading-anchors", .run = release_while_reading, "reset_gap", .anchor_pins = true},
    };
    int total = 0;
    for(size_t i = 0; i < _countof(tests); i++) {
        CHECKPOINT c = {.test = &tests[i], .fixture.provider.anchor_pins = tests[i].anchor_pins};
        c.reader = &c.fixture.reader;
        fixture_open(&c.fixture, (netdata_promql_read_t){
            .bounds = {fixture_ms(1), fixture_ms(CHECKPOINT_POINTS)}, .absolute = tests[i].absolute});
        c.series = open_series(&c.fixture, "fixture_checkpoints", tests[i].dimension);
        int errors = tests[i].run(&c);
        c.reader->series_close(c.series.handle);
        c.reader->close(c.reader->context);
        const netdata_promql_usage_t *usage = &c.fixture.provider.usage;
        printf("{\"checkpoint_callback\":\"%s\",\"errors\":%d,\"storage_points\":%" PRIu64 ",\"provider_folds\":%" PRIu64 "}\n",
               tests[i].name, errors, usage->points[0], usage->reconstruction_points);
        total += errors;
    }
    return total;
}

static int prefix_cost_case(const char *dimension, bool gauge) {
    const SHAPE shape = gauge ? CONSTANT : RISING;
    FIXTURE_READER fixture = {0};
    const netdata_promql_reader_t *reader = &fixture.reader;
    const netdata_promql_usage_t *usage = &fixture.provider.usage;
    fixture_open(&fixture, (netdata_promql_read_t){.bounds = {fixture_ms(1), fixture_ms(256)}, .count_selection = true});
    netdata_promql_series_t series = open_series(&fixture, "fixture_checkpoints", dimension);
    int errors = 0;
    for(unsigned target = 1; target < 256; target++) {
        void *cursor = open_cursor(reader, series, fixture_ms(target), fixture_ms(target + 1));
        errors += expect_points(reader, cursor, false, shape, target, target + 1);
        errors += expect_next(reader, cursor, fixture_ms(target + 1), NETDATA_PROMQL_STATUS_END);
        reader->cursor_close(cursor);
    }
    // The 255 counter cursors share the origin of the query at second 1, so they fold 2 + 3 + ... + 256 positions.
    const uint64_t points = usage->points[0], folds = usage->reconstruction_points;
    errors += points != (gauge ? 510 : 256 * 257 / 2 - 1) || folds != (gauge ? 0 : points);
    void *cursor = open_cursor(reader, series, fixture_ms(1), fixture_ms(256));
    if(gauge) {
        errors += expect_points(reader, cursor, false, shape, 1, 8);
        // Slots 6 and 7 were visited, so the release to 7 must not read slots 1-6 again.
        const uint64_t replayed = usage->selection.replay_points;
        errors += expect_release(reader, cursor, fixture_ms(7)) || usage->selection.replay_points != replayed;
        errors += expect_window(reader, cursor, fixture_ms(7), NETDATA_PROMQL_STATUS_OK);
        errors += expect_points(reader, cursor, true, shape, 7, 8);
        reader->cursor_close(cursor);
    }
    else {
        // Stop between two slots, then close at the exact end without asking for more.
        errors += expect_points(reader, cursor, false, shape, 1, 127);
        errors += expect_next(reader, cursor, fixture_ms(127) + 500, NETDATA_PROMQL_STATUS_BEFORE_NEXT);
        errors += usage->points[0] - points != 127 || usage->reconstruction_points - folds != 127;
        errors += expect_points(reader, cursor, false, shape, 128, 256);
        reader->cursor_close(cursor);
        errors += usage->points[0] - points != 256 || usage->reconstruction_points - folds != 256;
    }
    reader->series_close(series.handle);
    reader->close(reader->context);
    if(!strcmp(dimension, "cost_native")) {
        // A query that starts at second 127 needs the 126 increments before it once.
        fixture = (FIXTURE_READER){0};
        fixture_open(&fixture, (netdata_promql_read_t){.bounds = {fixture_ms(127), fixture_ms(128)}, .count_selection = true});
        series = open_series(&fixture, "fixture_checkpoints", dimension);
        cursor = open_cursor(reader, series, fixture_ms(127), fixture_ms(128));
        errors += expect_points(reader, cursor, false, shape, 127, 128);
        reader->cursor_close(cursor);
        errors += usage->selection.counter_prefix != 126 || usage->points[0] != 2;
        reader->series_close(series.handle);
        reader->close(reader->context);
    }
    printf("{\"prefix_cost\":\"%s\",\"errors\":%d,\"storage_points\":%" PRIu64 ",\"provider_folds\":%" PRIu64 "}\n",
           dimension, errors, points, folds);
    return errors;
}

static int prefix_cost_fixture(RRDSET *chart) {
    const char *names[] = {"cost_native", "cost_legacy", "cost_gauge"};
    int errors = 0;
    for(unsigned kind = 0; kind < 3; kind++) {
        const bool gauge = kind == 2;
        RRDDIM *metric = rrddim_add(chart, names[kind], NULL, 1, 1, gauge ? RRD_ALGORITHM_ABSOLUTE : RRD_ALGORITHM_INCREMENTAL);
        for(unsigned i = 1; i <= 256; i++)
            fixture_store(metric, 0, i, 2, 2, 1, kind ? SP_FLAG_ORDINARY_SOURCE : SP_FLAG_COUNTER_SOURCE);
        rrddim_finalize_collection_and_check_retention(metric);
        errors += prefix_cost_case(names[kind], gauge);
    }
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
    const PROVIDER_CASE test = {"gauge-off-grid", "sum_over_time(fixture_cadence[23s])", .value = "70", 29, 30, .reads = {4, 5, 4, 1}};
    // The reader gives a label without a value, which PromQL treats as absent.
    const PROVIDER_CASE units = {"empty-units", "count(fixture_cadence{netdata_units=\"\"})", .value = "1", 29, 30};
    int errors = provider_case(&test) + provider_case(&units);
    rrdset_free(chart);
    return errors;
}

static int checkpoint_pages_fixture(void) {
    const unsigned pages[] = {16, 17, 33, 129, 513, 2049};
    RRDSET *chart = fixture_chart("checkpoints", "fixture.checkpoints", "Checkpoint fixture", "events", 1);
    const char *partial[] = {"partial_native", "partial_legacy"};
    for(size_t kind = 0; kind < _countof(partial); kind++) {
        RRDDIM *dimension = rrddim_add(chart, partial[kind], NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
        storage_engine_store_change_collection_frequency(dimension->tiers[1].sch, 10);
        for(unsigned endpoint = 10; endpoint <= 40; endpoint += 10)
            fixture_store(dimension, 1, endpoint, 20, 2, endpoint == 40 ? 0 : 10,
                          kind ? SP_FLAG_ORDINARY_SOURCE : SP_FLAG_COUNTER_SOURCE);
        rrddim_finalize_collection_and_check_retention(dimension);
    }
    // The coarse slot 21-30 ends where the fine tier starts, and it owns that second.
    RRDDIM *coarse_fine = rrddim_add(chart, "coarse_fine", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
    storage_engine_store_change_collection_frequency(coarse_fine->tiers[1].sch, 10);
    for(unsigned i = 10; i <= 30; i += 10) fixture_store(coarse_fine, 1, i, 10, 1, 10, SP_FLAG_COUNTER_SOURCE);
    for(unsigned i = 30; i <= 40; i++) fixture_store(coarse_fine, 0, i, 2, 2, 1, SP_FLAG_COUNTER_SOURCE);
    rrddim_finalize_collection_and_check_retention(coarse_fine);
    const char *names[] = {"native", "legacy", "reset_gap", "legacy_negative", "mixed"};
    for(size_t d = 0; d < _countof(names); d++) {
        RRDDIM *dimension = rrddim_add(chart, names[d], NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
        const bool reset_gap = d == 2, mixed = d == 4;
        for(unsigned i = 1; i <= CHECKPOINT_POINTS; i++) {
            const bool gap = reset_gap && i == 73, reset = gap || (reset_gap && i == 69);
            const bool native = !d || reset_gap || (mixed && i > 16);
            const double value = gap ? NAN : d == 3 ? -2 : 2;
            fixture_store(dimension, 0, i, value, value, gap ? 0 : 1,
                          (native ? SP_FLAG_COUNTER_SOURCE : SP_FLAG_ORDINARY_SOURCE) | (reset ? SN_FLAG_RESET : SN_FLAG_NONE));
            if(i % CHECKPOINT_PAGE_POINTS == 0) storage_engine_store_flush(dimension->tiers[0].sch);
        }
        rrddim_finalize_collection_and_check_retention(dimension);
    }
    int errors = 0;
    for(unsigned d = 0; d < 2; d++) {
        for(size_t i = 0; i < _countof(pages); i++) {
            char name[96], expression[256], value[32];
            unsigned points = pages[i] * CHECKPOINT_PAGE_POINTS;
            snprintfz(name, sizeof(name), "checkpoint-%s-%u", names[d], pages[i]);
            snprintfz(expression, sizeof(expression),
                      "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"%s\"}[%us])", names[d], points);
            snprintfz(value, sizeof(value), "%u", points * (points + 1));
            errors += provider_case(&(PROVIDER_CASE){name, expression, .value = value, points, points});
        }
    }
    errors += prefix_cost_fixture(chart);
    errors += checkpoint_cases();
    static const PROVIDER_CASE values[] = {
        {"coarse-fine", "fixture_checkpoints{netdata_dimension_id=\"coarse_fine\"}", .value = "50", 40, 40},
        {"checkpoint-short", "fixture_checkpoints{netdata_dimension_id=\"native\"}", .value = "128", 64, 64},
        {"checkpoint-long", "fixture_checkpoints{netdata_dimension_id=\"native\"}", .value = "136", 68, 68},
        // 68 increments of 2, 4 after the reset at 69, and 8123 after the one at 73: n(n+1) of each, added.
        {"checkpoint-reset-gap", "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"reset_gap\"}[8196s])", .value = "65995964",
         CHECKPOINT_POINTS, CHECKPOINT_POINTS},
        {"checkpoint-reset-gap-alias", "{__name__=\"fixture.checkpoints\",netdata_dimension_id=\"reset_gap\"}+"
         "fixture_checkpoints{netdata_dimension_id=\"reset_gap\"}", .value = "32492", CHECKPOINT_POINTS, CHECKPOINT_POINTS},
        {"checkpoint-negative", "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"legacy_negative\"}[8196s])", .value = "-67182612",
         CHECKPOINT_POINTS, CHECKPOINT_POINTS},
        {"checkpoint-absolute", "sum_over_time(fixture_checkpoints{netdata_dimension_id=\"legacy_negative\"}[8196s])", .value = "67182612",
         CHECKPOINT_POINTS, CHECKPOINT_POINTS, .absolute = true},
    };
    for(size_t i = 0; i < _countof(values); i++) errors += provider_case(&values[i]);
    rrdset_free(chart);
    return errors;
}

static int discovery_case(const char *name, netdata_promql_bounds_t bounds, unsigned expected) {
    FIXTURE_READER fixture = {0};
    fixture_open(&fixture, (netdata_promql_read_t){.bounds = bounds});
    const netdata_promql_matcher_t matcher = fixture_matcher("__name__", "fixture_provider");
    void *selection = fixture_select(&fixture, &matcher, 1);
    netdata_promql_series_t series;
    netdata_promql_status_t status;
    unsigned rows = 0;
    while((status = fixture.reader.selection_next(selection, &series)) == NETDATA_PROMQL_STATUS_OK) {
        rows++;
        fixture.reader.series_close(series.handle);
    }
    fixture.reader.selection_close(selection);
    fixture.reader.close(fixture.reader.context);
    int errors = expect_status(status, NETDATA_PROMQL_STATUS_END, name) + (rows != expected) + fixture_samples_read(&fixture);
    printf("{\"discovery_case\":\"%s\",\"errors\":%d,\"rows\":%u}\n", name, errors, rows);
    return errors;
}

int promql_live_provider_fixture(void) {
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
    static const PROVIDER_CASE cases[] = {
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
        {"average-overlap-anchor", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "5", 5, 30, .anchor_pins = true, .step = 1, .reads = {5, 5, 8, 0}},
        {"rate-overlap", "rate(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "0", 5, 30, .step = 1, .reads = {5, 5, 8, 0}},
        // The instant scan borrows its first point again from (0s, 4s].
        {"average-forward", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "5", 4, 30, .reads = {4, 5, 4, 1}},
        // Gauge seconds 6-8 are empty. The disjoint ticks read 1-8, the overlapping ticks 5-9.
        // Only the marker at the exact endpoint 8 crosses the cursor. Counter second 2 resets
        // in a hole, so the two minima of [50, _, 2, 4] and [_, 2, 4, 6] must both be 2.
        {"average-sparse", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "5", 8, 30, .step = 4, .reads = {8, 6, 5, 0}},
        {"average-sparse-overlap", "avg_over_time(fixture_provider{netdata_dimension_id=\"gauge\"}[4s])", .value = "5", 9, 30, .anchor_pins = true, .step = 1, .reads = {5, 3, 2, 0}},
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
        {"two-windows-anchor", "sum_over_time(fixture_provider{netdata_dimension_id=\"negative\"}[4s])+sum_over_time(fixture_provider{netdata_dimension_id=\"negative\"}[2s])", .value = "82", 8, 30, .anchor_pins = true},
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
        {"fine-coarse-anchor-window", "quantile_over_time(.5,fixture_provider{netdata_dimension_id=\"seam\"}[40s])", .value = "23", 40, 50, .anchor_pins = true},
        {"reserved-chart-labels", "fixture_provider{netdata_dimension_id=\"gauge\",netdata_chart_label___name__=\"chart-value\",netdata_units=\"KiB\",netdata_chart_label_netdata_units=\"chart-units\"}", .value = "5", 4, 30},
        {"backed-quantile", "quantile_over_time(.5, fixture_provider{netdata_dimension_id=\"positive\"}[4096s])", .value = "4061", 4097, 30},
    };
    int errors = promql_metadata_reference_fixture(chart, gauge);
    for(size_t i = 0; i < _countof(cases); i++) errors += provider_case(&cases[i]);
    // Nine dimensions, each with the two names of the metric.
    const int64_t base = fixture_ms(0);
    errors += discovery_case("negative", (netdata_promql_bounds_t){-2000, -1000}, 0);
    errors += discovery_case("reversed", (netdata_promql_bounds_t){base + 2000, base + 1000}, 0);
    errors += discovery_case("between-seconds", (netdata_promql_bounds_t){base + 1001, base + 1999}, 0);
    errors += discovery_case("zero", (netdata_promql_bounds_t){0, 0}, 0);
    errors += discovery_case("positive-wide", (netdata_promql_bounds_t){1, INT64_MAX}, 18);
    errors += discovery_case("full-clock", (netdata_promql_bounds_t){INT64_MIN, INT64_MAX}, 18);
    errors += discovery_case("future-wide", (netdata_promql_bounds_t){INT64_MAX - 999, INT64_MAX}, 0);
    errors += gauge_cadence_fixture();
    errors += checkpoint_pages_fixture();
    errors += promql_body_fixture();
    errors += mqtt_ng_source_unittest();
    // Last, because it ends with the shutdown of the operations.
    errors += promql_api_fixture();
    rrdset_free(chart);
    return errors;
}

/* SPDX-License-Identifier: GPL-3.0-or-later */
/*
 * Expression panels over the shared four-series fixture of c_embedding.c. Each row was once a program of its own
 * that differed from the others only in its expressions. `embedding_rows NAME` runs one row and prints its
 * summary line; `embedding_rows --list` prints the row names, one per line.
 */
#define main retained_embedding_main
#include "c_embedding.c"
#undef main

static void completed_group_value_expressions(netdata_promql_engine_t *engine, const char *const expressions[2]) {
    const uint64_t pages[] = {1, 17, 1024};
    for (unsigned direction = 0; direction < 2; direction++) {
        four_series_float_query_members(engine, FOUR_SERIES_FLOAT_MAP, expressions[direction], 0, 1);
        for (unsigned page = 0; page < 3; page++) {
            for (unsigned kind = 0; kind < 3; kind++) {
                netdata_promql_engine_observations_t idle;
                assert(netdata_promql_engine_observations(engine, &idle) == NETDATA_PROMQL_OK);
                join_fixture source;
                memset(&source, 0, sizeof(source));
                init_fixture(&source.source, 3, pages[page]);
                static const uint8_t zones[] = {'0', '1', '2', '3'};
                for (unsigned row = 0; row < 4; row++) {
                    source.labels[row][0] = source.source.labels[0];
                    source.labels[row][1].name = text("zone");
                    source.labels[row][1].value = bytes(&zones[row], 1);
                }
                netdata_promql_provider_t input = provider(&source.source);
                input.context = &source;
                input.selection_next = join_selection_next;
                input.cursor_open = join_cursor_open;
                input.cursor_next = join_cursor_next;
                netdata_promql_query_t *query = compile(engine, expressions[direction]);
                netdata_promql_request_t request = instant(kind == 2 ? 1000 : 2000);
                if (kind) {
                    request.kind = NETDATA_PROMQL_REQUEST_RANGE;
                    request.end_ms = 2000;
                    request.step_ms = 1000;
                }
                netdata_promql_result_t *result = NULL;
                netdata_promql_report_t *report = NULL;
                assert(netdata_promql_collect(query, &input, &request, NULL, &result, &report) == NETDATA_PROMQL_OK);
                assert(result && report);
                released(&source.source);
                netdata_promql_query_observations_t observed;
                assert(netdata_promql_report_observations(report, &observed) == NETDATA_PROMQL_OK);
                assert(observed.samples_fetched == source.source.samples_returned);
                assert(observed.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current == 0);
                statistics_valid(&observed.statistics);
                unsigned points = kind == 2 ? 2u : 1u;
                assert(observed.output_samples == 4u * points);
                assert(observed.statistics.samples.total_queryable_samples == 8u * points);
                assert(netdata_promql_query_release(query) == NETDATA_PROMQL_OK);
                assert(netdata_promql_report_release(report) == NETDATA_PROMQL_OK);
                memset(source.labels, 0, sizeof(source.labels));
                memset(source.source.labels, 0, sizeof(source.source.labels));
                netdata_promql_result_info_t info;
                assert(netdata_promql_result_info(result, &info) == NETDATA_PROMQL_OK);
                assert(info.series_count == 4 && info.annotation_count == 0);
                assert(info.header.value_type == (kind ? NETDATA_PROMQL_TYPE_MATRIX : NETDATA_PROMQL_TYPE_VECTOR));
                for (uint64_t row = 0; row < 4; row++) {
                    netdata_promql_series_info_t series;
                    netdata_promql_label_t label;
                    assert(netdata_promql_result_series_info(result, row, &series) == NETDATA_PROMQL_OK);
                    assert(series.label_count == 1 && series.point_count == points);
                    assert(netdata_promql_result_label(result, row, 0, &label) == NETDATA_PROMQL_OK);
                    assert(label.name.len == 4 && memcmp(label.name.data, "zone", 4) == 0);
                    assert(label.value.len == 1 && label.value.data[0] == '0' + row);
                    for (uint64_t point = 0; point < points; point++) {
                        netdata_promql_point_info_t actual;
                        assert(netdata_promql_result_point(result, row, point, &actual) == NETDATA_PROMQL_OK);
                        assert(actual.time_ms == (kind == 2 ? (int64_t)(point + 1) * 1000 : 2000));
                        assert(actual.value_kind == NETDATA_PROMQL_VALUE_FLOAT && actual.value_bits == netdata_promql_double_bits(1.0));
                    }
                }
                assert(netdata_promql_result_release(result) == NETDATA_PROMQL_OK);
                fputs("{\"completed_single_group_case\":\"pass\",\"mode\":\"collect\",\"expression\":", stdout);
                print_json_string(expressions[direction]);
                printf(",\"page\":%" PRIu64 ",\"request_kind\":%u,\"status\":0,\"output_samples\":%" PRIu64
                       ",\"work\":%" PRIu64 ",\"fetched\":%" PRIu64 ",\"statistics\":[%" PRIu64 ",%" PRIu64 ",%" PRIu64 "],\"memory\":[",
                       pages[page], kind, observed.output_samples, observed.work, observed.samples_fetched,
                       observed.statistics.samples.total_queryable_samples, observed.statistics.samples.samples_read,
                       observed.statistics.samples.peak_samples);
                for (unsigned memory_kind = 0; memory_kind < NETDATA_PROMQL_MEMORY_KINDS; memory_kind++) {
                    netdata_promql_memory_observation_t memory = observed.memory[memory_kind];
                    printf("%s[%" PRIu64 ",%" PRIu64 ",%" PRIu64 ",%" PRIu64 "]", memory_kind ? "," : "",
                           memory.current, memory.peak, memory.acquired, memory.released);
                }
                puts("]}");
                balanced(engine, &idle);
            }
        }
    }
}

/* The fixture helper a row calls for each expression. */
enum helper {
    RATE_MEMBERS, /* four_series_float_query_members over FOUR_SERIES_RATE: 3 pages x 4 arms */
    JOIN,         /* four_series_float_query over FOUR_SERIES_JOIN: 3 pages x 3 arms */
    GROUP_VALUES, /* completed_group_value_expressions over a pair of expressions: 2 x 18 */
};

/*
 * How a row creates engines and checks that they return to idle. Every row runs once without and once with
 * delayed name removal, each on a fresh engine.
 */
enum layout {
    LIST,              /* the expressions in order; one balance check per engine */
    LIST_EACH,         /* the expressions in order; a balance check after each */
    PER_CHILD,         /* AGGREGATION over each child; one engine per child */
    AGGREGATION_MAJOR, /* AGGREGATION over every child, aggregations outermost, on one engine */
};

#define AGGREGATION "(%s by(zone)(%s)+1) / on(zone) (%s by(zone)(%s)+1)"
static const char *const aggregations[] = {"sum", "avg", "count", "min", "max", "group", "stdvar", "stddev"};

typedef struct {
    const char *name;
    enum helper helper;
    unsigned members;
    enum layout layout;
    /* The expressions, the children of AGGREGATION, or for GROUP_VALUES consecutive pairs. */
    const char *const *expressions;
    unsigned count;
    unsigned cases;
} row;

#define STRINGS(...) (const char *const[]){__VA_ARGS__}, \
    (unsigned)(sizeof((const char *const[]){__VA_ARGS__}) / sizeof(const char *))

static const row rows[] = {
    /* Ordinary changes() acquisition and actual callback failures. */
    {"changes_acquisition", RATE_MEMBERS, 0, LIST, STRINGS(
        "(changes(m_total[3s])+1) / on(zone) (changes(m_total[3s])+1)"), 24},
    {"comparison_map_label_borrow", RATE_MEMBERS, 1, PER_CHILD, STRINGS(
        "m_total > 0", "0 < m_total", "m_total > bool 0", "0 < bool m_total"), 768},
    /* Complete C outputs and the required callback failure phases. */
    {"delayed_raw_pairs", RATE_MEMBERS, 1, LIST, STRINGS(
        "avg by(zone)(m_total / on(member,zone) m_total)",
        "min by(zone)(m_total / on(member,zone) m_total)",
        "max by(zone)(m_total / on(member,zone) m_total)",
        "group by(zone)(m_total / on(member,zone) m_total)"), 96},
    /* Complete labels, values, callback ordering and provider failures of the join fixture. */
    {"derived_binary_clocks", JOIN, 0, LIST, STRINGS(
        "max_over_time((m / on(zone) m)[2s:1s])",
        "max_over_time((((m / on(zone) m)))[2s:1s])",
        "abs(max_over_time((m / on(zone) m)[2s:1s]))",
        "max_over_time((m == bool on(zone) m)[2s:1s])"), 72},
    {"direct_rate_family_labels", RATE_MEMBERS, 1, AGGREGATION_MAJOR, STRINGS(
        "rate(m_total[3s])", "increase(m_total[3s])", "delta(m_total[3s])", "irate(m_total[3s])",
        "idelta(m_total[3s])"), 960},
    {"endpoint_acquisition", RATE_MEMBERS, 0, LIST, STRINGS(
        "(first_over_time(m_total[3s])+1) / on(zone) (first_over_time(m_total[3s])+1)",
        "(last_over_time(m_total[3s])+1) / on(zone) (last_over_time(m_total[3s])+1)"), 48},
    {"extrema_acquisition", RATE_MEMBERS, 0, LIST, STRINGS(
        "(min_over_time(m_total[3s])+1) / on(zone) (min_over_time(m_total[3s])+1)",
        "(max_over_time(m_total[3s])+1) / on(zone) (max_over_time(m_total[3s])+1)"), 48},
    {"float_map_label_borrow", RATE_MEMBERS, 1, PER_CHILD, STRINGS(
        "abs(m_total)", "ceil(m_total)", "round(m_total,0.5)", "clamp_min(m_total,0)"), 768},
    {"grouped_ratio_clocks", RATE_MEMBERS, 1, LIST, STRINGS(
        "max_over_time((round(sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s])),1))[2s:1s]) > bool 0",
        "max_over_time((round((sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))),1))[2s:1s]) > bool 0",
        "max_over_time((clamp_min(sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s])),1))[2s:1s]) > bool 0",
        "max_over_time((+(sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))))[2s:1s]) > bool 0",
        "max_over_time((-(sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))))[2s:1s]) < bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))) * 100)[2s:1s]) > bool 0",
        "max_over_time((100 - (sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))))[2s:1s]) < bool 100",
        "max_over_time(((sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))) ^ 2)[2s:1s]) > bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))) % 2)[2s:1s]) >= bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))) > bool 0)[2s:1s]) > bool 0",
        "max_over_time((0 < bool (sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))))[2s:1s]) > bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))) > 0)[2s:1s]) > bool 0",
        "max_over_time((0 < (sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))))[2s:1s]) > bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s]))) < bool 0)[2s:1s]) == bool 0",
        "max_over_time((sum by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((sum by(zone)(increase(m_total[3s])) / sum by(zone)(increase(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((sum by(zone)(delta(m_total[3s])) / sum by(zone)(delta(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((avg by(zone)(rate(m_total[3s])) / avg by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((avg by(zone)(increase(m_total[3s])) / avg by(zone)(increase(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((avg by(zone)(delta(m_total[3s])) / avg by(zone)(delta(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((avg by(zone)(rate(m_total[3s])) / sum by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((sum by(zone)(rate(m_total[3s])) / avg by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((count by(zone)(rate(m_total[3s])) / count by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((min by(zone)(rate(m_total[3s])) / min by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((max by(zone)(rate(m_total[3s])) / max by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((group by(zone)(rate(m_total[3s])) / group by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        /* Equal contributors yield zero/zero; NaN compares unequal to zero. */
        "max_over_time((stdvar by(zone)(rate(m_total[3s])) / stdvar by(zone)(rate(m_total[3s])))[2s:1s]) != bool 0",
        "max_over_time((stddev by(zone)(rate(m_total[3s])) / stddev by(zone)(rate(m_total[3s])))[2s:1s]) != bool 0"),
        672},
    {"grouped_selector_clocks", RATE_MEMBERS, 1, LIST, STRINGS(
        "max_over_time((sum by(zone)(m_total))[2s:1s]) > bool 0",
        "max_over_time((avg by(zone)(m_total))[2s:1s]) > bool 0",
        "max_over_time((count by(zone)(m_total))[2s:1s]) > bool 0",
        "max_over_time((group by(zone)(m_total))[2s:1s]) > bool 0",
        "max_over_time((min by(zone)(m_total))[2s:1s]) > bool 0",
        "max_over_time((max by(zone)(m_total))[2s:1s]) > bool 0",
        /* Equal contributors have zero variance. */
        "max_over_time((stdvar by(zone)(m_total))[2s:1s]) >= bool 0",
        "max_over_time((stddev by(zone)(m_total))[2s:1s]) >= bool 0"), 192},
    /* Complete C outputs, allocation ownership and the required callback failures. */
    {"grouped_subquery_clocks", RATE_MEMBERS, 1, LIST, STRINGS(
        "max_over_time((abs(sum by(zone)(rate(m_total[3s]))))[2s:1s]) > bool 0",
        "max_over_time((round(sum by(zone)(rate(m_total[3s])),1))[2s:1s]) > bool 0",
        "max_over_time((-round(sum by(zone)(rate(m_total[3s])),1))[2s:1s]) < bool 0",
        "max_over_time((+(clamp_min((sum by(zone)(rate(m_total[3s]))),1)))[2s:1s]) > bool 0",
        "max_over_time((clamp_min(sum by(zone)(rate(m_total[3s])),1))[2s:1s]) > bool 0",
        "max_over_time((+(sum by(zone)(rate(m_total[3s]))))[2s:1s]) > bool 0",
        "max_over_time((-(sum by(zone)(rate(m_total[3s]))))[2s:1s]) < bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s]))) * 100)[2s:1s]) > bool 0",
        "max_over_time((100 - (sum by(zone)(rate(m_total[3s]))))[2s:1s]) < bool 100",
        "max_over_time(((sum by(zone)(rate(m_total[3s]))) ^ 2)[2s:1s]) > bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s]))) % 2)[2s:1s]) >= bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s]))) > bool 0)[2s:1s]) > bool 0",
        "max_over_time((0 < bool (sum by(zone)(rate(m_total[3s]))))[2s:1s]) > bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s]))) > 0)[2s:1s]) > bool 0",
        "max_over_time((0 < (sum by(zone)(rate(m_total[3s]))))[2s:1s]) > bool 0",
        "max_over_time(((sum by(zone)(rate(m_total[3s]))) < bool 0)[2s:1s]) == bool 0",
        "max_over_time((sum by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((((sum by(zone)(rate(m_total[3s])))))[2s:1s]) > bool 0",
        "sum_over_time((sum by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((sum by(zone)(increase(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((sum by(zone)(delta(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((avg by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((((avg by(zone)(rate(m_total[3s])))))[2s:1s]) > bool 0",
        "sum_over_time((avg by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((avg by(zone)(increase(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((avg by(zone)(delta(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((count by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((min by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((max by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        "max_over_time((group by(zone)(rate(m_total[3s])))[2s:1s]) > bool 0",
        /* Equal contributors have zero variance. */
        "max_over_time((stdvar by(zone)(rate(m_total[3s])))[2s:1s]) >= bool 0",
        "max_over_time((stddev by(zone)(rate(m_total[3s])))[2s:1s]) >= bool 0"), 768},
    {"mapped_fold_labels", RATE_MEMBERS, 1, PER_CHILD, STRINGS(
        "sum_over_time(m_total[3s]) / 3", "3 / avg_over_time(m_total[3s])", "sum_over_time(m_total[3s]) > 0",
        "0 < bool avg_over_time(m_total[3s])", "avg_over_time(m_total[3s]) / 3", "3 / sum_over_time(m_total[3s])"),
        1152},
    {"mapped_label_borrow", RATE_MEMBERS, 1, PER_CHILD, STRINGS("abs(m_total)"), 192},
    {"mapped_rate_label_borrow", RATE_MEMBERS, 1, PER_CHILD, STRINGS(
        "rate(m_total[3s]) / 3", "3 / increase(m_total[3s])", "rate(m_total[3s]) > 0",
        "0 < bool increase(m_total[3s])"), 768},
    {"mapped_reducer_labels", RATE_MEMBERS, 1, PER_CHILD, STRINGS(
        "min_over_time(m_total[3s]) / 3", "max_over_time(m_total[3s]) / 3", "count_over_time(m_total[3s]) > 0",
        "0 < bool present_over_time(m_total[3s])", "stdvar_over_time(m_total[3s]) / 3",
        "stddev_over_time(m_total[3s]) / 3"), 1152},
    /* Complete outputs and calibrated required callback failures. */
    {"nested_grouped_clocks", RATE_MEMBERS, 1, LIST, STRINGS(
        "max_over_time((count by(zone)(max by(zone,member)(m_total)))[2s:1s]) >= bool 0",
        "max_over_time((sum by(zone)(max by(zone)(m_total)))[2s:1s]) >= bool 0",
        "max_over_time((max by(zone)((min by(zone,member)(m_total))))[2s:1s]) >= bool 0",
        "max_over_time((stddev by(zone)(sum by(zone,member)(m_total)))[2s:1s]) >= bool 0",
        "max_over_time((count by(zone)(max by(zone,member)(rate(m_total[3s]))))[2s:1s]) >= bool 0",
        "max_over_time((sum by(zone)(max by(zone)(rate(m_total[3s]))))[2s:1s]) >= bool 0",
        "max_over_time((max by(zone)((min by(zone,member)(rate(m_total[3s])))))[2s:1s]) >= bool 0",
        "max_over_time((stddev by(zone)(sum by(zone,member)(rate(m_total[3s]))))[2s:1s]) >= bool 0"), 192},
    /* Actual C callbacks and calibrated provider/output failure owners. */
    {"output_identity", RATE_MEMBERS, 1, LIST_EACH, STRINGS(
        "-((sum by(zone)(rate(m_total[3s])) > bool 0) * -1)",
        "(-((sum by(zone)(rate(m_total[3s])) > bool 0) * -1))",
        "(sum by(zone)(rate(m_total[3s])) > 0) > bool 0",
        "-((abs(sum by(zone)(rate(m_total[3s]))) > bool 0) * -1)",
        "abs(label_join(sum by(zone)(m_total),\"zone\",\"\",\"zone\")) > bool 0",
        "abs(label_replace(sum by(zone)(m_total),\"zone\",\"$1\",\"zone\",\"(.*)\")) > bool 0",
        "abs(label_join(sum by(zone)(rate(m_total[3s])),\"zone\",\"\",\"zone\")) > bool 0",
        "abs(label_replace(sum by(zone)(rate(m_total[3s])),\"zone\",\"$1\",\"zone\",\"(.*)\")) > bool 0",
        "(sum by(zone)(m_total) + on(zone) sum by(zone)(m_total)) > bool 0",
        "(sum by(zone)(m_total) or sum by(zone)(m_total)) > bool 0",
        "(sum by(zone)(rate(m_total[3s])) + on(zone) sum by(zone)(rate(m_total[3s]))) > bool 0",
        "(sum by(zone)(rate(m_total[3s])) or sum by(zone)(rate(m_total[3s]))) > bool 0",
        "sum by(zone)(m_total+m_total) > bool 0",
        "sum by(zone)(rate(m_total[3s])+rate(m_total[3s])) > bool 0",
        "clamp_min(sum by(zone)(m_total+m_total),scalar(vector(time()))) > bool 0",
        "sum by(zone)(sum by(zone)(m_total)+on(zone)sum by(zone)(m_total)) > bool 0",
        "sum by(zone)(sum by(zone)(rate(m_total[3s]))+on(zone)sum by(zone)(rate(m_total[3s]))) > bool 0",
        "clamp_min(sum by(zone)(sum by(zone)(m_total)+on(zone)sum by(zone)(rate(m_total[3s]))),"
        "scalar(vector(time()))) > bool 0"), 432},
    /* changes()/resets() predecessor ownership and actual callback failures. */
    {"previous_owners", RATE_MEMBERS, 0, LIST, STRINGS(
        "(changes(m_total[3s])+1) / on(zone) (changes(m_total[3s])+1)",
        "(resets(m_total[3s])+1) / on(zone) (resets(m_total[3s])+1)"), 48},
    /* Ordinal translation of label functions and actual callback failures. */
    {"projected_grouped_clocks", RATE_MEMBERS, 1, LIST, STRINGS(
        "max_over_time((label_join(sum by(zone)(m_total),\"zone\",\"\",\"zone\"))[2s:1s]) >= bool 0",
        "max_over_time((label_replace(sum by(zone)(m_total),\"zone\",\"$1\",\"zone\",\"(.*)\"))[2s:1s]) >= bool 0",
        "max_over_time((label_join(sum by(zone)(rate(m_total[3s])),\"zone\",\"\",\"zone\"))[2s:1s]) >= bool 0",
        "max_over_time((label_replace(sum by(zone)(rate(m_total[3s])),\"zone\",\"$1\",\"zone\",\"(.*)\"))[2s:1s]) >= bool 0",
        "max_over_time((label_join(sum by(zone)(increase(m_total[3s])),\"zone\",\"\",\"zone\"))[2s:1s]) >= bool 0",
        "max_over_time((label_replace(sum by(zone)(increase(m_total[3s])),\"zone\",\"$1\",\"zone\",\"(.*)\"))[2s:1s]) >= bool 0",
        "max_over_time((label_join(sum by(zone)(delta(m_total[3s])),\"zone\",\"\",\"zone\"))[2s:1s]) >= bool 0",
        "max_over_time((label_replace(sum by(zone)(delta(m_total[3s])),\"zone\",\"$1\",\"zone\",\"(.*)\"))[2s:1s]) >= bool 0"),
        192},
    {"rate_family_label_borrow", RATE_MEMBERS, 1, PER_CHILD, STRINGS(
        "delta(m_total[3s]) / 3", "3 / irate(m_total[3s])", "idelta(m_total[3s]) > 0", "0 < bool delta(m_total[3s])",
        "irate(m_total[3s]) / 3", "3 / idelta(m_total[3s])"), 1152},
    {"rate_group_labels", RATE_MEMBERS, 1, AGGREGATION_MAJOR, STRINGS(
        "rate(m_total[3s])", "increase(m_total[3s])"), 384},
    {"regression_acquisition", RATE_MEMBERS, 0, LIST, STRINGS(
        "(deriv(m_total[3s])+1) / on(zone) (deriv(m_total[3s])+1)",
        "(predict_linear(m_total[3s],15)+1) / on(zone) (predict_linear(m_total[3s],15)+1)"), 48},
    /* Complete output and callback checks shared with ordinary scalar reductions. */
    {"scalar_arithmetic_values", GROUP_VALUES, 0, LIST, STRINGS(
        "m/(scalar(avg(m))+0)", "(scalar(avg(m))+0)/m",
        "m/(0+scalar(avg(m)))", "(0+scalar(avg(m)))/m"), 144},
    /* The provider, complete outputs and callback phases shared with grouped joins. */
    {"scalar_group_values", GROUP_VALUES, 0, LIST, STRINGS("m/scalar(avg(m))", "scalar(avg(m))/m"), 72},
    {"scalar_map_label_borrow", RATE_MEMBERS, 1, PER_CHILD, STRINGS(
        "m_total / 3", "3 / m_total", "m_total * 3", "ceil(m_total)"), 768},
    {"variance_acquisition", RATE_MEMBERS, 0, LIST, STRINGS(
        "(stdvar_over_time(m_total[3s])+1) / on(zone) (stdvar_over_time(m_total[3s])+1)",
        "(stddev_over_time(m_total[3s])+1) / on(zone) (stddev_over_time(m_total[3s])+1)"), 48},
};

/* Run one fixture helper; return how many cases it checked. */
static unsigned query(netdata_promql_engine_t *engine, const row *r, const char *const *expression) {
    switch (r->helper) {
    case RATE_MEMBERS:
        four_series_float_query_members(engine, FOUR_SERIES_RATE, *expression, r->members, 0);
        return 3 * 4;
    case JOIN:
        four_series_float_query(engine, FOUR_SERIES_JOIN, *expression);
        return 3 * 3;
    case GROUP_VALUES:
        completed_group_value_expressions(engine, expression);
        return 2 * 18;
    }
    abort();
}

static unsigned run_engine(const row *r, unsigned delayed, unsigned child) {
    netdata_promql_engine_options_t options;
    assert(netdata_promql_engine_options_default(&options) == NETDATA_PROMQL_OK);
    if (delayed) options.flags |= NETDATA_PROMQL_DELAYED_NAME_REMOVAL;
    netdata_promql_engine_t *engine = NULL;
    assert(netdata_promql_engine_create(&options, &engine) == NETDATA_PROMQL_OK);
    netdata_promql_engine_observations_t idle = engine_observations(engine);
    unsigned cases = 0;
    if (r->layout == LIST || r->layout == LIST_EACH) {
        unsigned step = r->helper == GROUP_VALUES ? 2 : 1;
        assert(r->count % step == 0);
        for (unsigned i = 0; i < r->count; i += step) {
            cases += query(engine, r, &r->expressions[i]);
            if (r->layout == LIST_EACH) balanced(engine, &idle);
        }
        if (r->layout == LIST) balanced(engine, &idle);
    } else {
        assert(r->helper != GROUP_VALUES);
        unsigned first = r->layout == PER_CHILD ? child : 0;
        unsigned last = r->layout == PER_CHILD ? child + 1 : r->count;
        for (unsigned op = 0; op < sizeof(aggregations) / sizeof(aggregations[0]); op++) {
            for (unsigned c = first; c < last; c++) {
                char expression[256];
                int length = snprintf(expression, sizeof(expression), AGGREGATION,
                                      aggregations[op], r->expressions[c], aggregations[op], r->expressions[c]);
                assert(length > 0 && (size_t)length < sizeof(expression));
                const char *generated = expression;
                cases += query(engine, r, &generated);
                balanced(engine, &idle);
            }
        }
    }
    assert(netdata_promql_engine_release(engine) == NETDATA_PROMQL_OK);
    return cases;
}

static unsigned run_row(const row *r) {
    unsigned cases = 0;
    unsigned children = r->layout == PER_CHILD ? r->count : 1;
    for (unsigned child = 0; child < children; child++)
        for (unsigned delayed = 0; delayed < 2; delayed++)
            cases += run_engine(r, delayed, child);
    return cases;
}

int main(int argc, char **argv) {
    const size_t count = sizeof(rows) / sizeof(rows[0]);
    if (argc == 2 && strcmp(argv[1], "--list") == 0) {
        for (size_t i = 0; i < count; i++) puts(rows[i].name);
        return 0;
    }
    for (size_t i = 0; argc == 2 && i < count; i++) {
        if (strcmp(argv[1], rows[i].name) != 0) continue;
        unsigned cases = run_row(&rows[i]);
        assert(cases == rows[i].cases);
        printf("{\"%s\":\"pass\",\"cases\":%u}\n", rows[i].name, cases);
        return 0;
    }
    fprintf(stderr, "usage: %s ROW | --list\n", argv[0]);
    return 2;
}

// SPDX-License-Identifier: GPL-3.0-or-later

#include "samples-test.h"
#include "netdata-promql.h"
#include "body.h"
#include "database/contexts/rrdcontext-internal.h"
#include "web/server/web_client_cache.h"

extern sqlite3 *db_context_meta;

static bool never_interrupted(struct web_client *client __maybe_unused, void *data __maybe_unused) { return false; }

char *fixture_get(const char *target) {
    size_t memory = 0;
    struct web_client *client = web_client_create(&memory);
    client->mode = HTTP_REQUEST_MODE_GET;
    client->acl = client->port_acl = HTTP_ACL_METRICS;
    client->user_auth.access = HTTP_ACCESS_ANONYMOUS_DATA;
    client->interrupt.callback = never_interrupted; // the client has no socket
    now_monotonic_high_precision_timeval(&client->timings.tv_in);
    if(web_client_decode_path_and_query_string(client, target) != HTTP_VALIDATION_OK) fatal("PromQL fixture: bad URL %s", target);
    char *path = strdupz(buffer_tostring(client->url_path_decoded));
    web_client_api_request_with_node_selection(localhost, client, path);
    freez(path);
    PROMQL_BODY *body = client->response.promql_body;
    size_t length = body ? promql_body_length(body) : buffer_strlen(client->response.data);
    char *answer = callocz(1, length + 1);
    memcpy(answer, body ? (const char *)promql_body_bytes(body) : buffer_tostring(client->response.data), length);
    web_client_free(client);
    return answer;
}

// Whether the answer of this Agent to an HTTP request contains `expected`.
static bool http_answers(const char *target, const char *expected) {
    char *answer = fixture_get(target);
    bool found = strstr(answer, expected) != NULL;
    if(!found) fprintf(stderr, "%s: expected %s, got %s\n", target, expected, answer);
    freez(answer);
    return found;
}

#ifdef NETDATA_RUST_AGENT_TESTS
// In src/crates/promql-engine/src/agent/agent_tests.rs.
bool netdata_promql_agent_cases(void (*report)(netdata_promql_bytes_t name, bool passed));
int64_t netdata_promql_agent_search(netdata_promql_bytes_t selector, int64_t start_ms, int64_t end_ms,
                                    void (*found)(void *data, netdata_promql_bytes_t labels), void *data);

static int agent_case_errors;

static void agent_case(netdata_promql_bytes_t name, bool passed) {
    agent_case_errors += !passed;
    printf("{\"agent_case\":\"%.*s\",\"errors\":%d}\n", (int)name.len, (const char *)name.data, !passed);
    fflush(stdout);
}

static int agent_cases_fixture(void) {
    bool complete = netdata_promql_agent_cases(agent_case);
    return agent_case_errors + !complete;
}

typedef struct {
    RRDSET *chart;
    // Changes the chart after the search found its first series.
    void (*change)(RRDSET *chart);
    // What the labels of each series contain.
    const char *labels[3];
    unsigned rows;
    int errors;
} SEARCH;

static void search_found(void *data, netdata_promql_bytes_t labels) {
    SEARCH *search = data;
    char *text = strndupz((const char *)labels.data, labels.len);
    for(size_t i = 0; i < _countof(search->labels) && search->labels[i]; i++) {
        if(strstr(text, search->labels[i])) continue;
        fprintf(stderr, "series %u has no %s: %s\n", search->rows, search->labels[i], text);
        search->errors++;
    }
    freez(text);
    if(!search->rows++ && search->change) search->change(search->chart);
}

// One search in the seconds 0 to 10, while the chart changes. All series that it found stay readable.
static int search(SEARCH search, const char *selector, unsigned rows, int64_t samples) {
    const netdata_promql_bytes_t text = {(const uint8_t *)selector, strlen(selector)};
    int64_t read = netdata_promql_agent_search(text, FIXTURE_BASE * MSEC_PER_SEC, (FIXTURE_BASE + 10) * MSEC_PER_SEC,
                                               search_found, &search);
    if(search.rows != rows || read != samples)
        fprintf(stderr, "search %s: %u series and %" PRId64 " samples, expected %u and %" PRId64 "\n",
                selector, search.rows, read, rows, samples);
    return search.errors + (search.rows != rows) + (read != samples);
}

static int search_case(const char *name, SEARCH data, const char *selector, unsigned rows, int64_t samples) {
    int errors = search(data, selector, rows, samples);
    printf("{\"metadata_ref_case\":\"%s\",\"errors\":%d,\"rows\":%u}\n", name, errors, rows);
    return errors;
}

static void change_texts(RRDSET *chart) {
    rrdset_reset_name(chart, "reference_changed");
    rrdlabels_add(chart->rrdlabels, "shared_reference", "changed-value", RRDLABEL_SRC_AUTO);
}

static int live_chart_fixture(RRDSET *chart) {
    char *name = strdupz(rrdset_name(chart));
    rrdlabels_add(chart->rrdlabels, "shared_reference", "original-value", RRDLABEL_SRC_AUTO);
    char label[256];
    snprintfz(label, sizeof(label), "\"netdata_chart_name\":\"%s\"", name);
    // The second name of the series has the texts of the first. In seconds 1 to 10, three have no value.
    int errors = search_case("immutable-source-views",
        (SEARCH){.chart = chart, .change = change_texts, .labels = {label, "\"shared_reference\":\"original-value\""}},
        "{__name__=~\"fixture[._]provider\",netdata_dimension_id=\"gauge\"}", 2, 14);
    errors += !strcmp(rrdset_name(chart), name);
    rrdset_reset_name(chart, name);
    freez(name);
    return errors;
}

static void change_labels(RRDSET *chart) {
    // A removal may leave the version of the labels unchanged.
    rrdlabels_flush(chart->rrdlabels);
    rrdlabels_add(localhost->rrdlabels, "changing_host", "after", RRDLABEL_SRC_AUTO);
}

static int changed_labels_fixture(void) {
    RRDSET *chart = fixture_chart("shared_labels", "fixture_shared_labels", "Labels changing during a search", "units", 1);
    const char *dimensions[] = {"first", "second", "third"};
    for(size_t i = 0; i < _countof(dimensions); i++) {
        RRDDIM *dimension = rrddim_add(chart, dimensions[i], NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        fixture_store(dimension, 0, 1, 5, 5, 1, SN_FLAG_NONE);
        rrddim_finalize_collection_and_check_retention(dimension);
    }
    RRDLABELS *saved = rrdlabels_create();
    rrdlabels_copy(saved, localhost->rrdlabels);
    rrdlabels_add(localhost->rrdlabels, "changing_host", "before", RRDLABEL_SRC_AUTO);
    rrdlabels_add(chart->rrdlabels, "netdata_changing", "present", RRDLABEL_SRC_AUTO);
    int errors = search_case("labels-of-one-moment",
        (SEARCH){.chart = chart, .change = change_labels, .labels = {
            "\"netdata_chart_label_netdata_changing\":\"present\"", "\"netdata_host_label_changing_host\":\"before\""}},
        "fixture_shared_labels", 3, 3);
    errors += search_case("labels-of-the-next-query",
        (SEARCH){.labels = {"\"netdata_host_label_changing_host\":\"after\""}},
        "fixture_shared_labels{netdata_chart_label_netdata_changing=\"\"}", 3, 3);
    rrdlabels_migrate_to_these(localhost->rrdlabels, saved);
    rrdlabels_destroy(saved);
    rrdset_free(chart);
    return errors;
}
#else
static int agent_cases_fixture(void) {
    return 0;
}

static int live_chart_fixture(RRDSET *chart __maybe_unused) {
    return 0;
}

static int changed_labels_fixture(void) {
    return 0;
}
#endif

// Reads of archived chart labels.
static unsigned sql_reads;

static int label_trace(unsigned event, void *context __maybe_unused, void *statement, void *unused __maybe_unused) {
    const char *sql = event == SQLITE_TRACE_STMT ? sqlite3_sql(statement) : NULL;
    if(sql && strstr(sql, "SELECT l.label_key, l.label_value, l.source_type FROM meta.chart_label")) sql_reads++;
    return 0;
}

typedef struct {
    const char *name, *target;
    // The complete list of the answer, or, with `rows`, a part of each series.
    const char *data;
    unsigned rows, sql_reads;
} METADATA_CASE;

static int metadata_case(METADATA_CASE test) {
    char *answer = fixture_get(test.target), expected[512];
    unsigned rows = fixture_count(answer, "\"__name__\":");
    int errors = rows != test.rows || sql_reads != test.sql_reads;
    if(test.rows) errors += fixture_count(answer, test.data) != test.rows;
    else {
        snprintfz(expected, sizeof(expected), "{\"status\":\"success\",\"data\":%s}", test.data);
        errors += strcmp(answer, expected) != 0;
    }
    if(errors)
        fprintf(stderr, "%s: expected %s with %u rows and %u reads of labels, got %u reads and %s\n",
                test.name, test.data, test.rows, test.sql_reads, sql_reads, answer);
    freez(answer);
    printf("{\"metadata_ref_case\":\"%s\",\"errors\":%d,\"rows\":%u}\n", test.name, errors, rows);
    return errors;
}

// The second `second`, or the seconds 1 to 4097 with 0.
static int names_case(const char *name, const char *context, const char *data, unsigned second) {
    char target[256];
    snprintfz(target, sizeof(target), "/api/v1/label/__name__/values?match[]=%s&start=%" PRId64 "&end=%" PRId64, context,
              FIXTURE_BASE + (second ? second : 1), FIXTURE_BASE + (second ? second : 4097));
    return metadata_case((METADATA_CASE){name, target, data});
}

// The descriptions of one metric, `rows` of them with this title and unit.
static int description_case(const char *name, const char *metric, const char *title, const char *unit, unsigned rows) {
    char target[256], description[256];
    snprintfz(target, sizeof(target), "/api/v1/metadata?metric=%s", metric);
    snprintfz(description, sizeof(description), "\"help\":\"%s\",\"unit\":\"%s\"}", title, unit);
    char *answer = fixture_get(target);
    unsigned found = fixture_count(answer, "\"help\":");
    int errors = found != rows || fixture_count(answer, description) != rows || !strstr(answer, "\"status\":\"success\"");
    if(errors) fprintf(stderr, "%s: expected %u times %s, got %s\n", name, rows, description, answer);
    freez(answer);
    printf("{\"metadata_description_case\":\"%s\",\"errors\":%d,\"rows\":%u}\n", name, errors, found);
    return errors;
}

static bool seed_archived_label(RRDSET *chart) {
    sqlite3_stmt *statement = NULL;
    const char *schema = "CREATE TABLE IF NOT EXISTS meta.chart_label(chart_id BLOB, source_type INT, label_key TEXT,"
        "label_value TEXT, date_created INT, PRIMARY KEY(chart_id,label_key))";
    const char *insert = "INSERT OR REPLACE INTO meta.chart_label(chart_id,source_type,label_key,label_value)"
        " VALUES(?1,?2,'cache_probe','cache-value')";
    bool seeded = db_context_meta && sqlite3_exec(db_context_meta, schema, NULL, NULL, NULL) == SQLITE_OK &&
        sqlite3_prepare_v2(db_context_meta, insert, -1, &statement, NULL) == SQLITE_OK &&
        sqlite3_bind_blob(statement, 1, chart->chart_uuid, sizeof(chart->chart_uuid), SQLITE_STATIC) == SQLITE_OK &&
        sqlite3_bind_int(statement, 2, RRDLABEL_SRC_AUTO) == SQLITE_OK && sqlite3_step(statement) == SQLITE_DONE;
    sqlite3_finalize(statement);
    return seeded;
}

static int archived_chart_fixture(void) {
    RRDSET *chart = fixture_chart("cached", "fixture.cached", "Cached labels fixture", "KiB", 1);
    RRDDIM *dimension = rrddim_add(chart, "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    fixture_store(dimension, 0, 2, 5, 5, 1, SN_FLAG_NONE);
    rrddim_finalize_collection_and_check_retention(dimension);
    RRDCONTEXT_ACQUIRED *context_owner = rrdcontext_acquired_dup(chart->rrdcontexts.rrdcontext);
    RRDINSTANCE_ACQUIRED *instance_owner = rrdinstance_acquired_dup(chart->rrdcontexts.rrdinstance);
    RRDINSTANCE *instance = rrdinstance_acquired_value(instance_owner);
    int errors = !seed_archived_label(chart);
    // Keep teardown pending after the chart is removed from the ID index.
    RRDSET_ACQUIRED *retiring = rrdset_acquire(localhost, rrdset_id(chart));
    rrdlabels_add(chart->rrdlabels, "cache_probe", "retiring", RRDLABEL_SRC_AUTO);
    rrdset_free(chart);
    RRDSET_ACQUIRED *indexed = rrdset_acquire(localhost, "promql_fixture.cached");
    errors += !retiring || indexed != NULL;
    rrdset_acquired_release(indexed);
    const char *series = "/api/v1/series?match[]={netdata_context=\"fixture.cached\"}";
    errors += metadata_case((METADATA_CASE){"retiring-chart-stored-row", series, "\"cache_probe\":\"retiring\"", .rows = 2});
    rrdset_acquired_release(retiring);
    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);
    errors += rrdinstance_rrdset_atomic_load(instance) != NULL;
    rrdinstance_metadata_lock(instance);
    rrdlabels_flush(instance->rrdlabels);
    rrd_flag_set(instance, RRD_FLAG_DEMAND_LABELS | RRD_FLAG_OWN_LABELS);
    instance->labels_generation++;
    rrdinstance_metadata_unlock(instance);

    errors += sqlite3_trace_v2(db_context_meta, SQLITE_TRACE_STMT, label_trace, NULL) != SQLITE_OK;
    errors += names_case("destroyed-chart-outside-retention", "fixture_cached", "[]", 4098);
    errors += description_case("archived-description-unloaded", "fixture.cached", "Cached labels fixture", "KiB", 1);
    errors += names_case("names-archived-unloaded", "fixture_cached", "[\"fixture_cached\"]", 0);
    errors += sql_reads || !rrd_flag_check(instance, RRD_FLAG_DEMAND_LABELS);
    // One read serves both names, and every later request.
    errors += metadata_case((METADATA_CASE){"archived-cold", series, "\"cache_probe\":\"cache-value\"", .rows = 2, .sql_reads = 1});
    errors += rrd_flag_check(instance, RRD_FLAG_DEMAND_LABELS) != 0;
    errors += metadata_case((METADATA_CASE){"archived-hit", series, "\"cache_probe\":\"cache-value\"", .rows = 2, .sql_reads = 1});
    sqlite3_trace_v2(db_context_meta, 0, NULL, NULL);
    sql_reads = 0;

    rrdinstance_metadata_lock(instance);
    string_freez(instance->title);
    string_freez(instance->units);
    instance->title = string_strdupz("Changed description");
    instance->units = string_strdupz("changed units");
    rrdinstance_metadata_unlock(instance);
    errors += description_case("description-updated-strings", "fixture.cached", "Changed description", "changed units", 1);
    rrdinstance_release(instance_owner);
    rrdcontext_release(context_owner);
    return errors;
}

static int names_retention_fixture(void) {
    RRDSET *chart = fixture_chart("witness", "fixture.witness", "Name retention fixture", "units", 1);
    RRDDIM *first = rrddim_add(chart, "first", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDDIM *later = rrddim_add(chart, "later", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    fixture_store(first, 0, 1, 1, 1, 1, SP_FLAG_ORDINARY_SOURCE);
    storage_engine_store_change_collection_frequency(later->tiers[1].sch, 60);
    fixture_store(later, 1, 60, 60, 1, 60, SP_FLAG_ORDINARY_SOURCE);
    rrddim_finalize_collection_and_check_retention(first);
    rrddim_finalize_collection_and_check_retention(later);
    int errors = names_case("names-first-witness", "fixture_witness", "[\"fixture_witness\"]", 1);
    errors += names_case("names-later-tier-witness", "fixture_witness", "[\"fixture_witness\"]", 60);
    errors += names_case("names-retention-hole", "fixture_witness", "[]", 30);
    errors += names_case("names-no-retention", "fixture_witness", "[]", 90);
    rrdset_free(chart);
    return errors;
}

static int description_fixture(void) {
    int errors = description_case("description-both-types", "fixture.provider", "Provider fixture", "KiB", 2);
    errors += description_case("description-enough", "fixture.provider&limit_per_metric=1", "Provider fixture", "KiB", 1);
    RRDSET *chart = fixture_chart("description", "fixture.description", "Description without samples", "MiB", 1);
    RRDDIM *dimension = rrddim_add(chart, "empty", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDMETRIC *metric = rrdmetric_acquired_value(dimension->rrdcontexts.rrdmetric);
    RRDINSTANCE *instance = rrdinstance_acquired_value(chart->rrdcontexts.rrdinstance);
    const char *title = "Description without samples";
    errors += description_case("description-no-samples", "fixture.description", title, "MiB", 1);
    RRD_FLAGS *flags[] = {&metric->flags, &instance->flags, &instance->rc->flags};
    const char *names[] = {"description-deleted-metric", "description-deleted-instance", "description-deleted-context"};
    for(size_t i = 0; i < _countof(flags); i++) {
        RRD_FLAGS original = __atomic_load_n(flags[i], __ATOMIC_SEQ_CST);
        rrd_flags_replace_atomic(flags[i], original | RRD_FLAG_DELETED);
        errors += description_case(names[i], "fixture.description", title, "MiB", 0);
        rrd_flags_replace_atomic(flags[i], original);
    }
    rrdset_free(chart);
    chart = fixture_chart("description_empty", "fixture.description_empty", "Description without dimensions", "KiB", 1);
    errors += description_case("description-no-dimensions", "fixture.description_empty", "Description without dimensions", "KiB", 0);
    rrdset_free(chart);
    return errors;
}

typedef struct {
    const char *name, *matchers;
    // The series of the context `fixture.filter`, and those of `fixture_filter`.
    unsigned dotted, plain;
    // The contexts that the search looks at. With 2 it is at least 2.
    unsigned visited;
    // The answer when it is no result.
    const char *error;
} FILTER_CASE;

static int filter_case(FILTER_CASE test) {
    char query[256], target[768], part[128];
    snprintfz(query, sizeof(query), "count by(netdata_context)({%s})", test.matchers);
    char *encoded = url_encode(query);
    snprintfz(target, sizeof(target), "/api/v1/query?time=%" PRId64 "&stats=all&query=%s", FIXTURE_BASE + 1, encoded);
    freez(encoded);
    char *answer = fixture_get(target);
    int errors;
    if(test.error) errors = !strstr(answer, test.error);
    else {
        errors = !strstr(answer, "\"status\":\"success\"") ||
            fixture_count(answer, "\"metric\":") != !!test.dotted + !!test.plain;
        const struct { const char *context; unsigned series; } found[] = {
            {"fixture.filter", test.dotted}, {"fixture_filter", test.plain}};
        for(size_t i = 0; i < _countof(found); i++) {
            snprintfz(part, sizeof(part), "{\"netdata_context\":\"%s\"},\"value\":[%" PRId64 ",\"%u\"]",
                      found[i].context, FIXTURE_BASE + 1, found[i].series);
            errors += found[i].series && !strstr(answer, part);
        }
        const char *visited = strstr(answer, "\"contextsVisited\":");
        unsigned long number = visited ? strtoul(visited + strlen("\"contextsVisited\":"), NULL, 10) : ULONG_MAX;
        errors += !visited || (test.visited < 2 ? number != test.visited : number < 2);
    }
    if(errors) fprintf(stderr, "context filter %s: got %s\n", test.name, answer);
    freez(answer);
    printf("{\"context_filter_case\":\"%s\",\"errors\":%d}\n", test.name, errors);
    return errors;
}

static int context_filter_fixture(void) {
    RRDSET *charts[] = {
        fixture_chart("filter", "fixture.filter", "Context filter fixture", "units", 1),
        fixture_chart("filter_collision", "fixture_filter", "Context filter fixture", "units", 1),
    };
    RRDDIM *dimensions[2];
    for(size_t i = 0; i < 2; i++) {
        dimensions[i] = rrddim_add(charts[i], "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        fixture_store(dimensions[i], 0, 1, 5, 5, 1, SN_FLAG_NONE);
        rrddim_finalize_collection_and_check_retention(dimensions[i]);
    }
#define EXACT "__name__=\"fixture.filter\""
#define ALIAS "__name__=\"fixture_filter\""
#define CONTEXT "netdata_context=\"fixture.filter\""
    static const FILTER_CASE cases[] = {
        {"exact", EXACT, .dotted = 1, .visited = 1},
        {"alias-collision", ALIAS, .dotted = 1, .plain = 1, .visited = 2},
        {"absent-key", "netdata_context=\"fixture.not_in_catalogue\"", .visited = 0},
        {"embedded-nul", "netdata_context=\"fixture.filter\\x00suffix\"", .visited = 0},
        {"one-alias-must-match-all", EXACT "," ALIAS, .visited = 1},
        {"context-and-alias", CONTEXT "," ALIAS, .dotted = 1, .visited = 1},
        {"one-name-survives", CONTEXT ",__name__!=\"fixture_filter\"", .dotted = 1, .visited = 1},
        {"both-names-excluded", CONTEXT ",__name__!=\"fixture.filter\",__name__!=\"fixture_filter\"", .visited = 1},
        {"dimension-equal", CONTEXT ",netdata_dimension_id=\"value\"", .dotted = 2, .visited = 1},
        {"dimension-excluded", CONTEXT ",netdata_dimension_id!=\"value\"", .visited = 1},
        {"host-excluded", CONTEXT ",netdata_host_id=\"absent-host\"", .visited = 0},
    };
    int errors = 0;
    for(size_t i = 0; i < _countof(cases); i++) errors += filter_case(cases[i]);

    // A metric without a UUID has no samples: its chart changed context.
    RRDINSTANCE *instance = rrdinstance_acquired_value(charts[0]->rrdcontexts.rrdinstance);
    RRDMETRIC *metric = rrdmetric_acquired_value(dimensions[0]->rrdcontexts.rrdmetric);
    rrdinstance_metadata_lock(instance);
    UUIDMAP_ID saved_uuid = metric->uuid;
    metric->uuid = 0;
    rrdinstance_metadata_unlock(instance);
    errors += filter_case((FILTER_CASE){"metric-without-uuid", EXACT, .visited = 1});
    rrdinstance_metadata_lock(instance);
    metric->uuid = saved_uuid;
    rrdinstance_metadata_unlock(instance);

    // A host that is not ready is an error, even when the filter excludes it.
    RRD_CONTEXT_LOAD_STATE saved_load = __atomic_load_n(&localhost->rrdctx.initial_load, __ATOMIC_ACQUIRE);
    __atomic_store_n(&localhost->rrdctx.initial_load, RRD_CONTEXT_LOAD_UNAVAILABLE, __ATOMIC_RELEASE);
    errors += filter_case((FILTER_CASE){"readiness-before-filter", CONTEXT ",netdata_host_id=\"absent-host\"",
                                        .error = "initial host metadata load is unavailable"});
    __atomic_store_n(&localhost->rrdctx.initial_load, saved_load, __ATOMIC_RELEASE);
#undef EXACT
#undef ALIAS
#undef CONTEXT
    for(size_t i = 0; i < 2; i++) rrdset_free(charts[i]);
    return errors;
}

// PromQL finds `series` series with the contexts that match `contexts`, all of `context`.
static bool promql_finds(const char *contexts, const char *context, unsigned series) {
    char query[256], target[512], expected[256] = "\"result\":[]";
    snprintfz(query, sizeof(query), "count by(netdata_context)({__name__=~\"%s\",__name__=~\"fixture[.].*\"})", contexts);
    char *encoded = url_encode(query);
    snprintfz(target, sizeof(target), "/api/v1/query?time=%" PRId64 "&query=%s", FIXTURE_BASE + 4, encoded);
    freez(encoded);
    if(series)
        snprintfz(expected, sizeof(expected), "\"result\":[{\"metric\":{\"netdata_context\":\"%s\"},\"value\":[%" PRId64 ",\"%u\"]}]",
                  context, FIXTURE_BASE + 4, series);
    return http_answers(target, expected);
}

static bool data_has(const char *context, const char *expected) {
    char target[256];
    snprintfz(target, sizeof(target), "/api/v3/data?scope_contexts=%s&after=%" PRId64 "&before=%" PRId64 "&points=1&group_by=dimension",
              context, FIXTURE_BASE, FIXTURE_BASE + 4);
    return http_answers(target, expected);
}

static int moved_chart_case(const char *name, int errors, const char *context, const char *left) {
    errors += !promql_finds(left, NULL, 0) + !promql_finds(context, context, 2) + !promql_finds("fixture[.]moved_.*", context, 2);
    errors += !data_has(context, "\"id\":\"gone\"") + !data_has(left, "\"labels\":[\"time\"]");
    printf("{\"moved_chart_case\":\"%s\",\"errors\":%d}\n", name, errors);
    return errors;
}

static RRDSET *moved_chart(const char *context) {
    return fixture_chart("moving", context, "Moved chart fixture", "units", 1);
}

static int move_errors;

// The chart's row in the metadata database is stored again only when the chart moves.
static void move_chart(RRDSET *chart) {
    char *first = strdupz(string2str(chart->context));
    rrdset_flag_clear(chart, RRDSET_FLAG_METADATA_UPDATE);
    move_errors += moved_chart(first) != chart || rrdset_flag_check(chart, RRDSET_FLAG_METADATA_UPDATE);
    move_errors += moved_chart("fixture.moved_second") != chart || !rrdset_flag_check(chart, RRDSET_FLAG_METADATA_UPDATE);
    freez(first);
}

#ifdef NETDATA_RUST_AGENT_TESTS
static int move_during_read(RRDSET *chart) {
    // The search gives the other name of the found metric, leaves the other metric out, and does not fail.
    return search((SEARCH){.chart = chart, .change = move_chart, .labels = {"\"netdata_context\":\"fixture.moved_first\""}},
                  "{netdata_context=\"fixture.moved_first\"}", 2, 8) + move_errors;
}

static int move_during_wide_read(RRDSET *chart) {
    // The found metric does not come again in the second context, and the other one comes there.
    return search_case("moved-chart-found-once", (SEARCH){.chart = chart, .change = move_chart},
                       "{netdata_context=~\"fixture[.]moved_.*\"}", 4, 16) + move_errors;
}
#else
static int move_during_read(RRDSET *chart) {
    move_chart(chart);
    return move_errors;
}

static int move_during_wide_read(RRDSET *chart) {
    return move_during_read(chart);
}
#endif

// A collector defines a chart again with another context: all its samples belong to that context.
static int moved_chart_fixture(void) {
    const char *first = "fixture.moved_first", *second = "fixture.moved_second";
    RRDSET *chart = moved_chart(first);
    RRDDIM *dimension = rrddim_add(chart, "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDDIM *gone = rrddim_add(chart, "gone", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    for(unsigned i = 1; i <= 4; i++) {
        fixture_store(dimension, 0, i, 5, 5, 1, SN_FLAG_NONE);
        fixture_store(gone, 0, i, 5, 5, 1, SN_FLAG_NONE);
    }
    const UUIDMAP_ID gone_uuid = gone->uuid; // the metric keeps it in the map
    // This dimension is not collected any more. Its samples stay.
    rrddim_finalize_collection_and_check_retention(gone);
    rrddim_free(chart, gone);
    int errors = moved_chart_case("before", 0, first, second);
    errors += moved_chart_case("moved", move_during_read(chart), second, first);

    // What the contexts worker does within a second, after a database rotation and after a child disconnected.
    rrdcontext_recalculate_host_retention(localhost, RRD_FLAG_NONE, false);
    errors += moved_chart_case("worker", 0, second, first);
    rrdcontext_recalculate_host_retention(localhost, RRD_FLAG_UPDATE_REASON_DB_ROTATION, false);
    errors += moved_chart_case("rotation", 0, second, first);
    rrdcontext_recalculate_host_retention(localhost, RRD_FLAG_UPDATE_REASON_DISCONNECTED_CHILD, false);
    errors += moved_chart_case("child-disconnected", 0, second, first);

    moved_chart(first);
    rrdcontext_recalculate_host_retention(localhost, RRD_FLAG_NONE, false);
    errors += moved_chart_case("returned", 0, first, second);

    // The emptied instance is removed.
    errors += move_during_wide_read(chart);
    rrdcontext_recalculate_host_retention(localhost, RRD_FLAG_NONE, false);
    rrdcontext_garbage_collect_single_host(localhost, false);
    RRDCONTEXT *emptied = dictionary_get(localhost->rrdctx.contexts, first);
    errors += moved_chart_case("clean-up", emptied && dictionary_entries(emptied->rrdinstances), second, first);

    // The other dimension is collected again, and continues its samples.
    gone = rrddim_add(chart, "gone", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    errors += moved_chart_case("collected-again", gone->uuid != gone_uuid, second, first);

    rrddim_finalize_collection_and_check_retention(gone);
    rrddim_finalize_collection_and_check_retention(dimension);
    rrdset_free(chart);
    return errors;
}

// A metric is not without samples because it, its instance or its context has the flag that says so.
static int flagged_chart_case(const char *name, RRDSET *chart, RRDDIM *dimension, bool flagged) {
    const char *context = string2str(chart->context);
    int errors = !flagged + !promql_finds(context, context, 1);
    printf("{\"flagged_chart_case\":\"%s\",\"errors\":%d}\n", name, errors);
    rrddim_finalize_collection_and_check_retention(dimension);
    rrdset_free(chart);
    return errors;
}

static int flagged_chart_fixture(void) {
    // The worker looks at a new chart before it has a sample.
    RRDSET *chart = fixture_chart("fresh", "fixture.fresh", "Flagged chart fixture", "units", 1);
    RRDDIM *dimension = rrddim_add(chart, "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    rrdcontext_recalculate_host_retention(localhost, RRD_FLAG_NONE, false);
    fixture_store(dimension, 0, 4, 5, 5, 1, SN_FLAG_NONE);
    int errors = flagged_chart_case("new", chart, dimension,
                                    rrd_flag_is_deleted(rrdcontext_acquired_value(chart->rrdcontexts.rrdcontext)));

    // All samples of a dimension expire, and then it is collected again.
    chart = fixture_chart("idle", "fixture.idle", "Flagged chart fixture", "units", 1);
    dimension = rrddim_add(chart, "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    fixture_store(dimension, 0, 1, 5, 5, 1, SN_FLAG_NONE);
    rrdcontext_recalculate_host_retention(localhost, RRD_FLAG_NONE, false);
    RRDMETRIC *metric = rrdmetric_acquired_value(dimension->rrdcontexts.rrdmetric);
    for(size_t tier = 0; tier < nd_profile.storage_tiers; tier++)
        localhost->db[tier].eng->api.metric_retention_delete_by_id(localhost->db[tier].si, rrdmetric_uuid_id(metric));
    rrdcontext_recalculate_host_retention(localhost, RRD_FLAG_UPDATE_REASON_DB_ROTATION, false);
    fixture_store(dimension, 0, 4, 5, 5, 1, SN_FLAG_NONE);
    rrdcontext_recalculate_host_retention(localhost, RRD_FLAG_UPDATE_REASON_DB_ROTATION, false);
    errors += flagged_chart_case("expired", chart, dimension, rrd_flag_is_deleted(metric));
    return errors;
}

int promql_metadata_reference_fixture(RRDSET *chart) {
    int errors = names_case("names-one-context", "{__name__=~\"fixture[._]provider\"}", "[\"fixture.provider\",\"fixture_provider\"]", 0);
    return errors + live_chart_fixture(chart) + archived_chart_fixture() + names_retention_fixture() + description_fixture() +
        changed_labels_fixture() + context_filter_fixture() + moved_chart_fixture() + flagged_chart_fixture() +
        agent_cases_fixture();
}

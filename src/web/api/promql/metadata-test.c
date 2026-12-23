// SPDX-License-Identifier: GPL-3.0-or-later

#include "provider-test.h"
#include "body.h"
#include "database/contexts/rrdcontext-internal.h"
#include "web/server/web_client_cache.h"

extern sqlite3 *db_context_meta;

// Reads of archived chart labels.
static unsigned sql_reads;

typedef struct {
    const char *wanted;
    STRING *name, *value;
} LABEL_STRINGS;

static int retain_label(STRING *name, STRING *value, RRDLABEL_SRC source __maybe_unused, void *data) {
    LABEL_STRINGS *label = data;
    if(strcmp(string2str(name), label->wanted)) return 0;
    label->name = string_dup(name);
    label->value = string_dup(value);
    return 1;
}

static LABEL_STRINGS label_strings(RRDLABELS *labels, const char *wanted) {
    LABEL_STRINGS label = {.wanted = wanted};
    rrdlabels_walkthrough_read_string(labels, retain_label, &label);
    return label;
}

static void label_strings_free(LABEL_STRINGS *label) {
    string_freez(label->name);
    string_freez(label->value);
}

// The reader lends the Agent's own strings and copies none.
static bool lent(netdata_promql_bytes_t bytes, const char *text) {
    return bytes.data == (const uint8_t *)text && bytes.len == strlen(text);
}

static int check_value(const netdata_promql_series_t *series, const char *name, STRING *value) {
    const netdata_promql_label_t *label = fixture_label(series, name);
    return !label || !lent(label->value, string2str(value));
}

typedef struct {
    const char *name, *metric, *dimension;
    netdata_promql_bounds_t bounds;
    bool names_only;
    unsigned rows, sql_reads;
    int (*check)(void *data, const netdata_promql_series_t *series, unsigned row);
    void *data;
} SELECTION_CASE;

static int selection_case(SELECTION_CASE test) {
    FIXTURE_READER fixture = {0};
    if(!test.bounds.end_ms) test.bounds = (netdata_promql_bounds_t){fixture_ms(0) + 1, fixture_ms(4097)};
    fixture_open(&fixture, (netdata_promql_read_t){.bounds = test.bounds, .names_only = test.names_only});
    const netdata_promql_matcher_t matchers[] = {
        fixture_matcher("__name__", test.metric),
        fixture_matcher("netdata_dimension_id", test.dimension),
    };
    void *selection = fixture_select(&fixture, matchers, test.dimension ? 2 : 1);
    netdata_promql_series_t series;
    netdata_promql_status_t status;
    unsigned rows = 0;
    int errors = 0;
    while((status = fixture.reader.selection_next(selection, &series)) == NETDATA_PROMQL_STATUS_OK) {
        if(test.check) errors += test.check(test.data, &series, rows);
        rows++;
        fixture.reader.series_close(series.handle);
    }
    fixture.reader.selection_close(selection);
    fixture.reader.close(fixture.reader.context);
    errors += status != NETDATA_PROMQL_STATUS_END || rows != test.rows || sql_reads != test.sql_reads || fixture_samples_read(&fixture);
    printf("{\"metadata_ref_case\":\"%s\",\"errors\":%d,\"rows\":%u}\n", test.name, errors, rows);
    return errors;
}

typedef struct {
    RRDSET *chart;
    RRDDIM *dimension;
    STRING *chart_name;
    LABEL_STRINGS label;
} LIVE_CHART;

static int check_live_chart(void *data, const netdata_promql_series_t *series, unsigned row) {
    LIVE_CHART *live = data;
    const netdata_promql_label_t *label = fixture_label(series, live->label.wanted);
    int errors = check_value(series, "netdata_context", live->chart->context) +
        check_value(series, "netdata_chart_name", live->chart_name) +
        check_value(series, "netdata_dimension_name", live->dimension->name) +
        check_value(series, "netdata_units", live->chart->units) + check_value(series, live->label.wanted, live->label.value);
    errors += !label || !lent(label->name, string2str(live->label.name));
    if(!row) {
        // The second name of the series keeps the strings of the first.
        rrdset_reset_name(live->chart, "reference_changed");
        rrdlabels_add(live->chart->rrdlabels, live->label.wanted, "changed-value", RRDLABEL_SRC_AUTO);
        errors += live->chart->name == live->chart_name;
    }
    return errors;
}

static int check_names_only(void *context, const netdata_promql_series_t *series, unsigned row __maybe_unused) {
    return check_value(series, "netdata_context", context) || series->label_count != 2 || !fixture_label(series, "__name__");
}

static int check_stored_label(void *data, const netdata_promql_series_t *series, unsigned row __maybe_unused) {
    LABEL_STRINGS *label = data;
    return check_value(series, label->wanted, label->value);
}

static int check_archived_label(void *instance, const netdata_promql_series_t *series, unsigned row __maybe_unused) {
    LABEL_STRINGS label = label_strings(((RRDINSTANCE *)instance)->rrdlabels, "cache_probe");
    int errors = strcmp(string2str(label.value), "cache-value") || check_value(series, "cache_probe", label.value);
    label_strings_free(&label);
    return errors;
}

static int live_chart_fixture(RRDSET *chart, RRDDIM *dimension) {
    rrdlabels_add(chart->rrdlabels, "shared_reference", "original-value", RRDLABEL_SRC_AUTO);
    LIVE_CHART live = {chart, dimension, string_dup(chart->name), label_strings(chart->rrdlabels, "shared_reference")};
    int errors = selection_case((SELECTION_CASE){
        "immutable-source-views", "fixture_provider", "gauge", .rows = 2, .check = check_live_chart, .data = &live});
    errors += selection_case((SELECTION_CASE){
        "names-one-context", "fixture_provider", .names_only = true, .rows = 2, .check = check_names_only, .data = chart->context});
    rrdset_reset_name(chart, string2str(live.chart_name));
    rrdlabels_add(chart->rrdlabels, "shared_reference", "original-value", RRDLABEL_SRC_AUTO);
    string_freez(live.chart_name);
    label_strings_free(&live.label);
    return errors;
}

static int label_trace(unsigned event, void *context __maybe_unused, void *statement, void *unused __maybe_unused) {
    const char *sql = event == SQLITE_TRACE_STMT ? sqlite3_sql(statement) : NULL;
    if(sql && strstr(sql, "SELECT l.label_key, l.label_value, l.source_type FROM meta.chart_label")) sql_reads++;
    return 0;
}

typedef enum { DESCRIPTION_NORMAL, DESCRIPTION_MUTATE, DESCRIPTION_CANCEL, DESCRIPTION_ENOUGH } DESCRIPTION_MODE;

typedef struct {
    FIXTURE_READER fixture;
    RRDINSTANCE *instance;
    const char *help, *unit;
    DESCRIPTION_MODE mode;
    unsigned rows;
    int errors;
} DESCRIPTION_PROBE;

static bool description_row(void *context, const netdata_promql_description_t *description) {
    DESCRIPTION_PROBE *probe = context;
    probe->errors += !lent(description->help, probe->help) || !lent(description->unit, probe->unit);
    if(probe->mode == DESCRIPTION_MUTATE && !probe->rows) {
        char help[64], unit[64];
        snprintfz(help, sizeof(help), "%s", probe->help);
        snprintfz(unit, sizeof(unit), "%s", probe->unit);
        rrdinstance_metadata_lock(probe->instance);
        string_freez(probe->instance->title);
        string_freez(probe->instance->units);
        probe->instance->title = string_strdupz("Changed description");
        probe->instance->units = string_strdupz("changed units");
        rrdinstance_metadata_unlock(probe->instance);
        // Only the references of the reader still keep the replaced strings.
        probe->errors += promql_label_compare(description->help, promql_bytes(help)) ||
            promql_label_compare(description->unit, promql_bytes(unit));
    }
    probe->rows++;
    if(probe->mode == DESCRIPTION_CANCEL) probe->fixture.stop = true;
    return probe->mode != DESCRIPTION_ENOUGH;
}

static int description_case(RRDINSTANCE *instance, const char *name, unsigned rows, DESCRIPTION_MODE mode) {
    DESCRIPTION_PROBE probe = {.instance = instance, .mode = mode};
    rrdinstance_metadata_lock(instance);
    probe.help = string2str(instance->title);
    probe.unit = string2str(instance->units);
    rrdinstance_metadata_unlock(instance);
    const netdata_promql_reader_t *reader = &probe.fixture.reader;
    fixture_open(&probe.fixture, (netdata_promql_read_t){.bounds = {INT64_MIN, INT64_MAX}});
    netdata_promql_status_t status = reader->describe(reader->context, promql_bytes(string2str(instance->rc->id)), description_row, &probe);
    reader->close(reader->context);
    int errors = probe.errors + (probe.rows != rows) + (fixture_samples_read(&probe.fixture) != 0) +
        (status != (mode == DESCRIPTION_CANCEL ? NETDATA_PROMQL_STATUS_CANCELLED : NETDATA_PROMQL_STATUS_OK));
    printf("{\"metadata_description_case\":\"%s\",\"errors\":%d,\"rows\":%u}\n", name, errors, probe.rows);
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
    LABEL_STRINGS label = label_strings(chart->rrdlabels, "cache_probe");
    rrdset_free(chart);
    RRDSET_ACQUIRED *indexed = rrdset_acquire(localhost, "promql_fixture.cached");
    errors += !retiring || indexed != NULL;
    rrdset_acquired_release(indexed);
    errors += selection_case((SELECTION_CASE){
        "retiring-chart-stored-row", "fixture_cached", .rows = 2, .check = check_stored_label, .data = &label});
    label_strings_free(&label);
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
    errors += selection_case((SELECTION_CASE){"destroyed-chart-outside-retention", "fixture_cached",
        .bounds = {fixture_ms(4098), fixture_ms(4098)}, .names_only = true});
    errors += description_case(instance, "archived-description-unloaded", 1, DESCRIPTION_NORMAL);
    errors += selection_case((SELECTION_CASE){"names-archived-unloaded", "fixture_cached",
        .names_only = true, .rows = 2, .check = check_names_only, .data = instance->rc->id});
    errors += !rrd_flag_check(instance, RRD_FLAG_DEMAND_LABELS);
    // One read serves both names, and every later request.
    errors += selection_case((SELECTION_CASE){"archived-cold", "fixture_cached",
        .rows = 2, .sql_reads = 1, .check = check_archived_label, .data = instance});
    errors += rrd_flag_check(instance, RRD_FLAG_DEMAND_LABELS) != 0;
    errors += selection_case((SELECTION_CASE){"archived-hit", "fixture_cached",
        .rows = 2, .sql_reads = 1, .check = check_archived_label, .data = instance});
    sqlite3_trace_v2(db_context_meta, 0, NULL, NULL);
    sql_reads = 0;
    errors += description_case(instance, "description-frozen-strings", 1, DESCRIPTION_MUTATE);
    errors += description_case(instance, "description-updated-strings", 1, DESCRIPTION_NORMAL);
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
    const struct { const char *name; int second; unsigned rows; } cases[] = {
        {"names-first-witness", 1, 2}, {"names-later-tier-witness", 60, 2},
        {"names-retention-hole", 30, 0}, {"names-no-retention", 90, 0},
    };
    int errors = 0;
    for(size_t i = 0; i < _countof(cases); i++)
        errors += selection_case((SELECTION_CASE){cases[i].name, "fixture_witness",
            .bounds = {fixture_ms(cases[i].second), fixture_ms(cases[i].second)}, .names_only = true,
            .rows = cases[i].rows, .check = check_names_only, .data = chart->context});
    rrdset_free(chart);
    return errors;
}

static int description_fixture(RRDSET *provider) {
    int errors = description_case(rrdinstance_acquired_value(provider->rrdcontexts.rrdinstance),
                                  "description-both-types", 2, DESCRIPTION_NORMAL);
    errors += description_case(rrdinstance_acquired_value(provider->rrdcontexts.rrdinstance),
                               "description-enough", 1, DESCRIPTION_ENOUGH);
    RRDSET *chart = fixture_chart("description", "fixture.description", "Description without samples", "MiB", 1);
    RRDDIM *dimension = rrddim_add(chart, "empty", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDMETRIC *metric = rrdmetric_acquired_value(dimension->rrdcontexts.rrdmetric);
    RRDINSTANCE *instance = rrdinstance_acquired_value(chart->rrdcontexts.rrdinstance);
    errors += description_case(instance, "description-no-samples", 1, DESCRIPTION_NORMAL);
    errors += description_case(instance, "description-cancel-after-row", 1, DESCRIPTION_CANCEL);
    RRD_FLAGS *flags[] = {&metric->flags, &instance->flags, &instance->rc->flags};
    const char *names[] = {"description-deleted-metric", "description-deleted-instance", "description-deleted-context"};
    for(size_t i = 0; i < _countof(flags); i++) {
        RRD_FLAGS original = __atomic_load_n(flags[i], __ATOMIC_SEQ_CST);
        rrd_flags_replace_atomic(flags[i], original | RRD_FLAG_DELETED);
        errors += description_case(instance, names[i], 0, DESCRIPTION_NORMAL);
        rrd_flags_replace_atomic(flags[i], original);
    }
    rrdset_free(chart);
    chart = fixture_chart("description_empty", "fixture.description_empty", "Description without dimensions", "KiB", 1);
    errors += description_case(rrdinstance_acquired_value(chart->rrdcontexts.rrdinstance),
                               "description-no-dimensions", 0, DESCRIPTION_NORMAL);
    rrdset_free(chart);
    return errors;
}

static int changed_labels_during_selection(FIXTURE_READER *fixture) {
    RRDSET *chart = fixture_chart("shared_labels", "fixture_shared_labels", "Labels changing during selection", "units", 1);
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
    const netdata_promql_matcher_t exact = fixture_matcher("__name__", "fixture_shared_labels");
    void *selection = fixture_select(fixture, &exact, 1);
    netdata_promql_series_t rows[3];
    const PROMQL_PHYSICAL *physical[3];
    for(size_t i = 0; i < 3; i++) {
        if(i == 2) {
            // A removal may leave the chart-label version unchanged.
            rrdlabels_flush(chart->rrdlabels);
            rrdlabels_add(localhost->rrdlabels, "changing_host", "after", RRDLABEL_SRC_AUTO);
        }
        if(fixture->reader.selection_next(selection, &rows[i]) != NETDATA_PROMQL_STATUS_OK) fatal("PromQL fixture: a series is missing");
        physical[i] = ((PROMQL_SERIES *)rows[i].handle)->physical;
    }
    fixture->reader.selection_close(selection);
    rrdlabels_migrate_to_these(localhost->rrdlabels, saved);
    rrdlabels_destroy(saved);
    int errors = physical[0]->chart_labels != physical[1]->chart_labels || physical[0]->host_labels != physical[1]->host_labels;
    errors += physical[0]->chart_labels == physical[2]->chart_labels || physical[0]->host_labels == physical[2]->host_labels;
    for(size_t i = 0; i < 3; i++) {
        errors += i < 2 ? !fixture_label_is(&rows[i], "netdata_chart_label_netdata_changing", "present") :
                          fixture_label(&rows[i], "netdata_chart_label_netdata_changing") != NULL;
        errors += !fixture_label_is(&rows[i], "netdata_host_label_changing_host", i < 2 ? "before" : "after");
        fixture->reader.series_close(rows[i].handle);
    }
    rrdset_free(chart);
    if(errors) fprintf(stderr, "labels that change during a selection: %d errors\n", errors);
    return errors;
}

typedef struct {
    const char *name;
    netdata_promql_matcher_t matchers[3];
    unsigned rows;
    netdata_promql_status_t status;
    // Of every row, when there is one.
    const char *context;
} FILTER_SCAN;

static int filter_scan(FIXTURE_READER *fixture, FILTER_SCAN scan, netdata_promql_series_t *retained) {
    size_t count = 0;
    while(count < _countof(scan.matchers) && scan.matchers[count].name.len) count++;
    fixture->provider.usage.selection = (netdata_promql_selection_usage_t){0};
    void *selection = fixture_select(fixture, scan.matchers, count);
    netdata_promql_series_t series;
    netdata_promql_status_t status;
    unsigned rows = 0;
    int errors = 0;
    while((status = fixture->reader.selection_next(selection, &series)) == NETDATA_PROMQL_STATUS_OK) {
        errors += scan.context && !fixture_label_is(&series, "netdata_context", scan.context);
        if(retained && !rows) *retained = series;
        else fixture->reader.series_close(series.handle);
        rows++;
    }
    fixture->reader.selection_close(selection);
    errors += status != scan.status || rows != scan.rows;
    if(errors) fprintf(stderr, "context filter %s: %u rows, status %u, %d errors\n", scan.name, rows, status, errors);
    return errors;
}

static netdata_promql_matcher_t not_equal(netdata_promql_matcher_t matcher) {
    matcher.kind = NETDATA_PROMQL_MATCH_KIND_NOT_EQUAL;
    return matcher;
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
    RRDSET *chart = charts[0];
    FIXTURE_READER fixture = {0};
    fixture_open(&fixture, (netdata_promql_read_t){.bounds = {fixture_ms(0), fixture_ms(10)}, .count_selection = true});
    const uint64_t *visited = &fixture.provider.usage.selection.contexts_visited;
    int errors = changed_labels_during_selection(&fixture);

    const netdata_promql_matcher_t exact = fixture_matcher("__name__", "fixture.filter");
    const netdata_promql_matcher_t alias = fixture_matcher("__name__", "fixture_filter");
    const netdata_promql_matcher_t context = fixture_matcher("netdata_context", "fixture.filter");
    const netdata_promql_matcher_t dimension = fixture_matcher("netdata_dimension_id", "value");
    const netdata_promql_matcher_t other_host = fixture_matcher("netdata_host_id", "absent-host");
    const netdata_promql_status_t end = NETDATA_PROMQL_STATUS_END, failed = NETDATA_PROMQL_STATUS_FAILED;
    errors += filter_scan(&fixture, (FILTER_SCAN){"exact", {exact}, .rows = 2, end, "fixture.filter"}, NULL);
    errors += *visited != 1;
    errors += filter_scan(&fixture, (FILTER_SCAN){"alias-collision", {alias}, .rows = 3, end}, NULL);
    errors += *visited < 2;
    errors += filter_scan(&fixture, (FILTER_SCAN){"absent-key",
        {fixture_matcher("netdata_context", "fixture.not_in_catalogue")}, .rows = 0, end}, NULL);
    errors += *visited != 0;
    static const uint8_t embedded[] = "fixture.filter\0suffix";
    netdata_promql_matcher_t with_nul = context;
    with_nul.value = (netdata_promql_bytes_t){embedded, sizeof(embedded) - 1};
    errors += filter_scan(&fixture, (FILTER_SCAN){"embedded-nul", {with_nul}, .rows = 0, end}, NULL);
    errors += *visited < 2;
    errors += filter_scan(&fixture, (FILTER_SCAN){"one-alias-must-match-all", {exact, alias}, .rows = 0, end}, NULL);
    errors += filter_scan(&fixture, (FILTER_SCAN){"context-and-alias", {context, alias}, .rows = 2, end, "fixture.filter"}, NULL);
    errors += *visited != 1;
    errors += filter_scan(&fixture, (FILTER_SCAN){"one-name-survives", {context, not_equal(alias)}, .rows = 2, end, "fixture.filter"}, NULL);
    errors += filter_scan(&fixture, (FILTER_SCAN){"both-names-excluded", {context, not_equal(exact), not_equal(alias)}, .rows = 0, end}, NULL);
    errors += filter_scan(&fixture, (FILTER_SCAN){"dimension-equal", {context, dimension}, .rows = 2, end, "fixture.filter"}, NULL);
    errors += filter_scan(&fixture, (FILTER_SCAN){"dimension-excluded", {context, not_equal(dimension)}, .rows = 0, end}, NULL);
    errors += filter_scan(&fixture, (FILTER_SCAN){"host-excluded", {context, other_host}, .rows = 0, end}, NULL);

    // A metric without a UUID has no samples: its chart changed context.
    RRDINSTANCE *instance = rrdinstance_acquired_value(chart->rrdcontexts.rrdinstance);
    RRDMETRIC *metric = rrdmetric_acquired_value(dimensions[0]->rrdcontexts.rrdmetric);
    rrdinstance_metadata_lock(instance);
    UUIDMAP_ID saved_uuid = metric->uuid;
    metric->uuid = 0;
    rrdinstance_metadata_unlock(instance);
    errors += filter_scan(&fixture, (FILTER_SCAN){"metric-without-uuid", {exact}, .rows = 0, end}, NULL);
    rrdinstance_metadata_lock(instance);
    metric->uuid = saved_uuid;
    rrdinstance_metadata_unlock(instance);

    // A host that is not ready is an error, even when the filter excludes it.
    RRD_CONTEXT_LOAD_STATE saved_load = __atomic_load_n(&localhost->rrdctx.initial_load, __ATOMIC_ACQUIRE);
    __atomic_store_n(&localhost->rrdctx.initial_load, RRD_CONTEXT_LOAD_UNAVAILABLE, __ATOMIC_RELEASE);
    errors += filter_scan(&fixture, (FILTER_SCAN){"readiness-before-filter", {context, other_host}, .rows = 0, failed}, NULL);
    __atomic_store_n(&localhost->rrdctx.initial_load, saved_load, __ATOMIC_RELEASE);

    netdata_promql_series_t retained = {0};
    errors += filter_scan(&fixture, (FILTER_SCAN){"retain-before-move", {exact}, .rows = 2, end, "fixture.filter"}, &retained);
    RRDINSTANCE_ACQUIRED *old_instance = rrdinstance_acquired_dup(chart->rrdcontexts.rrdinstance);
    RRDCONTEXT_ACQUIRED *old_context = rrdcontext_acquired_dup(chart->rrdcontexts.rrdcontext);
    string_freez(chart->context);
    chart->context = string_strdupz("fixture.moved");
    rrdinstance_from_rrdset(chart);
    errors += rrdmetric_acquired_value(dimensions[0]->rrdcontexts.rrdmetric)->uuid != saved_uuid;
    // Model collection of the old metadata after the real context migration.
    dictionary_del(rrdinstance_acquired_value(old_instance)->rrdmetrics, "value");
    errors += filter_scan(&fixture, (FILTER_SCAN){"old-context-not-rediscovered", {exact}, .rows = 0, end}, NULL);
    const netdata_promql_matcher_t moved = fixture_matcher("netdata_context", "fixture.moved");
    errors += filter_scan(&fixture, (FILTER_SCAN){"new-context-keeps-frozen-labels", {moved}, .rows = 2, end, "fixture.filter"}, NULL);
    if(retained.handle) fixture.reader.series_close(retained.handle);
    rrdinstance_release(old_instance);
    rrdcontext_release(old_context);

    void *selection = fixture_select(&fixture, &moved, 1);
    netdata_promql_series_t series;
    fixture.stop = true;
    errors += fixture.reader.selection_next(selection, &series) != NETDATA_PROMQL_STATUS_CANCELLED;
    fixture.reader.selection_close(selection);
    fixture.reader.close(fixture.reader.context);
    for(size_t i = 0; i < 2; i++) rrdset_free(charts[i]);
    printf("{\"metadata_ref_case\":\"context-prefilters\",\"errors\":%d,\"rows\":0}\n", errors);
    return errors;
}

static bool never_interrupted(struct web_client *client __maybe_unused, void *data __maybe_unused) { return false; }

// Whether the answer of this Agent to an HTTP request contains `expected`.
static bool http_answers(const char *target, const char *expected) {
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
    bool found = strstr(answer, expected) != NULL;
    if(!found) fprintf(stderr, "%s: expected %s, got %s\n", target, expected, answer);
    freez(answer);
    web_client_free(client);
    return found;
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

// Reads with PromQL while the chart moves. The chart's row in the metadata database is stored again only when it moves.
static int move_during_read(RRDSET *chart, const char *first, const char *second) {
    FIXTURE_READER fixture = {0};
    const netdata_promql_bounds_t bounds = {fixture_ms(0), fixture_ms(10)};
    fixture_open(&fixture, (netdata_promql_read_t){.bounds = bounds});
    const netdata_promql_matcher_t matcher = fixture_matcher("netdata_context", first);
    void *selection = fixture_select(&fixture, &matcher, 1), *cursor = NULL;
    netdata_promql_series_t series, other;
    if(fixture.reader.selection_next(selection, &series) != NETDATA_PROMQL_STATUS_OK) fatal("PromQL fixture: the chart has no series");

    rrdset_flag_clear(chart, RRDSET_FLAG_METADATA_UPDATE);
    int errors = moved_chart(first) != chart || rrdset_flag_check(chart, RRDSET_FLAG_METADATA_UPDATE);
    errors += moved_chart(second) != chart || !rrdset_flag_check(chart, RRDSET_FLAG_METADATA_UPDATE);

    // The walk gives the other name of the found metric, leaves the other metric out, and does not fail.
    unsigned rows = 0;
    netdata_promql_status_t status;
    while((status = fixture.reader.selection_next(selection, &other)) == NETDATA_PROMQL_STATUS_OK) {
        fixture.reader.series_close(other.handle);
        rows++;
    }
    errors += status != NETDATA_PROMQL_STATUS_END || rows != 1;
    // The samples of the found metric stay readable.
    errors += fixture.reader.cursor_open(series.handle, bounds, &cursor) != NETDATA_PROMQL_STATUS_OK;
    if(cursor) fixture.reader.cursor_close(cursor);
    fixture.reader.series_close(series.handle);
    fixture.reader.selection_close(selection);
    fixture.reader.close(fixture.reader.context);
    return errors;
}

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
    errors += moved_chart_case("moved", move_during_read(chart, first, second), second, first);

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
    moved_chart(second);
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

int promql_metadata_reference_fixture(RRDSET *chart, RRDDIM *dimension) {
    return live_chart_fixture(chart, dimension) + archived_chart_fixture() + names_retention_fixture() +
        description_fixture(chart) + context_filter_fixture() + moved_chart_fixture() + flagged_chart_fixture();
}

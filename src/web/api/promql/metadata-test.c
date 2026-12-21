// SPDX-License-Identifier: GPL-3.0-or-later

#include "provider-internal.h"
#include "database/contexts/rrdcontext-internal.h"
#include "database/rrddim-collection.h"

#define REFERENCE_BASE INT64_C(1700002800)
extern sqlite3 *db_context_meta;

typedef struct {
    RRDSET *chart;
    RRDDIM *dimension;
    RRDINSTANCE *instance;
    STRING *chart_name, *label_name, *label_value;
    uint64_t rows, pointer_checks, sql_reads;
    int errors;
    bool frozen, names_only, no_units, bounded;
    netdata_promql_bounds_t bounds;
} REFERENCE_RESULT;

static const netdata_promql_label_t *find_label(netdata_promql_labels_t labels, const char *name) {
    size_t length = strlen(name);
    for(uint64_t i = 0; i < labels.len; i++)
        if(labels.data[i].name.len == length && !memcmp(labels.data[i].name.data, name, length)) return &labels.data[i];
    return NULL;
}

static int retain_reference_label(STRING *name, STRING *value, RRDLABEL_SRC source __maybe_unused, void *context) {
    REFERENCE_RESULT *result = context;
    const char *wanted = result->frozen ? "shared_reference" : "cache_probe";
    if(!strcmp(string2str(name), wanted)) {
        result->label_name = string_dup(name);
        result->label_value = string_dup(value);
    }
    return 0;
}

static uint32_t reference_begin(void *context __maybe_unused, const netdata_promql_output_header_t *header,
                                 const netdata_promql_callback_control_t *control __maybe_unused,
                                 netdata_promql_bytes_t *error __maybe_unused) {
    return header->value_type == NETDATA_PROMQL_TYPE_VECTOR ? NETDATA_PROMQL_OK : NETDATA_PROMQL_OUTPUT_ERROR;
}

static void check_pointer(REFERENCE_RESULT *result, netdata_promql_labels_t labels, const char *name, const char *bytes) {
    const netdata_promql_label_t *label = find_label(labels, name);
    result->errors += !label || label->value.data != (const uint8_t *)bytes ||
        (label && (label->value.len != strlen(bytes) || memcmp(label->value.data, bytes, (size_t)label->value.len)));
    result->pointer_checks++;
}

static uint32_t reference_chunk(void *context, const netdata_promql_chunk_t *chunk,
                                 const netdata_promql_callback_control_t *control __maybe_unused,
                                 netdata_promql_bytes_t *error __maybe_unused) {
    REFERENCE_RESULT *result = context;
    if(chunk->kind == NETDATA_PROMQL_CHUNK_ANNOTATIONS) return NETDATA_PROMQL_OK;
    if(chunk->kind != NETDATA_PROMQL_CHUNK_SERIES || chunk->payload.series.points.len) return NETDATA_PROMQL_OUTPUT_ERROR;
    netdata_promql_labels_t labels = chunk->payload.series.labels;
    if(result->names_only) {
        STRING *context_name = result->chart ? result->chart->context : result->instance->rc->id;
        check_pointer(result, labels, "netdata_context", string2str(context_name));
        result->errors += labels.len != 2 || !find_label(labels, "__name__");
    }
    else if(result->no_units) {
        check_pointer(result, labels, "netdata_context", string2str(result->chart->context));
        result->errors += find_label(labels, "netdata_units") != NULL;
    }
    else if(result->frozen) {
        check_pointer(result, labels, "netdata_context", string2str(result->chart->context));
        check_pointer(result, labels, "netdata_chart_name", string2str(result->chart_name));
        check_pointer(result, labels, "netdata_dimension_name", string2str(result->dimension->name));
        check_pointer(result, labels, "netdata_units", string2str(result->chart->units));
        check_pointer(result, labels, "shared_reference", string2str(result->label_value));
        const netdata_promql_label_t *label = find_label(labels, "shared_reference");
        result->errors += !label || label->name.data != (const uint8_t *)string2str(result->label_name);
        result->pointer_checks++;
        if(!result->rows) {
            rrdset_reset_name(result->chart, "reference_changed");
            rrdlabels_add(result->chart->rrdlabels, "shared_reference", "changed-value", RRDLABEL_SRC_AUTO);
            result->errors += result->chart->name == result->chart_name;
        }
    }
    else {
        if(!result->label_value)
            rrdlabels_walkthrough_read_string(result->instance->rrdlabels, retain_reference_label, result);
        check_pointer(result, labels, "cache_probe", string2str(result->label_value));
    }
    result->rows++;
    return NETDATA_PROMQL_OK;
}

static uint32_t reference_commit(void *context __maybe_unused,
                                  const netdata_promql_query_observations_t *observations __maybe_unused,
                                  const netdata_promql_callback_control_t *control __maybe_unused,
                                  netdata_promql_bytes_t *error __maybe_unused) { return NETDATA_PROMQL_OK; }

static void reference_abort(void *context __maybe_unused,
                              const netdata_promql_accounting_context_t *account __maybe_unused) {}

static int reference_discover(netdata_promql_engine_t *engine, netdata_promql_selector_t *selector,
                               REFERENCE_RESULT *result, const char *name, uint64_t rows, uint64_t reads) {
    result->rows = result->pointer_checks = 0;
    PROMQL_PROVIDER_CONTEXT context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid,
        .names_only = result->names_only};
    netdata_promql_provider_t provider = promql_provider(&context);
    netdata_promql_output_t output = {.header = {NETDATA_PROMQL_ABI_VERSION, sizeof(output)}, .context = result,
        .begin = reference_begin, .chunk = reference_chunk, .commit = reference_commit, .abort = reference_abort};
    netdata_promql_report_t *report = NULL;
    const netdata_promql_selector_t *selectors[] = {selector};
    uint32_t status = netdata_promql_discover(engine, &provider,
        result->bounded ? result->bounds : (netdata_promql_bounds_t){REFERENCE_BASE * 1000 + 1, (REFERENCE_BASE + 4097) * 1000},
        selectors, 1, NULL, &output, &report);
    result->errors += status != NETDATA_PROMQL_OK || result->rows != rows || result->sql_reads != reads;
    for(size_t tier = 0; tier < RRD_STORAGE_TIERS; tier++)
        result->errors += context.storage_pages[tier] != 0 || context.storage_points[tier] != 0;
    if(report) netdata_promql_report_release(report);
    netdata_promql_engine_observations_t observations = {0};
    result->errors += netdata_promql_engine_observations(engine, &observations) != NETDATA_PROMQL_OK ||
        observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current ||
        observations.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current;
    printf("{\"metadata_ref_case\":\"%s\",\"errors\":%d,\"rows\":%"PRIu64",\"pointer_checks\":%"PRIu64
           ",\"sql_reads\":%"PRIu64",\"remaining_provider\":%"PRIu64",\"remaining_views\":%"PRIu64"}\n",
           name, result->errors, result->rows, result->pointer_checks, result->sql_reads,
           observations.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current,
           observations.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current);
    return result->errors;
}

static netdata_promql_selector_t *reference_selector(netdata_promql_engine_t *engine, const char *text) {
    netdata_promql_selector_t *selector = NULL;
    netdata_promql_report_t *report = NULL;
    netdata_promql_selector_compile(engine, promql_bytes(text), NULL, &selector, &report);
    if(report) netdata_promql_report_release(report);
    return selector;
}

static int label_trace(unsigned event, void *context, void *statement, void *unused __maybe_unused) {
    if(event == SQLITE_TRACE_STMT) {
        const char *sql = sqlite3_sql(statement);
        if(sql && strstr(sql, "SELECT l.label_key, l.label_value, l.source_type FROM meta.chart_label"))
            ((REFERENCE_RESULT *)context)->sql_reads++;
    }
    return 0;
}

typedef enum { DESCRIPTION_NORMAL, DESCRIPTION_MUTATE, DESCRIPTION_CANCEL } DESCRIPTION_MODE;

typedef struct {
    PROMQL_PROVIDER_CONTEXT provider;
    netdata_promql_control_t *control;
    RRDINSTANCE *instance;
    const uint8_t *help, *unit;
    char help_text[256], unit_text[256];
    unsigned rows, pointer_checks;
    int errors;
    DESCRIPTION_MODE mode;
} DESCRIPTION_PROBE;

static uint32_t description_probe_row(void *context, const PROMQL_DESCRIPTION *description,
                                      PROMQL_READ_FRAME *frame __maybe_unused,
                                      netdata_promql_bytes_t *error __maybe_unused) {
    DESCRIPTION_PROBE *probe = context;
    probe->errors += description->help.data != probe->help || description->unit.data != probe->unit;
    probe->pointer_checks += 2;
    if(probe->mode == DESCRIPTION_MUTATE && !probe->rows) {
        rrdinstance_metadata_lock(probe->instance);
        string_freez(probe->instance->title); string_freez(probe->instance->units);
        probe->instance->title = string_strdupz("Changed description");
        probe->instance->units = string_strdupz("changed units");
        rrdinstance_metadata_changed(probe->instance);
        rrdinstance_metadata_unlock(probe->instance);
        probe->errors += description->help.len != strlen(probe->help_text) ||
            memcmp(description->help.data, probe->help_text, (size_t)description->help.len) ||
            description->unit.len != strlen(probe->unit_text) ||
            memcmp(description->unit.data, probe->unit_text, (size_t)description->unit.len);
        probe->pointer_checks += 2;
    }
    probe->rows++;
    if(probe->mode == DESCRIPTION_CANCEL && probe->rows == 1)
        probe->errors += netdata_promql_control_cancel(probe->control) != NETDATA_PROMQL_OK;
    return NETDATA_PROMQL_OK;
}

static void description_probe_accounted(void *context, void *handle __maybe_unused,
                                         const netdata_promql_accounting_context_t *account) {
    DESCRIPTION_PROBE *probe = context;
    PROMQL_READ_FRAME frame = {.account = account, .call_control = probe->control};
    netdata_promql_bytes_t error = {0};
    uint32_t expected = probe->mode == DESCRIPTION_CANCEL ? NETDATA_PROMQL_CANCELLED : NETDATA_PROMQL_OK;
    probe->errors += promql_metadata_describe(&probe->provider, promql_bytes(string2str(probe->instance->rc->id)),
        &frame, description_probe_row, probe, &error) != expected;
}

static int description_probe(netdata_promql_engine_t *engine, RRDINSTANCE *instance,
                               const char *name, unsigned rows, DESCRIPTION_MODE mode) {
    DESCRIPTION_PROBE probe = {.provider = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid},
        .instance = instance, .mode = mode};
    if(netdata_promql_control_create(engine, NULL, &probe.control) != NETDATA_PROMQL_OK) return 1;
    rrdinstance_metadata_lock(instance);
    probe.help = (const uint8_t *)string2str(instance->title);
    probe.unit = (const uint8_t *)string2str(instance->units);
    snprintfz(probe.help_text, sizeof(probe.help_text) - 1, "%s", (const char *)probe.help);
    snprintfz(probe.unit_text, sizeof(probe.unit_text) - 1, "%s", (const char *)probe.unit);
    rrdinstance_metadata_unlock(instance);
    netdata_promql_report_t *report = NULL;
    int64_t limit;
    probe.errors += netdata_promql_api_parse_limit(engine, (netdata_promql_bytes_t){0}, NULL, &limit, &report) != NETDATA_PROMQL_OK;
    if(report) {
        probe.errors += netdata_promql_report_accounted(report, description_probe_accounted, &probe, NULL) != NETDATA_PROMQL_OK;
        netdata_promql_report_release(report);
    }
    probe.errors += netdata_promql_control_release(probe.control) != NETDATA_PROMQL_OK;
    probe.errors += probe.rows != rows;
    for(size_t tier = 0; tier < RRD_STORAGE_TIERS; tier++)
        probe.errors += probe.provider.storage_pages[tier] != 0 || probe.provider.storage_points[tier] != 0;
    netdata_promql_engine_observations_t observed = {0};
    probe.errors += netdata_promql_engine_observations(engine, &observed) != NETDATA_PROMQL_OK ||
        observed.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current || observed.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current;
    printf("{\"metadata_description_case\":\"%s\",\"errors\":%d,\"rows\":%u,\"pointer_checks\":%u}\n",
        name, probe.errors, probe.rows, probe.pointer_checks);
    return probe.errors;
}

static int names_retention_fixture(netdata_promql_engine_t *engine) {
    RRDSET *chart = rrdset_create(localhost, "promql_fixture", "witness", NULL, "fixture", "fixture.witness",
        "Name retention fixture", "units", "fixture", "fixture", 1, 1, RRDSET_TYPE_LINE);
    if(!chart) return 1;
    RRDDIM *first = rrddim_add(chart, "first", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    RRDDIM *later = rrddim_add(chart, "later", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    if(!first || !later) { rrdset_free(chart); return 1; }
    storage_engine_store_metric(first->tiers[0].sch, (REFERENCE_BASE + 1) * USEC_PER_SEC,
        1, 1, 1, 1, 0, SN_FLAG_NOT_ANOMALOUS | SP_FLAG_ORDINARY_SOURCE);
    storage_engine_store_change_collection_frequency(later->tiers[1].sch, 60);
    storage_engine_store_metric(later->tiers[1].sch, (REFERENCE_BASE + 60) * USEC_PER_SEC,
        60, 1, 1, 60, 0, SN_FLAG_NOT_ANOMALOUS | SP_FLAG_ORDINARY_SOURCE);
    rrddim_finalize_collection_and_check_retention(first);
    rrddim_finalize_collection_and_check_retention(later);
    netdata_promql_selector_t *selector = reference_selector(engine, "{__name__=~\"fixture[._]witness\"}");
    int errors = !selector;
    if(selector) {
        const struct { const char *name; int second; uint64_t rows; } cases[] = {
            {"names-first-witness", 1, 2}, {"names-later-tier-witness", 60, 2},
            {"names-retention-hole", 30, 0}, {"names-no-retention", 90, 0},
        };
        for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
            int64_t when = (REFERENCE_BASE + cases[i].second) * 1000;
            REFERENCE_RESULT result = {.chart = chart, .names_only = true, .bounded = true, .bounds = {when, when}};
            errors += reference_discover(engine, selector, &result, cases[i].name, cases[i].rows, 0);
        }
        netdata_promql_selector_release(selector);
    }
    rrdset_free(chart);
    return errors;
}

// A collector can create a chart with empty units. Its series then have no netdata_units label.
static int empty_units_fixture(netdata_promql_engine_t *engine) {
    RRDSET *chart = rrdset_create(localhost, "promql_fixture", "empty_units", NULL, "fixture", "fixture.empty_units",
        "Empty units fixture", "", "fixture", "fixture", 1, 1, RRDSET_TYPE_LINE);
    if(!chart) return 1;
    RRDDIM *dimension = rrddim_add(chart, "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    if(!dimension) { rrdset_free(chart); return 1; }
    rrddim_store_metric(dimension, (REFERENCE_BASE + 1) * USEC_PER_SEC, 5, SN_FLAG_NOT_ANOMALOUS);
    rrddim_finalize_collection_and_check_retention(dimension);
    const struct { const char *name, *selector; uint64_t rows; } cases[] = {
        {"empty-units", "fixture_empty_units", 1},
        {"empty-units-matched-as-absent", "fixture_empty_units{netdata_units=\"\"}", 1},
        {"empty-units-not-matched-as-present", "fixture_empty_units{netdata_units!=\"\"}", 0},
    };
    int errors = string_strlen(chart->units) != 0;
    for(size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        netdata_promql_selector_t *selector = reference_selector(engine, cases[i].selector);
        if(!selector) { errors++; continue; }
        REFERENCE_RESULT result = {.chart = chart, .no_units = true};
        errors += reference_discover(engine, selector, &result, cases[i].name, cases[i].rows, 0);
        netdata_promql_selector_release(selector);
    }
    rrdset_free(chart);
    return errors;
}

typedef struct {
    RRDSET *chart;
    RRDDIM *dimension;
    netdata_promql_control_t *control;
    int errors;
    unsigned checks;
} CONTEXT_FILTER_PROBE;

static int changed_labels_during_selection(PROMQL_PROVIDER_QUERY *query, PROMQL_READ_FRAME *frame) {
    RRDSET *chart = rrdset_create(localhost, "promql_fixture", "shared_labels", NULL, "fixture", "fixture_shared_labels",
        "Labels changing during selection", "units", "fixture", "fixture", 1, 1, RRDSET_TYPE_LINE);
    if(!chart) return 1;
    const char *dimensions[] = {"first", "second", "third"};
    for(size_t i = 0; i < 3; i++) {
        RRDDIM *dimension = rrddim_add(chart, dimensions[i], NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        if(!dimension) { rrdset_free(chart); return 1; }
        rrddim_store_metric(dimension, (REFERENCE_BASE + 1) * USEC_PER_SEC, 5, SN_FLAG_NOT_ANOMALOUS);
        rrddim_finalize_collection_and_check_retention(dimension);
    }
    PROMQL_SELECTION *selection = promql_malloc(frame->account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, sizeof(*selection));
    if(!selection) { rrdset_free(chart); return 1; }
    selection->query = query;
    RRDLABELS *saved = rrdlabels_create();
    rrdlabels_copy(saved, localhost->rrdlabels);
    rrdlabels_add(localhost->rrdlabels, "changing_host", "before", RRDLABEL_SRC_AUTO);
    rrdlabels_add(chart->rrdlabels, "netdata_changing", "present", RRDLABEL_SRC_AUTO);
    netdata_promql_matcher_t exact = {.kind = NETDATA_PROMQL_MATCH_EQUAL,
        .name = promql_bytes("__name__"), .value = promql_bytes("fixture_shared_labels")};
    netdata_promql_series_open_t rows[3] = {0};
    netdata_promql_bytes_t error = {0};
    int errors = !promql_selection_prefilters(selection, (netdata_promql_matchers_t){&exact, 1}, frame->account);
    size_t count = 0;
    while(!errors && count < 3) {
        if(count == 2) {
            // A removal may leave the chart-label version unchanged.
            rrdlabels_flush(chart->rrdlabels);
            rrdlabels_add(localhost->rrdlabels, "changing_host", "after", RRDLABEL_SRC_AUTO);
        }
        if(promql_metadata_next(selection, frame, &rows[count], &error) == NETDATA_PROMQL_OK) count++;
        else errors++;
    }
    promql_selection_destroy(selection);
    rrdlabels_migrate_to_these(localhost->rrdlabels, saved);
    rrdlabels_destroy(saved);
    if(count == 3) {
        PROMQL_PHYSICAL *first = ((PROMQL_SERIES *)rows[0].handle)->physical;
        PROMQL_PHYSICAL *second = ((PROMQL_SERIES *)rows[1].handle)->physical;
        PROMQL_PHYSICAL *third = ((PROMQL_SERIES *)rows[2].handle)->physical;
        errors += first->chart_labels != second->chart_labels || first->host_labels != second->host_labels;
        errors += first->chart_labels == third->chart_labels || first->host_labels == third->host_labels;
    }
    netdata_promql_provider_t provider = promql_provider(query->context);
    for(size_t i = 0; i < count; i++) {
        const netdata_promql_label_t *chart_label = find_label(rows[i].labels, "netdata_chart_label_netdata_changing");
        const netdata_promql_label_t *host_label = find_label(rows[i].labels, "netdata_host_label_changing_host");
        if(i < 2) errors += !chart_label || promql_label_compare(chart_label->value, promql_bytes("present"));
        else errors += chart_label != NULL;
        errors += !host_label || promql_label_compare(host_label->value, promql_bytes(i < 2 ? "before" : "after"));
        provider.series_close(provider.context, rows[i].handle, frame->account);
    }
    errors += query->used != 0 || query->hosts != NULL;
    rrdset_free(chart);
    if(errors) fprintf(stderr, "shared metadata changed during selection: %zu rows, %d errors\n", count, errors);
    return errors;
}

static void context_filter_scan(CONTEXT_FILTER_PROBE *probe, PROMQL_PROVIDER_QUERY *query,
                                 const netdata_promql_accounting_context_t *account,
                                 netdata_promql_matcher_t *matchers, size_t count, const char *name,
                                 unsigned expected_rows, uint32_t expected_status, const char *expected_context,
                                 netdata_promql_series_open_t *retained) {
    PROMQL_SELECTION *selection = promql_malloc(account, NETDATA_PROMQL_MEMORY_PROVIDER_HELD, sizeof(*selection));
    if(!selection) { probe->errors++; return; }
    selection->query = query;
    PROMQL_READ_FRAME frame = {.account = account, .call_control = probe->control};
    netdata_promql_bytes_t error = {0};
    uint32_t status = NETDATA_PROMQL_PROVIDER_ERROR;
    unsigned rows = 0;
    int errors = 0;
    netdata_promql_provider_t provider = promql_provider(query->context);
    if(promql_selection_prefilters(selection, (netdata_promql_matchers_t){matchers, count}, account)) {
        for(;;) {
            netdata_promql_series_open_t series = {0};
            status = promql_metadata_next(selection, &frame, &series, &error);
            if(status != NETDATA_PROMQL_OK) break;
            rows++;
            const netdata_promql_label_t *label = find_label(series.labels, "netdata_context");
            errors += !label || (expected_context && promql_label_compare(label->value, promql_bytes(expected_context)));
            if(retained && !retained->handle) *retained = series;
            else provider.series_close(provider.context, series.handle, account);
        }
    }
    promql_selection_destroy(selection);
    errors += status != expected_status || rows != expected_rows;
    if(errors) fprintf(stderr, "context filter %s: rows=%u/%u status=%u/%u errors=%d\n",
        name, rows, expected_rows, status, expected_status, errors);
    probe->errors += errors;
    probe->checks++;
}

static void context_filter_accounted(void *context, void *handle __maybe_unused,
                                      const netdata_promql_accounting_context_t *account) {
    CONTEXT_FILTER_PROBE *probe = context;
    PROMQL_PROVIDER_CONTEXT provider_context = {.scope = PROMQL_HOST_GUID, .host = localhost->machine_guid};
    PROMQL_PROVIDER_QUERY query = {.context = &provider_context, .first = REFERENCE_BASE, .last = REFERENCE_BASE + 10};
    PROMQL_READ_FRAME frame = {.account = account, .call_control = probe->control};
    probe->errors += changed_labels_during_selection(&query, &frame);
    probe->checks++;
    netdata_promql_matcher_t exact = {.kind = NETDATA_PROMQL_MATCH_EQUAL,
        .name = promql_bytes("__name__"), .value = promql_bytes("fixture.filter")};
    netdata_promql_matcher_t alias = exact;
    alias.value = promql_bytes("fixture_filter");
    netdata_promql_matcher_t context_match = {.kind = NETDATA_PROMQL_MATCH_EQUAL,
        .name = promql_bytes("netdata_context"), .value = promql_bytes("fixture.filter")};
    netdata_promql_matcher_t pairs[] = {exact, alias};
    PROMQL_SELECTION_STATS stats = {0};
    provider_context.selection_stats = &stats;
    context_filter_scan(probe, &query, account, &exact, 1, "exact", 2, NETDATA_PROMQL_END, "fixture.filter", NULL);
    probe->errors += stats.contexts_visited != 1;
    stats = (PROMQL_SELECTION_STATS){0};
    context_filter_scan(probe, &query, account, &alias, 1, "alias-collision", 3, NETDATA_PROMQL_END, NULL, NULL);
    probe->errors += stats.contexts_visited < 2;
    netdata_promql_matcher_t absent = context_match;
    absent.value = promql_bytes("fixture.not_in_catalogue");
    stats = (PROMQL_SELECTION_STATS){0};
    context_filter_scan(probe, &query, account, &absent, 1, "absent-key", 0, NETDATA_PROMQL_END, NULL, NULL);
    probe->errors += stats.contexts_visited != 0;
    static const uint8_t embedded[] = "fixture.filter\0suffix";
    absent.value = (netdata_promql_bytes_t){embedded, sizeof(embedded) - 1};
    context_filter_scan(probe, &query, account, &absent, 1, "embedded-nul", 0, NETDATA_PROMQL_END, NULL, NULL);
    probe->errors += stats.contexts_visited < 2;
    context_filter_scan(probe, &query, account, pairs, 2, "one-alias-must-match-all", 0, NETDATA_PROMQL_END, NULL, NULL);
    pairs[0] = context_match; pairs[1] = alias;
    stats = (PROMQL_SELECTION_STATS){0};
    context_filter_scan(probe, &query, account, pairs, 2, "context-and-alias", 2, NETDATA_PROMQL_END, "fixture.filter", NULL);
    probe->errors += stats.contexts_visited != 1;
    provider_context.selection_stats = NULL;
    pairs[1].kind = NETDATA_PROMQL_MATCH_NOT_EQUAL;
    context_filter_scan(probe, &query, account, pairs, 2, "one-name-survives", 2, NETDATA_PROMQL_END, "fixture.filter", NULL);
    netdata_promql_matcher_t exclusions[] = {context_match, exact, alias};
    exclusions[1].kind = exclusions[2].kind = NETDATA_PROMQL_MATCH_NOT_EQUAL;
    context_filter_scan(probe, &query, account, exclusions, 3, "both-names-excluded", 0, NETDATA_PROMQL_END, NULL, NULL);
    pairs[1] = (netdata_promql_matcher_t){.kind = NETDATA_PROMQL_MATCH_EQUAL,
        .name = promql_bytes("netdata_dimension_id"), .value = promql_bytes("value")};
    context_filter_scan(probe, &query, account, pairs, 2, "dimension-equal", 2, NETDATA_PROMQL_END, "fixture.filter", NULL);
    pairs[1].kind = NETDATA_PROMQL_MATCH_NOT_EQUAL;
    context_filter_scan(probe, &query, account, pairs, 2, "dimension-excluded", 0, NETDATA_PROMQL_END, NULL, NULL);
    pairs[1] = (netdata_promql_matcher_t){.kind = NETDATA_PROMQL_MATCH_EQUAL,
        .name = promql_bytes("netdata_host_id"), .value = promql_bytes("absent-host")};
    context_filter_scan(probe, &query, account, pairs, 2, "host-excluded", 0, NETDATA_PROMQL_END, NULL, NULL);

    RRDINSTANCE *instance = rrdinstance_acquired_value(probe->chart->rrdcontexts.rrdinstance);
    RRDMETRIC *metric = rrdmetric_acquired_value(probe->dimension->rrdcontexts.rrdmetric);
    rrdinstance_metadata_lock(instance);
    UUIDMAP_ID saved_uuid = metric->uuid;
    metric->uuid = 0;
    rrdinstance_metadata_unlock(instance);
    netdata_promql_matcher_t other = context_match;
    other.value = promql_bytes("fixture_filter");
    context_filter_scan(probe, &query, account, &other, 1, "excluded-identity-error", 1, NETDATA_PROMQL_END, "fixture_filter", NULL);
    context_filter_scan(probe, &query, account, &exact, 1, "included-identity-error", 0, NETDATA_PROMQL_PROVIDER_ERROR, NULL, NULL);
    rrdinstance_metadata_lock(instance);
    metric->uuid = saved_uuid;
    rrdinstance_metadata_unlock(instance);

    RRD_CONTEXT_LOAD_STATE saved_load = __atomic_load_n(&localhost->rrdctx.initial_load, __ATOMIC_ACQUIRE);
    __atomic_store_n(&localhost->rrdctx.initial_load, RRD_CONTEXT_LOAD_UNAVAILABLE, __ATOMIC_RELEASE);
    context_filter_scan(probe, &query, account, pairs, 2, "readiness-before-filter", 0, NETDATA_PROMQL_PROVIDER_ERROR, NULL, NULL);
    __atomic_store_n(&localhost->rrdctx.initial_load, saved_load, __ATOMIC_RELEASE);

    netdata_promql_series_open_t retained = {0};
    context_filter_scan(probe, &query, account, &exact, 1, "retain-before-move", 2, NETDATA_PROMQL_END, "fixture.filter", &retained);
    RRDINSTANCE_ACQUIRED *old_instance = rrdinstance_acquired_dup(probe->chart->rrdcontexts.rrdinstance);
    RRDCONTEXT_ACQUIRED *old_context = rrdcontext_acquired_dup(probe->chart->rrdcontexts.rrdcontext);
    string_freez(probe->chart->context);
    probe->chart->context = string_strdupz("fixture.moved");
    rrdinstance_from_rrdset(probe->chart);
    probe->errors += rrdmetric_acquired_value(probe->dimension->rrdcontexts.rrdmetric)->uuid != saved_uuid;
    // Model collection of the old metadata after the real context migration.
    dictionary_del(rrdinstance_acquired_value(old_instance)->rrdmetrics, "value");
    context_filter_scan(probe, &query, account, &exact, 1, "old-context-not-rediscovered", 0, NETDATA_PROMQL_END, NULL, NULL);
    other.value = promql_bytes("fixture.moved");
    context_filter_scan(probe, &query, account, &other, 1, "new-context-keeps-frozen-labels", 2, NETDATA_PROMQL_END, "fixture.filter", NULL);
    netdata_promql_provider_t provider = promql_provider(&provider_context);
    if(retained.handle) provider.series_close(provider.context, retained.handle, account);
    rrdinstance_release(old_instance);
    rrdcontext_release(old_context);
    probe->errors += netdata_promql_control_cancel(probe->control) != NETDATA_PROMQL_OK;
    context_filter_scan(probe, &query, account, &other, 1, "cancelled", 0, NETDATA_PROMQL_CANCELLED, NULL, NULL);
    probe->errors += query.used != 0 || query.hosts != NULL;
    promql_free(query.physical);
}

static int context_filter_fixture(netdata_promql_engine_t *engine) {
    RRDSET *charts[2] = {NULL, NULL};
    CONTEXT_FILTER_PROBE probe = {0};
    for(unsigned i = 0; i < 2; i++) {
        charts[i] = rrdset_create(localhost, "promql_fixture", i ? "filter_collision" : "filter", NULL,
            "fixture", i ? "fixture_filter" : "fixture.filter", "Context filter fixture", "units",
            "fixture", "fixture", 1, 1, RRDSET_TYPE_LINE);
        if(!charts[i]) { probe.errors++; break; }
        RRDDIM *dimension = rrddim_add(charts[i], "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        if(!dimension) { probe.errors++; break; }
        rrddim_store_metric(dimension, (REFERENCE_BASE + 1) * USEC_PER_SEC, 5, SN_FLAG_NOT_ANOMALOUS);
        rrddim_finalize_collection_and_check_retention(dimension);
        if(!i) { probe.chart = charts[i]; probe.dimension = dimension; }
    }
    if(!probe.errors && netdata_promql_control_create(engine, NULL, &probe.control) == NETDATA_PROMQL_OK) {
        netdata_promql_report_t *report = NULL;
        int64_t limit;
        probe.errors += netdata_promql_api_parse_limit(engine, (netdata_promql_bytes_t){0}, NULL, &limit, &report) != NETDATA_PROMQL_OK;
        if(report) {
            probe.errors += netdata_promql_report_accounted(report, context_filter_accounted, &probe, NULL) != NETDATA_PROMQL_OK;
            netdata_promql_report_release(report);
        }
        else probe.errors++;
        probe.errors += netdata_promql_control_release(probe.control) != NETDATA_PROMQL_OK;
    }
    else probe.errors++;
    for(unsigned i = 0; i < 2; i++) if(charts[i]) rrdset_free(charts[i]);
    netdata_promql_engine_observations_t observed = {0};
    probe.errors += probe.checks != 19 || netdata_promql_engine_observations(engine, &observed) != NETDATA_PROMQL_OK ||
        observed.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current || observed.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current;
    printf("{\"metadata_ref_case\":\"context-prefilters\",\"errors\":%d,\"checks\":%u,\"rows\":0,\"pointer_checks\":0,"
           "\"remaining_provider\":%"PRIu64",\"remaining_views\":%"PRIu64"}\n", probe.errors, probe.checks,
           observed.memory[NETDATA_PROMQL_MEMORY_PROVIDER_HELD].current,
           observed.memory[NETDATA_PROMQL_MEMORY_BORROWED_VIEW].current);
    return probe.errors;
}

int promql_metadata_reference_fixture(netdata_promql_engine_t *engine, RRDSET *chart, RRDDIM *dimension) {
    REFERENCE_RESULT result = {.chart = chart, .dimension = dimension, .frozen = true,
        .chart_name = string_dup(chart->name)};
    rrdlabels_add(chart->rrdlabels, "shared_reference", "original-value", RRDLABEL_SRC_AUTO);
    rrdlabels_walkthrough_read_string(chart->rrdlabels, retain_reference_label, &result);
    netdata_promql_selector_t *selector = reference_selector(engine,
        "{__name__=~\"fixture[._]provider\",netdata_dimension_id=\"gauge\"}");
    int errors = !selector;
    if(selector) {
        errors += reference_discover(engine, selector, &result, "immutable-source-views", 2, 0);
        netdata_promql_selector_release(selector);
    }
    netdata_promql_selector_t *names = reference_selector(engine, "{__name__=~\"fixture[._]provider\"}");
    if(names) {
        REFERENCE_RESULT projected = {.chart = chart, .names_only = true};
        errors += reference_discover(engine, names, &projected, "names-one-context", 2, 0);
        netdata_promql_selector_release(names);
    }
    else errors++;
    rrdset_reset_name(chart, string2str(result.chart_name));
    rrdlabels_add(chart->rrdlabels, "shared_reference", "original-value", RRDLABEL_SRC_AUTO);
    string_freez(result.chart_name);
    string_freez(result.label_name);
    string_freez(result.label_value);

    RRDSET *cached = rrdset_create(localhost, "promql_fixture", "cached", NULL, "fixture", "fixture.cached",
        "Cached labels fixture", "KiB", "fixture", "fixture", 1, 1, RRDSET_TYPE_LINE);
    if(!cached) return errors + 1;
    RRDDIM *cached_dimension = rrddim_add(cached, "value", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    if(!cached_dimension) { rrdset_free(cached); return errors + 1; }
    rrddim_store_metric(cached_dimension, (usec_t)(REFERENCE_BASE + 2) * USEC_PER_SEC, 5, SN_FLAG_NOT_ANOMALOUS);
    rrddim_finalize_collection_and_check_retention(cached_dimension);
    RRDCONTEXT_ACQUIRED *context_owner = rrdcontext_acquired_dup(cached->rrdcontexts.rrdcontext);
    RRDINSTANCE_ACQUIRED *instance_owner = rrdinstance_acquired_dup(cached->rrdcontexts.rrdinstance);
    RRDINSTANCE *instance = rrdinstance_acquired_value(instance_owner);
    sqlite3_stmt *statement = NULL;
    const char *schema = "CREATE TABLE IF NOT EXISTS meta.chart_label(chart_id BLOB, source_type INT, label_key TEXT,"
        "label_value TEXT, date_created INT, PRIMARY KEY(chart_id,label_key))";
    bool seeded = db_context_meta && sqlite3_exec(db_context_meta, schema, NULL, NULL, NULL) == SQLITE_OK &&
        sqlite3_prepare_v2(db_context_meta, "INSERT OR REPLACE INTO meta.chart_label(chart_id,source_type,label_key,label_value)"
        " VALUES(?1,?2,'cache_probe','cache-value')", -1, &statement, NULL) == SQLITE_OK &&
        sqlite3_bind_blob(statement, 1, cached->chart_uuid, sizeof(cached->chart_uuid), SQLITE_STATIC) == SQLITE_OK &&
        sqlite3_bind_int(statement, 2, RRDLABEL_SRC_AUTO) == SQLITE_OK && sqlite3_step(statement) == SQLITE_DONE;
    if(statement) sqlite3_finalize(statement);
    // Keep teardown pending after the chart is removed from the ID index.
    RRDSET_ACQUIRED *retiring = rrdset_acquire(localhost, rrdset_id(cached));
    rrdlabels_add(cached->rrdlabels, "cache_probe", "retiring", RRDLABEL_SRC_AUTO);
    REFERENCE_RESULT transition = {.instance = instance};
    rrdlabels_walkthrough_read_string(cached->rrdlabels, retain_reference_label, &transition);
    rrdset_free(cached);
    RRDSET_ACQUIRED *indexed = rrdset_acquire(localhost, "promql_fixture.cached");
    errors += !retiring || indexed != NULL;
    rrdset_acquired_release(indexed);
    selector = reference_selector(engine, "fixture_cached");
    if(selector) {
        errors += reference_discover(engine, selector, &transition, "retiring-chart-stored-row", 1, 0);
        netdata_promql_selector_release(selector);
    }
    else errors++;
    string_freez(transition.label_name);
    string_freez(transition.label_value);
    rrdset_acquired_release(retiring);
    dictionary_garbage_collect(localhost->rrdset_root_index_name);
    dictionary_garbage_collect(localhost->rrdset_root_index);
    errors += rrdinstance_rrdset_atomic_load(instance) != NULL;
    rrdinstance_metadata_lock(instance);
    rrdlabels_flush(instance->rrdlabels);
    rrd_flag_set(instance, RRD_FLAG_DEMAND_LABELS | RRD_FLAG_OWN_LABELS);
    rrdinstance_metadata_changed(instance);
    rrdinstance_metadata_unlock(instance);
    result = (REFERENCE_RESULT){.instance = instance};
    selector = reference_selector(engine, "fixture_cached");
    if(selector) {
        int64_t after = (REFERENCE_BASE + 4098) * 1000;
        REFERENCE_RESULT expired = {.instance = instance, .names_only = true, .bounded = true, .bounds = {after, after}};
        errors += reference_discover(engine, selector, &expired, "destroyed-chart-outside-retention", 0, 0);
    }
    if(seeded && selector && sqlite3_trace_v2(db_context_meta, SQLITE_TRACE_STMT, label_trace, &result) == SQLITE_OK) {
        errors += description_probe(engine, instance, "archived-description-unloaded", 1, DESCRIPTION_NORMAL);
        errors += result.sql_reads != 0 || !rrd_flag_check(instance, RRD_FLAG_DEMAND_LABELS);
        result.names_only = true;
        errors += reference_discover(engine, selector, &result, "names-archived-unloaded", 1, 0);
        errors += !rrd_flag_check(instance, RRD_FLAG_DEMAND_LABELS);
        result.names_only = false;
        errors += reference_discover(engine, selector, &result, "archived-cold", 1, 1);
        errors += rrd_flag_check(instance, RRD_FLAG_DEMAND_LABELS);
        errors += reference_discover(engine, selector, &result, "archived-hit", 1, 1);
        sqlite3_trace_v2(db_context_meta, 0, NULL, NULL);
    }
    else { fprintf(stderr, "metadata cache fixture could not seed or observe private SQL rows\n"); errors++; }
    if(selector) netdata_promql_selector_release(selector);
    string_freez(result.label_name);
    string_freez(result.label_value);
    // The chart is gone: only the callback's references retain the replaced strings.
    errors += description_probe(engine, instance, "description-frozen-strings", 1, DESCRIPTION_MUTATE);
    errors += description_probe(engine, instance, "description-updated-strings", 1, DESCRIPTION_NORMAL);
    rrdinstance_release(instance_owner);
    rrdcontext_release(context_owner);
    errors += names_retention_fixture(engine);
    errors += empty_units_fixture(engine);
    RRDSET *description = rrdset_create(localhost, "promql_fixture", "description", NULL, "fixture", "fixture.description",
        "Description without samples", "MiB", "fixture", "fixture", 1, 1, RRDSET_TYPE_LINE);
    if(!description) return errors + 1;
    RRDDIM *empty = rrddim_add(description, "empty", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    if(empty) {
        RRDINSTANCE *ri = rrdinstance_acquired_value(description->rrdcontexts.rrdinstance);
        errors += description_probe(engine, ri, "description-no-samples", 1, DESCRIPTION_NORMAL);
        errors += description_probe(engine, ri, "description-cancel-after-row", 1, DESCRIPTION_CANCEL);
        RRDMETRIC *rm = rrdmetric_acquired_value(empty->rrdcontexts.rrdmetric);
        RRD_FLAGS *flags[] = {&rm->flags, &ri->flags, &ri->rc->flags};
        const char *names[] = {"description-deleted-metric", "description-deleted-instance", "description-deleted-context"};
        for(size_t i = 0; i < 3; i++) {
            RRD_FLAGS original = __atomic_load_n(flags[i], __ATOMIC_SEQ_CST);
            rrd_flags_replace_atomic(flags[i], original | RRD_FLAG_DELETED);
            errors += description_probe(engine, ri, names[i], 0, DESCRIPTION_NORMAL);
            rrd_flags_replace_atomic(flags[i], original);
        }
    }
    else errors++;
    rrdset_free(description);
    RRDSET *no_dimensions = rrdset_create(localhost, "promql_fixture", "description_empty", NULL, "fixture", "fixture.description_empty",
        "Description without dimensions", "KiB", "fixture", "fixture", 1, 1, RRDSET_TYPE_LINE);
    if(!no_dimensions) return errors + 1;
    errors += description_probe(engine, rrdinstance_acquired_value(no_dimensions->rrdcontexts.rrdinstance),
        "description-no-dimensions", 0, DESCRIPTION_NORMAL);
    rrdset_free(no_dimensions);
    errors += context_filter_fixture(engine);
    return errors;
}

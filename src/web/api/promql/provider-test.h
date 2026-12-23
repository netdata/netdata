// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_PROVIDER_TEST_H
#define NETDATA_PROMQL_PROVIDER_TEST_H

#include "provider-internal.h"
#include "database/rrddim-collection.h"

#define FIXTURE_BASE INT64_C(1700002800)

typedef struct {
    PROMQL_PROVIDER provider;
    netdata_promql_reader_t reader;
    bool stop;
} FIXTURE_READER;

static inline int64_t fixture_ms(int64_t second) {
    return (FIXTURE_BASE + second) * MSEC_PER_SEC;
}

// `fixture->provider` may already have its options. A closed reader has no open handles, or it is fatal.
static inline void fixture_open(FIXTURE_READER *fixture, netdata_promql_read_t read) {
    read.tier = -1;
    read.timeout_us = UINT64_MAX;
    fixture->provider.host = localhost->machine_guid;
    fixture->provider.frame.stop = &fixture->stop;
    fixture->reader = promql_provider(&fixture->provider);
    if(fixture->reader.open(fixture->reader.context, &read) != NETDATA_PROMQL_STATUS_OK) fatal("PromQL fixture: cannot open the reader");
}

// The number of points and pages that the reader read.
static inline uint64_t fixture_samples_read(const FIXTURE_READER *fixture) {
    uint64_t read = 0;
    for(size_t tier = 0; tier < RRD_STORAGE_TIERS; tier++)
        read += fixture->provider.usage.points[tier] + fixture->provider.usage.pages[tier];
    return read;
}

static inline netdata_promql_matcher_t fixture_matcher(const char *name, const char *value) {
    return (netdata_promql_matcher_t){.kind = NETDATA_PROMQL_MATCH_KIND_EQUAL, .name = promql_bytes(name), .value = promql_bytes(value)};
}

static inline void *fixture_select(FIXTURE_READER *fixture, const netdata_promql_matcher_t *matchers, size_t count) {
    void *selection = NULL;
    if(fixture->reader.selection_open(fixture->reader.context, matchers, count, &selection) != NETDATA_PROMQL_STATUS_OK)
        fatal("PromQL fixture: cannot open a selection");
    return selection;
}

static inline const netdata_promql_label_t *fixture_label(const netdata_promql_series_t *series, const char *name) {
    for(size_t i = 0; i < series->label_count; i++)
        if(!promql_label_compare(series->labels[i].name, promql_bytes(name))) return &series->labels[i];
    return NULL;
}

static inline bool fixture_label_is(const netdata_promql_series_t *series, const char *name, const char *value) {
    const netdata_promql_label_t *label = fixture_label(series, name);
    return label && !promql_label_compare(label->value, promql_bytes(value));
}

static inline RRDSET *fixture_chart(const char *id, const char *context, const char *title, const char *units, int every) {
    return rrdset_create(localhost, "promql_fixture", id, NULL, "fixture", context, title, units,
                         "fixture", "fixture", 1, every, RRDSET_TYPE_LINE);
}

static inline void fixture_store(RRDDIM *dimension, unsigned tier, unsigned second, double sum, double extreme,
                                 uint32_t count, SN_FLAGS flags) {
    storage_engine_store_metric(dimension->tiers[tier].sch, (usec_t)(FIXTURE_BASE + second) * USEC_PER_SEC,
                                sum, extreme, extreme, count, 0, SN_FLAG_NOT_ANOMALOUS | flags);
}

int promql_metadata_reference_fixture(RRDSET *chart, RRDDIM *dimension);

#endif

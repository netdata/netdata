// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_PROMQL_SAMPLES_TEST_H
#define NETDATA_PROMQL_SAMPLES_TEST_H

#include "database/rrddim-collection.h"

#define FIXTURE_BASE INT64_C(1700002800)

// The answer of this Agent to an HTTP request. The caller frees it.
char *fixture_get(const char *target);

static inline unsigned fixture_count(const char *text, const char *part) {
    unsigned count = 0;
    for(; (text = strstr(text, part)); text += strlen(part)) count++;
    return count;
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

int promql_metadata_reference_fixture(RRDSET *chart);

#endif

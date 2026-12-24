// SPDX-License-Identifier: GPL-3.0-or-later

// The stored samples of the shared cases of the crate `netdata-agent`, made in the real storage engine. The contract is in
// src/crates/netdata-agent/src/sys/cases.rs, and the cases are in src/crates/netdata-agent/src/cases/storage.rs.

#ifdef NETDATA_RUST_AGENT_TESTS

#include "demand-rust-test.h"
#include "rrdengineapi.h"
#include "database/rrddim-collection.h"

#define CASES_BASE INT64_C(1700002800)
#define CASES_POINTS 1028
#define CASES_PAGE 4
#define CASES_COST_POINTS 256
#define CASES_TIERS_POINTS 85

static RRDDIM *add_metric(RRDSET *chart, const char *id, bool counter) {
    return rrddim_add(chart, id, NULL, 1, 1, counter ? RRD_ALGORITHM_INCREMENTAL : RRD_ALGORITHM_ABSOLUTE);
}

// `is_new` chooses the format of the page. Every sample in the slot is `extreme`.
static void store(RRDDIM *metric, unsigned tier, unsigned second, double sum, double extreme, uint32_t count,
                  bool is_new, SN_FLAGS flags) {
    storage_engine_store_metric(metric->tiers[tier].sch, (usec_t)(CASES_BASE + second) * USEC_PER_SEC, sum, extreme, extreme,
                                count, 0, SN_FLAG_NOT_ANOMALOUS | flags | (is_new ? SP_FLAG_COUNTER_SOURCE : SP_FLAG_ORDINARY_SOURCE));
}

static void add_small_pages(RRDSET *chart, const char *id, double value, unsigned last_old, bool restarts) {
    RRDDIM *metric = add_metric(chart, id, true);
    for(unsigned second = 1; second <= CASES_POINTS; second++) {
        bool empty = restarts && second == 73, reset = empty || (restarts && second == 69);
        double sum = empty ? NAN : value;
        store(metric, 0, second, sum, sum, empty ? 0 : 1, second > last_old, reset ? SN_FLAG_RESET : SN_FLAG_NONE);
        if(second % CASES_PAGE == 0) storage_engine_store_flush(metric->tiers[0].sch);
    }
    rrddim_finalize_collection_and_check_retention(metric);
}

static void add_coarse_slots(RRDSET *chart, const char *id, bool is_new) {
    RRDDIM *metric = add_metric(chart, id, true);
    storage_engine_store_change_collection_frequency(metric->tiers[1].sch, 10);
    for(unsigned second = 10; second <= 40; second += 10)
        store(metric, 1, second, 20, 2, second == 40 ? 0 : 10, is_new, SN_FLAG_NONE);
    rrddim_finalize_collection_and_check_retention(metric);
}

// Tier 0 goes on inside the last slot of tier 1, and has holes.
static void add_seam(RRDSET *chart, const char *id) {
    RRDDIM *metric = add_metric(chart, id, true);
    storage_engine_store_change_collection_frequency(metric->tiers[1].sch, 10);
    for(unsigned second = 10; second <= 60; second += 10) store(metric, 1, second, 10, 1, 10, false, SN_FLAG_NONE);
    static const unsigned pages[][2] = {{52, 55}, {62, 63}, {70, 71}};
    for(size_t i = 0; i < _countof(pages); i++) {
        for(unsigned second = pages[i][0]; second <= pages[i][1]; second++) store(metric, 0, second, 1, 1, 1, false, SN_FLAG_NONE);
        storage_engine_store_flush(metric->tiers[0].sch);
    }
    rrddim_finalize_collection_and_check_retention(metric);
}

static void add_one_page(RRDSET *chart, const char *id, bool counter, bool is_new) {
    RRDDIM *metric = add_metric(chart, id, counter);
    for(unsigned second = 1; second <= CASES_COST_POINTS; second++) store(metric, 0, second, 2, 2, 1, is_new, SN_FLAG_NONE);
    rrddim_finalize_collection_and_check_retention(metric);
}

// Tier 1 begins after tier 0 and ends before it. With `changed`, its slots up to second 40 are shorter.
static void add_two_tiers(RRDSET *chart, const char *id, bool counter, bool changed) {
    RRDDIM *metric = add_metric(chart, id, counter);
    for(unsigned second = 1; second <= CASES_TIERS_POINTS; second++) store(metric, 0, second, 1, 1, 1, false, SN_FLAG_NONE);
    for(unsigned second = 30; second <= 60; second += changed && second < 40 ? 5 : 10) {
        unsigned cadence = changed && second <= 40 ? 5 : 10;
        storage_engine_store_change_collection_frequency(metric->tiers[1].sch, (int)cadence);
        store(metric, 1, second, 3.0 * cadence, 3, cadence, false, SN_FLAG_NONE);
    }
    rrddim_finalize_collection_and_check_retention(metric);
}

static bool add_samples(RRDHOST *host) {
    if(!multidb_ctx[0] || nd_profile.storage_tiers < 2) return false;

    // The other tiers of a host without dbengine have it already.
    host->rrd_memory_mode = RRD_DB_MODE_DBENGINE;
    host->db[0].mode = RRD_DB_MODE_DBENGINE;
    host->db[0].eng = storage_engine_get(RRD_DB_MODE_DBENGINE);
    host->db[0].si = (STORAGE_INSTANCE *)multidb_ctx[0];

    RRDSET *chart = rrdset_create(host, "cases", "samples", NULL, "cases", "cases.samples", "Stored samples", "things",
                                  "cases", "cases", 1, 1, RRDSET_TYPE_LINE);
    add_small_pages(chart, "native", 2, 0, false);
    add_small_pages(chart, "legacy", 2, CASES_POINTS, false);
    add_small_pages(chart, "legacy_negative", -2, CASES_POINTS, false);
    add_small_pages(chart, "mixed", 2, 16, false);
    add_small_pages(chart, "reset_gap", 2, 0, true);
    add_coarse_slots(chart, "partial_native", true);
    add_coarse_slots(chart, "partial_legacy", false);
    add_seam(chart, "seam");
    add_one_page(chart, "cost_native", true, true);
    add_one_page(chart, "cost_legacy", true, false);
    add_one_page(chart, "cost_gauge", false, false);
    add_two_tiers(chart, "tiers_gauge", false, false);
    add_two_tiers(chart, "tiers_counter", true, false);
    add_two_tiers(chart, "changed_gauge", false, true);
    add_two_tiers(chart, "changed_counter", true, true);
    return true;
}

// The cache evicts a clean page only when nobody else holds it.
static bool evict_page(RRDHOST *host) {
    RRDDIM *native = rrddim_find(rrdset_find(host, "cases.samples", true), "native", true);
    METRIC *metric = (METRIC *)native->tiers[0].smh;
    PGC_PAGE *page = pgc_page_get_and_acquire(main_cache, mrg_metric_section(main_mrg, metric),
                                              mrg_metric_id(main_mrg, metric), CASES_BASE + 1, PGC_SEARCH_EXACT);
    return page && pgc_page_to_clean_evict_or_release(main_cache, page);
}

bool nd_agent_cases_samples_step(RRDHOST *host, nd_agent_cases_step_t step) {
    return step == ND_AGENT_CASES_STEP_ADD_SAMPLES ? add_samples(host) : evict_page(host);
}

#endif

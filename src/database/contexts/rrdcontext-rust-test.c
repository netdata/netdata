// SPDX-License-Identifier: GPL-3.0-or-later

// The data of the shared cases of the crate `netdata-agent`, made in the real Agent. The contract is in
// src/crates/netdata-agent/src/sys/cases.rs, and the cases are in src/crates/netdata-agent/src/cases.rs.

#ifdef NETDATA_RUST_AGENT_TESTS

#include "rrdcontext-internal.h"
#include "netdata-agent.h"
#include "database/engine/demand-rust-test.h"

#define CASES_GUID "ca5e0000-0000-4000-8000-000000000001"

extern sqlite3 *db_context_meta;

// The step that begins a removal holds the lock until another step gives it back.
static bool removal_begun;

static RRDHOST *cases_host(void) {
    rrd_rdlock();
    RRDHOST *host = rrdhost_find_by_guid(CASES_GUID);
    rrd_rdunlock();
    return host;
}

static RRDSET *cases_chart(RRDHOST *host, const char *id, const char *name, const char *context, const char *title,
                           const char *units) {
    return rrdset_create(host, "cases", id, name, "cases", context, title, units, "cases", "cases", 1, 1,
                         RRDSET_TYPE_LINE);
}

static void add_gauge(RRDSET *st, const char *id, const char *name) {
    rrddim_add(st, id, name, 1, 1, RRD_ALGORITHM_ABSOLUTE);
}

static bool store_label(nd_uuid_t chart) {
    const char *schema = "CREATE TABLE IF NOT EXISTS meta.chart_label(chart_id BLOB, source_type INT, label_key TEXT,"
        "label_value TEXT, date_created INT, PRIMARY KEY(chart_id,label_key))";
    const char *insert = "INSERT OR REPLACE INTO meta.chart_label(chart_id,source_type,label_key,label_value)"
        " VALUES(?1,?2,'place','shelf')";
    sqlite3_stmt *statement = NULL;
    bool stored = sqlite3_exec(db_context_meta, schema, NULL, NULL, NULL) == SQLITE_OK &&
        sqlite3_prepare_v2(db_context_meta, insert, -1, &statement, NULL) == SQLITE_OK &&
        sqlite3_bind_blob(statement, 1, chart, sizeof(nd_uuid_t), SQLITE_STATIC) == SQLITE_OK &&
        sqlite3_bind_int(statement, 2, RRDLABEL_SRC_AUTO) == SQLITE_OK && sqlite3_step(statement) == SQLITE_DONE;
    sqlite3_finalize(statement);
    return stored;
}

static bool remove_label(nd_uuid_t chart) {
    sqlite3_stmt *statement = NULL;
    bool removed = sqlite3_prepare_v2(db_context_meta, "DELETE FROM meta.chart_label WHERE chart_id = ?1", -1,
                                      &statement, NULL) == SQLITE_OK &&
        sqlite3_bind_blob(statement, 1, chart, sizeof(nd_uuid_t), SQLITE_STATIC) == SQLITE_OK &&
        sqlite3_step(statement) == SQLITE_DONE;
    sqlite3_finalize(statement);
    return removed;
}

static int refuse_labels(void *data __maybe_unused, int action, const char *table, const char *column __maybe_unused,
                         const char *database __maybe_unused, const char *trigger __maybe_unused) {
    return action == SQLITE_READ && table && !strcmp(table, "chart_label") ? SQLITE_DENY : SQLITE_OK;
}

// An instance as the load from the database makes it: without a chart, and with its labels still in the database.
static bool add_archived(RRDCONTEXT *rc, nd_uuid_t chart) {
    RRDINSTANCE tri = {
        .uuid = uuidmap_create(chart),
        .id = string_strdupz("cases.archived"),
        .name = string_strdupz("cases.archived"),
        .title = string_strdupz("An archived chart"),
        .family = string_strdupz("cases"),
        .chart_type = RRDSET_TYPE_LINE,
        .priority = 1,
        .update_every_s = 1,
        .flags = RRD_FLAG_ARCHIVED | RRD_FLAG_UPDATE_REASON_LOAD_SQL,
    };
    RRDINSTANCE_ACQUIRED *ria =
        (RRDINSTANCE_ACQUIRED *)dictionary_set_and_acquire_item(rc->rrdinstances, "cases.archived", &tri, sizeof(tri));
    if(!ria) return false;

    nd_uuid_t dimension;
    uuid_generate(dimension);
    RRDMETRIC trm = {
        .uuid = uuidmap_create(dimension),
        .id = string_strdupz("old"),
        .name = string_strdupz("old"),
        .algorithm = RRD_ALGORITHM_ABSOLUTE,
        .flags = RRD_FLAG_ARCHIVED | RRD_FLAG_UPDATE_REASON_LOAD_SQL,
    };
    bool added = dictionary_set(rrdinstance_acquired_value(ria)->rrdmetrics, "old", &trm, sizeof(trm));
    rrdinstance_release(ria);
    return added;
}

static const nd_uuid_t archived_uuid = {0xca, 0x5e, [6] = 0x40, [8] = 0x80, [15] = 0x02};

static bool make(void) {
    RRDHOST *host = rrdhost_find_or_create("cases", "cases", CASES_GUID, "linux", "UTC", "UTC", 0, "cases", "cases", 1,
        default_rrd_history_entries, RRD_DB_MODE_RAM, false, false, NULL, NULL, NULL, false, 0, 0, NULL, false);
    if(!host) return false;
    rrdhost_pin_release(host);
    rrdlabels_add(host->rrdlabels, "site", "lab", RRDLABEL_SRC_AUTO);
    rrdlabels_add(host->rrdlabels, "rack", "7", RRDLABEL_SRC_AUTO);

    RRDSET *live = cases_chart(host, "live", "live_name", "cases.main", "A live chart", "things/s");
    for(unsigned i = 0; i < 40; i++) {
        char name[8], value[8];
        snprintfz(name, sizeof(name), "l%02u", i);
        snprintfz(value, sizeof(value), "v%02u", i);
        rrdlabels_add(live->rrdlabels, name, value, RRDLABEL_SRC_AUTO);
    }
    rrddim_add(live, "up", "Up", 1, 1, RRD_ALGORITHM_INCREMENTAL);
    add_gauge(live, "level", "Level");
    rrddim_add(live, "share", "Share", 1, 1, RRD_ALGORITHM_PCENT_OVER_DIFF_TOTAL);
    add_gauge(cases_chart(host, "plain", NULL, "cases.main", "A plain chart", ""), "one", NULL);

    nd_uuid_t archived;
    uuid_copy(archived, archived_uuid);
    if(!store_label(archived) || !add_archived(rrdcontext_acquired_value(live->rrdcontexts.rrdcontext), archived))
        return false;

    add_gauge(cases_chart(host, "second", NULL, "cases.other", "A second chart", "things"), "one", NULL);
    return true;
}

static void end_removal(RRDHOST *host) {
    if(removal_begun) rw_spinlock_write_unlock(&host->metadata_lifetime_lock);
    removal_begun = false;
}

static bool remove_all(void) {
    RRDHOST *host = cases_host();
    if(!host) return true;

    end_removal(host);
    if(!rw_spinlock_trywrite_lock(&host->metadata_lifetime_lock)) return false;
    rrdhost_free___consume_metadata_lifetime_writelock(host);

    sqlite3_set_authorizer(db_context_meta, NULL, NULL);
    nd_uuid_t archived;
    uuid_copy(archived, archived_uuid);
    return remove_label(archived);
}

static void delete_context(RRDHOST *host) {
    rrdset_free(rrdset_find(host, "cases.live", true));
    rrdset_free(rrdset_find(host, "cases.plain", true));

    RRDCONTEXT_ACQUIRED *rca =
        (RRDCONTEXT_ACQUIRED *)dictionary_get_and_acquire_item(host->rrdctx.contexts, "cases.main");
    RRDCONTEXT *rc = rrdcontext_acquired_value(rca);
    RRDINSTANCE *ri;
    dfe_start_write(rc->rrdinstances, ri) {
        RRDMETRIC *rm;
        dfe_start_write(ri->rrdmetrics, rm) {
            dictionary_del(ri->rrdmetrics, rm_dfe.name);
        }
        dfe_done(rm);
        dictionary_del(rc->rrdinstances, ri_dfe.name);
    }
    dfe_done(ri);
    rrdcontext_delete_after_loading(host, rc);
    rrdcontext_release(rca);
}

static void set_initial_load(RRDHOST *host, RRD_CONTEXT_LOAD_STATE state) {
    __atomic_store_n(&host->rrdctx.initial_load, state, __ATOMIC_RELEASE);
}

bool nd_agent_cases_step(nd_agent_cases_step_t step, uint32_t page) {
    switch(step) {
        case ND_AGENT_CASES_STEP_MAKE:
        case ND_AGENT_CASES_STEP_REPLACE:
            return remove_all() && make();

        case ND_AGENT_CASES_STEP_REMOVE:
            return remove_all();

        default:
            break;
    }

    RRDHOST *host = cases_host();
    RRDSET *live = rrdset_find(host, "cases.live", true);
    RRDINSTANCE *ri = rrdinstance_acquired_value(live->rrdcontexts.rrdinstance);

    switch(step) {
        case ND_AGENT_CASES_STEP_MAKE:
        case ND_AGENT_CASES_STEP_REMOVE:
        case ND_AGENT_CASES_STEP_REPLACE:
            break;

        case ND_AGENT_CASES_STEP_BEGIN_REMOVAL:
            removal_begun = rw_spinlock_trywrite_lock(&host->metadata_lifetime_lock);
            return removal_begun;

        case ND_AGENT_CASES_STEP_END_REMOVAL:
            end_removal(host);
            break;

        case ND_AGENT_CASES_STEP_CONTEXTS_LOADING:
            set_initial_load(host, RRD_CONTEXT_LOAD_LOADING);
            break;

        case ND_AGENT_CASES_STEP_CONTEXTS_FAILED:
            set_initial_load(host, RRD_CONTEXT_LOAD_UNAVAILABLE);
            break;

        case ND_AGENT_CASES_STEP_CONTEXTS_LOADED:
            set_initial_load(host, RRD_CONTEXT_LOAD_COMPLETE);
            break;

        case ND_AGENT_CASES_STEP_DELETE_CONTEXT:
            delete_context(host);
            break;

        case ND_AGENT_CASES_STEP_DELETE_METRIC:
            rrddim_free(live, rrddim_find(live, "up", true));
            return dictionary_del(ri->rrdmetrics, "up");

        case ND_AGENT_CASES_STEP_ADD_METRIC:
            add_gauge(live, "late", NULL);
            break;

        case ND_AGENT_CASES_STEP_CHANGE_TEXTS:
            cases_chart(host, "live", "live_new", "cases.main", "A new title", "other");
            rrdlabels_add(live->rrdlabels, "l00", "new", RRDLABEL_SRC_AUTO);
            break;

        case ND_AGENT_CASES_STEP_BREAK_LABELS:
            return sqlite3_set_authorizer(db_context_meta, refuse_labels, NULL) == SQLITE_OK;

        case ND_AGENT_CASES_STEP_MARK_WITHOUT_DATA:
            rrdcontext_set_deleted(ri->rc, RRD_FLAG_NONE);
            rrdinstance_set_deleted(ri, RRD_FLAG_NONE);
            rrdmetric_set_deleted(rrdmetric_acquired_value(rrddim_find(live, "up", true)->rrdcontexts.rrdmetric),
                                  RRD_FLAG_NONE);
            break;

        case ND_AGENT_CASES_STEP_TAKE_UUID: {
            RRDMETRIC *rm = rrdmetric_acquired_value(rrddim_find(live, "level", true)->rrdcontexts.rrdmetric);
            rrdinstance_metadata_lock(ri);
            UUIDMAP_ID taken = rm->uuid;
            rm->uuid = 0;
            rrdinstance_metadata_unlock(ri);
            uuidmap_free(taken);
            break;
        }

        case ND_AGENT_CASES_STEP_ADD_SAMPLES:
        case ND_AGENT_CASES_STEP_EVICT_PAGE:
            return nd_agent_cases_samples_step(host, step, page);
    }
    return true;
}

#endif

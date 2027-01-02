// SPDX-License-Identifier: GPL-3.0-or-later

#include "pluginsd_internals.h"
#include "database/rrdset-collection.h"

// Two plugins that send the same chart: the first keeps it, and what the second sends for it is ignored, without
// failing the second plugin or affecting its other charts.

struct owners_plugin {
    struct plugind cd;
    PARSER *parser;
};

#define owners_check(condition) do {                                                                        \
        if(!(condition)) {                                                                                  \
            fprintf(stderr, "CHART OWNERS unittest: %s:%d: failed: %s\n", __FUNCTION__, __LINE__, #condition); \
            errors++;                                                                                       \
        }                                                                                                   \
    } while(0)

static void owners_plugin_start(struct owners_plugin *p, const char *name) {
    *p = (struct owners_plugin){ .cd = { .update_every = 1 } };
    p->cd.filename = string_strdupz(name);

    struct parser_user_object user = { .host = localhost, .enabled = 1, .cd = &p->cd };
    p->parser = parser_init(&user, -1, -1, PARSER_INPUT_SPLIT, NULL);
    pluginsd_keywords_init(p->parser, PARSER_INIT_PLUGINSD);
}

static void owners_plugin_stop(struct owners_plugin *p) {
    pluginsd_process_cleanup(p->parser);
    string_freez(p->cd.filename);
    *p = (struct owners_plugin){ 0 };
}

// runs the lines separated by \n; false when one of them fails
static bool owners_send(struct owners_plugin *p, const char *fmt, ...) PRINTFLIKE(2, 3);
static bool owners_send(struct owners_plugin *p, const char *fmt, ...) {
    char lines[2048];
    va_list args;
    va_start(args, fmt);
    vsnprintfz(lines, sizeof(lines), fmt, args);
    va_end(args);

    char *s = lines, *line;
    while((line = strsep(&s, "\n"))) {
        if(*line && parser_action(p->parser, line) != PARSER_RC_OK) {
            fprintf(stderr, "CHART OWNERS unittest: plugin '%s' failed\n", string2str(p->cd.filename));
            return false;
        }
    }
    return true;
}

static bool owners_define(struct owners_plugin *p, const char *id, const char *title, const char *dim, const char *options) {
    return owners_send(p,
                       "CHART owners.%s '' '%s' units owners owners.%s line 1000 1 '%s' '%s' module\n"
                       "DIMENSION %s '' absolute 1 1\n"
                       "CLABEL from '%s' 1\n"
                       "CLABEL_COMMIT\n"
                       "VARIABLE CHART owners_%s = 1\n"
                       "VARIABLE owners_implicit_%s = 1\n",
                       id, title, id, options, title, dim, title, dim, dim);
}

static bool owners_collect(struct owners_plugin *p, const char *id, const char *dim, int value) {
    return owners_send(p, "BEGIN owners.%s\nSET %s = %d\nEND\n", id, dim, value);
}

static RRDSET *owners_chart(const char *id) {
    char full_id[RRD_ID_LENGTH_MAX + 1];
    snprintfz(full_id, sizeof(full_id) - 1, "owners.%s", id);
    return rrdset_find(localhost, full_id, true);
}

static bool owners_label_is(RRDSET *st, const char *expected) {
    char value[128] = "";
    rrdlabels_get_value_strcpyz(st->rrdlabels, value, sizeof(value), "from");
    return strcmp(value, expected) == 0;
}

static int owners_second_plugin_is_ignored(void) {
    int errors = 0;
    struct owners_plugin a, b;
    owners_plugin_start(&a, "first");
    owners_plugin_start(&b, "second");

    owners_check(owners_define(&a, "shared", "first", "one", ""));
    owners_check(owners_define(&b, "shared", "second", "two", "hidden"));

    RRDSET *st = owners_chart("shared");
    owners_check(st);
    if(!st) goto cleanup;

    owners_check(strcmp(rrdset_title(st), "first") == 0);
    owners_check(!rrdset_flag_check(st, RRDSET_FLAG_HIDDEN));
    owners_check(rrddim_find(st, "one", true));
    owners_check(!rrddim_find(st, "two", true));
    owners_check(owners_label_is(st, "first"));
    owners_check(dictionary_entries(st->rrdvars) == 2);
    owners_check(!localhost->rrdvars || !dictionary_get(localhost->rrdvars, "owners_implicit_two"));

    // not even a wrong line for the chart fails the second plugin
    owners_check(owners_send(&b, "BEGIN owners.shared\nCLABEL from\nFLUSH"));

    // a second plugin in the middle of an update of the first one
    owners_check(owners_send(&a, "BEGIN owners.shared\nSET one = 5"));
    size_t counter = st->counter_done;
    size_t collections = b.parser->user.data_collections_count;
    owners_check(owners_collect(&b, "shared", "two", 7));
    owners_check(b.parser->user.data_collections_count == collections + 1);
    owners_check(st->counter_done == counter);
    owners_check(owners_send(&a, "END"));
    owners_check(st->counter_done == counter + 1);

    // and after it
    owners_check(owners_collect(&b, "shared", "two", 7));
    owners_check(st->counter_done == counter + 1);

    // it cannot make the chart obsolete
    owners_check(owners_define(&b, "shared", "second", "two", "obsolete"));
    owners_check(!rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE));

    // its other charts are collected, also right after an ignored definition
    owners_check(owners_define(&b, "own", "second", "two", ""));
    owners_check(owners_collect(&b, "own", "two", 7));
    RRDSET *own = owners_chart("own");
    owners_check(own && own->counter_done == 1);

    // the first plugin can define its chart again
    owners_check(owners_define(&a, "shared", "renamed", "one", ""));
    owners_check(strcmp(rrdset_title(st), "renamed") == 0);

cleanup:
    owners_plugin_stop(&b);
    owners_plugin_stop(&a);
    rrdset_free(owners_chart("own"));
    rrdset_free(owners_chart("shared"));
    return errors;
}

// The chart becomes free when its scope ends after the first plugin made it obsolete, or when that plugin stops.
static int owners_handover(bool obsolete) {
    const char *id = obsolete ? "obsoleted" : "stopped";
    int errors = 0;
    struct owners_plugin a, b;
    owners_plugin_start(&a, "first");
    owners_plugin_start(&b, "second");

    owners_check(owners_define(&a, id, "first", "one", ""));
    owners_check(owners_collect(&a, id, "one", 5));
    owners_check(owners_define(&b, id, "second", "two", ""));

    if(obsolete) {
        owners_check(owners_define(&a, id, "first", "one", "obsolete"));
        owners_check(owners_define(&b, id, "second", "two", ""));      // still the scope of the first plugin
        owners_check(!rrddim_find(owners_chart(id), "two", true));
        owners_check(owners_send(&a, "FLUSH"));
    }
    else
        owners_plugin_stop(&a);

    // the second plugin has not defined its dimensions yet, even when the chart is gone
    owners_check(owners_collect(&b, id, "two", 7));
    rrdset_free(owners_chart(id));
    owners_check(!owners_chart(id));
    owners_check(owners_collect(&b, id, "two", 7));

    owners_check(owners_define(&b, id, "second", "two", ""));
    owners_check(owners_collect(&b, id, "two", 7));
    RRDSET *st = owners_chart(id);
    owners_check(st && st->counter_done == 1 && rrddim_find(st, "two", false));

    // now the first plugin is the second one
    if(!obsolete)
        owners_plugin_start(&a, "first");
    owners_check(owners_define(&a, id, "first", "one", ""));
    owners_check(st && !rrddim_find(st, "one", true));

    owners_plugin_stop(&b);
    owners_plugin_stop(&a);
    rrdset_free(owners_chart(id));
    return errors;
}

// A plugin that revives the chart it made obsolete keeps it.
static int owners_revived(void) {
    int errors = 0;
    struct owners_plugin a, b;
    owners_plugin_start(&a, "first");
    owners_plugin_start(&b, "second");

    owners_check(owners_define(&a, "revived", "first", "one", ""));
    owners_check(owners_define(&a, "revived", "first", "one", "obsolete"));
    owners_check(owners_collect(&a, "revived", "one", 5));
    owners_check(owners_define(&b, "revived", "second", "two", ""));
    RRDSET *st = owners_chart("revived");
    owners_check(st && !rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE) && !rrddim_find(st, "two", true));

    owners_plugin_stop(&b);
    owners_plugin_stop(&a);
    rrdset_free(owners_chart("revived"));
    return errors;
}

// An obsolete chart is given up also when the plugin begins an update of it and does not finish it.
static int owners_cancelled(const char *cancel) {
    int errors = 0;
    struct owners_plugin a, b;
    owners_plugin_start(&a, "first");
    owners_plugin_start(&b, "second");

    owners_check(owners_define(&a, "other", "first", "one", ""));
    owners_check(owners_define(&a, "cancelled", "first", "one", ""));
    owners_check(owners_define(&a, "cancelled", "first", "one", "obsolete"));
    owners_check(owners_send(&a, "BEGIN owners.cancelled\nSET one = 5\n%s", cancel));

    owners_check(owners_define(&b, "cancelled", "second", "two", ""));
    RRDSET *st = owners_chart("cancelled");
    owners_check(st && rrddim_find(st, "two", true));

    owners_plugin_stop(&b);
    owners_plugin_stop(&a);
    rrdset_free(owners_chart("cancelled"));
    rrdset_free(owners_chart("other"));
    return errors;
}

// BEGIN on a chart that does not exist fails, and does not keep the chart from the plugin that defines it.
static int owners_begin_without_chart(void) {
    int errors = 0;
    struct owners_plugin a, b;
    owners_plugin_start(&a, "first");
    owners_plugin_start(&b, "second");

    char line[] = "BEGIN owners.missing";
    owners_check(parser_action(a.parser, line) == PARSER_RC_ERROR);
    owners_check(owners_define(&b, "missing", "second", "two", ""));
    RRDSET *st = owners_chart("missing");
    owners_check(st && rrddim_find(st, "two", true));

    owners_plugin_stop(&b);
    owners_plugin_stop(&a);
    rrdset_free(owners_chart("missing"));
    return errors;
}

#define OWNERS_VNODE "a11ce000-0000-4000-8000-0000000000c0"

// The charts of a vnode are free after it is archived or removed, although the plugin that had them still runs and the
// vnode is defined again before that plugin notices.
static int owners_host_comes_back(bool removed) {
    int errors = 0;
    struct owners_plugin a, b;
    owners_plugin_start(&a, "first");
    owners_plugin_start(&b, "second");

    const char *define = "HOST_DEFINE " OWNERS_VNODE " owners-vnode\nHOST_DEFINE_END";
    owners_check(owners_send(&a, "%s", define));
    owners_check(owners_define(&a, "vnode", "first", "one", ""));
    owners_check(owners_send(&a, "HOST localhost"));

    RRDHOST *host = rrdhost_find_by_guid(OWNERS_VNODE);
    owners_check(host);
    if(!host) goto cleanup;

    // offline, as the staleness detection leaves it
    rrdhost_flag_clear(host, RRDHOST_FLAG_VIRTUAL_HOST | RRDHOST_FLAG_COLLECTOR_ONLINE);
    bool locked = rw_spinlock_trywrite_lock(&host->metadata_lifetime_lock);
    owners_check(locked);
    if(!locked) goto cleanup;
    if(removed)
        rrdhost_free___consume_metadata_lifetime_writelock(host);
    else {
        rrd_wrlock();
        rrdhost_cleanup_data_collection_and_health(host);
        rw_spinlock_write_unlock(&host->metadata_lifetime_lock);
        rrd_wrunlock();
    }

    owners_check(owners_send(&b, "%s", define));
    owners_check(owners_define(&b, "vnode", "second", "two", ""));
    owners_check(owners_collect(&b, "vnode", "two", 7));
    host = rrdhost_find_by_guid(OWNERS_VNODE);
    RRDSET *st = host ? rrdset_find(host, "owners.vnode", true) : NULL;
    owners_check(st && st->counter_done == 1 && rrddim_find(st, "two", false));

    // now it is the first plugin that is refused, also while it stops
    owners_check(owners_send(&a, "HOST " OWNERS_VNODE));
    owners_check(owners_define(&a, "vnode", "first", "one", ""));
    owners_check(st && !rrddim_find(st, "one", true));
    owners_plugin_stop(&a);
    owners_plugin_start(&a, "first");
    owners_check(owners_send(&a, "HOST " OWNERS_VNODE));
    owners_check(owners_define(&a, "vnode", "first", "one", ""));
    owners_check(st && !rrddim_find(st, "one", true));

cleanup:
    owners_plugin_stop(&b);
    owners_plugin_stop(&a);
    rrd_wrlock();
    host = rrdhost_find_by_guid(OWNERS_VNODE);
    if(host)
        rrdhost_free___while_having_rrd_wrlock(host);
    rrd_wrunlock();
    return errors;
}

// A plugin that stops makes the charts it has obsolete: also one it gave up and revived without defining it again, but
// not a chart that no plugin defined, because it is a chart of the agent.
static int owners_stop_makes_obsolete(void) {
    int errors = 0;
    struct owners_plugin a;
    owners_plugin_start(&a, "first");

    owners_check(owners_define(&a, "back", "first", "one", ""));
    owners_check(owners_define(&a, "back", "first", "one", "obsolete"));
    owners_check(owners_send(&a, "FLUSH"));
    owners_check(owners_collect(&a, "back", "one", 5));
    RRDSET *back = owners_chart("back");
    owners_check(back && !rrdset_flag_check(back, RRDSET_FLAG_OBSOLETE));

    RRDSET *agent = rrdset_create(localhost, "owners", "agent", NULL, "owners", "owners.agent", "agent", "units",
                                  "agent", "module", 1000, 1, RRDSET_TYPE_LINE);
    rrddim_add(agent, "one", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
    owners_check(owners_send(&a, "BEGIN owners.agent\nDIMENSION one '' absolute 1 1\nSET one = 5\nEND"));

    pluginsd_chart_owner_obsolete_all(a.parser, localhost);
    owners_check(back && rrdset_flag_check(back, RRDSET_FLAG_OBSOLETE));
    owners_check(!rrdset_flag_check(agent, RRDSET_FLAG_OBSOLETE));

    owners_plugin_stop(&a);
    rrdset_free(owners_chart("back"));
    rrdset_free(owners_chart("agent"));
    return errors;
}

// The first plugin stops after the second one took its chart: the chart must stay. The second plugin sends the same
// definition, or no definition at all.
static int owners_taken_over(bool defines) {
    const char *id = defines ? "taken_defined" : "taken";
    int errors = 0;
    struct owners_plugin a, b;
    owners_plugin_start(&a, "first");
    owners_plugin_start(&b, "second");

    owners_check(owners_define(&a, id, "first", "one", ""));
    owners_check(owners_define(&a, id, "first", "one", "obsolete"));
    owners_check(owners_send(&a, "FLUSH"));

    if(defines)
        owners_check(owners_define(&b, id, "first", "one", ""));
    owners_check(owners_collect(&b, id, "one", 5));

    RRDSET *st = owners_chart(id);
    owners_check(st && !rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE));
    pluginsd_chart_owner_obsolete_all(a.parser, localhost);
    owners_check(st && !rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE));
    owners_plugin_stop(&a);

    // nobody collects the chart after the second one stops too
    pluginsd_chart_owner_obsolete_all(b.parser, localhost);
    owners_check(st && rrdset_flag_check(st, RRDSET_FLAG_OBSOLETE));
    owners_plugin_stop(&b);

    rrdset_free(owners_chart(id));
    return errors;
}

#define OWNERS_RACE_CHARTS 200
#define OWNERS_RACE_ROUNDS 50

struct owners_racer {
    const char *dim;
    int *ready;
    bool sent;
};

static void owners_racer_thread(void *arg) {
    struct owners_racer *r = arg;
    struct owners_plugin p;
    owners_plugin_start(&p, r->dim);
    r->sent = true;

    __atomic_add_fetch(r->ready, 1, __ATOMIC_ACQ_REL);
    while(__atomic_load_n(r->ready, __ATOMIC_ACQUIRE) < 2)
        tinysleep();

    char id[32];
    for(int c = 0; c < OWNERS_RACE_CHARTS && r->sent; c++) {
        snprintfz(id, sizeof(id) - 1, "race%d", c);
        r->sent = owners_define(&p, id, r->dim, r->dim, "");
    }
    for(int i = 0; i < OWNERS_RACE_ROUNDS && r->sent; i++) {
        for(int c = 0; c < OWNERS_RACE_CHARTS && r->sent; c++) {
            snprintfz(id, sizeof(id) - 1, "race%d", c);
            r->sent = owners_collect(&p, id, r->dim, i);
        }
    }

    // the charts must not change hands while the other plugin runs
    __atomic_add_fetch(r->ready, 1, __ATOMIC_ACQ_REL);
    while(__atomic_load_n(r->ready, __ATOMIC_ACQUIRE) < 4)
        tinysleep();

    owners_plugin_stop(&p);
}

static int owners_race(void) {
    int errors = 0, ready = 0;
    struct owners_racer r[2] = {
        { .dim = "one", .ready = &ready },
        { .dim = "two", .ready = &ready },
    };
    ND_THREAD *threads[2];
    for(int i = 0; i < 2; i++) {
        threads[i] = nd_thread_create("OWNERS-RACE", NETDATA_THREAD_OPTION_DONT_LOG | NETDATA_THREAD_OPTION_MANUAL_JOIN,
                                      owners_racer_thread, &r[i]);
        if(!threads[i])
            fatal("CHART OWNERS unittest: cannot create a thread");
    }
    for(int i = 0; i < 2; i++)
        nd_thread_join(threads[i]);

    owners_check(r[0].sent);
    owners_check(r[1].sent);

    int mixed = 0, missed = 0;
    for(int c = 0; c < OWNERS_RACE_CHARTS; c++) {
        char id[32];
        snprintfz(id, sizeof(id) - 1, "race%d", c);
        RRDSET *st = owners_chart(id);
        if(!st) {
            missed++;
            continue;
        }
        bool one = rrddim_find(st, "one", true) != NULL;
        bool two = rrddim_find(st, "two", true) != NULL;
        if(one == two || strcmp(rrdset_title(st), one ? "one" : "two") != 0)
            mixed++;
        if(st->counter_done != OWNERS_RACE_ROUNDS)
            missed++;
        rrdset_free(st);
    }
    owners_check(mixed == 0);
    owners_check(missed == 0);
    return errors;
}

int pluginsd_chart_owners_unittest(void) {
    int errors = 0;

    errors += owners_second_plugin_is_ignored();
    errors += owners_handover(true);
    errors += owners_handover(false);
    errors += owners_revived();
    errors += owners_cancelled("FLUSH");
    errors += owners_cancelled("BEGIN owners.other");
    errors += owners_begin_without_chart();
    errors += owners_host_comes_back(true);
    errors += owners_host_comes_back(false);
    errors += owners_stop_makes_obsolete();
    errors += owners_taken_over(true);
    errors += owners_taken_over(false);
    errors += owners_race();

    fprintf(stderr, "CHART OWNERS unittest: %s\n", errors ? "FAILED" : "PASSED");
    return errors;
}

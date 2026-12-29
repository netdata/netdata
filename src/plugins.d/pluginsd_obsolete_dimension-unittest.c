// SPDX-License-Identifier: GPL-3.0-or-later

#include "pluginsd_internals.h"
#include "database/rrdset-collection.h"

// Values collected for a dimension that is marked obsolete, while another thread holds its destroy_lock.
// - contexts and queries hold the lock briefly: the collection must wait for them and revive the dimension.
// - the reaper holds it until the dimension is freed, which a reference of the parser delays: SET2 must fail and
//   release that reference, so that the dimension is freed and can be defined again.

#define OBSOLETE_DIM_HOLD_UT (100 * USEC_PER_MS)
#define OBSOLETE_DIM_WATCHDOG_UT (10 * USEC_PER_SEC)

struct obsolete_dim_plugin {
    struct plugind cd;
    PARSER *parser;
};

struct obsolete_dim_holder {
    SPINLOCK *lock;
    bool locked;
    bool released;
};

struct obsolete_dim_watchdog {
    const char *id;
    bool stop;
};

static void obsolete_dim_plugin_start(struct obsolete_dim_plugin *p) {
    *p = (struct obsolete_dim_plugin){ .cd = { .update_every = 1 } };
    p->cd.filename = string_strdupz("obsolete-dimension-unittest");

    struct parser_user_object user = { .host = localhost, .enabled = 1, .cd = &p->cd };
    p->parser = parser_init(&user, -1, -1, PARSER_INPUT_SPLIT, NULL);
    pluginsd_keywords_init(p->parser, PARSER_INIT_PLUGINSD);
    parser_init_repertoire(p->parser, PARSER_INIT_PLUGINSD | PARSER_INIT_STREAMING);
}

static void obsolete_dim_plugin_stop(struct obsolete_dim_plugin *p) {
    pluginsd_process_cleanup(p->parser);
    string_freez(p->cd.filename);
    *p = (struct obsolete_dim_plugin){ 0 };
}

static bool obsolete_dim_command(struct obsolete_dim_plugin *p, const char *fmt, ...) PRINTFLIKE(2, 3);
static bool obsolete_dim_command(struct obsolete_dim_plugin *p, const char *fmt, ...) {
    char line[512];
    va_list args;
    va_start(args, fmt);
    vsnprintfz(line, sizeof(line), fmt, args);
    va_end(args);

    return parser_action(p->parser, line) == 0;
}

static RRDSET *obsolete_dim_define(struct obsolete_dim_plugin *p, const char *id, const char *slot) {
    if(!obsolete_dim_command(p, "CHART obsolete_dim.%s '' 'Obsolete dimension' events/s obsolete_dim "
                                "obsolete_dim.events line 1000 1", id) ||
       !obsolete_dim_command(p, "DIMENSION %s events '' absolute 1 1", slot))
        return NULL;

    char full_id[RRD_ID_LENGTH_MAX + 1];
    snprintfz(full_id, sizeof(full_id), "obsolete_dim.%s", id);
    return rrdset_find(localhost, full_id, false);
}

static void obsolete_dim_holder_thread(void *arg) {
    struct obsolete_dim_holder *h = arg;

    spinlock_lock(h->lock);
    __atomic_store_n(&h->locked, true, __ATOMIC_RELEASE);
    sleep_usec(OBSOLETE_DIM_HOLD_UT);
    __atomic_store_n(&h->released, true, __ATOMIC_RELEASE);
    spinlock_unlock(h->lock);
}

// A collection that waits for a lock the reaper never releases must fail the test, not hang it.
static void obsolete_dim_watchdog_thread(void *arg) {
    struct obsolete_dim_watchdog *w = arg;

    usec_t started_ut = now_monotonic_usec();
    while(!__atomic_load_n(&w->stop, __ATOMIC_ACQUIRE)) {
        if(now_monotonic_usec() - started_ut > OBSOLETE_DIM_WATCHDOG_UT)
            fatal("OBSOLETE DIMENSION unittest '%s': FAILED, SET2 waits for a dimension that is being deleted", w->id);

        sleep_usec(10 * USEC_PER_MS);
    }
}

// The lock is held briefly while the value is collected with SET2, or with SET and END.
static int obsolete_dim_busy_lock(bool v2) {
    const char *id = v2 ? "busy_v2" : "busy_v1";
    struct obsolete_dim_plugin p;
    obsolete_dim_plugin_start(&p);

    int errors = 0;
    RRDSET *st = obsolete_dim_define(&p, id, "");
    RRDDIM *rd = st ? rrddim_find(st, "events", false) : NULL;
    if(!rd) {
        fprintf(stderr, "OBSOLETE DIMENSION unittest '%s': cannot define the chart\n", id);
        obsolete_dim_plugin_stop(&p);
        return 1;
    }

    const unsigned long long now_s = (unsigned long long)now_realtime_sec();
    bool sent = v2 ? obsolete_dim_command(&p, "BEGIN2 obsolete_dim.%s 1 %llu #", id, now_s)
                   : (obsolete_dim_command(&p, "BEGIN obsolete_dim.%s", id) &&
                      obsolete_dim_command(&p, "SET events = 5"));

    rrddim_is_obsolete___safe_from_collector_thread(st, rd);

    struct obsolete_dim_holder h = { .lock = &rd->destroy_lock };
    ND_THREAD *thread = nd_thread_create("OBSDIM-HOLD", NETDATA_THREAD_OPTION_DONT_LOG | NETDATA_THREAD_OPTION_MANUAL_JOIN,
                                         obsolete_dim_holder_thread, &h);
    if(!thread) {
        fprintf(stderr, "OBSOLETE DIMENSION unittest '%s': cannot create a thread\n", id);
        obsolete_dim_plugin_stop(&p);
        rrdset_free(st);
        return 1;
    }
    while(!__atomic_load_n(&h.locked, __ATOMIC_ACQUIRE))
        tinysleep();

    sent = sent && (v2 ? obsolete_dim_command(&p, "SET2 events 5 # A") : obsolete_dim_command(&p, "END"));
    bool waited = __atomic_load_n(&h.released, __ATOMIC_ACQUIRE);
    if(v2)
        sent = sent && obsolete_dim_command(&p, "END2");
    nd_thread_join(thread);

    if(!sent || !waited || rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE) || !rd->collector.counter) {
        fprintf(stderr, "OBSOLETE DIMENSION unittest '%s': sent %d, waited %d, obsolete %d, collected %u times\n",
                id, sent, waited, rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE) ? 1 : 0, rd->collector.counter);
        errors++;
    }

    obsolete_dim_plugin_stop(&p);
    rrdset_free(st);
    return errors;
}

// The reaper frees the dimension while the parser holds a reference to it.
static int obsolete_dim_being_deleted(bool with_slots) {
    const char *id = with_slots ? "deleted_slots" : "deleted";
    const char *slot = with_slots ? "SLOT:1" : "";
    struct obsolete_dim_plugin p;
    obsolete_dim_plugin_start(&p);

    const unsigned long long now_s = (unsigned long long)now_realtime_sec();
    RRDSET *st = obsolete_dim_define(&p, id, slot);
    RRDDIM *rd = st ? rrddim_find(st, "events", false) : NULL;

    // the first SET2 leaves a reference in the parser's cache; the second BEGIN2 keeps it
    if(!rd ||
       !obsolete_dim_command(&p, "BEGIN2 obsolete_dim.%s 1 %llu #", id, now_s - 2) ||
       !obsolete_dim_command(&p, "SET2 %s events 5 # A", slot) ||
       !obsolete_dim_command(&p, "END2") ||
       !obsolete_dim_command(&p, "BEGIN2 obsolete_dim.%s 1 %llu #", id, now_s - 1)) {
        fprintf(stderr, "OBSOLETE DIMENSION unittest '%s': cannot collect the chart\n", id);
        obsolete_dim_plugin_stop(&p);
        rrdset_free(st);
        return 1;
    }

    // what svc_rrddim_obsolete_to_archive() does
    rrddim_is_obsolete___safe_from_collector_thread(st, rd);
    spinlock_lock(&rd->destroy_lock);
    rrddim_flag_set(rd, RRDDIM_FLAG_DELETE_COMMITTED);
    rrddim_free(st, rd);

    struct obsolete_dim_watchdog w = { .id = id };
    ND_THREAD *thread = nd_thread_create("OBSDIM-WATCH", NETDATA_THREAD_OPTION_DONT_LOG | NETDATA_THREAD_OPTION_MANUAL_JOIN,
                                         obsolete_dim_watchdog_thread, &w);
    if(!thread)
        fprintf(stderr, "OBSOLETE DIMENSION unittest '%s': cannot create the watchdog, a regression may hang\n", id);

    bool failed = !obsolete_dim_command(&p, "SET2 %s events 6 # A", slot);
    __atomic_store_n(&w.stop, true, __ATOMIC_RELEASE);
    if(thread)
        nd_thread_join(thread);

    PRD_ARRAY *arr = prd_array_get_unsafe(&st->pluginsd.prd_array);
    bool cached = arr && arr->size && (arr->entries[0].rda || arr->entries[0].rd || arr->entries[0].id);

    size_t referenced = dictionary_referenced_items(st->rrddim_root_index);

    int errors = 0;
    if(!failed || cached || referenced || p.parser->user.st) {
        fprintf(stderr, "OBSOLETE DIMENSION unittest '%s': SET2 failed %d, still cached %d, referenced %zu, "
                        "scope open %d\n", id, failed, cached, referenced, p.parser->user.st ? 1 : 0);
        errors++;
    }
    obsolete_dim_plugin_stop(&p);

    // the child connects again
    obsolete_dim_plugin_start(&p);
    if(obsolete_dim_define(&p, id, slot) != st ||
       !obsolete_dim_command(&p, "BEGIN2 obsolete_dim.%s 1 %llu #", id, now_s) ||
       !obsolete_dim_command(&p, "SET2 %s events 7 # A", slot) ||
       !obsolete_dim_command(&p, "END2") ||
       !(rd = rrddim_find(st, "events", false)) ||
       rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE | RRDDIM_FLAG_DELETE_COMMITTED)) {
        fprintf(stderr, "OBSOLETE DIMENSION unittest '%s': the dimension is not collected after it is defined again\n", id);
        errors++;
    }

    obsolete_dim_plugin_stop(&p);
    rrdset_free(st);
    return errors;
}

int pluginsd_obsolete_dimension_unittest(void) {
    int errors = 0;

    errors += obsolete_dim_busy_lock(true);
    errors += obsolete_dim_busy_lock(false);
    errors += obsolete_dim_being_deleted(false);
    errors += obsolete_dim_being_deleted(true);

    fprintf(stderr, "OBSOLETE DIMENSION unittest: %s\n", errors ? "FAILED" : "PASSED");
    return errors;
}

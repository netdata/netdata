// SPDX-License-Identifier: GPL-3.0-or-later

#include "pluginsd_internals.h"
#include "pluginsd_chart_owners.h"

struct chart_owner {
    PARSER *parser;             // identifies the owner; only the owner may dereference it
    STRING *plugin;
};

static struct {
    SPINLOCK spinlock;
    DICTIONARY *dict;           // struct chart_owner by host and chart id; lives until the agent exits
} chart_owners = {
    .spinlock = SPINLOCK_INITIALIZER,
    .dict = NULL,
};

#define CHART_OWNER_KEY_MAX (GUID_LEN + 1 + RRD_ID_LENGTH_MAX)

// runs for every BEGIN, so it does not use snprintfz()
static inline void chart_owner_key(char key[CHART_OWNER_KEY_MAX + 1], RRDHOST *host, const char *chart_id) {
    memcpy(key, host->machine_guid, GUID_LEN);
    key[GUID_LEN] = '/';
    strncpyz(&key[GUID_LEN + 1], chart_id, RRD_ID_LENGTH_MAX);
}

static inline STRING *chart_owner_plugin(PARSER *parser) {
    return parser->user.cd ? parser->user.cd->filename : NULL;
}

static void chart_owner_insert_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused) {
    struct chart_owner *owner = value;
    owner->plugin = string_dup(owner->plugin);
}

static void chart_owner_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused) {
    struct chart_owner *owner = value;
    string_freez(owner->plugin);
}

static DICTIONARY *chart_owners_dict(void) {
    DICTIONARY *dict = __atomic_load_n(&chart_owners.dict, __ATOMIC_ACQUIRE);
    if(likely(dict))
        return dict;

    spinlock_lock(&chart_owners.spinlock);
    dict = chart_owners.dict;
    if(!dict) {
        // an existing owner is never overwritten, so adding one is the claim
        dict = dictionary_create_advanced(DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE,
                                          &dictionary_stats_category_collectors, sizeof(struct chart_owner));
        dictionary_register_insert_callback(dict, chart_owner_insert_cb, NULL);
        dictionary_register_delete_callback(dict, chart_owner_delete_cb, NULL);
        __atomic_store_n(&chart_owners.dict, dict, __ATOMIC_RELEASE);
    }
    spinlock_unlock(&chart_owners.spinlock);

    return dict;
}

bool pluginsd_chart_owner_claim(PARSER *parser, RRDHOST *host, const char *chart_id, const char *keyword) {
    bool defines = strcmp(keyword, PLUGINSD_KEYWORD_CHART) == 0;

    char key[CHART_OWNER_KEY_MAX + 1];
    chart_owner_key(key, host, chart_id);

    if(unlikely(parser->user.chart_owner.refused) && !defines &&
       dictionary_get(parser->user.chart_owner.refused, key))
        return false;

    DICTIONARY *dict = chart_owners_dict();

    struct chart_owner me = { .parser = parser, .plugin = chart_owner_plugin(parser) };
    const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(dict, key);
    if(!item)
        item = dictionary_set_and_acquire_item(dict, key, &me, sizeof(me));

    struct chart_owner *owner = dictionary_acquired_item_value(item);
    bool mine = owner->parser == parser;

    if(likely(mine)) {
        if(unlikely(parser->user.chart_owner.refused) && defines)
            dictionary_del(parser->user.chart_owner.refused, key);
    }
    else {
        nd_log(NDLS_COLLECTORS, NDLP_WARNING,
               "PLUGINSD: 'host:%s/chart:%s' is already collected by plugin '%s', ignoring what plugin '%s' sends for it. "
               "Disable it in one of them.",
               rrdhost_hostname(host), chart_id, string2str(owner->plugin), string2str(me.plugin));

        if(!parser->user.chart_owner.refused)
            parser->user.chart_owner.refused = dictionary_create(DICT_OPTION_SINGLE_THREADED);

        bool refused = true;
        dictionary_set(parser->user.chart_owner.refused, key, &refused, sizeof(refused));
    }

    dictionary_acquired_item_release(dict, item);
    return mine;
}

void pluginsd_chart_owner_release(PARSER *parser, RRDHOST *host, const char *chart_id) {
    char key[CHART_OWNER_KEY_MAX + 1];
    chart_owner_key(key, host, chart_id);

    DICTIONARY *dict = chart_owners_dict();
    const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(dict, key);
    if(!item)
        return;

    // only the owner deletes its item, so it cannot be replaced between the check and the deletion
    struct chart_owner *owner = dictionary_acquired_item_value(item);
    if(owner->parser == parser)
        dictionary_del(dict, key);

    dictionary_acquired_item_release(dict, item);
}

void pluginsd_chart_owner_obsolete_all(PARSER *parser, RRDHOST *host) {
    DICTIONARY *dict = chart_owners_dict();
    char key[CHART_OWNER_KEY_MAX + 1];

    RRDSET *st;
    rrdset_foreach_read(st, host) {
        chart_owner_key(key, host, rrdset_id(st));

        const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(dict, key);
        if(!item)
            continue;

        struct chart_owner *owner = dictionary_acquired_item_value(item);
        if(owner->parser == parser)
            rrdset_is_obsolete___safe_from_collector_thread(st);

        dictionary_acquired_item_release(dict, item);
    }
    rrdset_foreach_done(st);
}

void pluginsd_chart_owner_release_all(PARSER *parser) {
    dictionary_destroy(parser->user.chart_owner.refused);
    parser->user.chart_owner.refused = NULL;

    if(!SERVING_PLUGINSD(parser))
        return;

    DICTIONARY *dict = chart_owners_dict();
    struct chart_owner *owner;
    dfe_start_write(dict, owner) {
        if(owner->parser == parser)
            dictionary_del(dict, owner_dfe.name);
    }
    dfe_done(owner);
    dictionary_garbage_collect(dict);
}

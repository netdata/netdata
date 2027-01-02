// SPDX-License-Identifier: GPL-3.0-or-later

#include "pluginsd_internals.h"
#include "pluginsd_chart_owners.h"

struct chart_owner {
    PARSER *parser;             // identifies the owner; only the owner may dereference it
    STRING *plugin;
};

#define REFUSED_KEY_MAX (GUID_LEN + 1 + RRD_ID_LENGTH_MAX)

static inline void refused_key(char key[REFUSED_KEY_MAX + 1], RRDHOST *host, const char *chart_id) {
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

// The host is localhost, or pinned because the plugin has it selected, so it cannot be archived or freed meanwhile, and
// its owners cannot be destroyed.
static DICTIONARY *chart_owners_of_host(RRDHOST *host) {
    DICTIONARY *dict = __atomic_load_n(&host->pluginsd_chart_owners, __ATOMIC_ACQUIRE);
    if(likely(dict))
        return dict;

    // an existing owner is never overwritten, so adding one is the claim
    DICTIONARY *new_dict = dictionary_create_advanced(DICT_OPTION_DONT_OVERWRITE_VALUE | DICT_OPTION_FIXED_SIZE,
                                                      &dictionary_stats_category_collectors, sizeof(struct chart_owner));
    dictionary_register_insert_callback(new_dict, chart_owner_insert_cb, NULL);
    dictionary_register_delete_callback(new_dict, chart_owner_delete_cb, NULL);

    if(__atomic_compare_exchange_n(&host->pluginsd_chart_owners, &dict, new_dict, false, __ATOMIC_ACQ_REL, __ATOMIC_ACQUIRE))
        return new_dict;

    // another plugin was faster
    dictionary_destroy(new_dict);
    return dict;
}

CHART_OWNER_CLAIM pluginsd_chart_owner_claim(PARSER *parser, RRDHOST *host, const char *chart_id, bool defines) {
    char key[REFUSED_KEY_MAX + 1];

    if(unlikely(parser->user.chart_owner.refused)) {
        refused_key(key, host, chart_id);

        if(!defines && dictionary_get(parser->user.chart_owner.refused, key))
            return CHART_OWNER_REFUSED;
    }

    DICTIONARY *dict = chart_owners_of_host(host);

    struct chart_owner me = { .parser = parser, .plugin = chart_owner_plugin(parser) };
    const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(dict, chart_id);
    if(!item) {
        if(!defines) {
            RRDSET_ACQUIRED *sta = rrdset_acquire(host, chart_id);
            if(!sta)
                return CHART_OWNER_NO_CHART;
            rrdset_acquired_release(sta);
        }

        item = dictionary_set_and_acquire_item(dict, chart_id, &me, sizeof(me));
    }

    struct chart_owner *owner = dictionary_acquired_item_value(item);
    bool mine = owner->parser == parser;

    if(likely(mine)) {
        if(unlikely(parser->user.chart_owner.refused) && defines)
            dictionary_del(parser->user.chart_owner.refused, key);
    }
    else {
        if(!parser->user.chart_owner.refused) {
            parser->user.chart_owner.refused = dictionary_create(DICT_OPTION_SINGLE_THREADED);
            refused_key(key, host, chart_id);
        }

        // once per chart: a plugin may define its charts in every iteration
        if(!dictionary_get(parser->user.chart_owner.refused, key)) {
            bool refused = true;
            dictionary_set(parser->user.chart_owner.refused, key, &refused, sizeof(refused));

            nd_log(NDLS_COLLECTORS, NDLP_WARNING,
                   "PLUGINSD: 'host:%s/chart:%s' is already collected by plugin '%s', ignoring what plugin '%s' sends for it. "
                   "Disable it in one of them.",
                   rrdhost_hostname(host), chart_id, string2str(owner->plugin), string2str(me.plugin));
        }
    }

    dictionary_acquired_item_release(dict, item);
    return mine ? CHART_OWNER_MINE : CHART_OWNER_REFUSED;
}

void pluginsd_chart_owner_release(PARSER *parser, RRDHOST *host, const char *chart_id) {
    DICTIONARY *dict = chart_owners_of_host(host);
    const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(dict, chart_id);
    if(!item)
        return;

    // only the owner deletes its item, so it cannot be replaced between the check and the deletion
    struct chart_owner *owner = dictionary_acquired_item_value(item);
    if(owner->parser == parser)
        dictionary_del(dict, chart_id);

    dictionary_acquired_item_release(dict, item);
}

void pluginsd_chart_owner_obsolete_all(PARSER *parser, RRDHOST *host) {
    DICTIONARY *dict = chart_owners_of_host(host);

    RRDSET *st;
    rrdset_foreach_read(st, host) {
        const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(dict, rrdset_id(st));
        if(!item)
            continue;

        struct chart_owner *owner = dictionary_acquired_item_value(item);
        if(owner->parser == parser && st->pluginsd.defined)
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

    // a host that is not found here is being freed, and its owners with it
    rrd_rdlock();
    RRDHOST *host;
    rrdhost_foreach_read(host) {
        DICTIONARY *dict = __atomic_load_n(&host->pluginsd_chart_owners, __ATOMIC_ACQUIRE);
        if(!dict)
            continue;

        struct chart_owner *owner;
        dfe_start_write(dict, owner) {
            if(owner->parser == parser)
                dictionary_del(dict, owner_dfe.name);
        }
        dfe_done(owner);
    }
    rrd_rdunlock();
}

void pluginsd_chart_owners_destroy(RRDHOST *host) {
    dictionary_destroy(host->pluginsd_chart_owners);
    host->pluginsd_chart_owners = NULL;
}

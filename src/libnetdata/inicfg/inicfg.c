// SPDX-License-Identifier: GPL-3.0-or-later

#include "inicfg_internals.h"

struct config netdata_config = APPCONFIG_INITIALIZER;

int inicfg_exists(struct config *root, const char *section, const char *name) {
    struct config_section *sect = inicfg_section_find(root, section);
    if(!sect) return 0;

    struct config_option *opt = inicfg_option_find(sect, name);
    if(!opt) return 0;

    return 1;
}

void inicfg_set_default_raw_value(struct config *root, const char *section, const char *name, const char *value) {
    struct config_section *sect = inicfg_section_find(root, section);
    if(!sect) {
        inicfg_set_raw_value(root, section, name, value, CONFIG_VALUE_TYPE_UNKNOWN);
        return;
    }

    struct config_option *opt = inicfg_option_find(sect, name);
    if(!opt) {
        inicfg_set_raw_value(root, section, name, value, CONFIG_VALUE_TYPE_UNKNOWN);
        return;
    }

    opt->flags |= CONFIG_VALUE_USED;

    if(opt->flags & CONFIG_VALUE_LOADED)
        return;

    if(string_strcmp(opt->value, value) != 0) {
        opt->flags |= CONFIG_VALUE_CHANGED;

        string_freez(opt->value);
        opt->value = string_strdupz(value);
    }
}

bool stream_conf_needs_dbengine(struct config *root) {
    struct config_section *sect;
    bool ret = false;

    APPCONFIG_LOCK(root);
    for(sect = root->sections; sect; sect = sect->next) {
        if(string_strcmp(sect->name, "stream") == 0)
            continue; // the first section is not relevant

        struct config_option *opt = inicfg_get_raw_value_of_option_in_section(sect, "enabled", NULL, CONFIG_VALUE_TYPE_UNKNOWN, NULL);
        if(!opt || !inicfg_test_boolean_value(string2str(opt->value)))
            continue;

        opt = inicfg_get_raw_value_of_option_in_section(sect, "db", NULL, CONFIG_VALUE_TYPE_UNKNOWN, NULL);
        if(opt && string_strcmp(opt->value, "dbengine") == 0) {
            ret = true;
            break;
        }
    }
    APPCONFIG_UNLOCK(root);

    return ret;
}

bool inicfg_section_exists(struct config *root, const char *section) {
    return inicfg_section_find(root, section) != NULL;
}

// an enabled api key section of stream.conf: a missing 'type' means 'api', a missing 'enabled' means 'no'
static bool stream_conf_section_is_enabled_api_key(struct config_section *sect) {
    struct config_option *opt = inicfg_option_find(sect, "type");
    if(opt && string_strcmp(opt->value, "api") != 0)
        return false;

    opt = inicfg_option_find(sect, "enabled");
    return opt && inicfg_test_boolean_value(string2str(opt->value));
}

// counts the enabled api key sections whose name is not a UUID; [stream] configures sending, it is not an api key
size_t stream_conf_api_keys_not_uuid(struct config *root) {
    size_t count = 0;

    APPCONFIG_LOCK(root);
    for (struct config_section *sect = root->sections; sect; sect = sect->next) {
        nd_uuid_t uuid;

        if (string_strcmp(sect->name, CONFIG_SECTION_STREAM) == 0 || uuid_parse(string2str(sect->name), uuid) == 0)
            continue;

        if (stream_conf_section_is_enabled_api_key(sect))
            count++;
    }
    APPCONFIG_UNLOCK(root);

    return count;
}

bool stream_conf_has_api_enabled(struct config *root) {
    bool is_parent = false;

    APPCONFIG_LOCK(root);
    for (struct config_section *sect = root->sections; sect; sect = sect->next) {
        nd_uuid_t uuid;

        if (uuid_parse(string2str(sect->name), uuid) != 0)
            continue;

        if (stream_conf_section_is_enabled_api_key(sect)) {
            is_parent = true;
            break;
        }
    }
    APPCONFIG_UNLOCK(root);

    return is_parent;
}

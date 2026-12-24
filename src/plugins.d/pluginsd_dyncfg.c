// SPDX-License-Identifier: GPL-3.0-or-later

#include "pluginsd_dyncfg.h"

static bool restore_fields(char **words, size_t count, size_t pos, const char **generation, const char **role) {
    const char *version = get_word(words, count, pos);
    if(!version || strcmp(version, DYNCFG_RESTORE_VERSION) != 0)
        return true; // legacy registrations can have unrelated trailing fields

    const char *token = get_word(words, count, pos + 1);
    if(!token || !*token || strlen(token) >= DYNCFG_GENERATION_SIZE || count != pos + (role ? 3 : 2))
        return false;
    for(const unsigned char *p = (const unsigned char *)token; *p; p++)
        if(*p <= ' ' || *p == 127 || strchr("=\"'\\", *p))
            return false;

    *generation = token;
    if(role)
        *role = get_word(words, count, pos + 2);
    return true;
}


// ----------------------------------------------------------------------------

PARSER_RC pluginsd_config(char **words, size_t num_words, PARSER *parser) {
    // config command is only available to localhost
    RRDHOST *host = localhost; /* pluginsd_require_scope_host(parser, PLUGINSD_KEYWORD_CONFIG);*/
    if(!host) return PARSER_RC_ERROR;

    size_t i = 1;
    char *id     = get_word(words, num_words, i++);
    char *action = get_word(words, num_words, i++);
    const char *generation = NULL, *role = NULL;

    if(!action) return PARSER_RC_ERROR;
    if(strcmp(action, PLUGINSD_KEYWORD_CONFIG_ACTION_CREATE) == 0) {
        char *status_str            = get_word(words, num_words, i++);
        char *type_str              = get_word(words, num_words, i++);
        char *path                  = get_word(words, num_words, i++);
        char *source_type_str       = get_word(words, num_words, i++);
        char *source                = get_word(words, num_words, i++);
        char *supported_cmds_str    = get_word(words, num_words, i++);
        char *view_permissions_str  = get_word(words, num_words, i++);
        char *edit_permissions_str  = get_word(words, num_words, i++);
        if(!restore_fields(words, num_words, i, &generation, &role))
            return PARSER_RC_ERROR;

        DYNCFG_STATUS status = dyncfg_status2id(status_str);
        DYNCFG_TYPE type = dyncfg_type2id(type_str);
        DYNCFG_SOURCE_TYPE source_type = dyncfg_source_type2id(source_type_str);
        DYNCFG_CMDS cmds = dyncfg_cmds2id(supported_cmds_str);
        HTTP_ACCESS view_access = http_access_from_hex(view_permissions_str);
        HTTP_ACCESS edit_access = http_access_from_hex(edit_permissions_str);

        // UAF-C fix: the node stores the plugin's TRANSPORT, not the raw
        // parser - both as the execute data (pluginsd_nrpc_handler
        // expects it and does acquire-or-503) and as the node's pinned
        // transport, so the node outliving the parser holds a valid (dead)
        // transport instead of a dangling parser pointer
        if(!dyncfg_add_low_level(&(struct dyncfg_add_spec) {
            .host = host,
            .id = id,
            .path = path,
            .status = status,
            .type = type,
            .source_type = source_type,
            .source = source,
            .cmds = cmds,
            .sync = false,
            .view_access = view_access,
            .edit_access = edit_access,
            .handler = pluginsd_nrpc_handler,
            .handler_data = parser->inflight.transport,
            .transport = parser->inflight.transport,
            .generation = generation,
            .restore_role = role,
        }))
            return PARSER_RC_ERROR;
    }
    else if(strcmp(action, PLUGINSD_KEYWORD_CONFIG_ACTION_DELETE) == 0) {
        bool unlist = num_words == i + 3 && !strcmp(words[i + 2], "unlist");
        if(!restore_fields(words, num_words, i, &generation, NULL)) {
            if(!unlist || !restore_fields(words, num_words - 1, i, &generation, NULL))
                return PARSER_RC_ERROR;
        }
        if(unlist && generation)
            dyncfg_plugin_unlist(id, parser->inflight.transport, generation);
        else
            dyncfg_plugin_delete(host, id, parser->inflight.transport, generation);
    }
    else if(strcmp(action, DYNCFG_RESTORE_VERSION) == 0) {
        if(num_words != i + 2)
            return PARSER_RC_ERROR;
        char *end;
        uint64_t revision = strtoull(words[i + 1], &end, 10);
        if(!revision || *end)
            return PARSER_RC_ERROR;
        dyncfg_resume_child(id, parser->inflight.transport, words[i], revision);
    }
    else if(strcmp(action, PLUGINSD_KEYWORD_CONFIG_ACTION_STATUS) == 0) {
        char *status_str         = get_word(words, num_words, i++);
        if(!restore_fields(words, num_words, i, &generation, NULL))
            return PARSER_RC_ERROR;
        dyncfg_plugin_status(id, dyncfg_status2id(status_str), parser->inflight.transport, generation);
    }
    else
        nd_log(NDLS_COLLECTORS, NDLP_WARNING, "DYNCFG: unknown action '%s' received from plugin", action);

    parser->user.data_collections_count++;
    return PARSER_RC_OK;
}

// ----------------------------------------------------------------------------

PARSER_RC pluginsd_dyncfg_noop(char **words __maybe_unused, size_t num_words __maybe_unused, PARSER *parser __maybe_unused) {
    return PARSER_RC_OK;
}

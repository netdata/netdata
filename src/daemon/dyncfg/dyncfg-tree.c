// SPDX-License-Identifier: GPL-3.0-or-later

#include "dyncfg-internals.h"
#include "dyncfg.h"

// Copy immutable strings and scalar metadata, never the saved payload or
// handler. Both the sort key and the JSON then refer to one registration.
struct tree_item {
    char *id;
    DYNCFG node;
    size_t length;
    HTTP_CONTENT_TYPE content_type;
};

static bool dyncfg_orphan(RRDHOST *host, DYNCFG *df) {
    if(dyncfg_registration_busy(df) || dyncfg_waiting_for_template(df))
        return false;
    return !nrpc_method_available(rrdhost_nrpc_owner(host), string2str(df->function));
}

static int dyncfg_tree_compar(const void *a, const void *b) {
    const struct tree_item *first = a, *second = b;
    int rc = string_cmp(first->node.path, second->node.path);
    return rc ? rc : strcmp(first->id, second->id);
}

static void dyncfg_to_json(struct tree_item *item, BUFFER *wb, bool anonymous) {
    DYNCFG *df = &item->node;
    const char *id = item->id;
    buffer_json_member_add_object(wb, id);
    {
        buffer_json_member_add_string(wb, "type", dyncfg_id2type(df->type));

        if(df->type == DYNCFG_TYPE_JOB)
            buffer_json_member_add_string(wb, "template", string2str(df->template));

        buffer_json_member_add_string(wb, "status", dyncfg_id2status(df->current.status));
        dyncfg_cmds2json_array(df->current.status == DYNCFG_STATUS_ORPHAN ? DYNCFG_CMD_REMOVE : df->cmds, "cmds", wb);
        buffer_json_member_add_object(wb, "access");
        {
            http_access2buffer_json_array(wb, "view", df->view_access);
            http_access2buffer_json_array(wb, "edit", df->edit_access);
        }
        buffer_json_object_close(wb);
        buffer_json_member_add_string(wb, "source_type", dyncfg_id2source_type(df->current.source_type));
        buffer_json_member_add_string(wb, "source", df->current.source_type == DYNCFG_SOURCE_TYPE_DYNCFG && anonymous ? "User details hidden in anonymous mode. Sign in to access configuration details." : string2str(df->current.source));
        buffer_json_member_add_boolean(wb, "sync", df->sync);
        buffer_json_member_add_boolean(wb, "user_disabled", df->dyncfg.user_disabled);
        buffer_json_member_add_boolean(wb, "restart_required", df->dyncfg.restart_required);
        buffer_json_member_add_boolean(wb, "plugin_rejected", df->dyncfg.plugin_rejected);
        buffer_json_member_add_object(wb, "payload");
        {
            if (item->length) {
                buffer_json_member_add_boolean(wb, "available", true);
                buffer_json_member_add_string(wb, "status", dyncfg_id2status(df->dyncfg.status));
                buffer_json_member_add_string(wb, "source_type", dyncfg_id2source_type(df->dyncfg.source_type));
                buffer_json_member_add_string(wb, "source", df->dyncfg.source_type == DYNCFG_SOURCE_TYPE_DYNCFG && anonymous ? "User details hidden in anonymous mode. Sign in to access configuration details." :string2str(df->dyncfg.source));
                buffer_json_member_add_uint64(wb, "created_ut", df->dyncfg.created_ut);
                buffer_json_member_add_uint64(wb, "modified_ut", df->dyncfg.modified_ut);
                buffer_json_member_add_string(wb, "content_type", content_type_id2string(item->content_type));
                buffer_json_member_add_uint64(wb, "content_length", item->length);
            } else
                buffer_json_member_add_boolean(wb, "available", false);
        }
        buffer_json_object_close(wb); // payload
        buffer_json_member_add_uint64(wb, "saves", df->dyncfg.saves);
        buffer_json_member_add_uint64(wb, "created_ut", df->current.created_ut);
        buffer_json_member_add_uint64(wb, "modified_ut", df->current.modified_ut);
    }
    buffer_json_object_close(wb);
}

static void dyncfg_tree_for_host(RRDHOST *host, BUFFER *wb, const char *path, const char *id, bool anonymous) {
    size_t entries = 0;
    size_t used = 0;
    struct tree_item *items = NULL;
    size_t restart_required = 0, plugin_rejected = 0, status_incomplete = 0, status_failed = 0;

    STRING *template = NULL;
    if(id && *id)
        template = string_strdupz(id);

    size_t path_len = strlen(path);
    DYNCFG *df;
    dfe_start_reentrant(dyncfg_globals.nodes, df) {
        CLEAN_DYNCFG_GUARD guard = dyncfg_lock(df_dfe.name);
        if(df->registration.hidden || dyncfg_lookup(df_dfe.name) != df || !UUIDeq(df->host_uuid, host->host_id) ||
           strncmp(string2str(df->path), path, path_len) != 0 ||
           (id && strcmp(id, df_dfe.name) && template && df->template != template))
            continue;

        if(used == entries) {
            entries = entries ? entries * 2 : 16;
            items = reallocz(items, entries * sizeof(*items));
        }
        bool orphan = dyncfg_orphan(host, df);
        struct tree_item *snapshot = &items[used++];
        *snapshot = (struct tree_item){
            .id = strdupz(df_dfe.name),
            .node = {
                .type = df->type, .cmds = df->cmds, .sync = df->sync,
                .view_access = df->view_access, .edit_access = df->edit_access,
                .template = string_dup(df->template), .path = string_dup(df->path),
                .current = df->current, .dyncfg = df->dyncfg,
            },
        };
        snapshot->node.current.source = string_dup(df->current.source);
        snapshot->node.dyncfg.source = string_dup(df->dyncfg.source);
        snapshot->node.dyncfg.payload = NULL;
        if(orphan)
            snapshot->node.current.status = DYNCFG_STATUS_ORPHAN;
        else if(snapshot->node.current.status == DYNCFG_STATUS_ORPHAN)
            snapshot->node.current.status = DYNCFG_STATUS_INCOMPLETE;
        if(df->dyncfg.payload) {
            snapshot->length = buffer_strlen(df->dyncfg.payload);
            snapshot->content_type = df->dyncfg.payload->content_type;
        }
    }
    dfe_done(df);

    string_freez(template);

    if(used > 1)
        qsort(items, used, sizeof(*items), dyncfg_tree_compar);

    buffer_flush(wb);
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);

    buffer_json_member_add_uint64(wb, "version", 1);

    buffer_json_member_add_object(wb, "tree");
    {
        STRING *last_path = NULL;
        for (size_t i = 0; i < used; i++) {
            df = &items[i].node;
            if (df->path != last_path) {
                last_path = df->path;

                if (i)
                    buffer_json_object_close(wb);

                buffer_json_member_add_object(wb, string2str(last_path));
            }

            dyncfg_to_json(&items[i], wb, anonymous);

            if (df->dyncfg.plugin_rejected)
                plugin_rejected++;

            if(df->current.status != DYNCFG_STATUS_ORPHAN) {
                if (df->dyncfg.restart_required)
                    restart_required++;

                if (df->current.status == DYNCFG_STATUS_FAILED)
                    status_failed++;

                if (df->current.status == DYNCFG_STATUS_INCOMPLETE)
                    status_incomplete++;
            }
        }

        if (used)
            buffer_json_object_close(wb);
    }
    buffer_json_object_close(wb); // tree

    buffer_json_member_add_object(wb, "attention");
    {
        buffer_json_member_add_boolean(wb, "degraded", restart_required + plugin_rejected + status_failed + status_incomplete > 0);
        buffer_json_member_add_uint64(wb, "restart_required", restart_required);
        buffer_json_member_add_uint64(wb, "plugin_rejected", plugin_rejected);
        buffer_json_member_add_uint64(wb, "status_failed", status_failed);
        buffer_json_member_add_uint64(wb, "status_incomplete", status_incomplete);
    }
    buffer_json_object_close(wb); // attention

    buffer_json_agents_v2(wb, NULL, 0, false, false, 0);

    buffer_json_finalize(wb);

    for(size_t i = 0; i < used; i++) {
        freez(items[i].id);
        dyncfg_cleanup(&items[i].node);
    }

    freez(items);
}

static int dyncfg_config_execute_cb(struct nrpc_request *req, void *data) {
    RRDHOST *host = data;
    int code;

    CLEAN_CHAR_P *buf = strdupz(req->function);

    char *words[MAX_FUNCTION_PARAMETERS];    // an array of pointers for the words in this line
    size_t num_words = quoted_strings_splitter_whitespace(buf, words, MAX_FUNCTION_PARAMETERS);

    const char *config = get_word(words, num_words, 0);
    const char *action = get_word(words, num_words, 1);
    const char *path = get_word(words, num_words, 2);
    const char *id = get_word(words, num_words, 3);

    if(!config || !*config || strcmp(config, PLUGINSD_FUNCTION_CONFIG) != 0) {
        char *msg = "invalid function call, expected: config";
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG TREE: function call '%s': %s", req->function, msg);
        code = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
        goto cleanup;
    }

    if(!action || !*action) {
        char *msg = "invalid function call, expected: config tree";
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG TREE: function call '%s': %s", req->function, msg);
        code = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
        goto cleanup;
    }

    if(strcmp(action, "tree") == 0) {
        // who may list is checked before this runs, in nrpc_method_authorize_acquire()
        // (signed-in members of the agent's space, on any plan, with a role that can
        // view node data); viewing and editing an entry are checked per entry,
        // against its view/edit access
        if(!path || !*path)
            path = "/";

        if(!id || !*id)
            id = NULL;
        else if(!dyncfg_is_valid_id(id)) {
            char *msg = "invalid id given";
            nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG TREE: function call '%s': %s", req->function, msg);
            code = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
            goto cleanup;
        }

        code = HTTP_RESP_OK;
        dyncfg_tree_for_host(host, req->result.wb, path, id, !(req->user_access & HTTP_ACCESS_SENSITIVE_DATA));
    }
    else {
        const char *name = id;
        id = action;
        action = path;
        path = NULL;

        DYNCFG_CMDS cmd = dyncfg_cmds2id(action);
        if(num_words > dyncfg_cmd_max_words(cmd)) {
            char *msg = "unexpected words after the command";
            nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG: function call '%s': %s", req->function, msg);
            code = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
            goto cleanup;
        }

        CLEAN_DYNCFG_GUARD guard = dyncfg_lock(id);
        const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(dyncfg_globals.nodes, id);
        if(!item) {
            item = dyncfg_get_template_of_new_job(id);

            if(item && (!name || !*name)) {
                const char *n = dictionary_acquired_item_name(item);
                if(strncmp(id, n, strlen(n)) == 0 && id[strlen(n)] == ':')
                    name = &id[strlen(n) + 1];
            }
        }

        if(item) {
            DYNCFG *df = dictionary_acquired_item_value(item);

            bool orphan = dyncfg_orphan(host, df);

            if(!orphan && df->registration.via_template && !df->registration.published &&
               (cmd == DYNCFG_CMD_ENABLE || cmd == DYNCFG_CMD_DISABLE || cmd == DYNCFG_CMD_RESTART)) {
                // A missing child announcement may mean a lost delivery.
                // Recheck the live template and permissions at admission.
                dictionary_acquired_item_release(dyncfg_globals.nodes, item);
                dyncfg_unlock(&guard);
                return dyncfg_function_intercept_cb(req, data);
            }
            if(cmd == DYNCFG_CMD_REMOVE) {
                bool delete = orphan && !strcmp(dictionary_acquired_item_name(item), id);

                if(delete) {
                    if(!http_access_user_has_enough_access_level_for_endpoint(req->user_access, df->edit_access)) {
                        dictionary_acquired_item_release(dyncfg_globals.nodes, item);
                        item = NULL;
                        code = dyncfg_default_response(
                            req->result.wb, HTTP_RESP_FORBIDDEN,
                            "dyncfg: you don't have enough edit permissions to execute this command");
                        goto cleanup;
                    }

                    // an inline Remove unregisters the job before it completes
                    bool running = dyncfg_inline_edit_running(id);
                    struct dyncfg_file_edit *file = running ? NULL : dyncfg_file_prepare_delete(id);
                    if(!file) {
                        dictionary_acquired_item_release(dyncfg_globals.nodes, item);
                        code = dyncfg_default_response(req->result.wb, HTTP_RESP_SERVICE_UNAVAILABLE,
                                                       running ? DYNCFG_EDIT_RUNNING_MSG :
                                                       "could not safely remove the saved configuration");
                        goto cleanup;
                    }
                    bool clean = dyncfg_file_commit(file, NULL);
                    dictionary_del(dyncfg_globals.nodes, id);
                    dictionary_acquired_item_release(dyncfg_globals.nodes, item);
                    item = NULL;
                    dictionary_garbage_collect(dyncfg_globals.nodes);
                    code = clean ? dyncfg_default_response(req->result.wb, HTTP_RESP_OK, "")
                                 : dyncfg_default_response(req->result.wb, HTTP_RESP_INTERNAL_SERVER_ERROR,
                                                           DYNCFG_COPY_LEFT_MSG);
                    goto cleanup;
                }
            }
            else if((cmd == DYNCFG_CMD_USERCONFIG || cmd == DYNCFG_CMD_TEST || cmd == DYNCFG_CMD_GET) && !orphan)  {
                const char *old_rfe_function = req->function;
                char buf2[2048];
                if(cmd == DYNCFG_CMD_GET)
                    snprintfz(buf2, sizeof(buf2), "config %s %s", dictionary_acquired_item_name(item), action);
                else
                    snprintfz(buf2, sizeof(buf2), "config %s %s %s", dictionary_acquired_item_name(item), action, name?name:"");
                req->function = buf2;
                dictionary_acquired_item_release(dyncfg_globals.nodes, item);
                item = NULL;
                dyncfg_unlock(&guard);
                code = dyncfg_function_intercept_cb(req, data);
                req->function = old_rfe_function;
                return code;
            }

            if(item)
                dictionary_acquired_item_release(dyncfg_globals.nodes, item);
        }

        code = HTTP_RESP_NOT_FOUND;
        nd_log(NDLS_DAEMON, NDLP_ERR,
               "DYNCFG: unknown config id '%s' in call: '%s'. "
               "This can happen if the plugin that registered the dynamic configuration is not running now.",
               id, req->function);

        nrpc_call_error(
            req->result.wb,
            "Unknown config id given.", code);
    }

cleanup:
    if(req->result.cb)
        req->result.cb(req->result.wb, code, req->result.data);

    return code;
}

// ----------------------------------------------------------------------------
// this adds a 'config' function to all leaf nodes (localhost and virtual nodes)
// which is used to serve the tree and act as a catch-all for all config calls
// for which there is no id overloaded.

void dyncfg_host_init(RRDHOST *host) {
    // IMPORTANT:
    // This function needs to be async, although it is internal.
    // The reason is that it can call by itself another function that may or may not be internal (sync).

    nrpc_method_register(&(struct nrpc_method_desc) {
        .owner = rrdhost_nrpc_owner(host),
        .name = PLUGINSD_FUNCTION_CONFIG,
        .help = "Dynamic configuration",
        .tags = "config",
        .timeout_s = 120,
        .priority = 1000,
        .version = DYNCFG_FUNCTIONS_VERSION,
        .access = HTTP_ACCESS_ANONYMOUS_DATA,
        .sync = false,
        .source = NRPC_SOURCE_DAEMON,
        .handler = dyncfg_config_execute_cb,
        .handler_data = host,
    });
}

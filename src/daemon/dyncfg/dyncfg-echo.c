// SPDX-License-Identifier: GPL-3.0-or-later

#include "dyncfg-internals.h"
#include "dyncfg.h"

// ----------------------------------------------------------------------------
// echo is when we send requests to plugins without any caller
// it is used for:
// 1. the first enable/disable requests we send, and also
// 2. updates to stock or user configurations
// 3. saved dynamic jobs we need to add to templates

struct dyncfg_echo {
    const DICTIONARY_ITEM *item;
    DYNCFG *df;                     // for additions this is the job, not the template
    BUFFER *wb;
    DYNCFG_CMDS cmd;
    const char *cmd_str;
};

void dyncfg_echo_cb(BUFFER *wb __maybe_unused, int code __maybe_unused, void *result_cb_data) {
    struct dyncfg_echo *e = result_cb_data;
    DYNCFG *df = e->df;

    const char *id = dictionary_acquired_item_name(e->item);
    CLEAN_DYNCFG_GUARD guard = dyncfg_lock(id);
    if(dyncfg_lookup(id) != df || df->registration.phase != DYNCFG_LEGACY)
        goto done;

    if(DYNCFG_RESP_SUCCESS(code)) {
        // successful response

        if(e->cmd == DYNCFG_CMD_ADD) {
            df->dyncfg.status = dyncfg_status_from_successful_response(code);
            dyncfg_update_status_on_successful_add_or_update(df, code);
        }
        else if(e->cmd == DYNCFG_CMD_UPDATE) {
            df->dyncfg.status = dyncfg_status_from_successful_response(code);
            dyncfg_update_status_on_successful_add_or_update(df, code);
        }
        else if(e->cmd == DYNCFG_CMD_DISABLE)
            df->dyncfg.status = df->current.status = DYNCFG_STATUS_DISABLED;
        else if(e->cmd == DYNCFG_CMD_ENABLE)
            df->dyncfg.status = df->current.status = dyncfg_status_from_successful_response(code);
    }
    else {
        // failed response

        nd_log(NDLS_DAEMON, NDLP_ERR,
               "DYNCFG: received response code %d on request to id '%s', cmd: %s",
               code, dictionary_acquired_item_name(e->item), e->cmd_str);

        if(e->cmd == DYNCFG_CMD_UPDATE || e->cmd == DYNCFG_CMD_ADD)
            e->df->dyncfg.plugin_rejected = true;
    }

done:
    dyncfg_unlock(&guard);
    buffer_free(e->wb);
    dictionary_acquired_item_release(dyncfg_globals.nodes, e->item);
    freez((void *)e->cmd_str);
    freez(e);
}

// Legacy echo still uses separate commands. Own every byte passed to nRPC,
// since the handler or a concurrent registration can replace the source.
void dyncfg_echo(const DICTIONARY_ITEM *item, DYNCFG *df, const char *id, DYNCFG_CMDS cmd) {
    CLEAN_DYNCFG_GUARD guard = dyncfg_lock(id);
    if(dyncfg_lookup(id) != df || df->registration.phase != DYNCFG_LEGACY)
        return;

    DYNCFG *route = cmd == DYNCFG_CMD_ADD ? dyncfg_parent(df) : df;
    if(!route || route->registration.phase != DYNCFG_LEGACY || !(route->cmds & cmd))
        return;

    RRDHOST *host = dyncfg_rrdhost(route);
    const char *verb = dyncfg_id2cmd_one(cmd);
    if(!host || !verb)
        return;

    CLEAN_BUFFER *payload = NULL;
    if(cmd == DYNCFG_CMD_ADD || cmd == DYNCFG_CMD_UPDATE) {
        if(!df->dyncfg.payload || !buffer_strlen(df->dyncfg.payload) ||
           df->dyncfg.source_type != DYNCFG_SOURCE_TYPE_DYNCFG)
            return;
        payload = buffer_dup(df->dyncfg.payload);
    }
    STRING *source = string_dup(df->dyncfg.source);
    CLEAN_BUFFER *command = buffer_create(128, NULL);
    buffer_sprintf(command, "%s %s", string2str(route->function), verb);
    if(cmd == DYNCFG_CMD_ADD)
        buffer_sprintf(command, " %s", strrchr(id, ':') + 1);

    struct dyncfg_echo *e = callocz(1, sizeof(*e));
    e->item = dictionary_acquired_item_dup(dyncfg_globals.nodes, item);
    e->wb = buffer_create(0, NULL);
    e->df = df;
    e->cmd = cmd;
    e->cmd_str = strdupz(verb);
    dyncfg_unlock(&guard);

    nrpc_call(&(struct nrpc_call_spec){
        .owner = rrdhost_nrpc_owner(host),
        .result_wb = e->wb,
        .cmd = buffer_tostring(command),
        .source = string2str(source),
        .user_access = HTTP_ACCESS_ALL,
        .timeout_s = 10,
        .payload = payload,
        .result.cb = dyncfg_echo_cb,
        .result.data = e,
    });
    string_freez(source);
}

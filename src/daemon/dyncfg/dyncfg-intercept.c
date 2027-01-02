// SPDX-License-Identifier: GPL-3.0-or-later

#include "dyncfg-internals.h"
#include "dyncfg.h"

struct dyncfg_call {
    ND_UUID transaction;
    BUFFER *payload;
    const char *function;
    const char *id;
    const char *add_name;
    const char *source;
    DYNCFG_CMDS cmd;
    nrpc_result_cb_t result_cb;
    void *result_cb_data;
    int *sync_result;
    bool from_dyncfg_echo;
    char *child;
    uint64_t binding;
    uint64_t revision;
    uint64_t health;
    bool restoring_disable;

    // Edits of inline handlers: the change to the saved record, ready before
    // the handler runs, and the link that keeps other edits of the ID out.
    struct dyncfg_file_edit *file;
    bool inline_edit;
    struct dyncfg_call *prev, *next;
};

static struct {
    SPINLOCK spinlock;
    struct dyncfg_call *running;
} inline_edits = { .spinlock = SPINLOCK_INITIALIZER };

static const char *dyncfg_call_target(const struct dyncfg_call *dc) {
    return dc->child ? dc->child : dc->id;
}

static bool dyncfg_inline_edit_running_unsafe(const char *id) {
    for(struct dyncfg_call *dc = inline_edits.running; dc; dc = dc->next)
        if(!strcmp(dyncfg_call_target(dc), id))
            return true;
    return false;
}

bool dyncfg_inline_edit_running(const char *id) {
    spinlock_lock(&inline_edits.spinlock);
    bool running = dyncfg_inline_edit_running_unsafe(id);
    spinlock_unlock(&inline_edits.spinlock);
    return running;
}

// The owner guard is released while the handler runs. A second edit of the
// same ID could then be applied in one order and saved in the other.
static bool dyncfg_inline_edit_begin(struct dyncfg_call *dc) {
    spinlock_lock(&inline_edits.spinlock);
    dc->inline_edit = !dyncfg_inline_edit_running_unsafe(dyncfg_call_target(dc));
    if(dc->inline_edit)
        DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(inline_edits.running, dc, prev, next);
    spinlock_unlock(&inline_edits.spinlock);
    return dc->inline_edit;
}

static void dyncfg_inline_edit_end(struct dyncfg_call *dc) {
    if(!dc->inline_edit)
        return;
    spinlock_lock(&inline_edits.spinlock);
    DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(inline_edits.running, dc, prev, next);
    spinlock_unlock(&inline_edits.spinlock);
    dc->inline_edit = false;
}

static void dyncfg_call_free(struct dyncfg_call *dc) {
    buffer_free(dc->payload);
    freez((void *)dc->function);
    freez((void *)dc->id);
    freez((void *)dc->source);
    freez((void *)dc->add_name);
    freez(dc->child);
    freez(dc);
}

// ----------------------------------------------------------------------------

ENUM_STR_MAP_DEFINE(DYNCFG_CMDS) = {
    { DYNCFG_CMD_GET, "get" },
    { DYNCFG_CMD_SCHEMA, "schema" },
    { DYNCFG_CMD_UPDATE, "update" },
    { DYNCFG_CMD_ADD, "add" },
    { DYNCFG_CMD_TEST, "test" },
    { DYNCFG_CMD_REMOVE, "remove" },
    { DYNCFG_CMD_ENABLE, "enable" },
    { DYNCFG_CMD_DISABLE, "disable" },
    { DYNCFG_CMD_RESTART, "restart" },
    { DYNCFG_CMD_USERCONFIG, "userconfig" },

    // terminator
    { 0, NULL }
};

ENUM_STR_DEFINE_FUNCTIONS(DYNCFG_CMDS, DYNCFG_CMD_NONE, "none");

static void dyncfg_log_user_action(DYNCFG_TYPE config_type, struct dyncfg_call *dc) {
    if(dc->cmd == DYNCFG_CMD_USERCONFIG || dc->cmd == DYNCFG_CMD_GET || dc->cmd == DYNCFG_CMD_SCHEMA)
        return;

    const char *type;
    switch(config_type) {
        default:
        case DYNCFG_TYPE_SINGLE:
            type = "on";
            break;

        case DYNCFG_TYPE_TEMPLATE:
            type = "on template";
            break;
        case DYNCFG_TYPE_JOB:
            type = "on job";
            break;
    }

    USER_AUTH req;
    if(!user_auth_from_source(dc->source, &req)) {
        ND_LOG_STACK lgs[] = {
            ND_LOG_FIELD_TXT(NDF_MODULE, "DYNCFG"),
            ND_LOG_FIELD_STR(NDF_NIDL_NODE, localhost->hostname),
            ND_LOG_FIELD_TXT(NDF_REQUEST, dc->function),
            ND_LOG_FIELD_UUID(NDF_TRANSACTION_ID, &dc->transaction.uuid),
            ND_LOG_FIELD_UUID(NDF_MESSAGE_ID, &dyncfg_user_action_msgid),
            ND_LOG_FIELD_END(),
        };
        ND_LOG_STACK_PUSH(lgs);

        nd_log(NDLS_DAEMON, NDLP_NOTICE,
               "DYNCFG USER ACTION '%s' %s%s%s '%s' from source: %s",
               DYNCFG_CMDS_2str(dc->cmd),
               dc->add_name ? dc->add_name : "",
               dc->add_name ? " " : "",
               type, dc->id, dc->source);

        return;
    }

    char access_str[1024];
    http_access2txt(access_str, sizeof(access_str), " ", req.access);

    ND_LOG_STACK lgs[] = {
        ND_LOG_FIELD_TXT(NDF_MODULE, "DYNCFG"),
        ND_LOG_FIELD_STR(NDF_NIDL_NODE, localhost->hostname),
        ND_LOG_FIELD_TXT(NDF_REQUEST, dc->function),
        ND_LOG_FIELD_UUID(NDF_TRANSACTION_ID, &dc->transaction.uuid),
        ND_LOG_FIELD_UUID(NDF_MESSAGE_ID, &dyncfg_user_action_msgid),

        ND_LOG_FIELD_UUID(NDF_ACCOUNT_ID, &req.cloud_account_id.uuid),
        ND_LOG_FIELD_TXT(NDF_SRC_IP, req.client_ip),
        ND_LOG_FIELD_TXT(NDF_SRC_FORWARDED_FOR, req.forwarded_for),
        ND_LOG_FIELD_TXT(NDF_USER_NAME, req.client_name),
        ND_LOG_FIELD_TXT(NDF_USER_ROLE, http_id2user_role(req.user_role)),
        ND_LOG_FIELD_CB(NDF_USER_ACCESS, log_cb_http_access_to_hex, &req.access),
        ND_LOG_FIELD_END(),
    };
    ND_LOG_STACK_PUSH(lgs);

    nd_log(NDLS_DAEMON, NDLP_NOTICE,
           "DYNCFG USER ACTION '%s' %s%s%s '%s' by user '%s', IP '%s'",
           DYNCFG_CMDS_2str(dc->cmd),
           dc->add_name ? dc->add_name : "",
           dc->add_name ? " " : "",
           type, dc->id, req.client_name,
           req.forwarded_for[0] ? req.forwarded_for : req.client_ip);
}

// ----------------------------------------------------------------------------
// we intercept the config function calls of the plugin

static DYNCFG_CMDS dyncfg_child_cmds(const DYNCFG *df_template) {
    return (df_template->cmds & ~DYNCFG_CMD_ADD) | DYNCFG_CMD_GET | DYNCFG_CMD_UPDATE | DYNCFG_CMD_TEST |
           DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE | DYNCFG_CMD_REMOVE;
}

static const DICTIONARY_ITEM *dyncfg_create_child(DYNCFG *df_template, const char *id, const char *source) {
    RRDHOST *host = dyncfg_rrdhost(df_template);
    if(!host)
        return NULL;

    // snapshot the template's execute pair and PIN its transport under the
    // template node's leaf lock: a lock-free read here could race a
    // conflict-transfer's displaced release (plugin restart) and hand the
    // new job node a freed transport. Our pin covers the window until the
    // job node's insert callback takes its own; released below.
    nrpc_handler_cb_t template_cb;
    void *template_cb_data;
    struct nrpc_transport *template_transport_pin =
        dyncfg_node_execute_snapshot(df_template, &template_cb, &template_cb_data);

    const DICTIONARY_ITEM *item = dyncfg_add_internal(&(struct dyncfg_add_spec) {
        .host = host,
        .id = id,
        .path = string2str(df_template->path),
        .status = DYNCFG_STATUS_ACCEPTED,
        .type = DYNCFG_TYPE_JOB,
        .source_type = DYNCFG_SOURCE_TYPE_DYNCFG,
        .source = source,
        .cmds = dyncfg_child_cmds(df_template),
        .sync = df_template->sync,
        .view_access = df_template->view_access,
        .edit_access = df_template->edit_access,
        .handler = template_cb,
        .handler_data = template_cb_data,
        .transport = template_transport_pin,
    }, false);

    nrpc_transport_entry_release(template_transport_pin);

    if(unlikely(!item)) {
        // the nodes dictionary is destroyed - the job node cannot be
        // created; the snapshot pin is released above and
        // dyncfg_add_internal() unwound its own tmp, so nothing is held
        nd_log(NDLS_DAEMON, NDLP_NOTICE,
               "DYNCFG: cannot add job '%s' - the dyncfg registry is not available", id);
        return NULL;
    }

    return item;
}

// What an accepted Add or Update saves. The caller owns the previous source
// and payload.
static void dyncfg_set_saved_state(DYNCFG *df, const struct dyncfg_call *dc) {
    df->cmds = dyncfg_sanitize_cmds(df->type, DYNCFG_SOURCE_TYPE_DYNCFG, df->cmds);
    df->dyncfg.source = string_strdupz(dc->source);
    df->dyncfg.payload = dc->payload;
    df->dyncfg.invalid_payload = false;
    df->dyncfg.source_type = DYNCFG_SOURCE_TYPE_DYNCFG;
    if(dc->child)
        df->dyncfg.user_disabled = false;
}

// An inline handler applies an edit at once, and the Agent cannot undo it. Do
// what is likely to fail first: write the new record, or move the old one aside.
static bool dyncfg_prepare_inline_edit(const DYNCFG *df, struct dyncfg_call *dc) {
    DYNCFG next = *df;
    switch(dc->cmd) {
        case DYNCFG_CMD_ADD:
            // the record of the job that dyncfg_create_child() will create
            next = (DYNCFG){
                .host_uuid = df->host_uuid,
                .path = df->path,
                .type = DYNCFG_TYPE_JOB,
                .cmds = dyncfg_child_cmds(df),
                .sync = df->sync,
                .template = string_strdupz(dc->id),
            };
            // fall through
        case DYNCFG_CMD_UPDATE:
            dyncfg_set_saved_state(&next, dc);
            dc->file = dyncfg_file_prepare_save(dyncfg_call_target(dc), &next);
            string_freez(next.dyncfg.source);
            if(dc->cmd == DYNCFG_CMD_ADD)
                string_freez(next.template);
            return dc->file != NULL;

        case DYNCFG_CMD_ENABLE:
        case DYNCFG_CMD_DISABLE:
            next.dyncfg.user_disabled = dc->cmd == DYNCFG_CMD_DISABLE;
            if(next.dyncfg.user_disabled == df->dyncfg.user_disabled)
                return true;
            dc->file = dyncfg_file_prepare_save(dc->id, &next);
            return dc->file != NULL;

        case DYNCFG_CMD_REMOVE:
            dc->file = dyncfg_file_prepare_delete(dc->id);
            return dc->file != NULL;

        default:
            return true;
    }
}

static bool dyncfg_save_record(struct dyncfg_call *dc, DYNCFG *df) {
    struct dyncfg_file_edit *file = dc->file;
    dc->file = NULL;
    return file ? dyncfg_file_commit(file, df) : dyncfg_file_save(dyncfg_call_target(dc), df);
}

// False when the saved record is still in place. A copy left behind changes
// only the answer, since the configuration is gone.
static bool dyncfg_delete_record(struct dyncfg_call *dc, BUFFER *wb, int *code) {
    struct dyncfg_file_edit *file = dc->file ? dc->file : dyncfg_file_prepare_delete(dc->id);
    dc->file = NULL;
    if(!file) {
        *code = dyncfg_default_response(wb, HTTP_RESP_INTERNAL_SERVER_ERROR, "could not remove saved configuration");
        return false;
    }
    if(!dyncfg_file_commit(file, NULL))
        *code = dyncfg_default_response(wb, HTTP_RESP_INTERNAL_SERVER_ERROR, DYNCFG_COPY_LEFT_MSG);
    return true;
}

// A plugin-only restart reads the in-memory saved state. Do not retain the
// proposed bytes there if the user was told the write failed.
static bool dyncfg_save_change(DYNCFG *df, int code, struct dyncfg_call *dc) {
    struct dyncfg_saved_state previous = df->dyncfg;
    DYNCFG_CMDS previous_cmds = df->cmds;
    dyncfg_set_saved_state(df, dc);
    df->dyncfg.status = dyncfg_status_from_successful_response(code);
    if(!dyncfg_save_record(dc, df)) {
        string_freez(df->dyncfg.source);
        df->dyncfg = previous;
        df->cmds = previous_cmds;
        return false;
    }

    string_freez(previous.source);
    dc->payload = previous.payload;
    dyncfg_update_status_on_successful_add_or_update(df, code);
    return true;
}

static int dyncfg_complete_add(DYNCFG *parent, struct dyncfg_call *dc, BUFFER *wb, int code,
                               struct dyncfg_delivery **delivery) {
    DYNCFG *child = dyncfg_lookup(dc->child);
    const DICTIONARY_ITEM *item = NULL;
    if(dc->binding) {
        if(child && child->registration.stock_add == dc->revision) {
            if(!DYNCFG_RESP_SUCCESS(code)) {
                child->registration.stock_add = 0;
                child->registration.edit_deadline = 0;
                return code;
            }
            dyncfg_begin_add(child, dc->binding, dc->revision, child->registration.edit_deadline);
        }
        if(!child || child->registration.parent != dc->binding || child->registration.revision != dc->revision)
            return dyncfg_default_response(wb, HTTP_RESP_SERVICE_UNAVAILABLE, "job registration changed");
        if(!DYNCFG_RESP_SUCCESS(code)) {
            if(!child->registration.published)
                dictionary_del(dyncfg_globals.nodes, dc->child);
            else
                child->current.status = DYNCFG_STATUS_INCOMPLETE;
            return code;
        }
    }
    else {
        if(!DYNCFG_RESP_SUCCESS(code))
            return code;
        item = dyncfg_create_child(parent, dc->child, dc->source);
        if(!item)
            return dyncfg_default_response(wb, HTTP_RESP_SERVICE_UNAVAILABLE, "job unavailable");
        child = dictionary_acquired_item_value(item);
    }
    if(!dyncfg_save_change(child, code, dc)) {
        child->current.status = DYNCFG_STATUS_INCOMPLETE;
        code = dyncfg_default_response(wb, HTTP_RESP_INTERNAL_SERVER_ERROR, "could not save the new job");
    }
    else if(dc->binding) {
        child->registration.add_saved = true;
        if(child->registration.published)
            *delivery = dyncfg_restore_begin(dc->child, child, parent, false);
    }
    if(item)
        dictionary_acquired_item_release(dyncfg_globals.nodes, item);
    return code;
}

static int dyncfg_complete_edit(struct dyncfg_call *dc, BUFFER *wb, int code, struct dyncfg_delivery **delivery) {
    CLEAN_DYNCFG_GUARD guard = dyncfg_lock(dc->child ? dc->child : dc->id);
    DYNCFG *df = dyncfg_lookup(dc->id);
    if(!df && dc->cmd == DYNCFG_CMD_REMOVE && dc->sync_result && !dc->binding && DYNCFG_RESP_SUCCESS(code)) {
        // An inline handler unregisters the job it removes. Without a saved
        // record that already dropped the node.
        dyncfg_delete_record(dc, wb, &code);
        dyncfg_log_user_action(DYNCFG_TYPE_JOB, dc);
        return code;
    }
    DYNCFG *parent = df ? dyncfg_parent(df) : NULL;
    if(!df || df->registration.binding != dc->binding ||
       (df->registration.parent && (!parent || parent->registration.binding != df->registration.parent)) ||
       (dc->binding && !dc->child && dc->revision != df->registration.edit_revision))
        return dyncfg_default_response(wb, HTTP_RESP_SERVICE_UNAVAILABLE, "registration changed");

    if(dc->cmd == DYNCFG_CMD_ADD) {
        code = dyncfg_complete_add(df, dc, wb, code, delivery);
        if(DYNCFG_RESP_SUCCESS(code))
            dyncfg_log_user_action(df->type, dc);
        return code;
    }

    struct dyncfg_registration *r = &df->registration;
    if(dc->restoring_disable) {
        bool conflict = dyncfg_restore_conflict(df, code, dc->revision);
        if(code == DYNCFG_RESP_ACCEPTED_DISABLED || code == 422 || conflict) {
            r->disable_requested = false;
            if(dc->revision == r->revision && !conflict) {
                r->deadline = 0;
                df->dyncfg.plugin_rejected = code == 422;
                r->phase = code == 422 ? DYNCFG_BLOCKED : DYNCFG_ADOPTED;
                if(r->health == dc->health)
                    df->current.status = code == 422 ? DYNCFG_STATUS_FAILED : DYNCFG_STATUS_DISABLED;
            }
            code = dyncfg_default_response(wb, HTTP_RESP_OK, "disabled");
        }
        else {
            if(dc->revision == r->revision)
                r->phase = DYNCFG_UNCERTAIN;
            code = dyncfg_default_response(wb, HTTP_RESP_SERVICE_UNAVAILABLE, "disable not confirmed");
        }
    }

    bool corrected = false;
    if(DYNCFG_RESP_SUCCESS(code)) {
        bool old_disabled = df->dyncfg.user_disabled;
        if(dc->cmd == DYNCFG_CMD_UPDATE) {
            DYNCFG_STATUS latest = df->current.status;
            if(!dyncfg_save_change(df, code, dc))
                code = dyncfg_default_response(wb, HTTP_RESP_INTERNAL_SERVER_ERROR, "could not save configuration");
            if(dc->binding) {
                corrected = r->phase != DYNCFG_ADOPTED;
                r->phase = DYNCFG_ADOPTED;
                if(r->health != dc->health)
                    df->current.status = latest;
            }
        }
        else if(dc->cmd == DYNCFG_CMD_DISABLE || dc->cmd == DYNCFG_CMD_ENABLE) {
            r->disable_requested = false;
            df->dyncfg.user_disabled = dc->cmd == DYNCFG_CMD_DISABLE;
        }
        else if(dc->cmd == DYNCFG_CMD_REMOVE) {
            if(dyncfg_delete_record(dc, wb, &code)) {
                dyncfg_log_user_action(df->type, dc);
                RRDHOST *host = dyncfg_rrdhost(df);
                if(host && dc->binding)
                    nrpc_method_unregister(rrdhost_nrpc_owner(host), string2str(df->function), NRPC_SOURCE_DAEMON);
                dictionary_del(dyncfg_globals.nodes, dc->id);
                return code;
            }
        }

        if(old_disabled != df->dyncfg.user_disabled && !dyncfg_save_record(dc, df)) {
            df->dyncfg.user_disabled = old_disabled;
            code = dyncfg_default_response(wb, HTTP_RESP_INTERNAL_SERVER_ERROR, "could not save configuration");
        }
        dyncfg_log_user_action(df->type, dc);
    }
    if(dc->binding) {
        r->mutation = DYNCFG_CMD_NONE;
        r->edit_revision = 0;
        r->edit_deadline = 0;
        // A template transition has its own delivery and must not wait on a
        // user callback. Reconcile only edits which can change its outcome.
        if(parent && r->revision != dc->revision &&
           (corrected || dc->cmd == DYNCFG_CMD_ENABLE || dc->cmd == DYNCFG_CMD_DISABLE || r->policy_pending))
            *delivery = dyncfg_apply_policy(dc->id, df, parent, DYNCFG_CMD_ENABLE);
    }
    return code;
}

static bool dyncfg_mutation(DYNCFG_CMDS cmd) {
    return cmd & (DYNCFG_CMD_ADD | DYNCFG_CMD_UPDATE | DYNCFG_CMD_REMOVE | DYNCFG_CMD_ENABLE |
                  DYNCFG_CMD_DISABLE | DYNCFG_CMD_RESTART);
}

void dyncfg_function_intercept_result_cb(BUFFER *wb, int code, void *result_cb_data) {
    struct dyncfg_call *dc = result_cb_data;
    struct dyncfg_delivery *delivery = NULL;
    if(!dc->from_dyncfg_echo && dyncfg_mutation(dc->cmd))
        code = dyncfg_complete_edit(dc, wb, code, &delivery);
    if(dc->file && !dyncfg_file_abort(dc->file))
        code = dyncfg_default_response(wb, HTTP_RESP_INTERNAL_SERVER_ERROR, "could not restore the saved configuration");
    dyncfg_inline_edit_end(dc);
    if(dc->sync_result)
        *dc->sync_result = code;
    dyncfg_deliver(delivery);

    if(dc->result_cb)
        dc->result_cb(wb, code, dc->result_cb_data);

    dyncfg_call_free(dc);
}

// ----------------------------------------------------------------------------

static void dyncfg_apply_action_on_all_template_jobs(struct nrpc_request *req, const char *template_id, DYNCFG_CMDS c) {
    STRING *template = string_strdupz(template_id);
    DYNCFG *df;

    size_t all = 0, done = 0;
    dfe_start_reentrant(dyncfg_globals.nodes, df) {
        CLEAN_DYNCFG_GUARD guard = dyncfg_lock(df_dfe.name);
        if(df->template == template && df->type == DYNCFG_TYPE_JOB)
            all++;
    }
    dfe_done(df);

    if(req->progress.cb)
        req->progress.cb(req->call_id, req->progress.data, done, all);

    dfe_start_reentrant(dyncfg_globals.nodes, df) {
        CLEAN_DYNCFG_GUARD guard = dyncfg_lock(df_dfe.name);
        if(df->template == template && df->type == DYNCFG_TYPE_JOB) {
            DYNCFG_CMDS cmd_to_send_to_plugin = c;

            if(c == DYNCFG_CMD_ENABLE)
                cmd_to_send_to_plugin = df->dyncfg.user_disabled ? DYNCFG_CMD_DISABLE : DYNCFG_CMD_ENABLE;
            else if(c == DYNCFG_CMD_DISABLE)
                cmd_to_send_to_plugin = DYNCFG_CMD_DISABLE;

            dyncfg_unlock(&guard);
            dyncfg_echo(df_dfe.item, df, df_dfe.name, cmd_to_send_to_plugin);

            if(req->progress.cb)
                req->progress.cb(req->call_id, req->progress.data, ++done, all);
        }
    }
    dfe_done(df);

    string_freez(template);
}

// ----------------------------------------------------------------------------
// the callback for all config functions

static int dyncfg_intercept_early_error(struct nrpc_request *req, int rc, const char *msg) {
    rc = dyncfg_default_response(req->result.wb, rc, msg);

    if(req->result.cb)
        req->result.cb(req->result.wb, rc, req->result.data);

    return rc;
}

const DICTIONARY_ITEM *dyncfg_get_template_of_new_job(const char *job_id) {
    CLEAN_CHAR_P *id_copy = strdupz(job_id);

    char *colon = strrchr(id_copy, ':');
    if(!colon) return NULL;

    *colon = '\0';
    const DICTIONARY_ITEM *item = dictionary_get_and_acquire_item(dyncfg_globals.nodes, id_copy);
    if(!item) return NULL;

    DYNCFG *df = dictionary_acquired_item_value(item);
    if(df->type != DYNCFG_TYPE_TEMPLATE) {
        dictionary_acquired_item_release(dyncfg_globals.nodes, item);
        return NULL;
    }

    return item;
}

static bool dyncfg_call_is_echo(nd_uuid_t *call_id) {
    return nrpc_call_has_result_cb(call_id, dyncfg_echo_cb);
}

bool dyncfg_transaction_is_echo(const char *transaction) {
    // inline callbacks receive the call id as their transaction
    nd_uuid_t call_id;
    if(!transaction || !*transaction || uuid_parse_flexi(transaction, call_id) != 0)
        return false;

    return dyncfg_call_is_echo(&call_id);
}

// Inline handlers apply edits before the Agent saves them. Reject known
// storage failures first, but allow Update to replace a damaged payload.
static const char *dyncfg_check_inline_edit(DYNCFG *df, const char *id, const char *child, DYNCFG_CMDS cmd) {
    bool flags_only = cmd == DYNCFG_CMD_ENABLE || cmd == DYNCFG_CMD_DISABLE;
    if(flags_only) {
        if(df->dyncfg.user_disabled == (cmd == DYNCFG_CMD_DISABLE))
            return NULL;
    }
    else if(cmd != DYNCFG_CMD_ADD && cmd != DYNCFG_CMD_UPDATE && cmd != DYNCFG_CMD_REMOVE)
        return NULL;

    bool damaged = flags_only && df->dyncfg.invalid_payload;
    if(dyncfg_file_unsafe(child ? child : id) || (damaged && !(df->cmds & DYNCFG_CMD_UPDATE)))
        return "repair the saved configuration and restart the Agent before retrying";
    if(damaged)
        return "update the damaged configuration before changing its enabled state";
    return NULL;
}

// The public grammar and permissions have already been checked. Admission
// and reservation run under the same owner as registration and completion.
static const char *dyncfg_check_registration(DYNCFG *df, DYNCFG *route, const char *id, const char *child,
                                              DYNCFG_CMDS cmd, bool echo, bool *restoring_disable,
                                              struct dyncfg_delivery **retry) {
    struct dyncfg_registration *r = &df->registration;
    if(!r->phase)
        return !echo && route->sync ? dyncfg_check_inline_edit(df, id, child, cmd) : NULL;

    DYNCFG *parent = dyncfg_parent(df);
    if(echo || r->hidden || (!r->published && route == df) ||
       (r->parent && (!parent || parent->registration.binding != r->parent)))
        return "registration changed";
    if(!dyncfg_mutation(cmd))
        return NULL;

    // A correction may be running even when persisting it failed. Let
    // Disable stop it, but never overwrite the damaged record with flags.
    bool stop_live = cmd == DYNCFG_CMD_DISABLE && r->phase == DYNCFG_ADOPTED;
    if(dyncfg_file_unsafe(id) || (child && dyncfg_file_unsafe(child)) ||
       (parent && dyncfg_file_unsafe(string2str(df->template))) ||
       (df->dyncfg.invalid_payload && !stop_live && cmd != DYNCFG_CMD_REMOVE && cmd != DYNCFG_CMD_UPDATE))
        return "repair the saved configuration before changing this job";
    if(dyncfg_registration_busy(df)) {
        if(cmd == DYNCFG_CMD_REMOVE && route == parent && r->phase == DYNCFG_CONFLICT && !r->edit_deadline)
            return NULL;
        if(cmd == DYNCFG_CMD_DISABLE && !r->edit_deadline && r->phase != DYNCFG_ADDING) {
            // Supersede an outstanding template command on the adopted
            // binding. Only unfinished adoption requires a restore.
            *restoring_disable = r->phase != DYNCFG_ADOPTED && !r->policy_pending;
            r->policy_pending = false;
            r->deadline = 0;
            return NULL;
        }
        if(r->policy_pending && !r->deadline && parent)
            *retry = dyncfg_apply_policy(id, df, parent, DYNCFG_CMD_ENABLE);
        else if(r->phase == DYNCFG_UNCERTAIN)
            *retry = dyncfg_restore_begin(id, df, parent, true);
        return "job configuration is pending, retry the command";
    }

    if(r->phase == DYNCFG_BLOCKED && (cmd == DYNCFG_CMD_ENABLE || cmd == DYNCFG_CMD_RESTART))
        return "replace or remove the rejected configuration first";
    return NULL;
}

static bool dyncfg_reserve_add(DYNCFG *parent, const char *id, struct nrpc_request *req, uint64_t revision) {
    DYNCFG *existing = dyncfg_lookup(id);
    if(existing) {
        // Keep the stock retry under template control until validation
        // succeeds. The Add reply and the new publication can arrive in either order.
        existing->registration.stock_add = revision;
        existing->registration.edit_deadline = *req->stop_monotonic_ut;
        return true;
    }
    const DICTIONARY_ITEM *item = dyncfg_create_child(parent, id, req->source);
    if(!item)
        return false;
    DYNCFG *job = dictionary_acquired_item_value(item);
    dyncfg_begin_add(job, parent->registration.binding, revision, *req->stop_monotonic_ut);
    dictionary_acquired_item_release(dyncfg_globals.nodes, item);
    return true;
}

int dyncfg_function_intercept_cb(struct nrpc_request *req, void *data __maybe_unused) {

    // IMPORTANT: this function MUST call the result_cb even on failures

    bool called_from_dyncfg_echo = dyncfg_call_is_echo(req->call_id);
    bool has_payload = req->payload && buffer_strlen(req->payload) ? true : false;
    bool make_the_call_to_plugin = true;

    int rc = HTTP_RESP_INTERNAL_SERVER_ERROR;
    DYNCFG_CMDS cmd;
    const DICTIONARY_ITEM *item = NULL;

    CLEAN_CHAR_P *buf = strdupz(req->function);

    char *words[20];
    size_t num_words = quoted_strings_splitter_whitespace(buf, words, 20);
    if(nrpc_call_has_result_cb(req->call_id, dyncfg_restore_result))
        return dyncfg_restore_dispatch(req, words, num_words);

    size_t i = 0;
    char *config = get_word(words, num_words, i++);
    char *id = get_word(words, num_words, i++);
    char *cmd_str = get_word(words, num_words, i++);
    char *add_name = get_word(words, num_words, i++);

    if(!config || !*config || !id || !*id || !cmd_str || strcmp(config, PLUGINSD_FUNCTION_CONFIG) != 0)
        return dyncfg_intercept_early_error(
            req, HTTP_RESP_BAD_REQUEST,
            "dyncfg functions intercept: this is not a dyncfg request");

    cmd = dyncfg_cmds2id(cmd_str);
    if(cmd == DYNCFG_CMD_NONE)
        return dyncfg_intercept_early_error(
            req, HTTP_RESP_BAD_REQUEST,
            "dyncfg functions intercept: invalid command received");

    if(num_words > dyncfg_cmd_max_words(cmd))
        return dyncfg_intercept_early_error(
            req, HTTP_RESP_BAD_REQUEST,
            "dyncfg functions intercept: unexpected words after the command");

    if(cmd == DYNCFG_CMD_ADD || cmd == DYNCFG_CMD_TEST || cmd == DYNCFG_CMD_USERCONFIG) {
        if(cmd == DYNCFG_CMD_TEST && (!add_name || !*add_name)) {
            // backwards compatibility for TEST without a name
            char *colon = strrchr(id, ':');
            if(colon) {
                *colon = '\0';
                add_name = ++colon;
            }
            else
                add_name = "test";
        }

        if(!add_name || !*add_name)
            return dyncfg_intercept_early_error(
                req, HTTP_RESP_BAD_REQUEST,
                "dyncfg functions intercept: this action requires a name");
    }

    if((cmd == DYNCFG_CMD_ADD || cmd == DYNCFG_CMD_UPDATE || cmd == DYNCFG_CMD_TEST || cmd == DYNCFG_CMD_USERCONFIG) && !has_payload)
        return dyncfg_intercept_early_error(
            req, HTTP_RESP_BAD_REQUEST,
            "dyncfg functions intercept: this action requires a payload");

    if((cmd != DYNCFG_CMD_ADD && cmd != DYNCFG_CMD_UPDATE && cmd != DYNCFG_CMD_TEST && cmd != DYNCFG_CMD_USERCONFIG) && has_payload)
        return dyncfg_intercept_early_error(
            req, HTTP_RESP_BAD_REQUEST,
            "dyncfg functions intercept: this action does not require a payload");

    CLEAN_CHAR_P *child = NULL;
    if(cmd == DYNCFG_CMD_ADD) {
        if(strchr(add_name, ':') || !dyncfg_is_valid_id(add_name))
            return dyncfg_intercept_early_error(req, HTTP_RESP_BAD_REQUEST, "invalid job name");
        size_t len = strlen(id) + strlen(add_name) + 2;
        child = mallocz(len);
        snprintfz(child, len, "%s:%s", id, add_name);
    }

    CLEAN_DYNCFG_GUARD guard = dyncfg_lock(child ? child : id);
    item = dictionary_get_and_acquire_item(dyncfg_globals.nodes, id);
    if(!item) {
        if(cmd == DYNCFG_CMD_TEST || cmd == DYNCFG_CMD_USERCONFIG) {
            // this may be a test on a new job
            item = dyncfg_get_template_of_new_job(id);
        }

        if(!item) {
            dyncfg_unlock(&guard);
            return dyncfg_intercept_early_error(
                req, HTTP_RESP_NOT_FOUND,
                "dyncfg functions intercept: id is not found");
        }
    }

    DYNCFG *df = dictionary_acquired_item_value(item);

    if(child && !called_from_dyncfg_echo) {
        DYNCFG *job = dyncfg_lookup(child);
        if(job && (!job->registration.hidden || job->registration.parent != df->registration.binding ||
                   job->registration.stock_add || job->dyncfg.saves || dyncfg_file_present(child))) {
            dyncfg_unlock(&guard);
            dictionary_acquired_item_release(dyncfg_globals.nodes, item);
            return dyncfg_intercept_early_error(req, HTTP_RESP_BAD_REQUEST,
                "dyncfg functions intercept: a configuration with this name already exists");
        }
    }

    // 1. check the permissions of the request
    DYNCFG *route = df;
    if(df->registration.via_template && !df->registration.published) {
        DYNCFG *parent = dyncfg_parent(df);
        if(parent && parent->registration.published && df->registration.parent == parent->registration.binding)
            route = parent;
    }

    switch(cmd) {
        case DYNCFG_CMD_GET:
        case DYNCFG_CMD_SCHEMA:
        case DYNCFG_CMD_USERCONFIG:
            if(!http_access_user_has_enough_access_level_for_endpoint(req->user_access, route->view_access)) {
                make_the_call_to_plugin = false;
                rc = dyncfg_default_response(
                    req->result.wb, HTTP_RESP_FORBIDDEN,
                    "dyncfg: you don't have enough view permissions to execute this command");
            }
            break;

        case DYNCFG_CMD_ENABLE:
        case DYNCFG_CMD_DISABLE:
        case DYNCFG_CMD_ADD:
        case DYNCFG_CMD_TEST:
        case DYNCFG_CMD_UPDATE:
        case DYNCFG_CMD_REMOVE:
        case DYNCFG_CMD_RESTART:
            if(!http_access_user_has_enough_access_level_for_endpoint(req->user_access, route->edit_access)) {
                make_the_call_to_plugin = false;
                rc = dyncfg_default_response(
                    req->result.wb, HTTP_RESP_FORBIDDEN,
                    "dyncfg: you don't have enough edit permissions to execute this command");
            }
            break;

        default: {
            make_the_call_to_plugin = false;
            rc = dyncfg_default_response(
                req->result.wb, HTTP_RESP_INTERNAL_SERVER_ERROR,
                "dyncfg: permissions for this command are not set");
        }
        break;
    }

    // 2. validate the request parameters

    if(make_the_call_to_plugin) {
        if (!(df->cmds & cmd)) {
            nd_log(NDLS_DAEMON, NDLP_ERR,
                   "DYNCFG: this command is not supported by the configuration node: %s", req->function);

            make_the_call_to_plugin = false;
            rc = dyncfg_default_response(
                req->result.wb, HTTP_RESP_BAD_REQUEST,
                "dyncfg functions intercept: this command is not supported by this configuration node");
        }
        else if (cmd == DYNCFG_CMD_ADD) {
            if (df->type != DYNCFG_TYPE_TEMPLATE) {
                make_the_call_to_plugin = false;
                rc = dyncfg_default_response(
                    req->result.wb, HTTP_RESP_BAD_REQUEST,
                    "dyncfg functions intercept: add command is only allowed in templates");

                nd_log(NDLS_DAEMON, NDLP_ERR,
                       "DYNCFG: add command can only be applied on templates, not %s: %s",
                       dyncfg_id2type(df->type), req->function);
            }
        }
        else if (
            cmd == DYNCFG_CMD_ENABLE && df->type == DYNCFG_TYPE_JOB &&
            dyncfg_is_user_disabled(string2str(df->template))) {
            nd_log(NDLS_DAEMON, NDLP_ERR,
                   "DYNCFG: cannot enable a job of a disabled template: %s",
                   req->function);

            make_the_call_to_plugin = false;
            rc = dyncfg_default_response(
                req->result.wb, HTTP_RESP_BAD_REQUEST,
                "dyncfg functions intercept: this job belongs to disabled template");
        }
    }

    struct dyncfg_registration *r = &df->registration;
    struct dyncfg_delivery *retry = NULL;
    bool restoring_disable = false;
    if(make_the_call_to_plugin) {
        const char *reason = dyncfg_check_registration(df, route, id, child, cmd, called_from_dyncfg_echo,
                                                       &restoring_disable, &retry);
        if(reason) {
            make_the_call_to_plugin = false;
            rc = dyncfg_default_response(req->result.wb, HTTP_RESP_SERVICE_UNAVAILABLE, reason);
        }
    }

    // 3. check if it is one of the commands we should execute

    if(make_the_call_to_plugin) {
        if (cmd & (DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE | DYNCFG_CMD_RESTART) && df->type == DYNCFG_TYPE_TEMPLATE) {
            if (!called_from_dyncfg_echo) {
                bool old_user_disabled = df->dyncfg.user_disabled;
                if (cmd == DYNCFG_CMD_ENABLE)
                    df->dyncfg.user_disabled = false;
                else if (cmd == DYNCFG_CMD_DISABLE)
                    df->dyncfg.user_disabled = true;

                if(df->dyncfg.user_disabled != old_user_disabled && !dyncfg_file_save(id, df)) {
                    df->dyncfg.user_disabled = old_user_disabled;
                    dyncfg_unlock(&guard);
                    dictionary_acquired_item_release(dyncfg_globals.nodes, item);
                    return dyncfg_intercept_early_error(req, HTTP_RESP_INTERNAL_SERVER_ERROR, "could not save template policy");
                }

                // log it
                {
                    struct dyncfg_call dc = {
                        .function = req->function,
                        .id = id,
                        .source = req->source,
                        .add_name = add_name,
                        .cmd = cmd,
                        .result_cb = NULL,
                        .result_cb_data = NULL,
                        .payload = req->payload,
                        .from_dyncfg_echo = called_from_dyncfg_echo,
                    };
                    uuid_copy(dc.transaction.uuid, *req->call_id);

                    dyncfg_log_user_action(df->type, &dc);
                }
            }

            uint64_t binding = r->binding;
            dyncfg_unlock(&guard);
            if(binding)
                dyncfg_restore_children(id, binding, cmd);
            else
                dyncfg_apply_action_on_all_template_jobs(req, id, cmd);

            rc = dyncfg_default_response(req->result.wb, HTTP_RESP_OK, "applied to all template job");
            make_the_call_to_plugin = false;
        }
        else if (cmd == DYNCFG_CMD_SCHEMA) {
            bool loaded = false;
            if (df->type == DYNCFG_TYPE_JOB) {
                if (df->template)
                    loaded = dyncfg_get_schema(string2str(df->template), req->result.wb);
            } else
                loaded = dyncfg_get_schema(id, req->result.wb);

            if (loaded) {
                req->result.wb->content_type = CT_APPLICATION_JSON;
                req->result.wb->expires = now_realtime_sec();
                rc = HTTP_RESP_OK;
                make_the_call_to_plugin = false;
            }
        }
    }

    // 4. execute the command

    if(make_the_call_to_plugin) {
        // Check the route before reserving an edit. Pin the selected transport
        // under the node's leaf lock so it survives a concurrent re-registration.
        nrpc_handler_cb_t handler = NULL;
        void *handler_data = NULL;
        struct nrpc_transport *transport_pin = NULL;
        if(!dyncfg_waiting_for_template(df))
            transport_pin = dyncfg_node_execute_snapshot(route, &handler, &handler_data);

        if(!handler) {
            nrpc_transport_entry_release(transport_pin);
            dyncfg_unlock(&guard);
            dictionary_acquired_item_release(dyncfg_globals.nodes, item);
            return dyncfg_intercept_early_error(req, HTTP_RESP_SERVICE_UNAVAILABLE,
                                                "configuration is not registered yet, retry the command");
        }

        CLEAN_BUFFER *command = NULL;
        CLEAN_BUFFER *replacement = NULL;
        uint64_t revision = 0;
        if(r->phase) {
            command = buffer_create(128, NULL);
            if(restoring_disable) {
                dyncfg_pending_disable(id, df, command, &replacement);
                revision = r->revision;
            }
            else {
                revision = dyncfg_revision();
                buffer_sprintf(command, "%s " DYNCFG_RESTORE_VERSION " %s %" PRIu64,
                               req->function, r->generation, revision);
            }
            if(child) {
                if(!dyncfg_reserve_add(df, child, req, revision)) {
                    nrpc_transport_entry_release(transport_pin);
                    dyncfg_unlock(&guard);
                    dictionary_acquired_item_release(dyncfg_globals.nodes, item);
                    return dyncfg_intercept_early_error(req, HTTP_RESP_SERVICE_UNAVAILABLE, "could not reserve job");
                }
            }
            else if(dyncfg_mutation(cmd)) {
                // A handoff can cross this edit. Keep the reservation's
                // revision addressable until the plugin confirms removal.
                if(cmd != DYNCFG_CMD_REMOVE || r->phase != DYNCFG_CONFLICT)
                    r->revision = revision;
                r->mutation = cmd;
                r->edit_revision = revision;
                r->edit_deadline = *req->stop_monotonic_ut;
            }
        }

        // A synchronous handler completes on this stack. The callback frees
        // dc and can change the handler's status if persistence fails.
        int sync_result = 0;
        struct dyncfg_call *dc = callocz(1, sizeof(*dc));
        dc->sync_result = route->sync ? &sync_result : NULL;
        dc->binding = r->binding;
        dc->revision = revision;
        dc->health = r->health;
        dc->restoring_disable = restoring_disable;
        dc->child = child;
        child = NULL;
        uuid_copy(dc->transaction.uuid, *req->call_id);
        dc->function = strdupz(req->function);
        dc->id = strdupz(id);
        dc->source = req->source ? strdupz(req->source) : NULL;
        dc->add_name = (add_name) ? strdupz(add_name) : NULL;
        dc->cmd = cmd;
        dc->result_cb = req->result.cb;
        dc->result_cb_data = req->result.data;
        dc->payload = buffer_dup(req->payload);
        dc->from_dyncfg_echo = called_from_dyncfg_echo;

        if(route->sync && !r->phase && !called_from_dyncfg_echo && dyncfg_mutation(cmd)) {
            const char *reason = NULL;
            if(!dyncfg_inline_edit_begin(dc)) {
                rc = HTTP_RESP_SERVICE_UNAVAILABLE;
                reason = DYNCFG_EDIT_RUNNING_MSG;
            }
            else if(!dyncfg_prepare_inline_edit(df, dc)) {
                rc = HTTP_RESP_INTERNAL_SERVER_ERROR;
                reason = "could not write to the configuration storage, nothing was changed";
            }
            if(reason) {
                dyncfg_inline_edit_end(dc);
                dyncfg_call_free(dc);
                nrpc_transport_entry_release(transport_pin);
                dyncfg_unlock(&guard);
                dictionary_acquired_item_release(dyncfg_globals.nodes, item);
                return dyncfg_intercept_early_error(req, rc, reason);
            }
        }

        req->result.cb = dyncfg_function_intercept_result_cb;
        req->result.data = dc;

        dyncfg_unlock(&guard);
        const char *function = req->function;
        BUFFER *payload = req->payload;
        if(command)
            req->function = buffer_tostring(command);
        if(replacement)
            req->payload = replacement;
        rc = handler(req, handler_data);
        if(sync_result)
            rc = sync_result;
        req->function = function;
        req->payload = payload;

        nrpc_transport_entry_release(transport_pin);
    }
    else {
        dyncfg_unlock(&guard);
        dyncfg_deliver(retry);
        if(req->result.cb)
            req->result.cb(req->result.wb, rc, req->result.data);
    }

    dictionary_acquired_item_release(dyncfg_globals.nodes, item);
    return rc;
}

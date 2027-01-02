// SPDX-License-Identifier: GPL-3.0-or-later

#include "dyncfg-internals.h"
#include "dyncfg.h"

// A dictionary reference protects lifetime, not the contents of a node. Use
// bounded stripes so even an absent ID (Add, registration or orphan removal)
// has an owner. A child transition also takes the immediate parent's stripe.
static netdata_mutex_t owners[257];

void dyncfg_guards_init(void) {
    for(size_t i = 0; i < _countof(owners); i++)
        netdata_mutex_init(&owners[i]);
}

void dyncfg_guards_destroy(void) {
    for(size_t i = 0; i < _countof(owners); i++)
        netdata_mutex_destroy(&owners[i]);
}

DYNCFG_GUARD dyncfg_lock(const char *id) {
    const char *colon = strrchr(id, ':');
    size_t a = XXH3_64bits(id, strlen(id)) % _countof(owners);
    size_t b = colon ? XXH3_64bits(id, colon - id) % _countof(owners) : a;
    if(a > b)
        SWAP(a, b);

    DYNCFG_GUARD guard = { .first = &owners[a], .second = a == b ? NULL : &owners[b] };
    netdata_mutex_lock(guard.first);
    if(guard.second)
        netdata_mutex_lock(guard.second);
    return guard;
}

void dyncfg_unlock(DYNCFG_GUARD *guard) {
    if(guard->second)
        netdata_mutex_unlock(guard->second);
    if(guard->first)
        netdata_mutex_unlock(guard->first);
    *guard = (DYNCFG_GUARD){0};
}

// Borrowed only within the guard. All node removals take the same guard.
DYNCFG *dyncfg_lookup(const char *id) {
    return dictionary_get(dyncfg_globals.nodes, id);
}

DYNCFG *dyncfg_parent(DYNCFG *df) {
    return df->type == DYNCFG_TYPE_JOB && df->template ? dyncfg_lookup(string2str(df->template)) : NULL;
}

uint64_t dyncfg_revision(void) {
    static uint64_t counter;
    return __atomic_add_fetch(&counter, 1, __ATOMIC_RELAXED);
}

bool dyncfg_registration_matches(DYNCFG *df, struct nrpc_transport *transport, const char *generation) {
    if(!df || (transport && df->transport != transport))
        return false;
    if(!generation)
        return df->registration.phase == DYNCFG_LEGACY;
    return df->registration.published && !strcmp(df->registration.generation, generation);
}

static bool has_replacement(DYNCFG *df) {
    return df->dyncfg.source_type == DYNCFG_SOURCE_TYPE_DYNCFG || df->dyncfg.invalid_payload;
}

// A new template protects saved jobs from orphan removal before its scan
// reserves them. Until then the child has no handler or an old binding.
bool dyncfg_waiting_for_template(DYNCFG *df) {
    if(!has_replacement(df))
        return false;

    DYNCFG *parent = dyncfg_parent(df);
    return parent && parent->registration.published && df->registration.parent != parent->registration.binding;
}

void dyncfg_begin_add(DYNCFG *df, uint64_t parent, uint64_t revision, usec_t deadline) {
    df->registration = (struct dyncfg_registration){
        .phase = DYNCFG_ADDING, .parent = parent, .binding = dyncfg_revision(),
        .revision = revision, .deadline = deadline,
    };
    snprintfz(df->registration.generation, DYNCFG_GENERATION_SIZE, "a%" PRIu64, revision);
}

bool dyncfg_registration_accept(const struct dyncfg_add_spec *s, DYNCFG *old) {
    if(!s->generation)
        return !old || !s->transport || old->transport != s->transport || !old->registration.phase;

    struct dyncfg_registration *r = old ? &old->registration : NULL;
    if(s->type == DYNCFG_TYPE_TEMPLATE)
        return !strcmp(s->restore_role, "template") &&
               !dyncfg_registration_matches(old, s->transport, s->generation);

    if(s->type == DYNCFG_TYPE_JOB) {
        const char *colon = strrchr(s->id, ':');
        if(!colon)
            return false;
        CLEAN_CHAR_P *id = strndupz(s->id, colon - s->id);
        DYNCFG *parent = dyncfg_lookup(id);
        if(!parent || !parent->registration.published || parent->transport != s->transport)
            return false;
        if(r && r->parent != parent->registration.binding)
            r = NULL;
    }

    bool same = r && !strcmp(r->generation, s->generation);
    if(!strcmp(s->restore_role, "added")) {
        if(r && r->stock_add) {
            char generation[DYNCFG_GENERATION_SIZE];
            snprintfz(generation, sizeof(generation), "a%" PRIu64, r->stock_add);
            return !strcmp(generation, s->generation);
        }
        return same && !r->published && r->phase == DYNCFG_ADDING;
    }
    if(!strcmp(s->restore_role, "publish")) {
        // Reserved child generations cannot create nodes after removal.
        if(*s->generation == 's' || *s->generation == 'a')
            return same && r->phase != DYNCFG_WITHDRAWN && r->phase != DYNCFG_CONFLICT;
        // An authorized stock retry may relist after its DELETE.
        return !r || r->phase == DYNCFG_WITHDRAWN || (r->hidden ? !same : same && r->published);
    }
    if(strcmp(s->restore_role, "request"))
        return false;

    // A named override is restored through the template, even when a file
    // arrives first. Never overwrite its reserved generation or saved source.
    bool adding = r && (r->phase == DYNCFG_ADDING || r->stock_add);
    if(s->type == DYNCFG_TYPE_JOB && old && (has_replacement(old) || adding))
        return false;
    return !same || old->transport != s->transport;
}

#define RESTORE_TIMEOUT_S 10

struct dyncfg_delivery {
    char *id;
    BUFFER *command;
    BUFFER *payload;
    STRING *source;
    BUFFER *response;
    RRDHOST *host;
    uint64_t revision, delivery, health;
    bool policy_only;
    bool blocked;
};

bool dyncfg_registration_busy(DYNCFG *df) {
    struct dyncfg_registration *r = &df->registration;
    usec_t now = now_monotonic_usec();
    if(r->edit_deadline && now >= r->edit_deadline)
        r->edit_deadline = 0;
    if(r->deadline && now >= r->deadline) {
        if(r->phase == DYNCFG_PENDING || r->phase == DYNCFG_ADDING || (r->via_template && !r->published)) {
            // Until Add is saved and published there is no decision to retry.
            if(r->phase != DYNCFG_ADDING)
                r->phase = DYNCFG_UNCERTAIN;
            df->current.status = DYNCFG_STATUS_INCOMPLETE;
        }
        r->deadline = 0;
        if(r->policy_pending)
            df->current.status = DYNCFG_STATUS_INCOMPLETE;
    }
    return r->phase == DYNCFG_ADDING || r->phase == DYNCFG_PENDING || r->phase == DYNCFG_UNCERTAIN ||
           (r->via_template && !r->published) ||
           r->policy_pending || r->edit_deadline;
}

static struct dyncfg_delivery *delivery_new(const char *id, DYNCFG *df, DYNCFG *route, bool retry) {
    struct dyncfg_registration *r = &df->registration;
    if(!retry)
        r->revision = dyncfg_revision();
    r->deadline = now_monotonic_usec() + RESTORE_TIMEOUT_S * USEC_PER_SEC;

    struct dyncfg_delivery *d = callocz(1, sizeof(*d));
    // A retry carries the same decision but owns a new local completion.
    d->delivery = r->delivery = dyncfg_revision();
    d->id = strdupz(id);
    d->command = buffer_create(128, NULL);
    d->source = string_dup(df->dyncfg.source);
    d->host = dyncfg_rrdhost(route);
    d->revision = r->revision;
    d->health = r->health;
    return d;
}

struct dyncfg_delivery *dyncfg_restore_begin(const char *id, DYNCFG *df, DYNCFG *parent, bool retry) {
    struct dyncfg_registration *r = &df->registration;
    DYNCFG *route = r->via_template ? parent : df;
    if(!route || !route->registration.published || (parent && r->parent != parent->registration.binding))
        return NULL;

    struct dyncfg_delivery *d = delivery_new(id, df, route, retry);
    bool unknown = dyncfg_file_unsafe(id) || (parent && dyncfg_file_unsafe(string2str(df->template)));
    bool disabled = df->dyncfg.user_disabled || r->disable_requested || (parent && parent->dyncfg.user_disabled);
    bool saved = !r->add_saved && has_replacement(df);
    BUFFER *payload = df->dyncfg.payload;
    d->blocked = unknown || df->dyncfg.invalid_payload ||
        (saved && (!payload || !buffer_strlen(payload) ||
                   functions_payload_validate(buffer_tostring(payload), buffer_strlen(payload))));
    if(saved && !d->blocked)
        d->payload = buffer_dup(payload);

    r->phase = DYNCFG_PENDING;
    r->policy_pending = false;
    const char *policy = unknown ? "unknown" : disabled ? "disabled" : "enabled";
    const char *selection = d->blocked ? "blocked" : saved ? "saved" : (r->add_saved || r->hidden) ? "current" : "file";
    buffer_sprintf(d->command, "%s restore %s %" PRIu64 " %s %s",
                   string2str(route->function), route->registration.generation, r->revision, policy, selection);
    if(r->via_template) {
        snprintfz(r->generation, sizeof(r->generation), "s%" PRIu64, r->revision);
        buffer_sprintf(d->command, " %s", strrchr(id, ':') + 1);
    }
    return d;
}

struct dyncfg_delivery *dyncfg_registration_start(const struct dyncfg_add_spec *s, DYNCFG *df) {
    struct dyncfg_registration *r = &df->registration;
    if(!s->generation) {
        *r = (struct dyncfg_registration){0};
        return NULL;
    }

    DYNCFG *parent = dyncfg_parent(df);
    if(!strcmp(s->restore_role, "added")) {
        if(r->stock_add)
            dyncfg_begin_add(df, parent->registration.binding, r->stock_add, r->edit_deadline);
        r->published = true;
        return r->add_saved ? dyncfg_restore_begin(s->id, df, parent, false) : NULL;
    }
    if(!strcmp(s->restore_role, "publish") && r->phase && r->phase != DYNCFG_WITHDRAWN &&
       !strcmp(r->generation, s->generation)) {
        r->published = true;
        if(df->type == DYNCFG_TYPE_JOB && r->phase == DYNCFG_BLOCKED && has_replacement(df))
            df->cmds |= DYNCFG_CMD_REMOVE;
        r->health++;
        return NULL;
    }

    bool reconcile = r->hidden && parent && (parent->dyncfg.user_disabled || df->dyncfg.user_disabled ||
                                             r->phase != DYNCFG_ADOPTED);
    *r = (struct dyncfg_registration){
        .binding = dyncfg_revision(), .published = true, .phase = DYNCFG_ADOPTED,
        .parent = parent ? parent->registration.binding : 0,
    };
    strncpyz(r->generation, s->generation, sizeof(r->generation) - 1);
    if(strcmp(s->restore_role, "request") == 0)
        return dyncfg_restore_begin(s->id, df, parent, false);
    if(reconcile)
        return dyncfg_apply_policy(s->id, df, parent, DYNCFG_CMD_ENABLE);
    return NULL;
}

struct dyncfg_delivery *dyncfg_apply_policy(const char *id, DYNCFG *df, DYNCFG *parent, DYNCFG_CMDS cmd) {
    struct dyncfg_registration *r = &df->registration;
    // A competing child has no work to stop. The handoff reads current policy.
    if(r->parent != parent->registration.binding || r->phase == DYNCFG_WITHDRAWN || r->phase == DYNCFG_CONFLICT ||
       r->phase == DYNCFG_ADDING || r->phase == DYNCFG_LEGACY)
        return NULL;

    bool disabled = df->dyncfg.user_disabled || parent->dyncfg.user_disabled || r->mutation == DYNCFG_CMD_DISABLE;
    // A corrective Update can commit in the plugin before we get its reply.
    // A wrapped Disable applies to both the rejected and the corrected binding.
    bool stop_repair = disabled && r->mutation == DYNCFG_CMD_UPDATE && r->published && !r->hidden;
    if(!stop_repair && (r->phase == DYNCFG_PENDING || r->phase == DYNCFG_UNCERTAIN || r->phase == DYNCFG_BLOCKED ||
                        !r->published || r->hidden)) {
        if(cmd == DYNCFG_CMD_RESTART)
            return NULL;
        if(r->published)
            r->via_template = false;
        return dyncfg_restore_begin(id, df, parent, false);
    }

    if(cmd == DYNCFG_CMD_RESTART && (r->policy_pending || parent->dyncfg.user_disabled || df->dyncfg.user_disabled))
        return NULL;
    if(cmd != DYNCFG_CMD_RESTART)
        cmd = disabled ? DYNCFG_CMD_DISABLE : DYNCFG_CMD_ENABLE;
    struct dyncfg_delivery *d = delivery_new(id, df, df, false);
    r->policy_pending = true;
    d->policy_only = true;
    buffer_sprintf(d->command, "%s %s " DYNCFG_RESTORE_VERSION " %s %" PRIu64,
                   string2str(df->function), dyncfg_id2cmd_one(cmd), r->generation, r->revision);
    return d;
}

void dyncfg_resume_child(const char *id, struct nrpc_transport *transport, const char *generation, uint64_t revision) {
    CLEAN_DYNCFG_GUARD guard = dyncfg_lock(id);
    DYNCFG *df = dyncfg_lookup(id);
    DYNCFG *parent = df ? dyncfg_parent(df) : NULL;
    if(!parent || !dyncfg_registration_matches(parent, transport, generation) ||
       df->registration.parent != parent->registration.binding || df->registration.published ||
       !df->registration.via_template || df->registration.revision != revision || !has_replacement(df))
        return;
    // The plugin selected this child before a concurrent Remove reached
    // its lane. A late result for the old reservation cannot delete it.
    struct dyncfg_registration *r = &df->registration;
    if(r->phase == DYNCFG_CONFLICT && r->mutation == DYNCFG_CMD_REMOVE) {
        r->mutation = DYNCFG_CMD_NONE;
        r->edit_revision = 0;
        r->edit_deadline = 0;
    }
    struct dyncfg_delivery *delivery = dyncfg_restore_begin(id, df, parent, false);
    dyncfg_unlock(&guard);
    dyncfg_deliver(delivery);
}

void dyncfg_restore_children(const char *id, uint64_t binding, DYNCFG_CMDS cmd) {
    size_t len = strlen(id);
    DYNCFG *node;
    dfe_start_reentrant(dyncfg_globals.nodes, node) {
        const char *child = node_dfe.name;
        if(strncmp(child, id, len) || child[len] != ':' || !child[len + 1] || strchr(child + len + 1, ':'))
            continue;

        CLEAN_DYNCFG_GUARD guard = dyncfg_lock(child);
        DYNCFG *parent = dyncfg_lookup(id);
        if(!parent || parent->registration.binding != binding || !parent->registration.published)
            break;
        if(dyncfg_lookup(child) != node || node->type != DYNCFG_TYPE_JOB || dyncfg_parent(node) != parent)
            continue;

        struct dyncfg_delivery *delivery;
        if(cmd == DYNCFG_CMD_ADD) {
            if(dyncfg_retire_private_child(child, node, binding))
                continue;
            if(!has_replacement(node) || node->registration.parent == binding)
                continue;
            node->registration = (struct dyncfg_registration){
                .parent = binding, .binding = dyncfg_revision(), .via_template = true,
            };
            delivery = dyncfg_restore_begin(child, node, parent, false);
        }
        else
            delivery = dyncfg_apply_policy(child, node, parent, cmd);

        dyncfg_unlock(&guard);
        dyncfg_deliver(delivery);
    }
    dfe_done(node);
}

// Only internally constructed calls with this result callback can enter here.
// Recheck the reservation after method lookup, before pinning the dispatcher.
int dyncfg_restore_dispatch(struct nrpc_request *req, char **words, size_t count) {
    nrpc_handler_cb_t handler = NULL;
    void *handler_data = NULL;
    struct nrpc_transport *pin = NULL;
    bool child = count == 8;
    if(child || count == 7 || count == 6) {
        CLEAN_BUFFER *id = buffer_create(128, NULL);
        buffer_strcat(id, words[1]);
        if(child)
            buffer_sprintf(id, ":%s", words[7]);
        CLEAN_DYNCFG_GUARD guard = dyncfg_lock(buffer_tostring(id));
        DYNCFG *df = dyncfg_lookup(buffer_tostring(id));
        DYNCFG *route = child && df ? dyncfg_parent(df) : df;
        size_t pos = count == 6 ? 4 : 3;
        if(df && route && route->registration.published &&
           !strcmp(route->registration.generation, words[pos]) &&
           df->registration.revision == strtoull(words[pos + 1], NULL, 10) &&
           (!child || df->registration.parent == route->registration.binding))
            pin = dyncfg_node_execute_snapshot(route, &handler, &handler_data);
    }
    if(!handler) {
        int rc = dyncfg_default_response(req->result.wb, HTTP_RESP_SERVICE_UNAVAILABLE, "registration changed");
        if(req->result.cb)
            req->result.cb(req->result.wb, rc, req->result.data);
        return rc;
    }

    int rc = handler(req, handler_data);
    nrpc_transport_entry_release(pin);
    return rc;
}

static void delivery_free(struct dyncfg_delivery *d) {
    buffer_free(d->response);
    buffer_free(d->command);
    buffer_free(d->payload);
    string_freez(d->source);
    freez(d->id);
    freez(d);
}

// Supersede an unacknowledged adoption without ever enabling the file.
// The public Disable owns the reply. Persist intent only on confirmation.
void dyncfg_pending_disable(const char *id, DYNCFG *df, BUFFER *command, BUFFER **payload) {
    df->registration.disable_requested = true;
    df->registration.via_template = !df->registration.published;
    struct dyncfg_delivery *d = dyncfg_restore_begin(id, df, dyncfg_parent(df), false);
    buffer_strcat(command, buffer_tostring(d->command));
    *payload = d->payload;
    d->payload = NULL;
    delivery_free(d);
}

// Only an explicit conflict on the current template delivery proves that
// the unpublished child holds a reservation and cannot be running.
bool dyncfg_restore_conflict(DYNCFG *df, int code, uint64_t revision) {
    struct dyncfg_registration *r = &df->registration;
    if(code != HTTP_RESP_CONFLICT || !r->via_template || r->published || !has_replacement(df))
        return false;

    // A template policy change can supersede the decision while the
    // original edit still owns confirmation of a user's Disable.
    if(revision == r->revision) {
        r->phase = DYNCFG_CONFLICT;
        r->deadline = 0;
        df->current.status = DYNCFG_STATUS_FAILED;
        df->dyncfg.plugin_rejected = true;
        df->cmds |= DYNCFG_CMD_REMOVE;
    }
    return true;
}

void dyncfg_restore_result(BUFFER *wb __maybe_unused, int code, void *data) {
    struct dyncfg_delivery *d = data;
    CLEAN_DYNCFG_GUARD guard = dyncfg_lock(d->id);
    DYNCFG *df = dyncfg_lookup(d->id);
    DYNCFG *parent = df ? dyncfg_parent(df) : NULL;
    if(df && df->registration.revision == d->revision && df->registration.delivery == d->delivery &&
       (!df->registration.parent || (parent && df->registration.parent == parent->registration.binding))) {
        struct dyncfg_registration *r = &df->registration;
        if(r->published)
            r->deadline = 0;
        if(!d->policy_only) {
            if(!d->blocked && (code == DYNCFG_RESP_ACCEPTED || code == DYNCFG_RESP_ACCEPTED_DISABLED)) {
                r->phase = DYNCFG_ADOPTED;
                df->dyncfg.plugin_rejected = false;
                df->dyncfg.status = dyncfg_status_from_successful_response(code);
                if(r->health == d->health)
                    df->current.status = df->dyncfg.status;
            }
            else if(code == 422) {
                r->phase = DYNCFG_BLOCKED;
                df->dyncfg.plugin_rejected = true;
                df->current.status = DYNCFG_STATUS_FAILED;
                if(df->type == DYNCFG_TYPE_JOB && has_replacement(df))
                    df->cmds |= DYNCFG_CMD_REMOVE;
            }
            else if(!dyncfg_restore_conflict(df, code, d->revision)) {
                r->phase = DYNCFG_UNCERTAIN;
                df->current.status = DYNCFG_STATUS_INCOMPLETE;
            }
        }
        else {
            r->policy_pending = !DYNCFG_RESP_SUCCESS(code);
            if(r->policy_pending)
                df->current.status = DYNCFG_STATUS_INCOMPLETE;
        }
    }
    dyncfg_unlock(&guard);
    delivery_free(d);
}

void dyncfg_deliver(struct dyncfg_delivery *d) {
    if(!d)
        return;
    if(!d->host) {
        dyncfg_restore_result(NULL, HTTP_RESP_SERVICE_UNAVAILABLE, d);
        return;
    }

    // nrpc_call can complete inline. No node lock or borrowed payload crosses it.
    d->response = buffer_create(0, NULL);
    nrpc_call(&(struct nrpc_call_spec){
        .owner = rrdhost_nrpc_owner(d->host),
        .result_wb = d->response,
        .cmd = buffer_tostring(d->command),
        .source = string2str(d->source),
        .user_access = HTTP_ACCESS_ALL,
        .timeout_s = RESTORE_TIMEOUT_S,
        .payload = d->payload,
        .result.cb = dyncfg_restore_result,
        .result.data = d,
    });
}

// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_DYNCFG_INTERNALS_H
#define NETDATA_DYNCFG_INTERNALS_H

#include "../common.h"
#include "database/rrd.h"
#include "nrpc/nrpc.h"

// The registration lives in the node, independently of collector health and saved data.
// Revision zero is reserved for unnegotiated traffic.
enum dyncfg_phase {
    DYNCFG_LEGACY,
    DYNCFG_ADDING,
    DYNCFG_PENDING,
    DYNCFG_UNCERTAIN,
    DYNCFG_ADOPTED,
    DYNCFG_BLOCKED,
    DYNCFG_CONFLICT, // the plugin reserved this saved child without adopting it
    DYNCFG_WITHDRAWN,
};

struct dyncfg_registration {
    char generation[DYNCFG_GENERATION_SIZE];
    uint64_t parent;
    uint64_t binding;
    uint64_t revision;
    uint64_t delivery;
    uint64_t health;
    uint64_t edit_revision;
    uint64_t stock_add;
    usec_t deadline;
    usec_t edit_deadline;
    enum dyncfg_phase phase;
    bool published;
    bool via_template;
    bool add_saved;
    bool hidden;
    bool disable_requested;
    bool policy_pending;
    DYNCFG_CMDS mutation;
};

// The access a configuration requires when its owner does not declare one
// (HTTP_ACCESS_NONE at registration), and until its owner registers it when
// it is loaded from a saved file, which does not store access masks.
#define DYNCFG_DEFAULT_VIEW_ACCESS \
    (HTTP_ACCESS_SIGNED_ID | HTTP_ACCESS_SAME_SPACE | HTTP_ACCESS_VIEW_AGENT_CONFIG)

#define DYNCFG_DEFAULT_EDIT_ACCESS \
    (HTTP_ACCESS_SIGNED_ID | HTTP_ACCESS_SAME_SPACE | HTTP_ACCESS_EDIT_AGENT_CONFIG | HTTP_ACCESS_COMMERCIAL_SPACE)

typedef struct dyncfg {
    ND_UUID host_uuid;
    STRING *function;
    STRING *template;
    STRING *path;
    DYNCFG_CMDS cmds;
    DYNCFG_TYPE type;
    struct dyncfg_registration registration;

    HTTP_ACCESS view_access;
    HTTP_ACCESS edit_access;

    struct {
        DYNCFG_STATUS status;
        DYNCFG_SOURCE_TYPE source_type;
        STRING *source;
        usec_t created_ut;
        usec_t modified_ut;
    } current;

    struct dyncfg_saved_state {
        uint32_t saves;
        bool restart_required;
        bool plugin_rejected;
        bool invalid_payload;
        bool user_disabled;
        DYNCFG_STATUS status;
        DYNCFG_SOURCE_TYPE source_type;
        STRING *source;
        BUFFER *payload;
        usec_t created_ut;
        usec_t modified_ut;
    } dyncfg;

    bool sync;
    nrpc_handler_cb_t handler;
    void *handler_data;

    // The transport pin (UAF-C fix): for plugin-backed nodes, handler_data
    // IS the plugin's transport and this field holds the SAME pointer with an
    // entry ref - the pin exists iff this field is set (handler_data alone
    // is NOT a discriminator: it is NULL for health/inline/registry-intercept
    // adds and a raw struct pointer in dyncfg-unittest). Pinned ONLY inside
    // the nodes-dict callbacks (insert, and the conflict transfer branch);
    // released ONLY in the delete callback. The spinlock is a LEAF guarding
    // (handler, handler_data, transport) so readers (the intercept
    // invocation and the template fan-out) can snapshot-and-pin without
    // racing a conflict transfer's displaced release.
    SPINLOCK transport_spinlock;
    struct nrpc_transport *transport;
} DYNCFG;

// snapshot the node's execute pair and entry-pin its transport (if any) under
// the node's leaf spinlock; the returned pin (may be NULL) must be released
// with nrpc_transport_entry_release() after the pair is used
static inline struct nrpc_transport *dyncfg_node_execute_snapshot(
        DYNCFG *df, nrpc_handler_cb_t *out_cb, void **out_cb_data) {
    spinlock_lock(&df->transport_spinlock);
    if(out_cb) *out_cb = df->handler;
    if(out_cb_data) *out_cb_data = df->handler_data;
    struct nrpc_transport *pin =
        df->transport ? nrpc_transport_entry_acquire(df->transport) : NULL;
    spinlock_unlock(&df->transport_spinlock);
    return pin;
}

struct dyncfg_globals {
    const char *dir;
    DICTIONARY *nodes;
};

extern struct dyncfg_globals dyncfg_globals;

// Hold both IDs in a fixed order for parent/child transitions. Release before
// any dispatch, including synchronous error callbacks and progress reports.
typedef struct {
    netdata_mutex_t *first, *second;
} DYNCFG_GUARD;
void dyncfg_guards_init(void);
void dyncfg_guards_destroy(void);
DYNCFG_GUARD dyncfg_lock(const char *id);
void dyncfg_unlock(DYNCFG_GUARD *guard);
#define CLEAN_DYNCFG_GUARD __attribute__((cleanup(dyncfg_unlock))) DYNCFG_GUARD

struct dyncfg_delivery;
uint64_t dyncfg_revision(void);
void dyncfg_begin_add(DYNCFG *df, uint64_t parent, uint64_t revision, usec_t deadline);
bool dyncfg_retire_private_child(const char *id, DYNCFG *df, uint64_t parent);
bool dyncfg_registration_matches(DYNCFG *df, struct nrpc_transport *transport, const char *generation);
bool dyncfg_registration_accept(const struct dyncfg_add_spec *s, DYNCFG *old);
struct dyncfg_delivery *dyncfg_registration_start(const struct dyncfg_add_spec *s, DYNCFG *df);
void dyncfg_restore_children(const char *id, uint64_t binding, DYNCFG_CMDS cmd);
void dyncfg_deliver(struct dyncfg_delivery *delivery);
void dyncfg_restore_result(BUFFER *wb, int code, void *data);
bool dyncfg_restore_conflict(DYNCFG *df, int code, uint64_t revision);
int dyncfg_restore_dispatch(struct nrpc_request *req, char **words, size_t count);
bool dyncfg_registration_busy(DYNCFG *df);
struct dyncfg_delivery *dyncfg_apply_policy(const char *id, DYNCFG *df, DYNCFG *parent, DYNCFG_CMDS cmd);
void dyncfg_pending_disable(const char *id, DYNCFG *df, BUFFER *command, BUFFER **payload);
struct dyncfg_delivery *dyncfg_restore_begin(const char *id, DYNCFG *df, DYNCFG *parent, bool retry);
DYNCFG *dyncfg_lookup(const char *id);
DYNCFG *dyncfg_parent(DYNCFG *df);
bool dyncfg_waiting_for_template(DYNCFG *df);

void dyncfg_load_all(void);
bool dyncfg_file_save(const char *id, DYNCFG *df);
struct dyncfg_file_edit;
struct dyncfg_file_edit *dyncfg_file_prepare_save(const char *id, const DYNCFG *df);
struct dyncfg_file_edit *dyncfg_file_prepare_delete(const char *id);
bool dyncfg_file_commit(struct dyncfg_file_edit *edit, DYNCFG *df);
bool dyncfg_file_abort(struct dyncfg_file_edit *edit);
#define DYNCFG_EDIT_RUNNING_MSG "another change to this configuration is running, retry the command"
#define DYNCFG_COPY_LEFT_MSG "the configuration was removed, but a copy of its saved file could not be deleted"
bool dyncfg_file_unsafe(const char *id);
bool dyncfg_file_present(const char *id);
void dyncfg_files_shutdown(void);
bool dyncfg_file_read_payload(FILE *fp, BUFFER *payload, size_t expected_size);

// Returns the canonical command mask a node should advertise given its type
// and current source_type. Idempotent and order-independent: re-run after a
// node's source_type changes (e.g. UPDATE flips an existing job from
// USER/STOCK to DYNCFG-owned) to refresh the mask -- this is what lets
// REMOVE appear on a freshly overridden alert without an Agent restart.
// The full rule table lives in dyncfg.c.
DYNCFG_CMDS dyncfg_sanitize_cmds(DYNCFG_TYPE type, DYNCFG_SOURCE_TYPE source_type, DYNCFG_CMDS cmds);
bool dyncfg_get_schema(const char *id, BUFFER *dst);

void dyncfg_echo_cb(BUFFER *wb, int code, void *result_cb_data);
void dyncfg_echo(const DICTIONARY_ITEM *item, DYNCFG *df, const char *id, DYNCFG_CMDS cmd);
// spec->transport must be the plugin transport when spec->handler_data is one
// (the pluginsd path and the template fan-out), NULL for every other caller.
// overwrite_cb stays a separate positional parameter because it discriminates
// the two call sites rather than describing the node: true (dyncfg_add_low_level)
// ARMS the conflict callback's execute-pair transfer - what lets a restarted
// plugin's re-registration take over the callback - while false (the template
// fan-out) suppresses it. No public wrapper exposes it.
const DICTIONARY_ITEM *dyncfg_add_internal(const struct dyncfg_add_spec *spec, bool overwrite_cb);

int dyncfg_function_intercept_cb(struct nrpc_request *req, void *data);
bool dyncfg_inline_edit_running(const char *id);
void dyncfg_cleanup(DYNCFG *v);

// the most words a command may have: "config <id> <cmd>", plus "<name>" for the commands that take one
static inline size_t dyncfg_cmd_max_words(DYNCFG_CMDS cmd) {
    return (cmd == DYNCFG_CMD_ADD || cmd == DYNCFG_CMD_TEST || cmd == DYNCFG_CMD_USERCONFIG) ? 4 : 3;
}

const DICTIONARY_ITEM *dyncfg_get_template_of_new_job(const char *job_id);

bool dyncfg_is_user_disabled(const char *id);

RRDHOST *dyncfg_rrdhost_by_uuid(ND_UUID *uuid);
RRDHOST *dyncfg_rrdhost(DYNCFG *df);

static inline void dyncfg_copy_dyncfg_source_to_current(DYNCFG *df) {
    STRING *old = df->current.source;
    df->current.source = string_dup(df->dyncfg.source);
    string_freez(old);
}

static inline void dyncfg_set_dyncfg_source_from_txt(DYNCFG *df, const char *source) {
    STRING *old = df->dyncfg.source;
    df->dyncfg.source = string_strdupz(source);
    string_freez(old);
}

static inline void dyncfg_set_current_from_dyncfg(DYNCFG *df) {
    df->current.status = df->dyncfg.status;
    df->current.source_type = df->dyncfg.source_type;

    dyncfg_copy_dyncfg_source_to_current(df);

    if(df->dyncfg.created_ut < df->current.created_ut)
        df->current.created_ut = df->dyncfg.created_ut;

    if(df->dyncfg.modified_ut > df->current.modified_ut)
        df->current.modified_ut = df->dyncfg.modified_ut;
}

static inline void dyncfg_update_status_on_successful_add_or_update(DYNCFG *df, int code) {
    df->dyncfg.plugin_rejected = false;

    if (code == DYNCFG_RESP_ACCEPTED_RESTART_REQUIRED)
        df->dyncfg.restart_required = true;
    else
        df->dyncfg.restart_required = false;

    dyncfg_set_current_from_dyncfg(df);
}

static inline DYNCFG_STATUS dyncfg_status_from_successful_response(int code) {
    DYNCFG_STATUS status = DYNCFG_STATUS_ACCEPTED;

    switch(code) {
        default:
        case DYNCFG_RESP_ACCEPTED:
        case DYNCFG_RESP_ACCEPTED_RESTART_REQUIRED:
            status = DYNCFG_STATUS_ACCEPTED;
            break;

        case DYNCFG_RESP_ACCEPTED_DISABLED:
            status = DYNCFG_STATUS_DISABLED;
            break;

        case DYNCFG_RESP_RUNNING:
            status = DYNCFG_STATUS_RUNNING;
            break;

    }

    return status;
}

#endif //NETDATA_DYNCFG_INTERNALS_H

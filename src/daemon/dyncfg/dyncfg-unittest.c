// SPDX-License-Identifier: GPL-3.0-or-later

#include "dyncfg-internals.h"
#include "dyncfg.h"
#include "health/health_internals.h"
#include "web/mcp/mcp-tools-execute-function.h"
#include "web/mcp/mcp-tools-execute-function-registry.h"

// ----------------------------------------------------------------------------
// unit test

#define LINE_FILE_STR TOSTRING(__LINE__) "@" __FILE__

struct dyncfg_unittest {
    bool enabled;
    size_t errors;

    DICTIONARY *nodes;

    SPINLOCK spinlock;
    struct dyncfg_unittest_action *queue;
} dyncfg_unittest_data = { 0 };

typedef struct {
    bool enabled;
    bool removed;
    struct {
        double dbl;
        bool bln;
    } value;
} TEST_CFG;

typedef struct {
    const char *id;
    const char *source;
    bool sync;
    DYNCFG_TYPE type;
    DYNCFG_CMDS cmds;
    DYNCFG_SOURCE_TYPE source_type;

    TEST_CFG current;
    TEST_CFG expected;

    bool received;
    bool finished;

    size_t last_saves;
    bool needs_save;
} TEST;

struct dyncfg_unittest_action {
    TEST *t;
    BUFFER *result;
    BUFFER *payload;
    DYNCFG_CMDS cmd;
    const char *add_name;
    const char *source;

    nrpc_result_cb_t result_cb;
    void *result_cb_data;

    struct dyncfg_unittest_action *prev, *next;
};

static void dyncfg_unittest_register_error(const char *id, const char *msg) {
    if(msg)
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG UNITTEST: error on id '%s': %s", id ? id : "", msg);

    __atomic_add_fetch(&dyncfg_unittest_data.errors, 1, __ATOMIC_RELAXED);
}

static int dyncfg_unittest_execute_cb(struct nrpc_request *req, void *data);

// every call that reaches the unittest plugin
static size_t dyncfg_unittest_plugin_calls = 0;

bool dyncfg_unittest_parse_payload(BUFFER *payload, TEST *t, DYNCFG_CMDS cmd, const char *add_name, const char *source) {
    CLEAN_JSON_OBJECT *jobj = json_tokener_parse(buffer_tostring(payload));
    if(!jobj) {
        dyncfg_unittest_register_error(t->id, "cannot parse json payload");
        return false;
    }

    struct json_object *json_double;
    struct json_object *json_boolean;

    json_object_object_get_ex(jobj, "double", &json_double);
    double value_double = json_object_get_double(json_double);

    json_object_object_get_ex(jobj, "boolean", &json_boolean);
    int value_boolean = json_object_get_boolean(json_boolean);

    if(cmd == DYNCFG_CMD_UPDATE) {
        t->current.value.dbl = value_double;
        t->current.value.bln = value_boolean;
    }
    else if(cmd == DYNCFG_CMD_ADD) {
        size_t buf_size = strlen(t->id) + strlen(add_name) + 20;
        CLEAN_CHAR_P *buf = mallocz(buf_size);
        snprintfz(buf, buf_size, "%s:%s", t->id, add_name);
        TEST tmp = {
            .id = strdupz(buf),
            .source = strdupz(source),
            .cmds = (t->cmds & ~DYNCFG_CMD_ADD) | DYNCFG_CMD_GET | DYNCFG_CMD_REMOVE | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE | DYNCFG_CMD_TEST,
            .sync = t->sync,
            .type = DYNCFG_TYPE_JOB,
            .source_type = DYNCFG_SOURCE_TYPE_DYNCFG,
            .received = true,
            .finished = true,
            .current =
                {.enabled = true,
                 .removed = false,
                 .value =
                     {
                         .dbl = value_double,
                         .bln = value_boolean,
                     }},
            .expected = {
                .enabled = true,
                .removed = false,
                .value = {
                    .dbl = 3.14,
                    .bln = true,
                }
            },
            .needs_save = true,
        };
        const DICTIONARY_ITEM *item = dictionary_set_and_acquire_item(dyncfg_unittest_data.nodes, buf, &tmp, sizeof(tmp));
        TEST *t2 = dictionary_acquired_item_value(item);
        dictionary_acquired_item_release(dyncfg_unittest_data.nodes, item);

        dyncfg_add_low_level(&(struct dyncfg_add_spec) {
            .host = localhost,
            .id = t2->id,
            .path = "/unittests",
            .status = DYNCFG_STATUS_RUNNING,
            .type = t2->type,
            .source_type = t2->source_type,
            .source = t2->source,
            .cmds = t2->cmds,
            .sync = t2->sync,
            .view_access = HTTP_ACCESS_NONE,
            .edit_access = HTTP_ACCESS_NONE,
            .handler = dyncfg_unittest_execute_cb,
            .handler_data = t2,
        });
    }
    else {
        dyncfg_unittest_register_error(t->id, "invalid command received to parse payload");
        return false;
    }

    return true;
}

static int dyncfg_unittest_action(struct dyncfg_unittest_action *a) {
    TEST *t = a->t;

    int rc = HTTP_RESP_OK;

    if(a->cmd == DYNCFG_CMD_ENABLE)
        t->current.enabled = true;
    else if(a->cmd == DYNCFG_CMD_DISABLE)
        t->current.enabled = false;
    else if(a->cmd == DYNCFG_CMD_ADD || a->cmd == DYNCFG_CMD_UPDATE)
        rc = dyncfg_unittest_parse_payload(a->payload, a->t, a->cmd, a->add_name, a->source) ? HTTP_RESP_OK : HTTP_RESP_BAD_REQUEST;
    else if(a->cmd == DYNCFG_CMD_REMOVE)
        t->current.removed = true;
    else
        rc = HTTP_RESP_BAD_REQUEST;

    dyncfg_default_response(a->result, rc, NULL);

    a->result_cb(a->result, rc, a->result_cb_data);

    buffer_free(a->payload);
    freez((void *)a->add_name);
    freez((void *)a->source);
    freez(a);

    __atomic_store_n(&t->finished, true, __ATOMIC_RELAXED);

    return rc;
}

static void dyncfg_unittest_thread_action(void *ptr __maybe_unused) {
    while(!nd_thread_signaled_to_cancel()) {
        struct dyncfg_unittest_action *a = NULL;
        spinlock_lock(&dyncfg_unittest_data.spinlock);
        a = dyncfg_unittest_data.queue;
        if(a)
            DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(dyncfg_unittest_data.queue, a, prev, next);
        spinlock_unlock(&dyncfg_unittest_data.spinlock);

        if(a)
            dyncfg_unittest_action(a);
        else
            sleep_usec(10 * USEC_PER_MS);
    }
}

static int dyncfg_unittest_execute_cb(struct nrpc_request *req, void *data) {

    int rc;
    bool run_the_callback = true;
    TEST *t = data;

    __atomic_add_fetch(&dyncfg_unittest_plugin_calls, 1, __ATOMIC_RELAXED);
    t->received = true;

    CLEAN_CHAR_P *buf = strdupz(req->function);

    char *words[MAX_FUNCTION_PARAMETERS];    // an array of pointers for the words in this line
    size_t num_words = quoted_strings_splitter_whitespace(buf, words, MAX_FUNCTION_PARAMETERS);

    const char *config = get_word(words, num_words, 0);
    const char *id = get_word(words, num_words, 1);
    const char *action = get_word(words, num_words, 2);
    const char *add_name = get_word(words, num_words, 3);

    if(!config || !*config || strcmp(config, PLUGINSD_FUNCTION_CONFIG) != 0) {
        char *msg = "did not receive a config call";
        dyncfg_unittest_register_error(id, msg);
        rc = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
        goto cleanup;
    }

    if(!id || !*id) {
        char *msg = "did not receive an id";
        dyncfg_unittest_register_error(id, msg);
        rc = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
        goto cleanup;
    }

    if(t->type != DYNCFG_TYPE_TEMPLATE && strcmp(t->id, id) != 0) {
        char *msg = "id received is not the expected";
        dyncfg_unittest_register_error(id, msg);
        rc = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
        goto cleanup;
    }

    if(!action || !*action) {
        char *msg = "did not receive an action";
        dyncfg_unittest_register_error(id, msg);
        rc = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
        goto cleanup;
    }

    DYNCFG_CMDS cmd = dyncfg_cmds2id(action);
    if(cmd == DYNCFG_CMD_NONE) {
        char *msg = "action received is not known";
        dyncfg_unittest_register_error(id, msg);
        rc = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
        goto cleanup;
    }

    if(!(t->cmds & cmd)) {
        char *msg = "received a command that is not supported";
        dyncfg_unittest_register_error(id, msg);
        rc = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
        goto cleanup;
    }

    if(t->current.removed && cmd != DYNCFG_CMD_ADD) {
        char *msg = "received a command for a removed entry";
        dyncfg_unittest_register_error(id, msg);
        rc = dyncfg_default_response(req->result.wb, HTTP_RESP_BAD_REQUEST, msg);
        goto cleanup;
    }

    struct dyncfg_unittest_action *a = callocz(1, sizeof(*a));
    a->t = t;
    a->add_name = add_name ? strdupz(add_name) : NULL;
    a->source = req->source ? strdupz(req->source) : NULL;
    a->result = req->result.wb;
    a->payload = buffer_dup(req->payload);
    a->cmd = cmd;
    a->result_cb = req->result.cb;
    a->result_cb_data = req->result.data;

    run_the_callback = false;

    if(t->sync)
        rc = dyncfg_unittest_action(a);
    else {
        spinlock_lock(&dyncfg_unittest_data.spinlock);
        DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(dyncfg_unittest_data.queue, a, prev, next);
        spinlock_unlock(&dyncfg_unittest_data.spinlock);
        rc = HTTP_RESP_OK;
    }

cleanup:
    if(run_the_callback) {
        __atomic_store_n(&t->finished, true, __ATOMIC_RELAXED);

        if (req->result.cb)
            req->result.cb(req->result.wb, rc, req->result.data);
    }

    return rc;
}

static bool dyncfg_unittest_check(TEST *t, DYNCFG_CMDS c, const char *cmd, bool received) {
    size_t errors = 0;

    fprintf(stderr, "CHECK '%s' after cmd '%s'...", t->id, cmd);

    if(t->received != received) {
        fprintf(stderr, "\n  - received flag found '%s', expected '%s'",
                t->received?"true":"false",
                received?"true":"false");
        errors++;
        goto cleanup;
    }

    if(!received)
        goto cleanup;

    usec_t give_up_ut = now_monotonic_usec() + 2 * USEC_PER_SEC;
    while(!__atomic_load_n(&t->finished, __ATOMIC_RELAXED)) {
        tinysleep();

        if(now_monotonic_usec() > give_up_ut) {
            fprintf(stderr, "\n  - gave up waiting for the plugin to process this!");
            errors++;
            goto cleanup;
        }
    }

    if(t->type != DYNCFG_TYPE_TEMPLATE && t->current.enabled != t->expected.enabled) {
        fprintf(stderr, "\n  - enabled flag found '%s', expected '%s'",
                t->current.enabled?"true":"false",
                t->expected.enabled?"true":"false");
        errors++;
    }
    if(t->current.removed != t->expected.removed) {
        fprintf(stderr, "\n  - removed flag found '%s', expected '%s'",
                t->current.removed?"true":"false",
                t->expected.removed?"true":"false");
        errors++;
    }
    if(t->current.value.bln != t->expected.value.bln) {
        fprintf(stderr, "\n  - boolean value found '%s', expected '%s'",
                t->current.value.bln?"true":"false",
                t->expected.value.bln?"true":"false");
        errors++;
    }
    if(t->current.value.dbl != t->expected.value.dbl) {
        fprintf(stderr, "\n  - double value found '%f', expected '%f'",
                t->current.value.dbl, t->expected.value.dbl);
        errors++;
    }

    DYNCFG *df = dictionary_get(dyncfg_globals.nodes, t->id);
    if(!df) {
        fprintf(stderr, "\n  - not found in DYNCFG nodes dictionary!");
        errors++;
    }
    else if(df->cmds != t->cmds) {
        fprintf(stderr, "\n  - has different cmds in DYNCFG nodes dictionary; found: ");
        dyncfg_cmds2fp(df->cmds, stderr);
        fprintf(stderr, ", expected: ");
        dyncfg_cmds2fp(t->cmds, stderr);
        fprintf(stderr, "\n");
        errors++;
    }
    else if(df->type == DYNCFG_TYPE_JOB && df->current.source_type == DYNCFG_SOURCE_TYPE_DYNCFG && !df->dyncfg.saves) {
        fprintf(stderr, "\n  - DYNCFG job has no saves!");
        errors++;
    }
    else if(df->type == DYNCFG_TYPE_JOB && df->current.source_type == DYNCFG_SOURCE_TYPE_DYNCFG && (!df->dyncfg.payload || !buffer_strlen(df->dyncfg.payload))) {
        fprintf(stderr, "\n  - DYNCFG job has no payload!");
        errors++;
    }
    else if(df->dyncfg.user_disabled && !df->dyncfg.saves) {
        fprintf(stderr, "\n  - DYNCFG disabled config has no saves!");
        errors++;
    }
    else if((c & (DYNCFG_CMD_ADD | DYNCFG_CMD_UPDATE)) && t->source && string_strcmp(df->current.source, t->source) != 0) {
        fprintf(stderr, "\n  - source does not match!");
        errors++;
    }
    else if((c & (DYNCFG_CMD_ADD | DYNCFG_CMD_UPDATE)) && df->current.source && !t->source) {
        fprintf(stderr, "\n  - there is a source but it shouldn't be any!");
        errors++;
    }
    else if(t->needs_save && df->dyncfg.saves <= t->last_saves) {
        fprintf(stderr, "\n  - should be saved, but it is not saved!");
        errors++;
    }
    else if(!t->needs_save && df->dyncfg.saves > t->last_saves) {
        fprintf(stderr, "\n  - should be not be saved, but it saved!");
        errors++;
    }

cleanup:
    if(errors) {
        fprintf(stderr, "\n  >>> FAILED\n\n");
        dyncfg_unittest_register_error(NULL, NULL);
        return false;
    }

    fprintf(stderr, " OK\n");
    return true;
}

static void dyncfg_unittest_reset(void) {
    TEST *t;
    dfe_start_read(dyncfg_unittest_data.nodes, t) {
        t->received = t->finished = false;
        t->needs_save = false;

        DYNCFG *df = dictionary_get(dyncfg_globals.nodes, t->id);
        if(!df) {
            nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG UNITTEST: cannot find id '%s'", t->id);
            dyncfg_unittest_register_error(NULL, NULL);
        }
        else
            t->last_saves = df->dyncfg.saves;
    }
    dfe_done(t);
}

void should_be_saved(TEST *t, DYNCFG_CMDS c) {
    DYNCFG *df;

    if(t->type == DYNCFG_TYPE_TEMPLATE) {
        df = dictionary_get(dyncfg_globals.nodes, t->id);
        t->current.enabled = !df->dyncfg.user_disabled;
    }

    t->needs_save =
        c == DYNCFG_CMD_UPDATE ||
        (t->current.enabled && c == DYNCFG_CMD_DISABLE) ||
        (!t->current.enabled && c == DYNCFG_CMD_ENABLE);
}

static int dyncfg_unittest_run(const char *cmd, BUFFER *wb, const char *payload, const char *source) {
    dyncfg_unittest_reset();

    CLEAN_CHAR_P *buf = strdupz(cmd);

    char *words[MAX_FUNCTION_PARAMETERS];    // an array of pointers for the words in this line
    size_t num_words = quoted_strings_splitter_whitespace(buf, words, MAX_FUNCTION_PARAMETERS);

    // const char *config = get_word(words, num_words, 0);
    const char *id = get_word(words, num_words, 1);
    char *action = get_word(words, num_words, 2);
    const char *add_name = get_word(words, num_words, 3);

    DYNCFG_CMDS c = dyncfg_cmds2id(action);

    TEST *t = dictionary_get(dyncfg_unittest_data.nodes, id);
    if(!t) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG UNITTEST: cannot find id '%s' from cmd: %s", id, cmd);
        dyncfg_unittest_register_error(NULL, NULL);
        return HTTP_RESP_NOT_FOUND;
    }

    if(t->type == DYNCFG_TYPE_TEMPLATE)
        t->received = t->finished = true;

    if(c == DYNCFG_CMD_DISABLE)
        t->expected.enabled = false;
    if(c == DYNCFG_CMD_ENABLE)
        t->expected.enabled = true;
    if(c == DYNCFG_CMD_UPDATE) {
        memset(&t->current.value, 0, sizeof(t->current.value));
        if(t->type == DYNCFG_TYPE_JOB) {
            // a successful update on a job flips ownership to DYNCFG, so the
            // node must advertise REMOVE -- we hardcode the expected change
            // here (rather than calling dyncfg_sanitize_cmds()) so a regression
            // in the SUT cannot mask itself by also breaking the oracle.
            t->cmds |= DYNCFG_CMD_REMOVE;
        }
    }

    if(c & (DYNCFG_CMD_UPDATE) || (c & (DYNCFG_CMD_DISABLE|DYNCFG_CMD_ENABLE) && t->type != DYNCFG_TYPE_TEMPLATE)) {
        freez((void *)t->source);
        t->source = strdupz(source);
    }

    buffer_flush(wb);

    CLEAN_BUFFER *pld = NULL;

    if(payload) {
        pld = buffer_create(1024, NULL);
        buffer_strcat(pld, payload);
    }

    should_be_saved(t, c);

    int rc = nrpc_call(&(struct nrpc_call_spec) {
        .owner = rrdhost_nrpc_owner(localhost),
        .result_wb = wb,
        .cmd = cmd,
        .source = source,
        .user_access = HTTP_ACCESS_ALL,
        .timeout_s = 10,
        .wait = true,
        .allow_restricted = false,
        .payload = pld,
    });
    if(!DYNCFG_RESP_SUCCESS(rc)) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG UNITTEST: failed to run: %s; returned code %d", cmd, rc);
        dyncfg_unittest_register_error(NULL, NULL);
    }

    dyncfg_unittest_check(t, c, cmd, true);

    if(rc == HTTP_RESP_OK && t->type == DYNCFG_TYPE_TEMPLATE) {
        if(c == DYNCFG_CMD_ADD) {
            size_t buf2_size = strlen(id) + strlen(add_name) + 2;
            CLEAN_CHAR_P *buf2 = mallocz(buf2_size);
            snprintfz(buf2, buf2_size, "%s:%s", id, add_name);
            TEST *tt = dictionary_get(dyncfg_unittest_data.nodes, buf2);
            if (!tt) {
                nd_log(NDLS_DAEMON, NDLP_ERR,
                       "DYNCFG UNITTEST: failed to find newly added id '%s' of command: %s",
                       id, cmd);
                dyncfg_unittest_register_error(NULL, NULL);
            }
            dyncfg_unittest_check(tt, c, cmd, true);
        }
        else {
            STRING *template = string_strdupz(t->id);
            DYNCFG *df;
            dfe_start_read(dyncfg_globals.nodes, df) {
                if(df->type == DYNCFG_TYPE_JOB && df->template == template) {
                    TEST *tt = dictionary_get(dyncfg_unittest_data.nodes, df_dfe.name);
                    if (!tt) {
                        nd_log(NDLS_DAEMON, NDLP_ERR,
                               "DYNCFG UNITTEST: failed to find id '%s' while running command: %s", df_dfe.name, cmd);
                        dyncfg_unittest_register_error(NULL, NULL);
                    }
                    else {
                        if(c == DYNCFG_CMD_DISABLE)
                            tt->expected.enabled = false;
                        if(c == DYNCFG_CMD_ENABLE)
                            tt->expected.enabled = true;
                        dyncfg_unittest_check(tt, c, cmd, true);
                    }
                }
            }
            dfe_done(df);
            string_freez(template);
        }
    }

    return rc;
}

static void dyncfg_unittest_cleanup_files(void) {
    CLEAN_CHAR_P *escaped_prefix = dyncfg_escape_id_for_filename("unittest:");
    char path[FILENAME_MAX];
    snprintfz(path, sizeof(path) - 1, "%s/%s", netdata_configured_varlib_dir, "config");

    DIR *dir = opendir(path);
    if (!dir) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG UNITTEST: cannot open directory '%s'", path);
        return;
    }

    struct dirent *entry;
    char filename[FILENAME_MAX + sizeof(entry->d_name)];
    while ((entry = readdir(dir)) != NULL) {
        if ((entry->d_type == DT_REG || entry->d_type == DT_LNK) &&
            (strstartswith(entry->d_name, "unittest:") || strstartswith(entry->d_name, escaped_prefix)) &&
            strendswith(entry->d_name, ".dyncfg")) {
            snprintf(filename, sizeof(filename), "%s/%s", path, entry->d_name);
            nd_log(NDLS_DAEMON, NDLP_INFO, "DYNCFG UNITTEST: deleting file '%s'", filename);
            unlink(filename);
        }
    }

    closedir(dir);
}

static TEST *dyncfg_unittest_add(TEST t) {
    dyncfg_unittest_reset();

    TEST *ret = dictionary_set(dyncfg_unittest_data.nodes, t.id, &t, sizeof(t));

    if(!dyncfg_add_low_level(&(struct dyncfg_add_spec) {
        .host = localhost,
        .id = t.id,
        .path = "/unittests",
        .status = DYNCFG_STATUS_RUNNING,
        .type = t.type,
        .source_type = t.source_type,
        .source = t.source,
        .cmds = t.cmds,
        .sync = t.sync,
        .view_access = HTTP_ACCESS_NONE,
        .edit_access = HTTP_ACCESS_NONE,
        .handler = dyncfg_unittest_execute_cb,
        .handler_data = ret,
    })) {
        dyncfg_unittest_register_error(t.id, "addition of job failed");
    }

    dyncfg_unittest_check(ret, DYNCFG_CMD_NONE, "plugin create", t.type != DYNCFG_TYPE_TEMPLATE);

    return ret;
}

void dyncfg_unittest_delete_cb(const DICTIONARY_ITEM *item __maybe_unused, void *value, void *data __maybe_unused) {
    TEST *v = value;
    freez((void *)v->id);
    freez((void *)v->source);
}

static void dyncfg_file_unittest_check(bool condition, const char *test) {
    if(condition)
        return;

    nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG FILE UNITTEST: failed test '%s'", test);
    dyncfg_unittest_register_error(NULL, NULL);
}

static bool dyncfg_file_unittest_write(const char *d_name, const void *data, size_t size) {
    char filename[PATH_MAX];
    snprintfz(filename, sizeof(filename), "%s/%s", dyncfg_globals.dir, d_name);

    FILE *fp = fopen(filename, "wb");
    if(!fp)
        return false;

    bool ok = fwrite(data, 1, size, fp) == size;
    if(fclose(fp) != 0)
        ok = false;
    if(!ok)
        unlink(filename);

    return ok;
}

static void dyncfg_file_unittest_unlink(const char *d_name) {
    char filename[PATH_MAX];
    snprintfz(filename, sizeof(filename), "%s/%s", dyncfg_globals.dir, d_name);
    unlink(filename);
}

static void dyncfg_file_unittest_remove(const char *id) {
    dictionary_del(dyncfg_globals.nodes, id);
    dictionary_garbage_collect(dyncfg_globals.nodes);
    dyncfg_file_delete(id);
}

static void dyncfg_file_unittest_load_text(const char *test, const char *d_name, const char *text) {
    if(!dyncfg_file_unittest_write(d_name, text, strlen(text))) {
        dyncfg_file_unittest_check(false, test);
        return;
    }

    dyncfg_file_load(d_name);
    dyncfg_file_unittest_unlink(d_name);
}

static void dyncfg_file_unittest(void) {
    static const unsigned char payload[] = { '{', '}', '\0', 'x' };

    const char *cleanup_id = "unittest:dyncfg-load:cleanup";
    CLEAN_CHAR_P *escaped_cleanup_id = dyncfg_escape_id_for_filename(cleanup_id);
    char cleanup_d_name[FILENAME_MAX];
    snprintfz(cleanup_d_name, sizeof(cleanup_d_name), "%s.dyncfg", escaped_cleanup_id);
    char cleanup_filename[PATH_MAX];
    snprintfz(cleanup_filename, sizeof(cleanup_filename), "%s/%s", dyncfg_globals.dir, cleanup_d_name);
    dyncfg_file_unittest_check(
        dyncfg_file_unittest_write(cleanup_d_name, "", 0), "canonical cleanup artifact write");
    dyncfg_unittest_cleanup_files();
    dyncfg_file_unittest_check(
        access(cleanup_filename, F_OK) != 0 && errno == ENOENT, "canonical cleanup artifact is removed");
    dyncfg_file_unittest_unlink(cleanup_d_name);

    const char *writer_id = "unittest:dyncfg-load:writer";

    DYNCFG saved = {
        .host_uuid = UUID_ZERO,
        .template = string_strdupz("unittest:dyncfg-load"),
        .path = string_strdupz("/unittests/dyncfg-load"),
        .cmds = DYNCFG_CMD_GET | DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_REMOVE,
        .type = DYNCFG_TYPE_JOB,
        .sync = true,
        .dyncfg = {
            .saves = 0,
            .user_disabled = true,
            .source_type = DYNCFG_SOURCE_TYPE_DYNCFG,
            .source = string_strdupz("dyncfg-file-unittest"),
            .payload = buffer_create(sizeof(payload), NULL),
            .created_ut = 1,
            .modified_ut = 2,
        },
    };
    buffer_memcat(saved.dyncfg.payload, payload, sizeof(payload));
    saved.dyncfg.payload->content_type = CT_APPLICATION_JSON;

    dyncfg_file_save(writer_id, &saved);
    CLEAN_CHAR_P *escaped_writer_id = dyncfg_escape_id_for_filename(writer_id);
    char writer_d_name[FILENAME_MAX];
    snprintfz(writer_d_name, sizeof(writer_d_name), "%s.dyncfg", escaped_writer_id);
    dyncfg_file_load(writer_d_name);

    DYNCFG *loaded = dictionary_get(dyncfg_globals.nodes, writer_id);
    dyncfg_file_unittest_check(loaded != NULL, "production writer artifact is accepted");
    if(loaded) {
        dyncfg_file_unittest_check(loaded->type == DYNCFG_TYPE_JOB, "writer type is preserved");
        dyncfg_file_unittest_check(loaded->dyncfg.saves == 1, "writer save count is preserved");
        dyncfg_file_unittest_check(loaded->dyncfg.user_disabled, "writer disabled state is preserved");
        dyncfg_file_unittest_check(
            loaded->dyncfg.payload && loaded->dyncfg.payload->content_type == CT_APPLICATION_JSON,
            "writer content type is preserved");
        dyncfg_file_unittest_check(
            loaded->dyncfg.payload && loaded->dyncfg.payload->len == sizeof(payload) &&
                memcmp(loaded->dyncfg.payload->buffer, payload, sizeof(payload)) == 0,
            "writer payload bytes are preserved");
    }
    dyncfg_file_unittest_remove(writer_id);
    dyncfg_cleanup(&saved);

    const char *minimal_id = "unittest:dyncfg-load:minimal";
    dyncfg_file_unittest_load_text(
        "minimal forward-compatible artifact write", "unittest-dyncfg-load-minimal.dyncfg",
        "version=99\nfuture_key=future value\nid=unittest:dyncfg-load:minimal\n");
    loaded = dictionary_get(dyncfg_globals.nodes, minimal_id);
    dyncfg_file_unittest_check(loaded != NULL, "unknown fields and newer versions are accepted");
    if(loaded) {
        dyncfg_file_unittest_check(loaded->type == DYNCFG_TYPE_SINGLE, "missing type keeps default");
        dyncfg_file_unittest_check(loaded->current.status == DYNCFG_STATUS_ORPHAN, "minimal file is orphaned");
        dyncfg_file_unittest_check(!loaded->dyncfg.payload, "missing payload remains absent");
    }
    dyncfg_file_unittest_remove(minimal_id);

    const char *malformed_id = "unittest:dyncfg-load:malformed-metadata";
    dyncfg_file_unittest_load_text(
        "malformed optional metadata write", "unittest-dyncfg-load-malformed-metadata.dyncfg",
        "id=unittest:dyncfg-load:malformed-metadata\n"
        "type=not-a-type\nsource_type=not-a-source\ncreated=not-a-number\nmodified=-\n"
        "sync=not-a-bool\nuser_disabled=not-a-bool\nsaves=not-a-number\ncmds=not-a-command\n");
    loaded = dictionary_get(dyncfg_globals.nodes, malformed_id);
    dyncfg_file_unittest_check(loaded != NULL, "malformed optional metadata retains compatibility defaults");
    if(loaded) {
        dyncfg_file_unittest_check(loaded->type == DYNCFG_TYPE_SINGLE, "unknown type defaults to single");
        dyncfg_file_unittest_check(
            loaded->dyncfg.source_type == DYNCFG_SOURCE_TYPE_INTERNAL,
            "unknown source type defaults to internal");
    }
    dyncfg_file_unittest_remove(malformed_id);

    const char *empty_payload_id = "unittest:dyncfg-load:empty-payload";
    dyncfg_file_unittest_load_text(
        "empty payload write", "unittest-dyncfg-load-empty-payload.dyncfg",
        "id=unittest:dyncfg-load:empty-payload\ncontent_type=application/json\ncontent_length=0\n---\n");
    loaded = dictionary_get(dyncfg_globals.nodes, empty_payload_id);
    dyncfg_file_unittest_check(
        loaded && loaded->dyncfg.payload && loaded->dyncfg.payload->len == 0,
        "empty payload section is accepted");
    dyncfg_file_unittest_remove(empty_payload_id);

    const char *mismatch_id = "unittest:dyncfg-load:length-mismatch";
    dyncfg_file_unittest_load_text(
        "advisory content length write", "unittest-dyncfg-load-length-mismatch.dyncfg",
        "id=unittest:dyncfg-load:length-mismatch\ncontent_type=application/json\ncontent_length=99\n---\nabc");
    loaded = dictionary_get(dyncfg_globals.nodes, mismatch_id);
    dyncfg_file_unittest_check(
        loaded && loaded->dyncfg.payload && loaded->dyncfg.payload->len == 3 &&
            memcmp(loaded->dyncfg.payload->buffer, "abc", 3) == 0,
        "declared length mismatch preserves complete remaining bytes");
    dyncfg_file_unittest_remove(mismatch_id);

    size_t entries_before = dictionary_entries(dyncfg_globals.nodes);
    dyncfg_file_unittest_load_text(
        "missing id write", "unittest-dyncfg-load-missing-id.dyncfg",
        "path=/unittests\nsource=cleanup-check\ncontent_type=application/json\ncontent_length=2\n---\n{}");
    dyncfg_file_unittest_check(
        dictionary_entries(dyncfg_globals.nodes) == entries_before, "missing id is not published");

    entries_before = dictionary_entries(dyncfg_globals.nodes);
    dyncfg_file_unittest_load_text(
        "empty id write", "unittest-dyncfg-load-empty-id.dyncfg", "id=\npath=/unittests\n");
    dyncfg_file_unittest_check(
        dictionary_entries(dyncfg_globals.nodes) == entries_before, "empty id is not published");

    const char *compatible_id = "unittest dyncfg load compatible";
    dyncfg_file_unittest_load_text(
        "historical id syntax write", "unittest-dyncfg-load-compatible-id.dyncfg",
        "id=unittest dyncfg load compatible\npath=/unittests\n");
    loaded = dictionary_get(dyncfg_globals.nodes, compatible_id);
    dyncfg_file_unittest_check(loaded != NULL, "historically accepted id syntax remains compatible");
    dyncfg_file_unittest_remove(compatible_id);

    CLEAN_BUFFER *read_buffer = buffer_create(8, NULL);
    FILE *short_fp = tmpfile();
    dyncfg_file_unittest_check(short_fp != NULL, "create short-read stream");
    if(short_fp) {
        dyncfg_file_unittest_check(
            fwrite("abc", 1, 3, short_fp) == 3 && fseek(short_fp, 0, SEEK_SET) == 0,
            "prepare short-read stream");

        bool ok = dyncfg_file_read_payload(short_fp, read_buffer, 5);
        dyncfg_file_unittest_check(!ok && read_buffer->len == 3, "short payload read is rejected");
        fclose(short_fp);
    }

#ifndef OS_WINDOWS
    int error_pipe[2] = { -1, -1 };
    bool error_pipe_ready =
        pipe(error_pipe) == 0 && sock_setnonblock(error_pipe[PIPE_READ], true) == 1;
    dyncfg_file_unittest_check(error_pipe_ready, "create nonblocking read-error stream");
    if(error_pipe_ready) {
        FILE *error_fp = fdopen(error_pipe[PIPE_READ], "r");
        dyncfg_file_unittest_check(error_fp != NULL, "open nonblocking read-error stream");
        if(error_fp) {
            bool ok = dyncfg_file_read_payload(error_fp, read_buffer, 1);
            dyncfg_file_unittest_check(
                !ok && read_buffer->len == 0 && ferror(error_fp), "payload stream error is rejected");
            fclose(error_fp);
            error_pipe[PIPE_READ] = -1;
        }
    }

    if(error_pipe[PIPE_READ] != -1)
        close(error_pipe[PIPE_READ]);
    if(error_pipe[PIPE_WRITE] != -1)
        close(error_pipe[PIPE_WRITE]);
#endif
}

// ----------------------------------------------------------------------------
// extra words after a command

static void dyncfg_status_unittest_check(bool condition, const char *id, const char *test) {
    if(condition)
        return;

    dyncfg_unittest_register_error(id, test);
}

static int dyncfg_unittest_remove_as(const char *id, HTTP_ACCESS access) {
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    char cmd[1024];
    snprintfz(cmd, sizeof(cmd), PLUGINSD_FUNCTION_CONFIG " %s remove", id);

    return nrpc_call(&(struct nrpc_call_spec) {
        .owner = rrdhost_nrpc_owner(localhost),
        .result_wb = wb,
        .cmd = cmd,
        .source = LINE_FILE_STR,
        .user_access = access,
        .timeout_s = 10,
        .wait = true,
        .allow_restricted = false,
    });
}

// A configuration loaded from a saved file has no registered owner yet. It carries the default access masks,
// so removing it needs the same access as editing a registered configuration that uses the defaults.
static void dyncfg_loaded_access_unittest(void) {
    const char *id = "unittest:dyncfg-load:access";

    DYNCFG saved = {
        .host_uuid = localhost->host_id,
        .template = string_strdupz("unittest:dyncfg-load"),
        .path = string_strdupz("/unittests/dyncfg-load"),
        .cmds = DYNCFG_CMD_GET | DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_REMOVE,
        .type = DYNCFG_TYPE_JOB,
        .sync = true,
        .dyncfg = {
            .source_type = DYNCFG_SOURCE_TYPE_DYNCFG,
            .source = string_strdupz("dyncfg-loaded-access-unittest"),
            .payload = buffer_create(0, NULL),
        },
    };
    buffer_strcat(saved.dyncfg.payload, "{}");
    saved.dyncfg.payload->content_type = CT_APPLICATION_JSON;
    dyncfg_file_save(id, &saved);
    dyncfg_cleanup(&saved);

    CLEAN_CHAR_P *escaped_id = dyncfg_escape_id_for_filename(id);
    char d_name[FILENAME_MAX];
    snprintfz(d_name, sizeof(d_name), "%s.dyncfg", escaped_id);
    char filename[PATH_MAX];
    snprintfz(filename, sizeof(filename), "%s/%s", dyncfg_globals.dir, d_name);

    dyncfg_status_unittest_check(access(filename, F_OK) == 0, id, "the job is saved");

    dyncfg_file_load(d_name);

    DYNCFG *loaded = dictionary_get(dyncfg_globals.nodes, id);
    dyncfg_status_unittest_check(loaded != NULL, id, "the saved job loads");
    if(!loaded) {
        unlink(filename);
        return;
    }

    dyncfg_status_unittest_check(
        loaded->view_access == DYNCFG_DEFAULT_VIEW_ACCESS, id, "a loaded job has the default view access");
    dyncfg_status_unittest_check(
        loaded->edit_access == DYNCFG_DEFAULT_EDIT_ACCESS, id, "a loaded job has the default edit access");

    int rc = dyncfg_unittest_remove_as(id, HTTP_ACCESS_ANONYMOUS_DATA);
    dyncfg_status_unittest_check(
        rc == HTTP_RESP_FORBIDDEN, id, "removing a loaded job without edit access is refused with 403");
    dyncfg_status_unittest_check(
        dictionary_get(dyncfg_globals.nodes, id) != NULL && access(filename, F_OK) == 0, id,
        "a refused remove keeps the loaded job and its file");

    rc = dyncfg_unittest_remove_as(id, HTTP_ACCESS_ANONYMOUS_DATA | DYNCFG_DEFAULT_EDIT_ACCESS);
    dyncfg_status_unittest_check(rc == HTTP_RESP_OK, id, "removing a loaded job with the default edit access succeeds");
    dyncfg_status_unittest_check(
        dictionary_get(dyncfg_globals.nodes, id) == NULL && access(filename, F_OK) != 0 && errno == ENOENT, id,
        "a successful remove deletes the loaded job and its file");

    // leave nothing behind when a check above failed
    dyncfg_file_unittest_remove(id);
}

// An MCP caller that may view a node but not edit it cannot change it through the metadata call, which appends
// " info" to the caller's function. And a command never carries words beyond its grammar:
// "config <id> disable info" is refused, not run as a disable.
static void dyncfg_command_words_unittest(void) {
    const char *id = "unittest:sync:single1";
    DYNCFG *df = dictionary_get(dyncfg_globals.nodes, id);
    dyncfg_status_unittest_check(df != NULL, id, "the node is registered");
    if(!df)
        return;

    dyncfg_status_unittest_check(!df->dyncfg.user_disabled, id, "the node starts enabled");

    // MCP does not expose dynamic configuration: every "config" command is refused, whatever
    // the caller's access, and the plugin is never called
    struct {
        HTTP_ACCESS access;
        const char *function;
        const char *expected_error;
    } mcp_cases[] = {
        // a caller that may view the node but not edit it
        { HTTP_ACCESS_SIGNED_ID | HTTP_ACCESS_SAME_SPACE | HTTP_ACCESS_ANONYMOUS_DATA | HTTP_ACCESS_VIEW_AGENT_CONFIG,
          PLUGINSD_FUNCTION_CONFIG " unittest:sync:single1 disable", NULL },
        { HTTP_ACCESS_ALL, PLUGINSD_FUNCTION_CONFIG " unittest:sync:single1 get", "Dynamic configuration is not available through MCP" },
        { HTTP_ACCESS_ALL, PLUGINSD_FUNCTION_CONFIG " unittest:sync:single1 disable", "Dynamic configuration is not available through MCP" },
        { HTTP_ACCESS_ALL, "  " PLUGINSD_FUNCTION_CONFIG "   unittest:sync:single1 disable", "Dynamic configuration is not available through MCP" },
        { HTTP_ACCESS_ALL, PLUGINSD_FUNCTION_CONFIG " tree '/' ''", "Dynamic configuration is not available through MCP" },
    };

    mcp_functions_registry_init();
    for(size_t i = 0; i < _countof(mcp_cases); i++) {
        MCP_CLIENT *mcpc = mcp_create_client(MCP_TRANSPORT_HTTP, NULL);
        USER_AUTH auth;
        memset(&auth, 0, sizeof(auth));
        auth.access = mcp_cases[i].access;
        mcpc->user_auth = &auth;

        struct json_object *params = json_object_new_object();
        json_object_object_add(params, "node", json_object_new_string(rrdhost_hostname(localhost)));
        json_object_object_add(params, "function", json_object_new_string(mcp_cases[i].function));

        size_t calls = __atomic_load_n(&dyncfg_unittest_plugin_calls, __ATOMIC_RELAXED);
        MCP_RETURN_CODE mcp_rc = mcp_tool_execute_function_execute(mcpc, params, 0);
        const char *error = buffer_tostring(mcpc->error);

        char msg[1024];
        snprintfz(msg, sizeof(msg), "MCP '%s' with access " HTTP_ACCESS_FORMAT " is refused without reaching the plugin (rc %d, error '%s')",
                  mcp_cases[i].function, (HTTP_ACCESS_FORMAT_CAST)mcp_cases[i].access, (int)mcp_rc, error);
        dyncfg_status_unittest_check(
            mcp_rc != MCP_RC_OK &&
            (!mcp_cases[i].expected_error || strstr(error, mcp_cases[i].expected_error)) &&
            __atomic_load_n(&dyncfg_unittest_plugin_calls, __ATOMIC_RELAXED) == calls && !df->dyncfg.user_disabled,
            id, msg);

        json_object_put(params);
        mcp_free_client(mcpc);
    }
    mcp_functions_registry_cleanup();

    const char *cmds[] = {
        PLUGINSD_FUNCTION_CONFIG " unittest:sync:single1 disable info",
        PLUGINSD_FUNCTION_CONFIG " unittest:sync:single1 enable info",
        PLUGINSD_FUNCTION_CONFIG " unittest:sync:single1 get info",
        PLUGINSD_FUNCTION_CONFIG " unittest:sync:single1 disable now please",
        PLUGINSD_FUNCTION_CONFIG " unittest:none:such remove info", // served by the host's catch-all config method
    };

    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    for(size_t i = 0; i < _countof(cmds); i++) {
        size_t calls = __atomic_load_n(&dyncfg_unittest_plugin_calls, __ATOMIC_RELAXED);
        buffer_flush(wb);
        int rc = nrpc_call(&(struct nrpc_call_spec) {
            .owner = rrdhost_nrpc_owner(localhost),
            .result_wb = wb,
            .cmd = cmds[i],
            .source = LINE_FILE_STR,
            .user_access = HTTP_ACCESS_ALL,
            .timeout_s = 10,
            .wait = true,
            .allow_restricted = false,
        });

        char msg[1024];
        snprintfz(msg, sizeof(msg), "'%s' is refused with 400 (got %d) without reaching the plugin", cmds[i], rc);
        dyncfg_status_unittest_check(
            rc == HTTP_RESP_BAD_REQUEST && __atomic_load_n(&dyncfg_unittest_plugin_calls, __ATOMIC_RELAXED) == calls,
            id, msg);
    }
    dyncfg_status_unittest_check(!df->dyncfg.user_disabled, id, "commands with extra words leave the node enabled");
}

// ----------------------------------------------------------------------------
// a failed save must not damage the saved record

static char *dyncfg_save_unittest_read(const char *d_name) {
    char filename[PATH_MAX];
    snprintfz(filename, sizeof(filename), "%s/%s", dyncfg_globals.dir, d_name);
    FILE *fp = fopen(filename, "rb");
    if(!fp)
        return NULL;
    char *text = callocz(1, 4096);
    size_t len = fread(text, 1, 4095, fp);
    text[len] = '\0';
    fclose(fp);
    return text;
}

static bool dyncfg_save_unittest_matches(const char *d_name, const char *expected) {
    CLEAN_CHAR_P *text = dyncfg_save_unittest_read(d_name);
    return text && expected && !strcmp(text, expected);
}

static bool dyncfg_save_unittest_exists(const char *d_name) {
    char filename[PATH_MAX];
    struct stat st;
    snprintfz(filename, sizeof(filename), "%s/%s", dyncfg_globals.dir, d_name);
    return lstat(filename, &st) == 0;
}

static size_t dyncfg_save_unittest_temporary_files(void) {
    size_t count = 0;
    DIR *dir = opendir(dyncfg_globals.dir);
    if(!dir)
        return SIZE_MAX;
    struct dirent *entry;
    while((entry = readdir(dir)))
        count += strstartswith(entry->d_name, ".dyncfg-");
    closedir(dir);
    return count;
}

// dyncfg_file_save() returns nothing, but it counts only the successful saves.
static bool dyncfg_save_unittest_saved(const char *id, DYNCFG *df) {
    uint32_t saves = df->dyncfg.saves;
    dyncfg_file_save(id, df);
    return df->dyncfg.saves == saves + 1;
}

static bool dyncfg_save_unittest_payload(const char *id, DYNCFG *df, const char *payload) {
    buffer_flush(df->dyncfg.payload);
    buffer_strcat(df->dyncfg.payload, payload);
    return dyncfg_save_unittest_saved(id, df);
}

// Restart: the record must still load, with the payload last saved.
static bool dyncfg_save_unittest_reloads(const char *id, const char *payload) {
    CLEAN_CHAR_P *escaped_id = dyncfg_escape_id_for_filename(id);
    char d_name[FILENAME_MAX];
    snprintfz(d_name, sizeof(d_name), "%s.dyncfg", escaped_id);
    dyncfg_file_load(d_name);
    DYNCFG *loaded = dictionary_get(dyncfg_globals.nodes, id);
    bool ok = loaded && loaded->dyncfg.payload &&
              !strcmp(buffer_tostring(loaded->dyncfg.payload), payload);
    dictionary_del(dyncfg_globals.nodes, id);
    dictionary_garbage_collect(dyncfg_globals.nodes);
    return ok;
}

#ifndef OS_WINDOWS
// The file size limit fails the write in the middle, like a full disk. It is
// high enough for the log of this process.
static bool dyncfg_save_unittest_too_big(const char *id, DYNCFG *df) {
    const size_t limit = 8 * 1024 * 1024;
    struct rlimit old, low;
    if(getrlimit(RLIMIT_FSIZE, &old) != 0)
        return false;
    low = old;
    low.rlim_cur = limit;
    void (*handler)(int) = signal(SIGXFSZ, SIG_IGN);
    bool limited = setrlimit(RLIMIT_FSIZE, &low) == 0;

    buffer_flush(df->dyncfg.payload);
    buffer_need_bytes(df->dyncfg.payload, limit + 1);
    memset(df->dyncfg.payload->buffer, 'x', limit);
    df->dyncfg.payload->buffer[limit] = '\0';
    df->dyncfg.payload->len = limit;
    usec_t created_ut = df->dyncfg.created_ut, modified_ut = df->dyncfg.modified_ut;
    bool failed = limited && !dyncfg_save_unittest_saved(id, df) &&
                  df->dyncfg.created_ut == created_ut && df->dyncfg.modified_ut == modified_ut;

    setrlimit(RLIMIT_FSIZE, &old);
    signal(SIGXFSZ, handler);
    return failed;
}
#endif

static void dyncfg_save_unittest(void) {
    const char *id = "unittest:save";
    const char *name = "unittest%3Asave.dyncfg";
    char path[PATH_MAX];
    snprintfz(path, sizeof(path), "%s/%s", dyncfg_globals.dir, name);

    DYNCFG df = {
        .path = string_strdupz("/unittests"),
        .cmds = DYNCFG_CMD_GET | DYNCFG_CMD_UPDATE,
        .type = DYNCFG_TYPE_SINGLE,
        .dyncfg = {
            .source_type = DYNCFG_SOURCE_TYPE_DYNCFG,
            .source = string_strdupz("save-unittest"),
            .payload = buffer_create(0, NULL),
        },
    };
    df.dyncfg.payload->content_type = CT_APPLICATION_JSON;

    dyncfg_file_unittest_check(dyncfg_save_unittest_payload(id, &df, "{\"v\":1}") && df.dyncfg.saves == 1 &&
                               dyncfg_save_unittest_reloads(id, "{\"v\":1}"), "create a record");
    dyncfg_file_unittest_check(dyncfg_save_unittest_payload(id, &df, "{\"v\":22}") && df.dyncfg.saves == 2 &&
                               dyncfg_save_unittest_reloads(id, "{\"v\":22}"), "replace with a longer record");
    dyncfg_file_unittest_check(dyncfg_save_unittest_payload(id, &df, "{}") &&
                               dyncfg_save_unittest_reloads(id, "{}"), "replace with a shorter record");

#ifndef OS_WINDOWS
    struct stat st;
    dyncfg_file_unittest_check(chmod(path, 0604) == 0 && dyncfg_save_unittest_payload(id, &df, "{\"v\":3}") &&
                               stat(path, &st) == 0 && (st.st_mode & 07777) == 0604,
                               "replacement keeps the permissions");

    CLEAN_CHAR_P *before = dyncfg_save_unittest_read(name);
    dyncfg_file_unittest_check(dyncfg_save_unittest_too_big(id, &df), "replacement fails in the middle");
    CLEAN_CHAR_P *after = dyncfg_save_unittest_read(name);
    dyncfg_file_unittest_check(before && after && !strcmp(before, after), "failed replacement keeps the record");
    dyncfg_file_unittest_check(dyncfg_save_unittest_reloads(id, "{\"v\":3}"), "record reloads after a failed replacement");
    dyncfg_file_unittest_check(dyncfg_save_unittest_temporary_files() == 0, "failed replacement cleans up");

    // root ignores these permissions
    if(geteuid() != 0) {
        dyncfg_file_unittest_check(chmod(path, 0400) == 0 && !dyncfg_save_unittest_payload(id, &df, "{\"v\":4}") &&
                                   dyncfg_save_unittest_matches(name, before), "read-only record is not replaced");
        dyncfg_file_unittest_check(chmod(path, 0600) == 0 && chmod(dyncfg_globals.dir, 0500) == 0 &&
                                   !dyncfg_save_unittest_payload(id, &df, "{\"v\":4}") &&
                                   dyncfg_save_unittest_matches(name, before),
                                   "failure to create the temporary file keeps the record");
        dyncfg_file_unittest_check(chmod(dyncfg_globals.dir, 0700) == 0, "restore directory access");
    }

    // removed by hand
    dyncfg_file_unittest_check(unlink(path) == 0 && dyncfg_save_unittest_too_big(id, &df) &&
                               !dyncfg_save_unittest_exists(name), "failed recreation leaves no file");
    dyncfg_file_unittest_check(dyncfg_save_unittest_payload(id, &df, "{\"v\":5}") &&
                               dyncfg_save_unittest_reloads(id, "{\"v\":5}"), "recreate a removed record");

    // the record is a symlink
    const char *target = "unittest-save-target";
    char target_path[PATH_MAX];
    snprintfz(target_path, sizeof(target_path), "%s/%s", dyncfg_globals.dir, target);
    dyncfg_file_unittest_check(rename(path, target_path) == 0 && symlink(target, path) == 0, "symlink fixture");
    dyncfg_file_unittest_check(dyncfg_save_unittest_reloads(id, "{\"v\":5}") &&
                               dyncfg_save_unittest_payload(id, &df, "{\"v\":6}") &&
                               lstat(path, &st) == 0 && S_ISLNK(st.st_mode) &&
                               lstat(target_path, &st) == 0 && S_ISREG(st.st_mode) &&
                               dyncfg_save_unittest_reloads(id, "{\"v\":6}"), "replacement updates the symlink target");
    dyncfg_file_unittest_check(dyncfg_save_unittest_too_big(id, &df) && lstat(path, &st) == 0 &&
                               S_ISLNK(st.st_mode) && dyncfg_save_unittest_reloads(id, "{\"v\":6}"),
                               "failed replacement keeps the symlink target");
    unlink(target_path);
    unlink(path);

    dyncfg_file_unittest_check(dyncfg_save_unittest_too_big(id, &df) && !dyncfg_save_unittest_exists(name),
                               "failed creation leaves nothing");
    dyncfg_file_unittest_check(dyncfg_save_unittest_payload(id, &df, "{\"v\":7}") &&
                               dyncfg_save_unittest_reloads(id, "{\"v\":7}"), "creation works after a failure");
#endif
    dyncfg_file_delete(id);

    // the escaped name takes all of NAME_MAX (255)
    char long_id[sizeof("unittest:") + 237];
    memset(long_id, 'x', sizeof(long_id));
    memcpy(long_id, "unittest:", sizeof("unittest:") - 1);
    long_id[sizeof(long_id) - 1] = '\0';
    CLEAN_CHAR_P *escaped = dyncfg_escape_id_for_filename(long_id);
    dyncfg_file_unittest_check(strlen(escaped) + strlen(".dyncfg") == 255 &&
                               dyncfg_save_unittest_payload(long_id, &df, "{\"v\":8}") &&
                               dyncfg_save_unittest_payload(long_id, &df, "{\"v\":9}") &&
                               dyncfg_save_unittest_reloads(long_id, "{\"v\":9}"), "replace a record with the longest name");
    dyncfg_file_delete(long_id);

    dyncfg_file_unittest_check(dyncfg_save_unittest_temporary_files() == 0, "no temporary files are left");
    dyncfg_cleanup(&df);
}

// ----------------------------------------------------------------------------
// health alerts that the user disabled

#define HEALTH_TEST_ID "health:alert:prototype"
#define HEALTH_TEST_JOB HEALTH_TEST_ID ":unittest-disabled"

static const char *health_test_rules(char *dst, size_t size, bool enabled) {
    snprintfz(dst, size,
              "{\"format_version\":1,\"rules\":[{\"enabled\":%s,\"type\":\"instance\",\"config\":{"
              "\"match\":{\"on\":\"chart\",\"host_labels\":\"*\",\"instance_labels\":\"*\"},"
              "\"value\":{\"update_every\":1,\"calculation\":\"1\",\"database_lookup\":{\"after\":0,\"before\":0,"
              "\"time_group\":\"average\",\"time_group_condition\":\"equal\",\"time_group_value\":0,"
              "\"dims_group\":\"sum\",\"data_source\":\"samples\",\"options\":[],\"dimensions\":\"*\"}}}}]}",
              enabled ? "true" : "false");
    return dst;
}

static int health_test_request(const char *cmd, const char *text) {
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = NULL;
    if(text) {
        payload = buffer_create(0, NULL);
        buffer_strcat(payload, text);
        payload->content_type = CT_APPLICATION_JSON;
    }
    return nrpc_call(&(struct nrpc_call_spec) {
        .owner = rrdhost_nrpc_owner(localhost),
        .result_wb = wb,
        .cmd = cmd,
        .payload = payload,
        .source = LINE_FILE_STR,
        .user_access = HTTP_ACCESS_ALL,
        .timeout_s = 10,
        .wait = true,
        .allow_restricted = false,
    });
}

// The real health handler: an edit does not enable an alert that the user disabled.
static void dyncfg_health_disabled_unittest(void) {
    enum { NO_RULES, RULES_OFF, RULES_ON };
    const char *add = "config " HEALTH_TEST_ID " add unittest-disabled";
    const char *update = "config " HEALTH_TEST_JOB " update";
    const char *enable = "config " HEALTH_TEST_JOB " enable";
    const char *disable = "config " HEALTH_TEST_JOB " disable";
    const char *remove = "config " HEALTH_TEST_JOB " remove";
    const char *template_enable = "config " HEALTH_TEST_ID " enable";
    const char *template_disable = "config " HEALTH_TEST_ID " disable";
    const struct { const char *cmd; int rules, code; bool enabled, user_disabled; const char *test; } steps[] = {
        { add,              RULES_ON,  DYNCFG_RESP_ACCEPTED,          true,  false, "Add starts the alert" },
        { update,           RULES_OFF, DYNCFG_RESP_ACCEPTED_DISABLED, false, false, "Update turns all rules off" },
        { update,           RULES_ON,  DYNCFG_RESP_ACCEPTED,          true,  false, "Update turns a rule on again" },
        { disable,          NO_RULES,  HTTP_RESP_OK,                  false, true,  "Disable stops the alert" },
        { update,           RULES_ON,  DYNCFG_RESP_ACCEPTED_DISABLED, false, true,  "Update keeps a disabled alert off" },
        { update,           RULES_OFF, DYNCFG_RESP_ACCEPTED_DISABLED, false, true,  "Update turns the rules of a disabled alert off" },
        { update,           RULES_ON,  DYNCFG_RESP_ACCEPTED_DISABLED, false, true,  "Update turns the rules of a disabled alert on" },
        { enable,           NO_RULES,  DYNCFG_RESP_ACCEPTED,          true,  false, "Enable starts the updated alert" },
        { template_disable, NO_RULES,  HTTP_RESP_OK,                  false, false, "the template stops the alert" },
        { update,           RULES_ON,  DYNCFG_RESP_ACCEPTED_DISABLED, false, false, "Update keeps an alert of a disabled template off" },
        { template_enable,  NO_RULES,  HTTP_RESP_OK,                  true,  false, "the template starts the alert" },
    };

    bool initialized_prototypes = !health_globals.prototypes.dict;
    if(initialized_prototypes)
        health_init_prototypes();
    health_dyncfg_register_all_prototypes();

    char rules[1024];
    for(size_t i = 0; i < _countof(steps); i++) {
        const char *payload = steps[i].rules == NO_RULES ? NULL :
            health_test_rules(rules, sizeof(rules), steps[i].rules == RULES_ON);
        int code = health_test_request(steps[i].cmd, payload);

        const RRD_ALERT_PROTOTYPE *ap = dictionary_get(health_globals.prototypes.dict, "unittest-disabled");
        const DYNCFG *df = dictionary_get(dyncfg_globals.nodes, HEALTH_TEST_JOB);
        char msg[256];
        snprintfz(msg, sizeof(msg), "%s (code %d, alert %s)", steps[i].test, code,
                  !ap ? "missing" : ap->_internal.enabled ? "enabled" : "disabled");
        dyncfg_status_unittest_check(code == steps[i].code && ap && ap->_internal.enabled == steps[i].enabled &&
                                     df && df->dyncfg.user_disabled == steps[i].user_disabled &&
                                     (df->current.status != DYNCFG_STATUS_DISABLED) == steps[i].enabled,
                                     steps[i].cmd, msg);
    }

    // Add under a disabled template
    health_test_request(remove, NULL);
    health_test_request(template_disable, NULL);
    int code = health_test_request(add, health_test_rules(rules, sizeof(rules), true));
    const RRD_ALERT_PROTOTYPE *ap = dictionary_get(health_globals.prototypes.dict, "unittest-disabled");
    dyncfg_status_unittest_check(code == DYNCFG_RESP_ACCEPTED_DISABLED && ap && !ap->_internal.enabled, add,
                                 "Add keeps an alert of a disabled template off");
    health_test_request(template_enable, NULL);
    dyncfg_status_unittest_check(ap && ap->_internal.enabled, template_enable, "the template starts the added alert");
    health_test_request(remove, NULL);

    health_dyncfg_unregister_all_prototypes();
    if(initialized_prototypes) {
        dictionary_destroy(health_globals.prototypes.dict);
        health_globals.prototypes.dict = NULL;
    }
    dyncfg_file_unittest_remove(HEALTH_TEST_ID);
}

int dyncfg_unittest(void) {
    dyncfg_unittest_data.nodes = dictionary_create(DICT_OPTION_NONE);
    dictionary_register_delete_callback(dyncfg_unittest_data.nodes, dyncfg_unittest_delete_cb, NULL);

    dyncfg_unittest_cleanup_files();
    nrpc_inflight_calls_create();
    dyncfg_init(false);
    dyncfg_file_unittest();

    // ------------------------------------------------------------------------
    // create the thread for testing async communication

    ND_THREAD *thread = nd_thread_create("unittest", NETDATA_THREAD_OPTION_DEFAULT, dyncfg_unittest_thread_action, NULL);

    // ------------------------------------------------------------------------
    // single

    TEST *single1 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:sync:single1"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_SINGLE,
        .cmds = DYNCFG_CMD_GET | DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_INTERNAL,
        .sync = true,
        .current = {
            .enabled = true,
        },
        .expected = {
            .enabled = true,
        }
    }); (void)single1;

    TEST *single2 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:async:single2"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_SINGLE,
        .cmds = DYNCFG_CMD_GET | DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_INTERNAL,
        .sync = false,
        .current = {
            .enabled = true,
        },
        .expected = {
            .enabled = true,
        }
    }); (void)single2;

    // ------------------------------------------------------------------------
    // template

    TEST *template1 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:sync:template1"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_TEMPLATE,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_ADD | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_INTERNAL,
        .sync = true,
    }); (void)template1;

    TEST *template2 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:async:template2"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_TEMPLATE,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_ADD | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_INTERNAL,
        .sync = false,
    }); (void)template2;

    // ------------------------------------------------------------------------
    // job

    TEST *user1 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:sync:template1:user1"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_JOB,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_USER,
        .sync = true,
        .current = {
            .enabled = true,
        },
        .expected = {
            .enabled = true,
        }
    }); (void)user1;

    TEST *user2 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:async:template2:user2"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_JOB,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_USER,
        .sync = false,
        .expected = {
            .enabled = true,
        }
    }); (void)user2;

    // ------------------------------------------------------------------------

    int rc; (void)rc;
    BUFFER *wb = buffer_create(0, NULL);

    // ------------------------------------------------------------------------
    // dynamic job

    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1 add dyn1", wb, "{\"double\":3.14,\"boolean\":true}", LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1 add dyn2", wb, "{\"double\":3.14,\"boolean\":true}", LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2 add dyn3", wb, "{\"double\":3.14,\"boolean\":true}", LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2 add dyn4", wb, "{\"double\":3.14,\"boolean\":true}", LINE_FILE_STR);

    // ------------------------------------------------------------------------
    // updating an existing user/stock-style job makes it dyncfg-owned and removable

    user1->expected.value.dbl = 3.14;
    user1->expected.value.bln = true;
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1:user1 update", wb, "{\"double\":3.14,\"boolean\":true}", LINE_FILE_STR);

    // direct, helper-free assertion that the production node really exposes
    // REMOVE after the ownership flip -- catches regressions in dyncfg_sanitize_cmds()
    // or the intercept-on-successful-update path independently of the harness oracle.
    {
        DYNCFG *df = dictionary_get(dyncfg_globals.nodes, user1->id);
        if(!df)
            dyncfg_unittest_register_error(user1->id, "node missing after update");
        else {
            if(df->current.source_type != DYNCFG_SOURCE_TYPE_DYNCFG)
                dyncfg_unittest_register_error(user1->id, "after update, current.source_type should be DYNCFG");
            if(!(df->cmds & DYNCFG_CMD_REMOVE))
                dyncfg_unittest_register_error(user1->id, "after update flipping ownership to DYNCFG, cmds must include REMOVE");
        }
    }

    // ------------------------------------------------------------------------
    // saving of user_disabled

    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:single1 disable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:single2 disable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1:user1 disable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2:user2 disable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1:dyn1 disable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1:dyn2 disable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2:dyn3 disable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2:dyn4 disable", wb, NULL, LINE_FILE_STR);

    // ------------------------------------------------------------------------
    // enabling

    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:single1 enable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:single2 enable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1:user1 enable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2:user2 enable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1:dyn1 enable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1:dyn2 enable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2:dyn3 enable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2:dyn4 enable", wb, NULL, LINE_FILE_STR);

    // ------------------------------------------------------------------------
    // extra words after a command

    dyncfg_command_words_unittest();

    // ------------------------------------------------------------------------
    // access masks of configurations loaded from disk

    dyncfg_loaded_access_unittest();
    dyncfg_save_unittest();

    // ------------------------------------------------------------------------
    // updating a disabled alert

    dyncfg_health_disabled_unittest();

    // ------------------------------------------------------------------------
    // disabling template

    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1 disable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2 disable", wb, NULL, LINE_FILE_STR);

    // ------------------------------------------------------------------------
    // enabling template

    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1 enable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2 enable", wb, NULL, LINE_FILE_STR);

    // ------------------------------------------------------------------------
    // adding job on disabled template

    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1 disable", wb, NULL, LINE_FILE_STR);
    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2 disable", wb, NULL, LINE_FILE_STR);

    TEST *user3 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:sync:template1:user3"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_JOB,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_USER,
        .sync = true,
        .expected = {
            .enabled = false,
        }
    }); (void)user3;

    TEST *user4 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:async:template2:user4"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_JOB,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_USER,
        .sync = false,
        .expected = {
            .enabled = false,
        }
    }); (void)user4;

    TEST *user5 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:sync:template1:user5"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_JOB,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_USER,
        .sync = true,
        .expected = {
            .enabled = false,
        }
    }); (void)user5;

    TEST *user6 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:async:template2:user6"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_JOB,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_USER,
        .sync = false,
        .expected = {
            .enabled = false,
        }
    }); (void)user6;

//    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1:user5 disable", wb, NULL, LINE_FILE_STR);
//    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2:user6 disable", wb, NULL, LINE_FILE_STR);

//    // ------------------------------------------------------------------------
//    // enable template with disabled jobs
//
//    user3->expected.enabled = true;
//    user5->expected.enabled = false;
//    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:sync:template1 enable", wb, NULL, LINE_FILE_STR);
//
//    user4->expected.enabled = true;
//    user6->expected.enabled = false;
//    dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " unittest:async:template2 enable", wb, NULL, LINE_FILE_STR);


//    // ------------------------------------------------------------------------
//
//    rc = dyncfg_unittest_run(PLUGINSD_FUNCTION_CONFIG " tree", wb, NULL);
//    if(rc == HTTP_RESP_OK)
//        fprintf(stderr, "%s\n", buffer_tostring(wb));

    nd_thread_signal_cancel(thread);
    nd_thread_join(thread);
    dyncfg_unittest_cleanup_files();
    dictionary_destroy(dyncfg_unittest_data.nodes);
    buffer_free(wb);
    return __atomic_load_n(&dyncfg_unittest_data.errors, __ATOMIC_RELAXED) > 0 ? 1 : 0;
}

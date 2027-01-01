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
    DYNCFG_STATUS status;           // the status the plugin registers it with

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
    const char *path = dyncfg_globals.dir;

    DIR *dir = opendir(path);
    if (!dir) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "DYNCFG UNITTEST: cannot open directory '%s'", path);
        return;
    }

    struct dirent *entry;
    char filename[FILENAME_MAX + sizeof(entry->d_name)];
    while ((entry = readdir(dir)) != NULL) {
        if ((strstartswith(entry->d_name, "unittest:") || strstartswith(entry->d_name, escaped_prefix)) &&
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
        .status = t.status,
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

static bool dyncfg_file_delete(const char *id) {
    struct dyncfg_file_edit *edit = dyncfg_file_prepare_delete(id);
    return edit && dyncfg_file_commit(edit, NULL);
}

static void dyncfg_file_unittest_remove(const char *id) {
    dictionary_del(dyncfg_globals.nodes, id);
    dictionary_garbage_collect(dyncfg_globals.nodes);
    dyncfg_file_delete(id);
}

static void dyncfg_file_unittest_reload(void) {
    dyncfg_files_shutdown();
    dyncfg_load_all();
}

static void dyncfg_file_unittest_load_text(const char *test, const char *d_name, const char *text) {
    if(!dyncfg_file_unittest_write(d_name, text, strlen(text))) {
        dyncfg_file_unittest_check(false, test);
        return;
    }

    dyncfg_file_unittest_reload();
    dyncfg_file_unittest_unlink(d_name);
}

static bool dyncfg_file_unittest_matches(const char *name, const char *expected) {
    char filename[PATH_MAX];
    snprintfz(filename, sizeof(filename), "%s/%s", dyncfg_globals.dir, name);
    FILE *fp = fopen(filename, "rb");
    if(!fp)
        return false;
    size_t len = strlen(expected);
    CLEAN_CHAR_P *data = mallocz(len + 1);
    bool match = fread(data, 1, len + 1, fp) == len && !ferror(fp) && !memcmp(data, expected, len);
    fclose(fp);
    return match;
}

static void dyncfg_saved_state_unittest(void) {
    const char *id = "unittest:state";
    const char *name = "unittest%3Astate.dyncfg";
    const char *alias = "unittest%3Aother.dyncfg";
    const char *other = "unittest:other";
    const char *flags = "id=unittest:state\nuser_disabled=true\nsource_type=internal\n";
    const char *replacement = "id=unittest:state\nuser_disabled=false\nsource_type=dyncfg\n"
                              "content_type=application/json\ncontent_length=2\n---\n{}";
    const struct {
        const char *description;
        const char *fields;
        bool unsafe;
        bool invalid_payload;
    } cases[] = {
        { "valid flag-only record", "user_disabled=true\nsource_type=internal\nfuture=value\n", false, false },
        { "flag-only with no override", "user_disabled=true\nsource_type=none\n", false, false },
        { "missing disabled flag", "source_type=internal\n", true, false },
        { "malformed disabled flag", "user_disabled=1\n", true, false },
        { "duplicated disabled flag", "user_disabled=true\nuser_disabled=false\n", true, false },
        { "conflicting template", "type=job\ntemplate=wrong\nuser_disabled=true\n", true, false },
        { "missing replacement", "user_disabled=true\nsource_type=dyncfg\n", false, true },
        { "missing separator", "user_disabled=true\ncontent_length=2\n", false, true },
        { "empty replacement", "user_disabled=true\nsource_type=dyncfg\ncontent_type=application/json\n"
                               "content_length=0\n---\n", false, true },
        { "mismatched length", "user_disabled=true\nsource_type=dyncfg\ncontent_type=application/json\n"
                               "content_length=3\n---\n{}", false, true },
        { "malformed length", "user_disabled=true\nsource_type=dyncfg\ncontent_type=application/json\n"
                              "content_length=2junk\n---\n{}", false, true },
        { "ambiguous source", "user_disabled=true\nsource_type=dyncfg\nsource_type=internal\n", true, false },
    };

    for(size_t i = 0; i < _countof(cases); i++) {
        char text[512];
        snprintfz(text, sizeof(text), "id=%s\n%s", id, cases[i].fields);
        dyncfg_file_unittest_check(dyncfg_file_unittest_write(name, text, strlen(text)), cases[i].description);
        dyncfg_file_unittest_reload();
        DYNCFG *loaded = dictionary_get(dyncfg_globals.nodes, id);
        dyncfg_file_unittest_check(loaded && dyncfg_file_present(id) && !dyncfg_file_present(other) &&
                                   dyncfg_file_unsafe(id) == cases[i].unsafe &&
                                   loaded->dyncfg.invalid_payload == cases[i].invalid_payload &&
                                   (cases[i].unsafe || loaded->dyncfg.user_disabled) && !dyncfg_file_unsafe(other),
                                   cases[i].description);
        if(loaded && loaded->type == DYNCFG_TYPE_JOB)
            dyncfg_file_unittest_check(!string_strcmp(loaded->template, "unittest"),
                                       "job template follows the guarded ID");
        if(loaded && (cases[i].unsafe || cases[i].invalid_payload))
            dyncfg_file_unittest_check(!dyncfg_file_save(id, loaded) && dyncfg_file_unittest_matches(name, text),
                                       "flag-only saves preserve damaged records");
        if(cases[i].unsafe)
            dyncfg_file_unittest_check(!dyncfg_file_delete(id), "unsafe storage cannot be deleted");
        dictionary_del(dyncfg_globals.nodes, id);
        dyncfg_file_unittest_unlink(name);
    }

    DYNCFG candidate = {0};
    dyncfg_file_unittest_check(dyncfg_file_unittest_write(name, flags, strlen(flags)) &&
                               dyncfg_file_unittest_write(alias, replacement, strlen(replacement)), "duplicate fixtures");
    dyncfg_file_unittest_reload();
    dyncfg_file_unittest_check(dyncfg_file_unsafe(id) && dyncfg_file_unsafe(other) &&
                               !dyncfg_file_save(id, &candidate) && !dyncfg_file_delete(id) &&
                               dyncfg_file_unittest_matches(name, flags) && dyncfg_file_unittest_matches(alias, replacement),
                               "duplicate identity preserves both records before any rename");
    dictionary_del(dyncfg_globals.nodes, id);
    dyncfg_file_unittest_unlink(name);

    // Repair leaves a unique record at a historical path. A flag-only save
    // must keep its payload and must not manufacture a duplicate.
    dyncfg_file_unittest_reload();
    DYNCFG *loaded = dictionary_get(dyncfg_globals.nodes, id);
    dyncfg_file_unittest_check(loaded && !dyncfg_file_unsafe(id) && dyncfg_file_unsafe(other) &&
                               !dyncfg_file_unsafe("unittest:unrelated") && !loaded->dyncfg.invalid_payload,
                               "repaired record has an unambiguous owner");
    if(loaded) {
        loaded->dyncfg.user_disabled = true;
        dyncfg_file_unittest_check(dyncfg_file_save(id, loaded), "save through original path");
        dictionary_del(dyncfg_globals.nodes, id);
        dyncfg_file_unittest_reload();
        loaded = dictionary_get(dyncfg_globals.nodes, id);
        dyncfg_file_unittest_check(loaded && !dyncfg_file_unsafe(id) && loaded->dyncfg.user_disabled &&
                                   loaded->dyncfg.payload && !strcmp(buffer_tostring(loaded->dyncfg.payload), "{}"),
                                   "reloaded flags retain replacement");
    }
    dyncfg_file_unittest_remove(id);
    dyncfg_file_unittest_check(!dyncfg_file_unsafe(other) && !dyncfg_file_present(id),
                               "removal releases the original path");

    const char *collision = "id=unittest%3Astate\nuser_disabled=true\n";
    dyncfg_file_unittest_check(dyncfg_file_unittest_write(alias, collision, strlen(collision)) &&
                               dyncfg_file_unittest_write(name, flags, strlen(flags)), "escaped collision fixtures");
    dyncfg_file_unittest_reload();
    dyncfg_file_unittest_check(dyncfg_file_unsafe(id) && dyncfg_file_unsafe("unittest%3Astate") &&
                               !dyncfg_file_delete(id) && !dyncfg_file_save("unittest%3Astate", &candidate) &&
                               dyncfg_file_unittest_matches(name, flags) && dyncfg_file_unittest_matches(alias, collision),
                               "canonical path conflict blocks both IDs");
    dictionary_del(dyncfg_globals.nodes, id);
    dictionary_del(dyncfg_globals.nodes, "unittest%3Astate");
    dyncfg_file_unittest_unlink(name);
    dyncfg_file_unittest_unlink(alias);

    char path[PATH_MAX];
    const char *dir = dyncfg_globals.dir;
    snprintfz(path, sizeof(path), "%s/%s", dir, name);
    dyncfg_file_unittest_check(mkdir(path, 0700) == 0, "create nonregular entry");
    dyncfg_file_unittest_reload();
    dyncfg_file_unittest_check(dyncfg_file_unsafe(id) && !dyncfg_file_unsafe(other) &&
                               !dyncfg_file_save(id, &candidate), "unreadable entry blocks only its path");
    dyncfg_file_unittest_check(rmdir(path) == 0, "remove nonregular entry");

    dyncfg_globals.dir = path;
    dyncfg_file_unittest_reload();
    dyncfg_globals.dir = dir;
    dyncfg_file_unittest_check(dyncfg_file_unsafe(id) && dyncfg_file_unsafe(other) &&
                               !dyncfg_file_save(id, &candidate), "failed scan cannot prove absence");
    dyncfg_file_unittest_reload();
    dyncfg_file_unittest_check(!dyncfg_file_unsafe(id) && !dyncfg_file_unsafe(other),
                               "a complete scan restores absence");
    dyncfg_file_unittest_check(dyncfg_file_unittest_write(name, flags, strlen(flags)) &&
                               !dyncfg_file_save(id, &candidate) && !dyncfg_file_delete(id) &&
                               dyncfg_file_unittest_matches(name, flags), "do not replace an unseen record");
    dyncfg_file_unittest_unlink(name);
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

    dyncfg_file_unittest_check(dyncfg_file_save(writer_id, &saved), "production writer succeeds");
    dyncfg_file_unittest_reload();

    DYNCFG *loaded = dictionary_get(dyncfg_globals.nodes, writer_id);
    dyncfg_file_unittest_check(loaded != NULL, "production writer artifact is accepted");
    if(loaded) {
        dyncfg_file_unittest_check(!dyncfg_file_unsafe(writer_id) && !loaded->dyncfg.invalid_payload,
                                   "writer metadata and payload framing are valid");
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
// status vocabulary and the standby status

static void dyncfg_status_unittest_check(bool condition, const char *id, const char *test) {
    if(condition)
        return;

    dyncfg_unittest_register_error(id, test);
}

static void dyncfg_status_unittest(void) {
    for(int s = DYNCFG_STATUS_NONE; s <= DYNCFG_STATUS_STANDBY; s++)
        dyncfg_status_unittest_check(
            dyncfg_status2id(dyncfg_id2status((DYNCFG_STATUS)s)) == (DYNCFG_STATUS)s,
            dyncfg_id2status((DYNCFG_STATUS)s), "status word does not parse back to its value");

    dyncfg_status_unittest_check(
        strcmp(dyncfg_id2status(DYNCFG_STATUS_STANDBY), "standby") == 0, NULL, "standby has its word");
    dyncfg_status_unittest_check(
        dyncfg_status2id("standby") == DYNCFG_STATUS_STANDBY, NULL, "standby word parses");
    dyncfg_status_unittest_check(
        dyncfg_status2id("not-a-status") == DYNCFG_STATUS_NONE, NULL, "an unknown word parses to none");
}

// reads one entry of the /unittests tree as the API serves it
static bool dyncfg_unittest_tree_entry(const char *id, DYNCFG_STATUS *status, bool *user_disabled, bool *degraded) {
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    char cmd[1024];
    snprintfz(cmd, sizeof(cmd), PLUGINSD_FUNCTION_CONFIG " tree /unittests %s", id);

    int rc = nrpc_call(&(struct nrpc_call_spec) {
        .owner = rrdhost_nrpc_owner(localhost),
        .result_wb = wb,
        .cmd = cmd,
        .source = LINE_FILE_STR,
        .user_access = HTTP_ACCESS_ALL,
        .timeout_s = 10,
        .wait = true,
        .allow_restricted = false,
        .payload = NULL,
    });
    if(rc != HTTP_RESP_OK)
        return false;

    CLEAN_JSON_OBJECT *jobj = json_tokener_parse(buffer_tostring(wb));
    struct json_object *tree, *path, *node, *value, *attention;
    if(!jobj ||
       !json_object_object_get_ex(jobj, "tree", &tree) ||
       !json_object_object_get_ex(tree, "/unittests", &path) ||
       !json_object_object_get_ex(path, id, &node) ||
       !json_object_object_get_ex(jobj, "attention", &attention))
        return false;

    if(!json_object_object_get_ex(node, "status", &value))
        return false;
    *status = dyncfg_status2id(json_object_get_string(value));

    if(!json_object_object_get_ex(node, "user_disabled", &value))
        return false;
    *user_disabled = json_object_get_boolean(value);

    if(!json_object_object_get_ex(attention, "degraded", &value))
        return false;
    *degraded = json_object_get_boolean(value);

    return true;
}

struct inline_test_state {
    size_t calls;
    int result;
    size_t replies;
};

static int inline_test_handler(const char *transaction __maybe_unused, const char *id __maybe_unused,
                               DYNCFG_CMDS cmd, const char *name __maybe_unused, BUFFER *payload __maybe_unused,
                               usec_t *stop __maybe_unused, bool *cancelled __maybe_unused, BUFFER *wb,
                               HTTP_ACCESS access __maybe_unused, const char *source __maybe_unused, void *data) {
    struct inline_test_state *state = data;
    state->calls++;
    return dyncfg_default_response(wb, cmd == DYNCFG_CMD_UPDATE ? DYNCFG_RESP_ACCEPTED : HTTP_RESP_OK, "");
}

static void inline_test_result(BUFFER *wb __maybe_unused, int code, void *data) {
    struct inline_test_state *state = data;
    state->replies++;
    state->result = code;
}

static void inline_test_call(struct inline_test_state *state, const char *cmd, BUFFER *payload,
                             int expected, size_t calls) {
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    *state = (struct inline_test_state){0};
    int code = nrpc_call(&(struct nrpc_call_spec){
        .owner = rrdhost_nrpc_owner(localhost), .cmd = cmd, .payload = payload,
        .source = "fixture", .user_access = HTTP_ACCESS_ALL, .timeout_s = 10, .wait = true,
        .result_wb = wb, .result.cb = inline_test_result, .result.data = state,
    });
    CLEAN_JSON_OBJECT *doc = json_tokener_parse(buffer_tostring(wb));
    struct json_object *status = NULL;
    dyncfg_status_unittest_check(doc && json_object_object_get_ex(doc, "status", &status) &&
                                 json_object_get_int(status) == expected && code == expected &&
                                 state->replies == 1 && state->result == expected && state->calls == calls,
                                 cmd, "inline dispatch count, return code, callback and body");
}

static void dyncfg_inline_save_unittest(void) {
    const char *id = "unittest:inline";
    const char *file = "unittest%3Ainline.dyncfg";
    const char damaged[] = "id=unittest:inline\ntype=single\nuser_disabled=false\nsource_type=dyncfg\n"
                           "content_type=application/json\ncontent_length=2\n---\n{}\n";
    dyncfg_file_unittest_check(dyncfg_file_unittest_write(file, damaged, sizeof(damaged) - 1), "inline fixture");
    dyncfg_file_unittest_reload();

    struct inline_test_state state = {0};
    dyncfg_add(&(struct dyncfg_add_inline_spec){
        .host = localhost, .id = id, .path = "/unittests", .status = DYNCFG_STATUS_RUNNING,
        .type = DYNCFG_TYPE_SINGLE, .source_type = DYNCFG_SOURCE_TYPE_INTERNAL, .source = "fixture",
        .cmds = DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .view_access = HTTP_ACCESS_NONE, .edit_access = HTTP_ACCESS_NONE,
        .cb = inline_test_handler, .data = &state,
    });

    // A flag-only save cannot repair a damaged payload. Reject before changing live state.
    inline_test_call(&state, "config unittest:inline disable", NULL, HTTP_RESP_SERVICE_UNAVAILABLE, 0);
    dyncfg_file_unittest_check(dyncfg_file_unittest_matches(file, damaged), "keep the damaged record for repair");
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{}");
    payload->content_type = CT_APPLICATION_JSON;
    inline_test_call(&state, "config unittest:inline update", payload, DYNCFG_RESP_ACCEPTED, 1);
    inline_test_call(&state, "config unittest:inline disable", NULL, HTTP_RESP_OK, 1);

    // The scan succeeded, but the storage fails now. The handler must not apply what cannot be saved.
    const char *dir = dyncfg_globals.dir;
    char path[PATH_MAX];
    snprintfz(path, sizeof(path), "%s/%s", dir, file);
    dyncfg_globals.dir = path;
    inline_test_call(&state, "config unittest:inline enable", NULL, HTTP_RESP_INTERNAL_SERVER_ERROR, 0);
    inline_test_call(&state, "config unittest:inline update", payload, HTTP_RESP_INTERNAL_SERVER_ERROR, 0);
    // Once the scan itself fails, even a replacement cannot safely overwrite an unknown record.
    dyncfg_file_unittest_reload();
    inline_test_call(&state, "config unittest:inline enable", NULL, HTTP_RESP_SERVICE_UNAVAILABLE, 0);
    inline_test_call(&state, "config unittest:inline update", payload, HTTP_RESP_SERVICE_UNAVAILABLE, 0);
    dyncfg_globals.dir = dir;
    dyncfg_file_unittest_reload();
    inline_test_call(&state, "config unittest:inline enable", NULL, HTTP_RESP_OK, 1);

    dyncfg_del(localhost, id);
    dyncfg_file_unittest_remove(id);
}

// Like health: Add registers the job and Remove unregisters it, both before
// the edit completes.
struct inline_remove_test {
    struct inline_test_state state; // inline_test_call() resets it
    int remove_code;
    bool keep_node;
};

static int inline_remove_test_handler(const char *transaction __maybe_unused, const char *id, DYNCFG_CMDS cmd,
                                      const char *name, BUFFER *payload __maybe_unused, usec_t *stop __maybe_unused,
                                      bool *cancelled __maybe_unused, BUFFER *wb, HTTP_ACCESS access __maybe_unused,
                                      const char *source __maybe_unused, void *data);

static void inline_remove_test_register(struct inline_remove_test *t, const char *id, DYNCFG_TYPE type) {
    bool job = type == DYNCFG_TYPE_JOB;
    dyncfg_add(&(struct dyncfg_add_inline_spec){
        .host = localhost, .id = id, .path = "/unittests", .status = DYNCFG_STATUS_ACCEPTED, .type = type,
        .source_type = job ? DYNCFG_SOURCE_TYPE_DYNCFG : DYNCFG_SOURCE_TYPE_INTERNAL, .source = "fixture",
        .cmds = job ? DYNCFG_CMD_UPDATE | DYNCFG_CMD_REMOVE : DYNCFG_CMD_ADD,
        .view_access = HTTP_ACCESS_NONE, .edit_access = HTTP_ACCESS_NONE,
        .cb = inline_remove_test_handler, .data = t,
    });
}

static int inline_remove_test_handler(const char *transaction __maybe_unused, const char *id, DYNCFG_CMDS cmd,
                                      const char *name, BUFFER *payload __maybe_unused, usec_t *stop __maybe_unused,
                                      bool *cancelled __maybe_unused, BUFFER *wb, HTTP_ACCESS access __maybe_unused,
                                      const char *source __maybe_unused, void *data) {
    struct inline_remove_test *t = data;
    t->state.calls++;

    if(cmd == DYNCFG_CMD_ADD) {
        char job[256];
        snprintfz(job, sizeof(job), "%s:%s", id, name);
        inline_remove_test_register(t, job, DYNCFG_TYPE_JOB);
        return dyncfg_default_response(wb, DYNCFG_RESP_ACCEPTED, "");
    }

    if(!t->keep_node)
        dyncfg_del(localhost, id);
    return dyncfg_default_response(wb, t->remove_code, "");
}

static void dyncfg_inline_remove_unittest(void) {
    const char *id = "unittest:inline_remove";
    const char *job = "unittest:inline_remove:job";
    const char *name = "unittest%3Ainline_remove%3Ajob.dyncfg";
    const char *add = "config unittest:inline_remove add job";
    const char *remove = "config unittest:inline_remove:job remove";
    struct inline_remove_test t = { .remove_code = HTTP_RESP_OK };
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{}");
    payload->content_type = CT_APPLICATION_JSON;
    inline_remove_test_register(&t, id, DYNCFG_TYPE_TEMPLATE);

    const char *dir = dyncfg_globals.dir;
    char missing[PATH_MAX], file[PATH_MAX];
    snprintfz(missing, sizeof(missing), "%s/missing", dir);
    snprintfz(file, sizeof(file), "%s/%s", dir, name);

    dyncfg_globals.dir = missing;
    inline_test_call(&t.state, add, payload, HTTP_RESP_INTERNAL_SERVER_ERROR, 0);
    dyncfg_globals.dir = dir;
    dyncfg_status_unittest_check(!dyncfg_lookup(job) && !dyncfg_file_present(job), job,
                                 "a job that cannot be saved is not added");

    // A job without a saved record.
    inline_remove_test_register(&t, job, DYNCFG_TYPE_JOB);
    t.keep_node = true;
    t.remove_code = HTTP_RESP_BAD_REQUEST;
    inline_test_call(&t.state, remove, NULL, HTTP_RESP_BAD_REQUEST, 1);
    dyncfg_status_unittest_check(dyncfg_lookup(job) != NULL, job, "a rejected Remove keeps the job");

    t.keep_node = false;
    t.remove_code = HTTP_RESP_OK;
    inline_test_call(&t.state, remove, NULL, HTTP_RESP_OK, 1);
    dyncfg_status_unittest_check(!dyncfg_lookup(job), job, "Remove deletes an unsaved job");

    // A handler that fails after its node is gone did not complete the Remove.
    inline_remove_test_register(&t, job, DYNCFG_TYPE_JOB);
    t.remove_code = HTTP_RESP_INTERNAL_SERVER_ERROR;
    inline_test_call(&t.state, remove, NULL, HTTP_RESP_SERVICE_UNAVAILABLE, 1);

    // An untracked file is not ours to delete, and it can restore the job on restart.
    inline_remove_test_register(&t, job, DYNCFG_TYPE_JOB);
    t.remove_code = HTTP_RESP_OK;
    dyncfg_file_unittest_check(dyncfg_file_unittest_write(name, "leftover", 8), "leftover fixture");
    inline_test_call(&t.state, remove, NULL, HTTP_RESP_INTERNAL_SERVER_ERROR, 0);
    dyncfg_file_unittest_check(dyncfg_file_unittest_matches(name, "leftover"), "Remove keeps an untracked file");
    dyncfg_file_unittest_unlink(name);
    inline_test_call(&t.state, remove, NULL, HTTP_RESP_OK, 1);

    // A saved record that cannot be deleted fails the Remove, and the job stays.
    inline_test_call(&t.state, add, payload, DYNCFG_RESP_ACCEPTED, 1);
    dyncfg_globals.dir = file;
    inline_test_call(&t.state, remove, NULL, HTTP_RESP_INTERNAL_SERVER_ERROR, 0);
    dyncfg_globals.dir = dir;
    dyncfg_status_unittest_check(dyncfg_file_present(job), job, "a failed deletion keeps the saved record");

    // With the storage back, Remove deletes both the record and the job.
    inline_test_call(&t.state, remove, NULL, HTTP_RESP_OK, 1);
    dyncfg_status_unittest_check(!dyncfg_lookup(job) && !dyncfg_file_present(job), job, "Remove deletes a saved job");

    dyncfg_del(localhost, id);
}

// Hold real nRPC completions at the plugin boundary. These tests can reorder
// registration, health and results without relying on scheduler timing.
struct restore_test_reply {
    nrpc_result_cb_t cb;
    void *data;
    BUFFER *wb;
    char command[512];
    char payload[128];
};

struct restore_test_plugin {
    struct restore_test_reply calls[16];
    size_t count;
};

static int restore_test_handler(struct nrpc_request *req, void *data) {
    struct restore_test_plugin *plugin = data;
    if(plugin->count == _countof(plugin->calls)) {
        dyncfg_unittest_register_error("restore", "unexpected replay loop");
        req->result.cb(req->result.wb, 500, req->result.data);
        return 500;
    }
    struct restore_test_reply *reply = &plugin->calls[plugin->count++];
    reply->cb = req->result.cb;
    reply->data = req->result.data;
    reply->wb = req->result.wb;
    strncpyz(reply->command, req->function, sizeof(reply->command) - 1);
    if(req->payload)
        strncpyz(reply->payload, buffer_tostring(req->payload), sizeof(reply->payload) - 1);
    return HTTP_RESP_OK;
}

static void restore_test_answer(struct restore_test_reply *reply, int code) {
    if(!reply->cb) {
        dyncfg_unittest_register_error("restore", "missing or repeated callback");
        return;
    }
    dyncfg_default_response(reply->wb, code, "");
    reply->cb(reply->wb, code, reply->data);
    reply->cb = NULL;
}

static struct dyncfg_add_spec restore_test_spec(struct restore_test_plugin *plugin, const char *id,
                                                const char *generation, DYNCFG_TYPE type) {
    return (struct dyncfg_add_spec) {
        .host = localhost, .id = id, .path = "/unittests",
        .status = DYNCFG_STATUS_ACCEPTED, .type = type,
        .source_type = DYNCFG_SOURCE_TYPE_USER, .source = "fixture",
        .cmds = DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE | DYNCFG_CMD_UPDATE | DYNCFG_CMD_RESTART | DYNCFG_CMD_GET,
        .sync = false, .view_access = HTTP_ACCESS_NONE, .edit_access = HTTP_ACCESS_NONE,
        .handler = restore_test_handler, .handler_data = plugin,
        .generation = generation, .restore_role = type == DYNCFG_TYPE_TEMPLATE ? "template" : "request",
    };
}

static int restore_test_call(const char *cmd, BUFFER *wb, BUFFER *payload) {
    return nrpc_call(&(struct nrpc_call_spec){
        .owner = rrdhost_nrpc_owner(localhost),
        .result_wb = wb, .cmd = cmd, .source = "fixture", .user_access = HTTP_ACCESS_ALL,
        .timeout_s = 10, .wait = false, .payload = payload,
    });
}

// Reenter the config API on the first template delivery. The other saved
// child is still on disk only, independent of dictionary traversal order.
static int restore_test_inspect_during_scan(struct nrpc_request *req, void *data) {
    struct restore_test_plugin *plugin = data;
    int rc = restore_test_handler(req, plugin);
    if(plugin->count != 1)
        return rc;

    DYNCFG *one = dyncfg_lookup("unittest:scan:one");
    if(!one) {
        dyncfg_unittest_register_error("unittest:scan:one", "missing saved child");
        return rc;
    }
    const char *child = one->registration.parent ? "unittest:scan:two" : "unittest:scan:one";
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{}");
    payload->content_type = CT_APPLICATION_JSON;
    char command[128];
    const struct {
        const char *action;
        BUFFER *payload;
        int expected;
    } actions[] = {
        { "get", NULL, HTTP_RESP_SERVICE_UNAVAILABLE },
        { "test candidate", payload, HTTP_RESP_SERVICE_UNAVAILABLE },
        { "userconfig candidate", payload, HTTP_RESP_SERVICE_UNAVAILABLE },
        { "remove", NULL, HTTP_RESP_NOT_FOUND },
    };
    for(size_t i = 0; i < _countof(actions); i++) {
        snprintfz(command, sizeof(command), "config %s %s", child, actions[i].action);
        int status = restore_test_call(command, wb, actions[i].payload);
        dyncfg_status_unittest_check(status == actions[i].expected && plugin->count == 1, child, command);
    }
    dyncfg_status_unittest_check(dyncfg_lookup(child) && dyncfg_file_present(child), child,
                                 "inspection cannot remove the child awaiting registration");
    return rc;
}

static void dyncfg_restore_scan_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:scan";
    const char *names[] = { "one", "two" };
    for(size_t i = 0; i < _countof(names); i++) {
        char file[128], record[512];
        snprintfz(file, sizeof(file), "unittest%%3Ascan%%3A%s.dyncfg", names[i]);
        int len = snprintfz(record, sizeof(record),
                            "id=%s:%s\ntype=job\nuser_disabled=false\nsource_type=dyncfg\n"
                            "cmds=get test userconfig remove\ncontent_type=application/json\ncontent_length=2\n---\n{}",
                            id, names[i]);
        dyncfg_file_unittest_check(dyncfg_file_unittest_write(file, record, len), "saved scan child");
    }
    dyncfg_file_unittest_reload();
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "t1", DYNCFG_TYPE_TEMPLATE);
    parent.handler = restore_test_inspect_during_scan;
    dyncfg_add_low_level(&parent);
    dyncfg_status_unittest_check(plugin.count == 2, id, "one restore per child after inspection");
    for(size_t i = 0; i < _countof(names); i++)
        restore_test_answer(&plugin.calls[i], 202);

    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    for(size_t i = 0; i < _countof(names); i++) {
        char child[128], command[160], generation[DYNCFG_GENERATION_SIZE];
        snprintfz(child, sizeof(child), "%s:%s", id, names[i]);
        DYNCFG *df = dyncfg_lookup(child);
        if(!df) {
            dyncfg_unittest_register_error(child, "saved child lost during registration");
            continue;
        }
        strncpyz(generation, df->registration.generation, sizeof(generation) - 1);
        struct dyncfg_add_spec job = restore_test_spec(&plugin, child, generation, DYNCFG_TYPE_JOB);
        job.source_type = DYNCFG_SOURCE_TYPE_DYNCFG;
        job.restore_role = "publish";
        dyncfg_add_low_level(&job);
        snprintfz(command, sizeof(command), "config %s get", child);
        size_t n = plugin.count;
        int status = restore_test_call(command, wb, NULL);
        dyncfg_status_unittest_check(status == HTTP_RESP_OK && plugin.count == n + 1 &&
                                     strstr(plugin.calls[n].command, " get restore-v1 "), child,
                                     "published job handles inspection");
        if(plugin.count == n + 1)
            restore_test_answer(&plugin.calls[n], 200);
        dyncfg_plugin_delete(localhost, child, NULL, generation);
        dyncfg_file_unittest_remove(child);
    }
    dyncfg_plugin_delete(localhost, id, NULL, "t1");
}

// Match the unnegotiated monitored-directories registration. This owner is
// already running and only wants an Update when a replacement exists.
static void dyncfg_legacy_single_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "systemd-journal:monitored-directories";
    struct dyncfg_add_spec s = restore_test_spec(&plugin, id, NULL, DYNCFG_TYPE_SINGLE);
    s.restore_role = NULL;
    s.cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_GET | DYNCFG_CMD_UPDATE;
    s.path = "/logs/systemd-journal";
    s.status = DYNCFG_STATUS_RUNNING;
    s.source_type = DYNCFG_SOURCE_TYPE_INTERNAL;
    dyncfg_add_low_level(&s);
    dyncfg_status_unittest_check(plugin.count == 0, id, "nonparticipant gets no activation request");

    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{}");
    payload->content_type = CT_APPLICATION_JSON;
    const char *update = "config systemd-journal:monitored-directories update";
    restore_test_call(update, wb, payload);
    restore_test_answer(&plugin.calls[0], 200);
    dyncfg_add_low_level(&s);
    dyncfg_status_unittest_check(plugin.count == 2 && !strcmp(plugin.calls[1].command, update) &&
                                 !strcmp(plugin.calls[1].payload, "{}"), id, "legacy replay sends only Update");
    restore_test_answer(&plugin.calls[1], 200);
    dyncfg_del_low_level(localhost, id);
    dyncfg_file_unittest_remove(id);
}

static void dyncfg_restore_single_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:restore:single";
    struct dyncfg_add_spec s = restore_test_spec(&plugin, id, "g1", DYNCFG_TYPE_SINGLE);
    dyncfg_add_low_level(&s);
    dyncfg_status_unittest_check(plugin.count == 1 && strstr(plugin.calls[0].command, " restore g1 ") &&
                                 strstr(plugin.calls[0].command, " enabled file"), id, "one private decision");

    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    restore_test_call("config unittest:restore:single restore g1 1 enabled file", wb, NULL);
    restore_test_call("config unittest:restore:single enable restore-v1 g1 1", wb, NULL);
    restore_test_call("config unittest:restore:single restart", wb, NULL);
    dyncfg_status_unittest_check(plugin.count == 1, id, "public requests cannot supply authority or start pending job");

    s.generation = "g2";
    dyncfg_add_low_level(&s);
    dyncfg_plugin_status(id, DYNCFG_STATUS_RUNNING, NULL, "g2");
    dyncfg_plugin_delete(localhost, id, NULL, "g1");
    dyncfg_plugin_status(id, DYNCFG_STATUS_FAILED, NULL, "g1");
    restore_test_answer(&plugin.calls[0], 422);
    restore_test_answer(&plugin.calls[1], 202);

    DYNCFG_STATUS status;
    bool disabled, degraded;
    dyncfg_status_unittest_check(dyncfg_unittest_tree_entry(id, &status, &disabled, &degraded) &&
                                 status == DYNCFG_STATUS_RUNNING && !disabled && !degraded,
                                 id, "late decisions and previous registration frames cannot replace health");
    s.restore_role = "publish";
    s.status = DYNCFG_STATUS_RUNNING;
    dyncfg_add_low_level(&s);
    dyncfg_status_unittest_check(plugin.count == 2, id, "metadata refresh does not replay");

    s.generation = "g3";
    s.restore_role = "request";
    dyncfg_add_low_level(&s);
    DYNCFG *df = dyncfg_lookup(id);
    df->registration.deadline = 1; // expire without another request driving transport GC
    dyncfg_status_unittest_check(dyncfg_unittest_tree_entry(id, &status, &disabled, &degraded) &&
                                 status == DYNCFG_STATUS_INCOMPLETE, id, "inspection checks decision deadline");
    restore_test_call("config unittest:restore:single enable", wb, NULL);
    dyncfg_status_unittest_check(plugin.count == 4 && !strcmp(plugin.calls[2].command, plugin.calls[3].command),
                                 id, "retry keeps the exact decision");
    restore_test_call("config unittest:restore:single disable", wb, NULL);
    dyncfg_status_unittest_check(plugin.count == 5 && strstr(plugin.calls[4].command, " disabled file"),
                                 id, "new Disable supersedes a lost reply");
    // Drop the superseding Disable itself. A new Disable must never retry
    // with the pre-existing enabled flag, even if neither reply arrived.
    df->registration.deadline = df->registration.edit_deadline = 1;
    CLEAN_BUFFER *second = buffer_create(0, NULL);
    restore_test_call("config unittest:restore:single disable", second, NULL);
    dyncfg_status_unittest_check(plugin.count == 6 && strstr(plugin.calls[5].command, " disabled file") &&
                                 strcmp(plugin.calls[4].command, plugin.calls[5].command), id, "Disable retries cannot enable");
    restore_test_answer(&plugin.calls[5], 298);
    restore_test_answer(&plugin.calls[4], 503);
    restore_test_answer(&plugin.calls[2], 202);
    restore_test_answer(&plugin.calls[3], 202);
    dyncfg_status_unittest_check(dyncfg_unittest_tree_entry(id, &status, &disabled, &degraded) && disabled,
                                 id, "old replies cannot undo disable");
    const char *path = dyncfg_globals.dir;
    char missing[PATH_MAX];
    snprintfz(missing, sizeof(missing), "%s/missing", path);
    dyncfg_globals.dir = missing;
    restore_test_call("config unittest:restore:single enable", wb, NULL);
    restore_test_answer(&plugin.calls[6], 202);
    dyncfg_globals.dir = path;
    restore_test_call("config unittest:restore:single enable", wb, NULL);
    restore_test_answer(&plugin.calls[7], 200);
    dyncfg_status_unittest_check(df->dyncfg.saves == 2, id, "a retry after failed persistence writes the flag");
    dyncfg_plugin_delete(localhost, id, NULL, "g3");
    dyncfg_file_unittest_remove(id);
}

static void dyncfg_restore_policy_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:policy";
    const char *child = "unittest:policy:job";
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "g1t", DYNCFG_TYPE_TEMPLATE);
    struct dyncfg_add_spec job = restore_test_spec(&plugin, child, "g1b", DYNCFG_TYPE_JOB);
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *edit = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{}");
    payload->content_type = CT_APPLICATION_JSON;
    dyncfg_file_unittest_load_text("sparse saved child", "unittest%3Apolicy%3Ajob.dyncfg",
                                    "id=unittest:policy:job\nuser_disabled=false\nsource_type=none\n");
    dyncfg_add_low_level(&parent);
    restore_test_call("config unittest:policy disable", wb, NULL);
    dyncfg_add_low_level(&job);
    dyncfg_status_unittest_check(plugin.count == 1 && strstr(plugin.calls[0].command, " disabled file"),
                                 child, "sparse saved child inherits template policy");
    restore_test_answer(&plugin.calls[0], 298);
    restore_test_call("config unittest:policy enable", wb, NULL);
    restore_test_answer(&plugin.calls[1], 202);
    restore_test_call("config unittest:policy:job update", edit, payload);
    restore_test_call("config unittest:policy disable", wb, NULL);
    dyncfg_status_unittest_check(plugin.count == 4 && strstr(plugin.calls[3].command, " disable restore-v1 "),
                                 child, "a stalled edit cannot stall template Disable");
    restore_test_call("config unittest:policy:job update", wb, payload);
    dyncfg_status_unittest_check(plugin.count == 4, child, "a racing edit cannot supersede template Disable");
    restore_test_answer(&plugin.calls[3], 200);
    restore_test_answer(&plugin.calls[2], 202);
    dyncfg_status_unittest_check(dyncfg_lookup(child)->dyncfg.source_type == DYNCFG_SOURCE_TYPE_DYNCFG,
                                 child, "a committed edit remains persisted across template policy");
    dyncfg_plugin_delete(localhost, child, NULL, "g1b");
    dyncfg_plugin_delete(localhost, id, NULL, "g1t");
    dyncfg_file_unittest_remove(child);
    dyncfg_file_unittest_remove(id);
}

static void dyncfg_restore_policy_retry_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:policy_retry";
    const char *child = "unittest:policy_retry:job";
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "g1t", DYNCFG_TYPE_TEMPLATE);
    struct dyncfg_add_spec job = restore_test_spec(&plugin, child, "g1b", DYNCFG_TYPE_JOB);
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    dyncfg_add_low_level(&parent);
    restore_test_call("config unittest:policy_retry disable", wb, NULL);
    dyncfg_add_low_level(&job);
    restore_test_answer(&plugin.calls[0], 298);
    restore_test_call("config unittest:policy_retry enable", wb, NULL);
    restore_test_answer(&plugin.calls[1], 503);
    restore_test_call("config unittest:policy_retry:job disable", wb, NULL);
    dyncfg_status_unittest_check(plugin.count == 3 && strstr(plugin.calls[2].command, " disable restore-v1 g1b "),
                                 child, "direct Disable supersedes a failed template Enable");
    restore_test_answer(&plugin.calls[2], 200);
    dyncfg_status_unittest_check(dyncfg_lookup(child)->dyncfg.user_disabled, child, "confirmed child intent is saved");

    dyncfg_plugin_delete(localhost, child, NULL, "g1b");
    dyncfg_plugin_delete(localhost, id, NULL, "g1t");
    dyncfg_file_unittest_remove(child);
    dyncfg_file_unittest_remove(id);
}

enum repair_outcome { REPAIR_FIRST, POLICY_FIRST, REPAIR_SAVE_FAILED };

static void dyncfg_restore_crossing_repair_unittest(enum repair_outcome order) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:repair";
    const char *child = "unittest:repair:job";
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "t1", DYNCFG_TYPE_TEMPLATE);
    struct dyncfg_add_spec job = restore_test_spec(&plugin, child, NULL, DYNCFG_TYPE_JOB);
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *edit = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{}");
    payload->content_type = CT_APPLICATION_JSON;
    dyncfg_file_unittest_load_text("blocked child", "unittest%3Arepair%3Ajob.dyncfg",
        "id=unittest:repair:job\ntype=job\nuser_disabled=false\nsource_type=dyncfg\n");
    dyncfg_add_low_level(&parent);
    DYNCFG *df = dyncfg_lookup(child);
    char generation[DYNCFG_GENERATION_SIZE];
    strncpyz(generation, df->registration.generation, sizeof(generation) - 1);
    job.generation = generation;
    job.restore_role = "publish";
    dyncfg_add_low_level(&job);
    restore_test_answer(&plugin.calls[0], 422);
    restore_test_call("config unittest:repair:job update", edit, payload);
    if(order == REPAIR_SAVE_FAILED) {
        const char *path = dyncfg_globals.dir;
        char missing[PATH_MAX];
        snprintfz(missing, sizeof(missing), "%s/missing", path);
        dyncfg_globals.dir = missing;
        restore_test_answer(&plugin.calls[1], 202);
        dyncfg_globals.dir = path;
        restore_test_call("config unittest:repair:job disable", wb, NULL);
        dyncfg_status_unittest_check(plugin.count == 3 && strstr(plugin.calls[2].command, " disable restore-v1 "),
                                     child, "Disable reaches a live correction after a failed save");
        if(plugin.count == 3)
            restore_test_answer(&plugin.calls[2], 200);
        dyncfg_status_unittest_check(df->dyncfg.invalid_payload && !df->dyncfg.user_disabled && !df->dyncfg.saves &&
                                     strstr(buffer_tostring(wb), "could not save"), child,
                                     "failed flag persistence is reported without replacing damaged settings");
        goto cleanup;
    }
    // The correction committed, but its result has not reached the daemon.
    restore_test_call("config unittest:repair disable", wb, NULL);
    bool wrapped = plugin.count == 3 && strstr(plugin.calls[2].command, " disable restore-v1 ");
    dyncfg_status_unittest_check(wrapped, child, "template Disable reaches an already corrected binding");
    if(order == POLICY_FIRST)
        restore_test_answer(&plugin.calls[2], wrapped ? 200 : 503);
    restore_test_answer(&plugin.calls[1], 202);
    if(order == REPAIR_FIRST)
        restore_test_answer(&plugin.calls[2], wrapped ? 200 : 503);
    if(plugin.count == 4) {
        dyncfg_status_unittest_check(strstr(plugin.calls[3].command, " disable restore-v1 ") != NULL,
                                     child, "reconciliation respects the disabled template");
        restore_test_answer(&plugin.calls[3], 200);
    }
    dyncfg_status_unittest_check(df->registration.phase == DYNCFG_ADOPTED && !dyncfg_registration_busy(df) &&
                                 !df->dyncfg.invalid_payload && df->dyncfg.saves == 1, child,
                                 "late replies leave a saved correction under template policy");
cleanup:
    dyncfg_plugin_delete(localhost, child, NULL, generation);
    dyncfg_plugin_delete(localhost, id, NULL, "t1");
    dyncfg_file_unittest_remove(child);
    dyncfg_file_unittest_remove(id);
}

static void dyncfg_restore_hidden_add_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:stock_add";
    const char *child = "unittest:stock_add:job";
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "t1", DYNCFG_TYPE_TEMPLATE);
    struct dyncfg_add_spec job = restore_test_spec(&plugin, child, "g1b", DYNCFG_TYPE_JOB);
    job.source_type = DYNCFG_SOURCE_TYPE_STOCK;
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{}");
    payload->content_type = CT_APPLICATION_JSON;
    dyncfg_add_low_level(&parent);
    dyncfg_add_low_level(&job);
    restore_test_answer(&plugin.calls[0], 202);
    dyncfg_plugin_unlist(child, NULL, "g1b");
    restore_test_call("config unittest:stock_add add job", wb, payload);
    dyncfg_status_unittest_check(plugin.count == 2, child, "an unsaved hidden job allows Add");
    if(plugin.count == 2)
        restore_test_answer(&plugin.calls[1], 422);
    DYNCFG *df = dyncfg_lookup(child);
    dyncfg_status_unittest_check(df && df->registration.hidden && dyncfg_registration_matches(df, NULL, "g1b"),
                                 child, "rejected Add preserves the stock retry");
    parent.generation = "t2";
    dyncfg_add_low_level(&parent);
    dyncfg_status_unittest_check(!dyncfg_lookup(child), child, "new template releases obsolete hidden job");

    job.generation = "g2b";
    size_t n = plugin.count;
    dyncfg_add_low_level(&job);
    restore_test_answer(&plugin.calls[n], 202);
    dyncfg_plugin_unlist(child, NULL, "g2b");
    parent.generation = parent.restore_role = NULL;
    dyncfg_add_low_level(&parent);
    dyncfg_status_unittest_check(!dyncfg_lookup(child), child, "legacy template releases obsolete hidden job");
    dyncfg_del_low_level(localhost, id);
}

static void dyncfg_restore_hidden_discovery_unittest(bool accepted) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:stock_race";
    const char *child = "unittest:stock_race:job";
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "t1", DYNCFG_TYPE_TEMPLATE);
    struct dyncfg_add_spec job = restore_test_spec(&plugin, child, "g1b", DYNCFG_TYPE_JOB);
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{}");
    payload->content_type = CT_APPLICATION_JSON;
    job.source_type = DYNCFG_SOURCE_TYPE_STOCK;
    dyncfg_add_low_level(&parent);
    dyncfg_add_low_level(&job);
    restore_test_answer(&plugin.calls[0], 202);
    dyncfg_plugin_unlist(child, NULL, "g1b");
    restore_test_call("config unittest:stock_race add job", wb, payload);
    char added[DYNCFG_GENERATION_SIZE];
    snprintfz(added, sizeof(added), "a%" PRIu64, dyncfg_lookup(child)->registration.stock_add);
    job.source_type = DYNCFG_SOURCE_TYPE_USER;
    job.generation = "g2b";
    dyncfg_add_low_level(&job);
    dyncfg_status_unittest_check(plugin.count == 2, child, "crossing discovery waits for the stock Add");
    restore_test_answer(&plugin.calls[1], accepted ? 202 : 422);
    if(accepted) {
        job.generation = added;
        job.restore_role = "added";
        job.source_type = DYNCFG_SOURCE_TYPE_DYNCFG;
    }
    // On rejection Go restates the passive registration.
    dyncfg_add_low_level(&job);
    dyncfg_status_unittest_check(plugin.count == 3 &&
                                 strstr(plugin.calls[2].command, accepted ? " enabled current" : " enabled file") &&
                                 dyncfg_file_present(child) == accepted, child, "one decision for the winner");
    if(plugin.count >= 3)
        restore_test_answer(&plugin.calls[2], 202);
    dyncfg_plugin_delete(localhost, child, NULL, job.generation);
    dyncfg_plugin_delete(localhost, id, NULL, "t1");
    dyncfg_file_unittest_remove(child);
}

static void dyncfg_restore_failed_add_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:failed_add";
    const char *child = "unittest:failed_add:job";
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "t1", DYNCFG_TYPE_TEMPLATE);
    struct dyncfg_add_spec job = restore_test_spec(&plugin, child, NULL, DYNCFG_TYPE_JOB);
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{}");
    payload->content_type = CT_APPLICATION_JSON;
    dyncfg_add_low_level(&parent);
    restore_test_call("config unittest:failed_add add job", wb, payload);
    char generation[DYNCFG_GENERATION_SIZE];
    strncpyz(generation, dyncfg_lookup(child)->registration.generation, sizeof(generation) - 1);
    job.generation = generation;
    job.restore_role = "added";
    job.source_type = DYNCFG_SOURCE_TYPE_DYNCFG;
    dyncfg_add_low_level(&job);
    const char *path = dyncfg_globals.dir;
    char missing[PATH_MAX];
    snprintfz(missing, sizeof(missing), "%s/missing", path);
    dyncfg_globals.dir = missing;
    restore_test_answer(&plugin.calls[0], 202);
    dyncfg_globals.dir = path;
    dyncfg_lookup(child)->registration.deadline = 1;
    restore_test_call("config unittest:failed_add:job enable", wb, NULL);
    restore_test_call("config unittest:failed_add enable", wb, NULL);
    dyncfg_status_unittest_check(plugin.count == 1, child, "an unsaved Add has no policy to replay");
    parent.generation = "t2";
    dyncfg_add_low_level(&parent);
    dyncfg_status_unittest_check(plugin.count == 1 && !dyncfg_lookup(child), child,
                                 "failed Add cannot replay on plugin-only restart");
    if(plugin.count > 1)
        restore_test_answer(&plugin.calls[1], 503);
    dyncfg_plugin_delete(localhost, id, NULL, "t2");
    dyncfg_file_unittest_remove(child);
}

static void dyncfg_restore_hidden_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:hidden";
    const char *child = "unittest:hidden:stock";
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "g1t", DYNCFG_TYPE_TEMPLATE);
    struct dyncfg_add_spec job = restore_test_spec(&plugin, child, "g1b", DYNCFG_TYPE_JOB);
    job.source_type = DYNCFG_SOURCE_TYPE_STOCK;
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    DYNCFG_STATUS status;
    bool disabled, degraded;
    dyncfg_add_low_level(&parent);
    dyncfg_add_low_level(&job);
    restore_test_answer(&plugin.calls[0], 202);
    dyncfg_plugin_unlist(child, NULL, job.generation);
    dyncfg_status_unittest_check(!dyncfg_unittest_tree_entry(child, &status, &disabled, &degraded),
                                 child, "stock retry is absent from the tree");
    restore_test_call("config unittest:hidden:stock restart", wb, NULL);
    restore_test_call("config unittest:hidden disable", wb, NULL);
    dyncfg_status_unittest_check(plugin.count == 2 && strstr(plugin.calls[1].command, " disabled current"),
                                 child, "hidden owner accepts only template policy");
    // The failed stock probe recovered while the Disable was on the wire.
    job.generation = "g2b";
    job.restore_role = "publish";
    dyncfg_add_low_level(&job);
    dyncfg_status_unittest_check(plugin.count == 3 && strstr(plugin.calls[2].command, " disable restore-v1 g2b "),
                                 child, "relist reconciles pending template policy");
    restore_test_answer(&plugin.calls[2], 200);
    restore_test_answer(&plugin.calls[1], 503);
    dyncfg_plugin_unlist(child, NULL, "g1b");
    dyncfg_plugin_status(child, DYNCFG_STATUS_DISABLED, NULL, "g2b");
    dyncfg_status_unittest_check(dyncfg_unittest_tree_entry(child, &status, &disabled, &degraded) &&
                                 status == DYNCFG_STATUS_DISABLED && !disabled,
                                 child, "old unlist and reply cannot retire relisted job");
    restore_test_call("config unittest:hidden enable", wb, NULL);
    restore_test_answer(&plugin.calls[3], 202);
    restore_test_call("config unittest:hidden disable", wb, NULL);
    dyncfg_plugin_unlist(child, NULL, "g2b");
    dyncfg_status_unittest_check(plugin.count == 6 && strstr(plugin.calls[5].command, " disabled current"),
                                 child, "unlist supersedes a racing visible Disable");
    restore_test_answer(&plugin.calls[4], 503);
    restore_test_answer(&plugin.calls[5], 298);
    dyncfg_plugin_delete(localhost, child, NULL, "g2b");
    dyncfg_plugin_delete(localhost, id, NULL, "g1t");
    dyncfg_file_unittest_remove(id);
}

static void dyncfg_restore_conflict_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:conflict";
    const char *child = "unittest:conflict:job";
    const char *remove = "config unittest:conflict:job remove";
    const char *file = "unittest%3Aconflict%3Ajob.dyncfg";
    const char *record = "id=unittest:conflict:job\ntype=job\nuser_disabled=false\nsource_type=dyncfg\n"
                         "cmds=get enable disable remove\ncontent_type=application/json\ncontent_length=2\n---\n{}";
    dyncfg_file_unittest_check(dyncfg_file_unittest_write(file, record, strlen(record)), "saved conflicting job");
    dyncfg_file_unittest_reload();
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *edit = buffer_create(0, NULL);
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "t1", DYNCFG_TYPE_TEMPLATE);
    dyncfg_add_low_level(&parent);
    parent.generation = "t2";
    dyncfg_add_low_level(&parent);
    restore_test_answer(&plugin.calls[0], HTTP_RESP_CONFLICT);
    restore_test_call(remove, wb, NULL);
    restore_test_answer(&plugin.calls[1], HTTP_RESP_NOT_FOUND);
    restore_test_call(remove, wb, NULL);
    dyncfg_status_unittest_check(plugin.count == 2 && dyncfg_file_present(child), child,
                                 "neither a stale conflict nor a missing route authorizes Remove");

    dyncfg_resume_child(child, NULL, "t2", dyncfg_lookup(child)->registration.revision);
    dyncfg_status_unittest_check(plugin.count == 3, child, "a handoff can still resolve an uncertain restore");
    restore_test_answer(&plugin.calls[2], 202);
    dyncfg_lookup(child)->registration.deadline = 1;
    restore_test_call(remove, wb, NULL);
    dyncfg_status_unittest_check(plugin.count == 3 && dyncfg_file_present(child), child,
                                 "a live job may be missing its publication");

    parent.generation = "t3";
    dyncfg_add_low_level(&parent);
    DYNCFG *df = dyncfg_lookup(child);
    uint64_t revision = df->registration.revision;
    restore_test_answer(&plugin.calls[3], HTTP_RESP_CONFLICT);
    int status = nrpc_call(&(struct nrpc_call_spec){
        .owner = rrdhost_nrpc_owner(localhost), .result_wb = wb, .cmd = remove, .source = "fixture",
        .user_access = HTTP_ACCESS_ANONYMOUS_DATA, .timeout_s = 10,
    });
    dyncfg_status_unittest_check(status == HTTP_RESP_FORBIDDEN && plugin.count == 4, child,
                                 "conflict removal requires edit permission");
    restore_test_call(remove, edit, NULL);
    char expected[128];
    snprintfz(expected, sizeof(expected), "%s restore-v1 s%" PRIu64 " %" PRIu64, remove, revision,
              df->registration.edit_revision);
    dyncfg_status_unittest_check(plugin.count == 5 && !strcmp(plugin.calls[4].command, expected) &&
                                 df->registration.edit_revision > revision && !plugin.calls[4].payload[0] &&
                                 dyncfg_file_unittest_matches(file, record), child,
                                 "Remove goes through the template with the reserved child generation");
    if(plugin.count == 5) {
        restore_test_call(remove, wb, NULL);
        dyncfg_status_unittest_check(plugin.count == 5, child, "only one Remove can be pending");
        restore_test_answer(&plugin.calls[4], 503);
        dyncfg_status_unittest_check(dyncfg_file_unittest_matches(file, record), child,
                                     "rejected Remove keeps the saved settings");

        restore_test_call(remove, edit, NULL);
        parent.generation = "t4";
        dyncfg_add_low_level(&parent);
        restore_test_answer(&plugin.calls[5], 200);
        dyncfg_status_unittest_check(dyncfg_lookup(child) && dyncfg_file_present(child), child,
                                     "old Remove completion cannot delete a new reservation");
        restore_test_call("config unittest:conflict:job disable", edit, NULL);
        restore_test_call("config unittest:conflict enable", wb, NULL);
        restore_test_answer(&plugin.calls[7], HTTP_RESP_CONFLICT);
        dyncfg_status_unittest_check(df->dyncfg.user_disabled && !df->registration.disable_requested &&
                                     df->registration.phase == DYNCFG_PENDING, child,
                                     "a crossing policy keeps confirmed Disable and owns the newer decision");
        restore_test_answer(&plugin.calls[6], 202);
        restore_test_answer(&plugin.calls[8], HTTP_RESP_CONFLICT);
        if(plugin.count == 10)
            restore_test_answer(&plugin.calls[9], HTTP_RESP_CONFLICT);
        size_t n = plugin.count;
        restore_test_call(remove, edit, NULL);
        restore_test_answer(&plugin.calls[n], 200);
        dyncfg_status_unittest_check(!dyncfg_lookup(child) && !dyncfg_file_present(child), child,
                                     "confirmed Remove deletes the conflicting saved child");
    }
    dyncfg_plugin_delete(localhost, id, NULL, parent.generation);
    dyncfg_file_unittest_remove(child);
}

static void dyncfg_restore_named_unittest(void) {
    struct restore_test_plugin plugin = {0};
    const char *id = "unittest:restore:template";
    const char *child = "unittest:restore:template:job";
    struct dyncfg_add_spec parent = restore_test_spec(&plugin, id, "t1", DYNCFG_TYPE_TEMPLATE);
    struct dyncfg_add_spec job = restore_test_spec(&plugin, child, "g1", DYNCFG_TYPE_JOB);
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = buffer_create(0, NULL);
    buffer_strcat(payload, "{\"value\":1}");
    payload->content_type = CT_APPLICATION_JSON;
    dyncfg_add_low_level(&parent);

    for(size_t order = 0; order < 2; order++) {
        size_t n = plugin.count;
        restore_test_call("config unittest:restore:template add job", wb, payload);
        DYNCFG *df = dyncfg_lookup(child);
        if(!df) {
            dyncfg_unittest_register_error(child, "Add did not reserve the child");
            return;
        }
        char generation[DYNCFG_GENERATION_SIZE];
        strncpyz(generation, df->registration.generation, sizeof(generation) - 1);
        job.generation = generation;
        job.restore_role = "added";
        job.source_type = DYNCFG_SOURCE_TYPE_DYNCFG;
        if(order)
            restore_test_answer(&plugin.calls[n], 202);
        else
            dyncfg_add_low_level(&job);
        dyncfg_status_unittest_check(plugin.count == n + 1, child, "Add waits for both halves");
        if(order)
            dyncfg_add_low_level(&job);
        else
            restore_test_answer(&plugin.calls[n], 202);

        dyncfg_status_unittest_check(plugin.count == n + 2 && strstr(plugin.calls[n + 1].command, " enabled current") &&
                                     !plugin.calls[n + 1].payload[0], child, "no reapplication of an interactive Add");
        restore_test_answer(&plugin.calls[n + 1], 202);
        if(!order) {
            restore_test_call("config unittest:restore:template:job remove", wb, NULL);
            dyncfg_plugin_delete(localhost, child, NULL, generation);
            restore_test_answer(&plugin.calls[n + 2], 200);
            dyncfg_status_unittest_check(!dyncfg_lookup(child), child, "Delete before Remove result releases reservation");
            job.restore_role = "publish";
            dyncfg_add_low_level(&job);
            dyncfg_status_unittest_check(!dyncfg_lookup(child), child, "late publish cannot resurrect removed job");
        }
        else
            dyncfg_plugin_delete(localhost, child, NULL, generation);
    }

    parent.generation = "t2";
    size_t n = plugin.count;
    dyncfg_add_low_level(&parent);
    job = restore_test_spec(&plugin, child, "crossing", DYNCFG_TYPE_JOB);
    dyncfg_add_low_level(&job);
    dyncfg_status_unittest_check(plugin.count == n + 1 && strstr(plugin.calls[n].command, " restore t2 ") &&
                                 strstr(plugin.calls[n].command, " enabled saved job") &&
                                 !strcmp(plugin.calls[n].payload, buffer_tostring(payload)), child,
                                 "template owns one decision even if a passive file arrives");
    restore_test_call("config unittest:restore:template:job remove", wb, NULL);
    dyncfg_status_unittest_check(dyncfg_file_present(child), child, "pending saved job cannot be removed as an orphan");

    uint64_t previous = dyncfg_lookup(child)->registration.revision;
    restore_test_answer(&plugin.calls[n], HTTP_RESP_CONFLICT);
    CLEAN_BUFFER *edit = buffer_create(0, NULL);
    restore_test_call("config unittest:restore:template:job remove", edit, NULL);
    dyncfg_status_unittest_check(plugin.count == n + 2, child, "Remove may cross a handoff");
    n++;
    dyncfg_resume_child(child, NULL, "t1", previous);
    dyncfg_resume_child(child, NULL, "t2", previous);
    dyncfg_resume_child(child, NULL, "t2", previous);
    restore_test_answer(&plugin.calls[n], 200);
    dyncfg_status_unittest_check(plugin.count == n + 2 && strstr(plugin.calls[n + 1].command, " enabled saved job") &&
                                 dyncfg_lookup(child) && dyncfg_lookup(child)->registration.revision > previous, child,
                                 "a sole claimant gets fresh policy once from its current template");
    n++;
    restore_test_call("config unittest:restore:template disable", wb, NULL);
    dyncfg_status_unittest_check(plugin.count == n + 2 && strstr(plugin.calls[n + 1].command, " disabled saved job"),
                                 child, "template Disable supersedes pending adoption");
    restore_test_answer(&plugin.calls[n + 1], 298);
    restore_test_answer(&plugin.calls[n], 202);
    dyncfg_status_unittest_check(dyncfg_lookup(child)->dyncfg.status == DYNCFG_STATUS_DISABLED &&
                                 !dyncfg_lookup(child)->dyncfg.user_disabled, child, "template policy is separate");
    dyncfg_plugin_delete(localhost, id, NULL, "t2");
    // A plugin-only rollback must replay a dynamic-only child even though
    // its last registration belonged to a negotiated template.
    n = plugin.count;
    parent.generation = NULL;
    parent.restore_role = NULL;
    dyncfg_add_low_level(&parent);
    dyncfg_status_unittest_check(plugin.count == n + 1 &&
                                 !strcmp(plugin.calls[n].command, "config unittest:restore:template add job") &&
                                 !strcmp(plugin.calls[n].payload, buffer_tostring(payload)), child,
                                 "older plugin receives saved child without daemon restart");
    if(plugin.count == n + 1)
        restore_test_answer(&plugin.calls[n], 202);
    dyncfg_del_low_level(localhost, id);
    dyncfg_file_unittest_remove(child);
    dyncfg_file_unittest_remove(id);
}

static void dyncfg_unittest_tree_is_standby(const char *id, const char *when) {
    DYNCFG_STATUS status = DYNCFG_STATUS_NONE;
    bool user_disabled = true, degraded = true;

    if(!dyncfg_unittest_tree_entry(id, &status, &user_disabled, &degraded)) {
        dyncfg_status_unittest_check(false, id, when);
        return;
    }

    fprintf(stderr, "CHECK '%s' tree %s: status '%s', user_disabled %s, degraded %s\n",
            id, when, dyncfg_id2status(status), user_disabled ? "true" : "false", degraded ? "true" : "false");

    dyncfg_status_unittest_check(status == DYNCFG_STATUS_STANDBY, id, "the tree lists the job as standby");
    dyncfg_status_unittest_check(!user_disabled, id, "the tree does not list a standby job as user-disabled");
    dyncfg_status_unittest_check(!degraded, id, "a standby job does not degrade the tree");
}

// A plugin reports a job it holds enabled but does not run by design. The
// daemon lists that status, never turns it into a user-disabled state, and
// replays the job as enabled after a restart.
static void dyncfg_standby_unittest(void) {
    const char *id = "unittest:sync:template1:standby1";

    // registered as standby: the daemon enables it, it does not disable it
    dyncfg_unittest_add((TEST){
        .id = strdupz(id),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_JOB,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_USER,
        .status = DYNCFG_STATUS_STANDBY,
        .sync = true,
        .expected = {
            .enabled = true,
        }
    });

    DYNCFG *df = dictionary_get(dyncfg_globals.nodes, id);
    dyncfg_status_unittest_check(df != NULL, id, "the standby job is registered");
    if(!df)
        return;

    dyncfg_status_unittest_check(!df->dyncfg.user_disabled, id, "a job registered as standby is not user-disabled");

    // the reply to ENABLE implies running; the plugin corrects it with a status frame
    uint32_t saves = df->dyncfg.saves;
    dyncfg_status_low_level(localhost, id, DYNCFG_STATUS_STANDBY);
    dyncfg_status_unittest_check(df->current.status == DYNCFG_STATUS_STANDBY, id, "the status frame stores standby");
    dyncfg_status_unittest_check(
        !df->dyncfg.user_disabled && df->dyncfg.saves == saves, id, "a standby status frame changes no saved state");
    dyncfg_unittest_tree_is_standby(id, "after the status frame");

    // restart: only the saved file survives the process, and it carries no status
    dyncfg_file_save(id, df);
    dyncfg_del_low_level(localhost, id);
    dictionary_del(dyncfg_globals.nodes, id);
    dictionary_garbage_collect(dyncfg_globals.nodes);

    dyncfg_file_unittest_reload();

    DYNCFG *loaded = dictionary_get(dyncfg_globals.nodes, id);
    dyncfg_status_unittest_check(loaded != NULL, id, "the saved standby job loads");
    if(!loaded)
        return;

    dyncfg_status_unittest_check(loaded->current.status == DYNCFG_STATUS_ORPHAN, id, "a loaded job waits as orphan");
    dyncfg_status_unittest_check(!loaded->dyncfg.user_disabled, id, "a saved standby job is not user-disabled");

    // the plugin registers it as standby again: the daemon replays it as enabled
    dyncfg_unittest_add((TEST){
        .id = strdupz(id),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_JOB,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_UPDATE | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_USER,
        .status = DYNCFG_STATUS_STANDBY,
        .sync = true,
        .expected = {
            .enabled = true,
        },
        .last_saves = loaded->dyncfg.saves,
    });

    dyncfg_status_low_level(localhost, id, DYNCFG_STATUS_STANDBY);
    dyncfg_unittest_tree_is_standby(id, "after the replay");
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
    dyncfg_status_unittest_check(dyncfg_file_save(id, &saved), id, "the job is saved");
    dyncfg_cleanup(&saved);

    CLEAN_CHAR_P *escaped_id = dyncfg_escape_id_for_filename(id);
    char d_name[FILENAME_MAX];
    snprintfz(d_name, sizeof(d_name), "%s.dyncfg", escaped_id);
    char filename[PATH_MAX];
    snprintfz(filename, sizeof(filename), "%s/%s", dyncfg_globals.dir, d_name);

    dyncfg_file_unittest_reload();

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

static bool dyncfg_save_unittest_payload(const char *id, DYNCFG *df, const char *payload) {
    buffer_flush(df->dyncfg.payload);
    buffer_strcat(df->dyncfg.payload, payload);
    return dyncfg_file_save(id, df);
}

// Restart: the record must still load, with the payload last saved.
static bool dyncfg_save_unittest_reloads(const char *id, const char *payload) {
    dyncfg_file_unittest_reload();
    DYNCFG *loaded = dictionary_get(dyncfg_globals.nodes, id);
    bool ok = loaded && !dyncfg_file_unsafe(id) && !loaded->dyncfg.invalid_payload && loaded->dyncfg.payload &&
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
    struct dyncfg_saved_state before = df->dyncfg;
    bool failed = limited && !dyncfg_file_save(id, df) && df->dyncfg.saves == before.saves &&
                  df->dyncfg.created_ut == before.created_ut && df->dyncfg.modified_ut == before.modified_ut;

    setrlimit(RLIMIT_FSIZE, &old);
    signal(SIGXFSZ, handler);
    return failed;
}
#endif

struct dyncfg_save_unittest_race {
    const char *id;
    DYNCFG *df;
    bool saved;
};

static void dyncfg_save_unittest_race_thread(void *ptr) {
    struct dyncfg_save_unittest_race *r = ptr;
    r->saved = dyncfg_file_save(r->id, r->df);
}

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
                                   dyncfg_file_unittest_matches(name, before), "read-only record is not replaced");
        dyncfg_file_unittest_check(chmod(path, 0600) == 0 && chmod(dyncfg_globals.dir, 0500) == 0 &&
                                   !dyncfg_save_unittest_payload(id, &df, "{\"v\":4}") &&
                                   dyncfg_file_unittest_matches(name, before),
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
    dyncfg_file_unittest_check(!dyncfg_save_unittest_payload(id, &df, "{}") && !dyncfg_save_unittest_exists(target),
                               "dangling symlink is refused");
    unlink(path);
    dyncfg_file_unittest_reload();

    dyncfg_file_unittest_check(dyncfg_save_unittest_too_big(id, &df) && !dyncfg_save_unittest_exists(name) &&
                               !dyncfg_file_present(id) && !dyncfg_file_unsafe(id), "failed creation leaves nothing");
    dyncfg_file_unittest_check(dyncfg_save_unittest_payload(id, &df, "{\"v\":7}") && dyncfg_file_present(id) &&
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

    // two IDs that escape to one name: one creator wins, and its record is complete
    buffer_flush(df.dyncfg.payload);
    buffer_strcat(df.dyncfg.payload, "{}");
    DYNCFG other = df;
    bool exclusive = true;
    for(size_t i = 0; i < 50; i++) {
        struct dyncfg_save_unittest_race r[2] = { { .id = id, .df = &df }, { .id = "unittest%3Asave", .df = &other } };
        ND_THREAD *threads[2];
        for(size_t t = 0; t < 2; t++)
            threads[t] = nd_thread_create("unittest", NETDATA_THREAD_OPTION_DEFAULT,
                                          dyncfg_save_unittest_race_thread, &r[t]);
        for(size_t t = 0; t < 2; t++)
            nd_thread_join(threads[t]);
        const char *winner = r[0].saved ? r[0].id : r[1].id;
        const char *loser = r[0].saved ? r[1].id : r[0].id;
        exclusive = r[0].saved != r[1].saved && dyncfg_file_present(winner) && !dyncfg_file_present(loser) &&
                    dyncfg_save_unittest_reloads(winner, "{}") && exclusive;
        dyncfg_file_delete(winner);
    }
    dyncfg_file_unittest_check(exclusive, "one of two concurrent creators wins");

    dyncfg_file_unittest_check(dyncfg_save_unittest_temporary_files() == 0, "no temporary files are left");
    dyncfg_cleanup(&df);
}

// ----------------------------------------------------------------------------
// what an inline handler runs with must be what is saved

#define INLINE_LIVE_ID "unittest:inline_live"
#define INLINE_LIVE_JOB INLINE_LIVE_ID ":job"
#define INLINE_LIVE_FILE "unittest%3Ainline_live%3Ajob.dyncfg"

struct inline_live_test {
    struct inline_test_state state; // inline_test_call() resets it
    int reject;                     // answer this without applying
    void (*during)(struct inline_live_test *t); // runs once, after applying or rejecting
    int during_code[2];
    bool cancelled;
    bool exists;
    bool disabled;
    char payload[32];
};

static int inline_live_test_handler(const char *transaction __maybe_unused, const char *id, DYNCFG_CMDS cmd,
                                    const char *name, BUFFER *payload, usec_t *stop __maybe_unused,
                                    bool *cancelled __maybe_unused, BUFFER *wb, HTTP_ACCESS access __maybe_unused,
                                    const char *source __maybe_unused, void *data);

static void inline_live_test_register(struct inline_live_test *t, const char *id, DYNCFG_TYPE type) {
    bool job = type == DYNCFG_TYPE_JOB;
    dyncfg_add(&(struct dyncfg_add_inline_spec){
        .host = localhost, .id = id, .path = "/unittests", .status = DYNCFG_STATUS_ACCEPTED, .type = type,
        .source_type = job ? DYNCFG_SOURCE_TYPE_DYNCFG : DYNCFG_SOURCE_TYPE_INTERNAL, .source = "fixture",
        .cmds = job ? DYNCFG_CMD_UPDATE | DYNCFG_CMD_REMOVE : DYNCFG_CMD_ADD,
        .view_access = HTTP_ACCESS_NONE, .edit_access = HTTP_ACCESS_NONE,
        .cb = inline_live_test_handler, .data = t,
    });
}

static int inline_live_test_handler(const char *transaction __maybe_unused, const char *id, DYNCFG_CMDS cmd,
                                    const char *name, BUFFER *payload, usec_t *stop __maybe_unused,
                                    bool *cancelled __maybe_unused, BUFFER *wb, HTTP_ACCESS access __maybe_unused,
                                    const char *source __maybe_unused, void *data) {
    struct inline_live_test *t = data;
    t->state.calls++;
    void (*during)(struct inline_live_test *) = t->during;
    t->during = NULL;
    if(t->reject) {
        if(during)
            during(t);
        return dyncfg_default_response(wb, t->reject, "");
    }

    if(cmd == DYNCFG_CMD_ADD) {
        char job[256];
        snprintfz(job, sizeof(job), "%s:%s", id, name);
        inline_live_test_register(t, job, DYNCFG_TYPE_JOB);
    }
    // the other job has no live state
    if(name ? !strcmp(name, "job") : !strcmp(id, INLINE_LIVE_JOB)) {
        if(cmd == DYNCFG_CMD_ADD || cmd == DYNCFG_CMD_UPDATE) {
            t->exists = true;
            strncpyz(t->payload, buffer_tostring(payload), sizeof(t->payload) - 1);
        }
        else if(cmd == DYNCFG_CMD_ENABLE || cmd == DYNCFG_CMD_DISABLE)
            t->disabled = cmd == DYNCFG_CMD_DISABLE;
        else if(cmd == DYNCFG_CMD_REMOVE)
            t->exists = false;
    }
    if(cmd == DYNCFG_CMD_REMOVE)
        dyncfg_del(localhost, id);

    if(during)
        during(t);
    return dyncfg_default_response(wb, payload ? DYNCFG_RESP_ACCEPTED : HTTP_RESP_OK, "");
}

static bool inline_live_test_is_cancelled(void *data) {
    struct inline_live_test *t = data;
    return t->cancelled;
}

// t is NULL for a call that is not the one under test
static int inline_live_test_request(struct inline_live_test *t, const char *cmd, const char *text) {
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    CLEAN_BUFFER *payload = NULL;
    if(text) {
        payload = buffer_create(0, NULL);
        buffer_strcat(payload, text);
        payload->content_type = CT_APPLICATION_JSON;
    }
    if(t)
        t->state.calls = 0;
    return nrpc_call(&(struct nrpc_call_spec){
        .owner = rrdhost_nrpc_owner(localhost), .cmd = cmd, .payload = payload,
        .source = "fixture", .user_access = HTTP_ACCESS_ALL, .timeout_s = 10, .wait = true, .result_wb = wb,
        .is_cancelled = { .cb = t ? inline_live_test_is_cancelled : NULL, .data = t },
    });
}

static bool inline_live_test_matches_saved(const struct inline_live_test *t) {
    CLEAN_CHAR_P *saved = dyncfg_save_unittest_read(INLINE_LIVE_FILE);
    if(!saved || !t->exists)
        return !saved && !t->exists;
    const char *payload = strstr(saved, "---\n");
    return payload && !strcmp(payload + 4, t->payload) &&
           strstr(saved, t->disabled ? "\nuser_disabled=true\n" : "\nuser_disabled=false\n");
}

static void inline_live_test_expect(struct inline_live_test *t, const char *cmd, const char *text,
                                    int expected, size_t calls, const char *test) {
    int code = inline_live_test_request(t, cmd, text);
    char msg[256];
    snprintfz(msg, sizeof(msg), "%s (code %d, calls %zu)", test, code, t->state.calls);
    dyncfg_status_unittest_check(code == expected && t->state.calls == calls, cmd, msg);
    dyncfg_status_unittest_check(inline_live_test_matches_saved(t), cmd, test);
    dyncfg_status_unittest_check(dyncfg_save_unittest_temporary_files() == 0, cmd, "no temporary files are left");
}

static void inline_live_test_during_cancel(struct inline_live_test *t) {
    t->cancelled = true;
}

static void inline_live_test_during_edits(struct inline_live_test *t) {
    t->during_code[0] = inline_live_test_request(NULL, "config " INLINE_LIVE_JOB " update", "{\"v\":100}");
    t->during_code[1] = inline_live_test_request(NULL, "config " INLINE_LIVE_ID " add other", "{}");
}

static void inline_live_test_during_remove(struct inline_live_test *t) {
    t->during_code[0] = inline_live_test_request(NULL, "config " INLINE_LIVE_JOB " remove", NULL);
}

// The final rename cannot replace a directory.
static void inline_live_test_during_break(struct inline_live_test *t __maybe_unused) {
    char path[PATH_MAX];
    snprintfz(path, sizeof(path), "%s/%s", dyncfg_globals.dir, INLINE_LIVE_FILE);
    unlink(path);
    dyncfg_file_unittest_check(mkdir(path, 0700) == 0, "break the final rename");
}

static void inline_live_test_during_foreign_file(struct inline_live_test *t __maybe_unused) {
    dyncfg_file_unittest_check(dyncfg_file_unittest_write(INLINE_LIVE_FILE, "foreign", 7), "foreign fixture");
}

#ifndef OS_WINDOWS
static void inline_live_test_during_read_only(struct inline_live_test *t __maybe_unused) {
    dyncfg_file_unittest_check(chmod(dyncfg_globals.dir, 0500) == 0, "read-only directory");
}
#endif

// what a health reload does to an alert that is gone from its .conf file
static void inline_live_test_during_unregister(struct inline_live_test *t __maybe_unused) {
    dyncfg_del(localhost, INLINE_LIVE_JOB);
}

static void inline_live_test_remove_temporary_files(void) {
    DIR *dir = opendir(dyncfg_globals.dir);
    struct dirent *entry;
    while(dir && (entry = readdir(dir)))
        if(strstartswith(entry->d_name, ".dyncfg-")) {
            char path[PATH_MAX];
            snprintfz(path, sizeof(path), "%s/%s", dyncfg_globals.dir, entry->d_name);
            dyncfg_file_unittest_check(remove(path) == 0, "remove a temporary file");
        }
    if(dir)
        closedir(dir);
}

// Without the fix a failed edit is applied. Undo it, so that every case stands alone.
static void inline_live_test_reset(struct inline_live_test *t, const struct inline_live_test *before) {
    if(t->exists && !before->exists)
        dyncfg_del(localhost, INLINE_LIVE_JOB);
    else if(!t->exists && before->exists)
        inline_live_test_register(t, INLINE_LIVE_JOB, DYNCFG_TYPE_JOB);
    t->exists = before->exists;
    t->disabled = before->disabled;
    strncpyz(t->payload, before->payload, sizeof(t->payload) - 1);
}

static void dyncfg_inline_live_unittest(void) {
    const char *add = "config " INLINE_LIVE_ID " add job";
    const char *update = "config " INLINE_LIVE_JOB " update";
    const char *enable = "config " INLINE_LIVE_JOB " enable";
    const char *disable = "config " INLINE_LIVE_JOB " disable";
    const char *remove = "config " INLINE_LIVE_JOB " remove";
    const int failed = HTTP_RESP_INTERNAL_SERVER_ERROR;
    struct inline_live_test t = {0};
    const struct inline_live_test empty = {0};
    inline_live_test_register(&t, INLINE_LIVE_ID, DYNCFG_TYPE_TEMPLATE);

    const char *dir = dyncfg_globals.dir;
    char missing[PATH_MAX], file[PATH_MAX];
    snprintfz(missing, sizeof(missing), "%s/missing", dir);
    snprintfz(file, sizeof(file), "%s/%s", dir, INLINE_LIVE_FILE);

    // the first save
    dyncfg_globals.dir = missing;
    int code = inline_live_test_request(&t, add, "{\"v\":1}");
    dyncfg_globals.dir = dir;
    dyncfg_status_unittest_check(code == failed && !t.exists && !dyncfg_lookup(INLINE_LIVE_JOB), add,
                                 "Add without storage does not create a live job");
    inline_live_test_reset(&t, &empty);
    dyncfg_file_unittest_check(dyncfg_file_unittest_write(INLINE_LIVE_FILE, "untracked", 9), "untracked fixture");
    code = inline_live_test_request(&t, add, "{\"v\":1}");
    dyncfg_status_unittest_check(code == failed && !t.exists &&
                                 dyncfg_file_unittest_matches(INLINE_LIVE_FILE, "untracked"), add,
                                 "Add over an untracked file does not create a live job");
    inline_live_test_reset(&t, &empty);
    dyncfg_file_unittest_unlink(INLINE_LIVE_FILE);
    t.reject = HTTP_RESP_BAD_REQUEST;
    inline_live_test_expect(&t, add, "{\"v\":1}", HTTP_RESP_BAD_REQUEST, 1, "a rejected Add saves nothing");
    dyncfg_status_unittest_check(!dyncfg_file_present(INLINE_LIVE_JOB), add, "a rejected Add claims nothing");
    t.reject = 0;
    inline_live_test_expect(&t, add, "{\"v\":1}", DYNCFG_RESP_ACCEPTED, 1, "Add after the failures");
#ifndef OS_WINDOWS
    struct stat st;
    mode_t mask = umask(0);
    umask(mask);
    dyncfg_file_unittest_check(stat(file, &st) == 0 && (st.st_mode & 0777) == (0666 & ~mask),
                               "a new record gets the default permissions");
#endif

    // storage failures and retries; the handler starts enabled, then disabled
    const struct { const char *cmd, *text; int code; } edits[] = {
        { update,  "{\"v\":2}", DYNCFG_RESP_ACCEPTED },
        { disable, NULL,        HTTP_RESP_OK },
        { update,  "{\"v\":3}", DYNCFG_RESP_ACCEPTED },
        { enable,  NULL,        HTTP_RESP_OK },
        { remove,  NULL,        HTTP_RESP_OK },
        { add,     "{\"v\":4}", DYNCFG_RESP_ACCEPTED },
    };
    for(size_t i = 0; i < _countof(edits); i++) {
        struct inline_live_test before = t;
        CLEAN_CHAR_P *saved = dyncfg_save_unittest_read(INLINE_LIVE_FILE);
        dyncfg_globals.dir = saved ? file : missing;
        code = inline_live_test_request(&t, edits[i].cmd, edits[i].text);
        dyncfg_globals.dir = dir;
        dyncfg_status_unittest_check(code == failed && t.exists == before.exists && t.disabled == before.disabled &&
                                     !strcmp(t.payload, before.payload), edits[i].cmd,
                                     "an edit that cannot be saved is not applied");
        dyncfg_status_unittest_check(inline_live_test_matches_saved(&t), edits[i].cmd,
                                     "an edit that cannot be saved keeps the record");
        inline_live_test_reset(&t, &before);

        if(saved) {
            t.reject = HTTP_RESP_BAD_REQUEST;
            inline_live_test_expect(&t, edits[i].cmd, edits[i].text, t.reject, 1, "a rejected edit keeps the record");
            t.reject = 0;
        }
        inline_live_test_expect(&t, edits[i].cmd, edits[i].text, edits[i].code, 1, "a retry is applied and saved");
    }

    // cancellation, before and after the handler applied the edit
    t.cancelled = true;
    inline_live_test_expect(&t, update, "{\"v\":5}", HTTP_RESP_CLIENT_CLOSED_REQUEST, 0, "a cancelled edit is not applied");
    t.cancelled = false;
    t.during = inline_live_test_during_cancel;
    inline_live_test_expect(&t, update, "{\"v\":6}", DYNCFG_RESP_ACCEPTED, 1, "a late cancellation still saves");
    t.cancelled = false;

    // edits that arrive while the handler runs
    t.during = inline_live_test_during_edits;
    code = inline_live_test_request(&t, update, "{\"v\":7}");
    dyncfg_status_unittest_check(code == DYNCFG_RESP_ACCEPTED && inline_live_test_matches_saved(&t) &&
                                 !strcmp(t.payload, "{\"v\":7}"), update, "concurrent edits of one job are not mixed");
    dyncfg_status_unittest_check(t.during_code[0] == HTTP_RESP_SERVICE_UNAVAILABLE, update,
                                 "a second edit of the job is refused");
    dyncfg_status_unittest_check(t.during_code[1] == DYNCFG_RESP_ACCEPTED, update, "an edit of another job is accepted");
    inline_live_test_request(NULL, "config " INLINE_LIVE_ID ":other remove", NULL);

    // the last rename fails, after the edit was applied
    t.during = inline_live_test_during_break;
    code = inline_live_test_request(&t, update, "{\"v\":8}");
    DYNCFG *df = dyncfg_lookup(INLINE_LIVE_JOB);
    dyncfg_status_unittest_check(code == failed && df && !strcmp(buffer_tostring(df->dyncfg.payload), "{\"v\":7}") &&
                                 dyncfg_save_unittest_temporary_files() == 0, update, "a failed rename is reported");
    dyncfg_file_unittest_check(rmdir(file) == 0, "repair the storage");
    inline_live_test_expect(&t, update, "{\"v\":8}", DYNCFG_RESP_ACCEPTED, 1, "retry after a failed rename");

    // the handler already unregistered the job, so a second Remove looks like that of an orphan
    t.during = inline_live_test_during_remove;
    inline_live_test_expect(&t, remove, NULL, HTTP_RESP_OK, 1, "Remove deletes the job and its record");
    dyncfg_status_unittest_check(t.during_code[0] == HTTP_RESP_SERVICE_UNAVAILABLE, remove,
                                 "a second Remove is refused while the first runs");
    dyncfg_status_unittest_check(!dyncfg_lookup(INLINE_LIVE_JOB) && !dyncfg_file_present(INLINE_LIVE_JOB), remove,
                                 "Remove leaves nothing");

    t.during = inline_live_test_during_break;
    code = inline_live_test_request(&t, add, "{\"v\":9}");
    df = dyncfg_lookup(INLINE_LIVE_JOB);
    dyncfg_status_unittest_check(code == failed && df && df->current.status == DYNCFG_STATUS_INCOMPLETE &&
                                 !dyncfg_file_present(INLINE_LIVE_JOB), add, "a job whose last rename failed is incomplete");
    dyncfg_file_unittest_check(rmdir(file) == 0, "repair the storage");
    inline_live_test_expect(&t, remove, NULL, HTTP_RESP_OK, 1, "Remove deletes an incomplete job");

    // the first edit of a job without a record, rejected after the job is gone
    inline_live_test_register(&t, INLINE_LIVE_JOB, DYNCFG_TYPE_JOB);
    t.reject = HTTP_RESP_BAD_REQUEST;
    t.during = inline_live_test_during_unregister;
    inline_live_test_expect(&t, update, "{\"v\":10}", HTTP_RESP_SERVICE_UNAVAILABLE, 1, "the job was unregistered");
    dyncfg_status_unittest_check(!dyncfg_lookup(INLINE_LIVE_JOB), update, "a job without a record does not become an orphan");
    dictionary_del(dyncfg_globals.nodes, INLINE_LIVE_JOB);
    t.reject = 0;

    // a directory under the name of the record
    inline_live_test_expect(&t, add, "{\"v\":11}", DYNCFG_RESP_ACCEPTED, 1, "Add before the last cases");
    inline_live_test_during_break(&t);
    code = inline_live_test_request(&t, remove, NULL);
    bool kept = rmdir(file) == 0;
    dyncfg_status_unittest_check(code == failed && t.exists && kept && dyncfg_save_unittest_temporary_files() == 0,
                                 remove, "Remove does not move a directory");
    inline_live_test_remove_temporary_files();
    inline_live_test_reset(&t, &(struct inline_live_test){ .exists = true, .payload = "{\"v\":11}" });
    inline_live_test_expect(&t, update, "{\"v\":12}", DYNCFG_RESP_ACCEPTED, 1, "save after the repair");

#ifndef OS_WINDOWS
    // the record is moved aside, but the copy cannot be deleted; root ignores these permissions
    if(geteuid() != 0) {
        t.during = inline_live_test_during_read_only;
        code = inline_live_test_request(&t, remove, NULL);
        dyncfg_file_unittest_check(chmod(dyncfg_globals.dir, 0700) == 0, "restore directory access");
        dyncfg_status_unittest_check(code == failed && dyncfg_save_unittest_temporary_files() == 1, remove,
                                     "a copy that Remove leaves behind is reported");
        dyncfg_status_unittest_check(inline_live_test_matches_saved(&t) && !dyncfg_lookup(INLINE_LIVE_JOB) &&
                                     !dyncfg_file_present(INLINE_LIVE_JOB), remove, "the job is removed all the same");
        inline_live_test_remove_temporary_files();
        inline_live_test_expect(&t, add, "{\"v\":12}", DYNCFG_RESP_ACCEPTED, 1, "Add after a copy was left behind");
    }
#endif

    // a first save must not replace a file that appeared while the handler ran
    inline_live_test_expect(&t, remove, NULL, HTTP_RESP_OK, 1, "Remove before the first save");
    t.during = inline_live_test_during_foreign_file;
    code = inline_live_test_request(&t, add, "{\"v\":12}");
    dyncfg_status_unittest_check(code == failed && dyncfg_file_unittest_matches(INLINE_LIVE_FILE, "foreign") &&
                                 dyncfg_save_unittest_temporary_files() == 0, add, "a first save keeps the other file");
    dyncfg_file_unittest_unlink(INLINE_LIVE_FILE);
    inline_live_test_expect(&t, update, "{\"v\":12}", DYNCFG_RESP_ACCEPTED, 1, "save after the other file is gone");

#ifndef OS_WINDOWS
    // a rejected Remove puts back a symlink, not its target
    char target[PATH_MAX];
    struct stat link_st;
    snprintfz(target, sizeof(target), "%s/unittest-live-target", dir);
    dyncfg_file_unittest_check(rename(file, target) == 0 && symlink("unittest-live-target", file) == 0, "symlink fixture");
    t.reject = HTTP_RESP_BAD_REQUEST;
    inline_live_test_expect(&t, remove, NULL, t.reject, 1, "a rejected Remove keeps a symlinked record");
    t.reject = 0;
    dyncfg_file_unittest_check(lstat(file, &link_st) == 0 && S_ISLNK(link_st.st_mode), "the record is still a symlink");
    dyncfg_file_unittest_check(unlink(file) == 0 && rename(target, file) == 0, "undo the symlink fixture");
#endif

    // the record cannot go back, because another file took its name
    t.reject = HTTP_RESP_BAD_REQUEST;
    t.during = inline_live_test_during_foreign_file;
    code = inline_live_test_request(&t, remove, NULL);
    t.reject = 0;
    dyncfg_status_unittest_check(code == failed && dyncfg_save_unittest_temporary_files() == 1 &&
                                 dyncfg_file_unittest_matches(INLINE_LIVE_FILE, "foreign"), remove,
                                 "a record that cannot be put back is reported and kept aside");
    code = inline_live_test_request(&t, update, "{\"v\":13}");
    dyncfg_status_unittest_check(code == HTTP_RESP_SERVICE_UNAVAILABLE && t.state.calls == 0 &&
                                 dyncfg_file_unittest_matches(INLINE_LIVE_FILE, "foreign"), update,
                                 "the other file is not overwritten");
    inline_live_test_remove_temporary_files();
    dyncfg_file_unittest_unlink(INLINE_LIVE_FILE);
    dyncfg_file_unittest_reload();
    inline_live_test_expect(&t, remove, NULL, HTTP_RESP_OK, 1, "Remove after the repair");

    dyncfg_del(localhost, INLINE_LIVE_ID);
}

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
        int code = inline_live_test_request(NULL, steps[i].cmd, payload);

        const RRD_ALERT_PROTOTYPE *ap = dictionary_get(health_globals.prototypes.dict, "unittest-disabled");
        const DYNCFG *df = dyncfg_lookup(HEALTH_TEST_JOB);
        char msg[256];
        snprintfz(msg, sizeof(msg), "%s (code %d, alert %s)", steps[i].test, code,
                  !ap ? "missing" : ap->_internal.enabled ? "enabled" : "disabled");
        dyncfg_status_unittest_check(code == steps[i].code && ap && ap->_internal.enabled == steps[i].enabled &&
                                     df && df->dyncfg.user_disabled == steps[i].user_disabled &&
                                     (df->current.status != DYNCFG_STATUS_DISABLED) == steps[i].enabled,
                                     steps[i].cmd, msg);
    }

    // Add under a disabled template
    inline_live_test_request(NULL, remove, NULL);
    inline_live_test_request(NULL, template_disable, NULL);
    int code = inline_live_test_request(NULL, add, health_test_rules(rules, sizeof(rules), true));
    const RRD_ALERT_PROTOTYPE *ap = dictionary_get(health_globals.prototypes.dict, "unittest-disabled");
    dyncfg_status_unittest_check(code == DYNCFG_RESP_ACCEPTED_DISABLED && ap && !ap->_internal.enabled, add,
                                 "Add keeps an alert of a disabled template off");
    inline_live_test_request(NULL, template_enable, NULL);
    dyncfg_status_unittest_check(ap && ap->_internal.enabled, template_enable, "the template starts the added alert");
    inline_live_test_request(NULL, remove, NULL);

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

    nrpc_inflight_calls_create();
    dyncfg_init(false);

    // All reloads exercise the production directory scanner, isolated from
    // real saved configurations and concurrent invocations of this test.
    const char *config_dir = dyncfg_globals.dir;
    ND_UUID run;
    uuid_generate(run.uuid);
    char uuid[UUID_COMPACT_STR_LEN], directory[PATH_MAX];
    uuid_unparse_lower_compact(run.uuid, uuid);
    int len = snprintf(directory, sizeof(directory), "%s/unittest-%s", config_dir, uuid);
    if(len < 0 || (size_t)len >= sizeof(directory) || mkdir(directory, 0700) != 0) {
        dictionary_destroy(dyncfg_unittest_data.nodes);
        return 1;
    }
    dyncfg_globals.dir = directory;
    dyncfg_load_all();
    dyncfg_file_unittest();
    dyncfg_saved_state_unittest();
    dyncfg_save_unittest();
    dyncfg_status_unittest();
    dyncfg_inline_save_unittest();
    dyncfg_inline_remove_unittest();
    dyncfg_inline_live_unittest();
    dyncfg_health_disabled_unittest();
    dyncfg_loaded_access_unittest();
    dyncfg_legacy_single_unittest();
    dyncfg_restore_scan_unittest();
    dyncfg_restore_single_unittest();
    dyncfg_restore_policy_unittest();
    dyncfg_restore_policy_retry_unittest();
    dyncfg_restore_crossing_repair_unittest(REPAIR_FIRST);
    dyncfg_restore_crossing_repair_unittest(POLICY_FIRST);
    dyncfg_restore_crossing_repair_unittest(REPAIR_SAVE_FAILED);
    dyncfg_restore_hidden_add_unittest();
    dyncfg_restore_hidden_discovery_unittest(true);
    dyncfg_restore_hidden_discovery_unittest(false);
    dyncfg_restore_failed_add_unittest();
    dyncfg_restore_hidden_unittest();
    dyncfg_restore_conflict_unittest();
    dyncfg_restore_named_unittest();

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
        .status = DYNCFG_STATUS_RUNNING,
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
        .status = DYNCFG_STATUS_RUNNING,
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
        .status = DYNCFG_STATUS_RUNNING,
        .sync = true,
    }); (void)template1;

    // Replay the standby file before the other tests create saved jobs.
    dyncfg_standby_unittest();

    TEST *template2 = dyncfg_unittest_add((TEST){
        .id = strdupz("unittest:async:template2"),
        .source = strdupz(LINE_FILE_STR),
        .type = DYNCFG_TYPE_TEMPLATE,
        .cmds = DYNCFG_CMD_SCHEMA | DYNCFG_CMD_ADD | DYNCFG_CMD_ENABLE | DYNCFG_CMD_DISABLE,
        .source_type = DYNCFG_SOURCE_TYPE_INTERNAL,
        .status = DYNCFG_STATUS_RUNNING,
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
        .status = DYNCFG_STATUS_RUNNING,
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
        .status = DYNCFG_STATUS_RUNNING,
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
        .status = DYNCFG_STATUS_RUNNING,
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
        .status = DYNCFG_STATUS_RUNNING,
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
        .status = DYNCFG_STATUS_RUNNING,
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
        .status = DYNCFG_STATUS_RUNNING,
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
    dyncfg_files_shutdown();
    dyncfg_globals.dir = config_dir;
    dyncfg_file_unittest_check(rmdir(directory) == 0, "test directory is empty after cleanup");
    dictionary_destroy(dyncfg_unittest_data.nodes);
    buffer_free(wb);
    return __atomic_load_n(&dyncfg_unittest_data.errors, __ATOMIC_RELAXED) > 0 ? 1 : 0;
}

// SPDX-License-Identifier: GPL-3.0-or-later

#include "mcp-tools-execute-function.h"
#include "mcp-tools-execute-function-registry.h"
#include "nrpc/nrpc.h"

// ----------------------------------------------------------------------------
// Regression test for GHSA-6628-vxm3-4g8g.
//
// An anonymous MCP execute_function caller could obtain protected function
// metadata (systemd-journal __logs_sources option names, file counts, sizes,
// coverage windows, timestamps) that the normal /api/v3/function path denies.
// The metadata is produced by mcp_functions_registry_get() -> "<fn> info", which
// then ran with HTTP_ACCESS_ALL and ignored the caller's real access (it now runs
// with the caller's access, see MCP_UT_PROBE_FN below).
//
// The fix authorizes the caller (nrpc_method_authorize) in
// mcp_tool_execute_function_execute() BEFORE that metadata path runs. The
// metadata call itself is now also refused for this caller, so CASE 1 checks
// that the denial comes from that gate.
//
// This test drives the real MCP handler with an anonymous caller and a
// protected function whose "info" callback:
//   (a) increments a call counter — reaching it means the elevated metadata
//       path executed, which must NOT happen for an unauthorized caller; and
//   (b) embeds a secret marker in its option metadata — which must never appear
//       in the response sent to an unauthorized caller.
// Remove the authorization call from the handler and this test fails: the
// denial then comes from the metadata call, not from the gate.

#define MCP_UT_FN "unittest-mcp-protected"
#define MCP_UT_SECRET "UNITTEST_SECRET_SOURCE_METADATA"

static int mcp_ut_info_calls = 0;

// Inline execute callback. Returns a systemd-journal-like "info" schema whose
// required parameter carries option metadata (the sensitive part). Reaching
// here means the metadata path ran.
static int mcp_ut_protected_cb(BUFFER *wb, const char *function __maybe_unused,
                               BUFFER *payload __maybe_unused, const char *source __maybe_unused) {
    mcp_ut_info_calls++;

    buffer_flush(wb);
    wb->content_type = CT_APPLICATION_JSON;
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    buffer_json_member_add_uint64(wb, "v", 3);
    buffer_json_member_add_uint64(wb, "status", HTTP_RESP_OK);
    buffer_json_member_add_string(wb, "type", "table");
    buffer_json_member_add_string(wb, "help", "unittest protected function");

    buffer_json_member_add_array(wb, "required_params");
    {
        buffer_json_add_array_item_object(wb); // the __logs_sources selector
        buffer_json_member_add_string(wb, "id", "__logs_sources");
        buffer_json_member_add_string(wb, "name", "source");
        buffer_json_member_add_string(wb, "help", "select a log source");
        buffer_json_member_add_string(wb, "type", "select");

        buffer_json_member_add_array(wb, "options");
        {
            buffer_json_add_array_item_object(wb);
            buffer_json_member_add_string(wb, "id", "all");
            buffer_json_member_add_string(wb, "name", "all");
            // Sensitive metadata that /api/v3/function denies to anonymous callers.
            buffer_json_member_add_string(wb, "info", MCP_UT_SECRET " 4 files, 48MiB, covering 2d");
            buffer_json_object_close(wb);
        }
        buffer_json_array_close(wb); // options

        buffer_json_object_close(wb);
    }
    buffer_json_array_close(wb); // required_params

    buffer_json_finalize(wb);
    return HTTP_RESP_OK;
}

static bool mcp_ut_output_contains(MCP_CLIENT *mcpc, const char *needle) {
    if (mcpc->error && buffer_strlen(mcpc->error) && strstr(buffer_tostring(mcpc->error), needle))
        return true;
    for (size_t i = 0; i < mcpc->response_chunks_used; i++) {
        BUFFER *b = mcpc->response_chunks[i].buffer;
        if (b && buffer_strlen(b) && strstr(buffer_tostring(b), needle))
            return true;
    }
    return false;
}

static struct json_object *mcp_ut_params(const char *node, const char *function) {
    struct json_object *p = json_object_new_object();
    json_object_object_add(p, "node", json_object_new_string(node));
    json_object_object_add(p, "function", json_object_new_string(function));
    return p;
}

// ----------------------------------------------------------------------------
// The "<fn> info" metadata call runs with the caller's identity: the function
// text comes from the caller and a handler may act on extra words in it.
// MCP_UT_PROBE_FN is open to anonymous callers and records the source of
// every "info" call it receives.

#define MCP_UT_PROBE_FN "unittest-mcp-probe"

static int mcp_ut_probe_info_calls = 0;
static int mcp_ut_probe_all_calls = 0;
static const char *mcp_ut_probe_caller_function = "";
static char mcp_ut_probe_error[512];
static char mcp_ut_probe_source[1024];
static char mcp_ut_probe_function[512];

// counts every call whose text is not exactly what the caller asked to run: the metadata calls
static int mcp_ut_probe_cb(BUFFER *wb, const char *function,
                           BUFFER *payload __maybe_unused, const char *source) {
    mcp_ut_probe_all_calls++;
    if (strcmp(function, mcp_ut_probe_caller_function) != 0) {
        mcp_ut_probe_info_calls++;
        strncpyz(mcp_ut_probe_source, source ? source : "", sizeof(mcp_ut_probe_source) - 1);
        strncpyz(mcp_ut_probe_function, function, sizeof(mcp_ut_probe_function) - 1);
    }

    buffer_flush(wb);
    wb->content_type = CT_APPLICATION_JSON;
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    buffer_json_member_add_uint64(wb, "v", 3);
    buffer_json_member_add_uint64(wb, "status", HTTP_RESP_OK);
    buffer_json_member_add_string(wb, "type", "table");
    buffer_json_member_add_string(wb, "help", "unittest probe function");
    buffer_json_finalize(wb);
    return HTTP_RESP_OK;
}

// run execute_function as a caller with the given access; returns the number of metadata calls it caused
static int mcp_ut_probe_run(const char *node, const char *function, HTTP_ACCESS access) {
    MCP_CLIENT *mcpc = mcp_create_client(MCP_TRANSPORT_HTTP, NULL);
    USER_AUTH auth;
    memset(&auth, 0, sizeof(auth));
    auth.access = access;
    mcpc->user_auth = &auth;

    struct json_object *params = mcp_ut_params(node, function);

    int before = mcp_ut_probe_info_calls;
    mcp_ut_probe_caller_function = function;
    mcp_ut_probe_source[0] = '\0';
    mcp_ut_probe_function[0] = '\0';
    (void) mcp_tool_execute_function_execute(mcpc, params, 0);
    strncpyz(mcp_ut_probe_error, mcpc->error ? buffer_tostring(mcpc->error) : "", sizeof(mcp_ut_probe_error) - 1);

    mcp_ut_probe_caller_function = "";
    json_object_put(params);
    mcp_free_client(mcpc);
    return mcp_ut_probe_info_calls - before;
}

static int mcp_ut_probe_cases(RRDHOST *host) {
    int errors = 0;
    const char *node = rrdhost_hostname(host);

    nrpc_method_register_builtin(&(struct nrpc_builtin_desc) {
        .owner = rrdhost_nrpc_owner(host),
        .name = MCP_UT_PROBE_FN,
        .help = "unittest probe function",
        .tags = "top",
        .timeout_s = 10,
        .priority = 0,
        .version = 3,
        .access = HTTP_ACCESS_ANONYMOUS_DATA,
        .handler = mcp_ut_probe_cb,
    });

    const HTTP_ACCESS anon = HTTP_ACCESS_ANONYMOUS_DATA;
    char anon_permissions[64], all_permissions[64];
    snprintfz(anon_permissions, sizeof(anon_permissions), ",permissions=" HTTP_ACCESS_FORMAT ",", (HTTP_ACCESS_FORMAT_CAST)anon);
    snprintfz(all_permissions, sizeof(all_permissions), ",permissions=" HTTP_ACCESS_FORMAT ",", (HTTP_ACCESS_FORMAT_CAST)HTTP_ACCESS_ALL);

    // ---- CASE 3: an anonymous caller's info call carries the caller's access, never more.
    {
        int calls = mcp_ut_probe_run(node, MCP_UT_PROBE_FN " act", anon);
        if (calls != 1) {
            fprintf(stderr, "  FAILED: anonymous caller: %d info call(s), expected 1\n", calls);
            errors++;
        }
        else if (strcmp(mcp_ut_probe_function, MCP_UT_PROBE_FN " act info") != 0) {
            fprintf(stderr, "  FAILED: anonymous caller: info call was '%s'\n", mcp_ut_probe_function);
            errors++;
        }
        else if (!strstr(mcp_ut_probe_source, anon_permissions) || strstr(mcp_ut_probe_source, "role=god")) {
            fprintf(stderr, "  FAILED: anonymous caller: info call ran as '%s', expected the caller's access\n",
                    mcp_ut_probe_source);
            errors++;
        }
        else
            fprintf(stderr, "  OK: anonymous caller's info call ran with the caller's access (%s)\n", mcp_ut_probe_source);
    }

    // ---- CASE 4: info responses are kept per caller access, and reused for the same access.
    {
        int calls = mcp_ut_probe_run(node, MCP_UT_PROBE_FN " act", HTTP_ACCESS_ALL);
        if (calls != 1 || !strstr(mcp_ut_probe_source, all_permissions)) {
            fprintf(stderr, "  FAILED: full-access caller after anonymous: %d info call(s), source '%s' "
                            "(expected its own info call)\n", calls, mcp_ut_probe_source);
            errors++;
        }
        else
            fprintf(stderr, "  OK: full-access caller got its own info call\n");

        calls = mcp_ut_probe_run(node, MCP_UT_PROBE_FN " act", anon);
        if (calls != 0) {
            fprintf(stderr, "  FAILED: repeated anonymous caller: %d info call(s), expected the cached entry\n", calls);
            errors++;
        }
        else
            fprintf(stderr, "  OK: repeated anonymous caller reused its cached entry\n");
    }

    // ---- CASE 5: a function name whose " info" suffix would not fit is refused, never cut.
    {
        char name[MCP_FUNCTION_NAME_MAX + 2];
        size_t prefix = strlen(MCP_UT_PROBE_FN " ");
        memcpy(name, MCP_UT_PROBE_FN " ", prefix);

        memset(&name[prefix], 'x', MCP_FUNCTION_NAME_MAX - prefix);
        name[MCP_FUNCTION_NAME_MAX] = '\0';
        char expected[MCP_FUNCTION_NAME_MAX + 16];
        snprintfz(expected, sizeof(expected), "%s info", name);
        int calls = mcp_ut_probe_run(node, name, anon);
        if (calls != 1 || strcmp(mcp_ut_probe_function, expected) != 0) {
            fprintf(stderr, "  FAILED: %d-byte name: %d metadata call(s) '%s', expected one '<name> info'\n",
                    MCP_FUNCTION_NAME_MAX, calls, mcp_ut_probe_function);
            errors++;
        }
        else
            fprintf(stderr, "  OK: %d-byte name accepted\n", MCP_FUNCTION_NAME_MAX);

        name[MCP_FUNCTION_NAME_MAX] = 'x';
        name[MCP_FUNCTION_NAME_MAX + 1] = '\0';
        int all_before = mcp_ut_probe_all_calls;
        (void) mcp_ut_probe_run(node, name, anon);
        int all_calls = mcp_ut_probe_all_calls - all_before;
        if (all_calls != 0 || !strstr(mcp_ut_probe_error, "Function name is longer than")) {
            fprintf(stderr, "  FAILED: %d-byte name: %d call(s), error '%s', expected a refusal\n",
                    MCP_FUNCTION_NAME_MAX + 1, all_calls, mcp_ut_probe_error);
            errors++;
        }
        else
            fprintf(stderr, "  OK: %d-byte name refused\n", MCP_FUNCTION_NAME_MAX + 1);
    }

    nrpc_method_unregister(rrdhost_nrpc_owner(host), MCP_UT_PROBE_FN, NRPC_SOURCE_DAEMON);
    return errors;
}

int mcp_execute_function_access_unittest(void) {
    fprintf(stderr, "\n%s() running...\n", __FUNCTION__);

    RRDHOST *host = localhost;
    if (!host) {
        fprintf(stderr, "  FAILED: localhost is NULL (rrd_init not prepared)\n");
        return 1;
    }

    mcp_functions_registry_init();

    // The info path executes the method, which registers an in-flight
    // call. Normal startup (and dyncfg_unittest) create the in-flight calls table; the
    // standalone -W mcpfunctionaccesstest path does not, so ensure it here
    // (create is idempotent).
    nrpc_inflight_calls_create();

    // A protected function mirroring systemd-journal's access requirements.
    nrpc_method_register_builtin(&(struct nrpc_builtin_desc) {
        .owner = rrdhost_nrpc_owner(host),
        .name = MCP_UT_FN,
        .help = "unittest protected function",
        .tags = "logs",
        .timeout_s = 10,
        .priority = 0,
        .version = 1,
        .access = HTTP_ACCESS_SIGNED_ID | HTTP_ACCESS_SAME_SPACE | HTTP_ACCESS_SENSITIVE_DATA,
        .handler = mcp_ut_protected_cb,
    });

    const char *node = rrdhost_hostname(host);
    int errors = 0;

    // ---- CASE 1: anonymous caller MUST be denied before any metadata is generated.
    // Runs first, while the registry cache is empty: if the authorization gate is
    // removed, the handler reaches mcp_functions_registry_get() -> "<fn> info",
    // the callback fires, and the option metadata leaks.
    {
        MCP_CLIENT *mcpc = mcp_create_client(MCP_TRANSPORT_HTTP, NULL);
        USER_AUTH anon;
        memset(&anon, 0, sizeof(anon));
        anon.access = HTTP_ACCESS_ANONYMOUS_DATA;
        mcpc->user_auth = &anon;

        struct json_object *params = mcp_ut_params(node, MCP_UT_FN);

        mcp_ut_info_calls = 0;
        MCP_RETURN_CODE rc = mcp_tool_execute_function_execute(mcpc, params, 0);

        if (rc == MCP_RC_OK) {
            fprintf(stderr, "  FAILED: anonymous execute_function returned MCP_RC_OK (expected denial)\n");
            errors++;
        }
        if (mcp_ut_info_calls != 0) {
            fprintf(stderr, "  FAILED: metadata (info) path executed for anonymous caller "
                            "(callback fired %d time(s)) — GHSA-6628-vxm3-4g8g regression\n",
                    mcp_ut_info_calls);
            errors++;
        }
        if (!mcp_ut_output_contains(mcpc, "You are not authorized to execute function")) {
            fprintf(stderr, "  FAILED: anonymous caller was not denied by the authorization gate\n");
            errors++;
        }
        if (mcp_ut_output_contains(mcpc, MCP_UT_SECRET)) {
            fprintf(stderr, "  FAILED: protected option metadata leaked to anonymous caller — "
                            "GHSA-6628-vxm3-4g8g regression\n");
            errors++;
        }
        if (rc != MCP_RC_OK && mcp_ut_info_calls == 0 && !mcp_ut_output_contains(mcpc, MCP_UT_SECRET) &&
            mcp_ut_output_contains(mcpc, "You are not authorized to execute function"))
            fprintf(stderr, "  OK: anonymous caller denied before metadata generation\n");

        json_object_put(params);
        mcp_free_client(mcpc);
    }

    // ---- CASE 2 (positive control): an authorized caller reaches the metadata path.
    // Without this, CASE 1's zero would be meaningless — proves the callback CAN
    // fire through this handler and the gate does not over-block. The authorized
    // caller supplies no selections, so the handler stops at the required-params
    // prompt (no data query), keeping the control robust.
    {
        MCP_CLIENT *mcpc = mcp_create_client(MCP_TRANSPORT_HTTP, NULL);
        USER_AUTH full;
        memset(&full, 0, sizeof(full));
        full.access = HTTP_ACCESS_ALL;
        mcpc->user_auth = &full;

        struct json_object *params = mcp_ut_params(node, MCP_UT_FN);

        mcp_ut_info_calls = 0;
        (void) mcp_tool_execute_function_execute(mcpc, params, 0);

        if (mcp_ut_info_calls == 0) {
            fprintf(stderr, "  FAILED: authorized caller never reached the metadata path "
                            "(gate over-blocks, or the positive control is broken)\n");
            errors++;
        }
        else
            fprintf(stderr, "  OK: authorized caller reached the metadata path "
                            "(callback fired %d time(s))\n", mcp_ut_info_calls);

        json_object_put(params);
        mcp_free_client(mcpc);
    }

    errors += mcp_ut_probe_cases(host);

    nrpc_method_unregister(rrdhost_nrpc_owner(host), MCP_UT_FN, NRPC_SOURCE_DAEMON);
    mcp_functions_registry_cleanup();

    fprintf(stderr, "%s() %s (%d error%s)\n\n",
            __FUNCTION__, errors ? "FAILED" : "passed", errors, errors == 1 ? "" : "s");
    return errors;
}

// ----------------------------------------------------------------------------
// The POST body sent to a v3 has_history Function carries "selections" only
// when it holds an entry. A free-text "q" becomes a wildcard condition that
// never turns into a selection, and a Function may refuse a key it does not
// take, so an empty "selections" object is never sent. The control Function
// has a required parameter, so a caller's selection must still reach its body.

#define MCP_UT_PAYLOAD_FN "unittest-mcp-payload"
#define MCP_UT_PAYLOAD_REQUIRED_FN "unittest-mcp-payload-required"

static char mcp_ut_payload_seen[4096];
static int mcp_ut_payload_calls = 0;

static int mcp_ut_payload_cb(BUFFER *wb, const char *function,
                             BUFFER *payload, const char *source __maybe_unused) {
    buffer_flush(wb);
    wb->content_type = CT_APPLICATION_JSON;
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);

    if (strstr(function, " info")) {
        buffer_json_member_add_uint64(wb, "v", 3);
        buffer_json_member_add_uint64(wb, "status", HTTP_RESP_OK);
        buffer_json_member_add_string(wb, "type", "traces");
        buffer_json_member_add_boolean(wb, "has_history", true);
        buffer_json_member_add_string(wb, "help", "unittest payload function");
        buffer_json_member_add_array(wb, "accepted_params");
        buffer_json_add_array_item_string(wb, "after");
        buffer_json_add_array_item_string(wb, "before");
        buffer_json_add_array_item_string(wb, "last");
        buffer_json_array_close(wb);
        buffer_json_member_add_array(wb, "required_params");
        if (strstr(function, MCP_UT_PAYLOAD_REQUIRED_FN)) {
            buffer_json_add_array_item_object(wb);
            buffer_json_member_add_string(wb, "id", "__source");
            buffer_json_member_add_string(wb, "name", "source");
            buffer_json_member_add_string(wb, "type", "select");
            buffer_json_member_add_array(wb, "options");
            buffer_json_add_array_item_object(wb);
            buffer_json_member_add_string(wb, "id", "all");
            buffer_json_member_add_string(wb, "name", "all");
            buffer_json_object_close(wb);
            buffer_json_array_close(wb);
            buffer_json_object_close(wb);
        }
        buffer_json_array_close(wb);
    }
    else {
        mcp_ut_payload_calls++;
        strncpyz(mcp_ut_payload_seen, payload ? buffer_tostring(payload) : "",
                 sizeof(mcp_ut_payload_seen) - 1);
        buffer_json_member_add_uint64(wb, "status", HTTP_RESP_OK);
        buffer_json_member_add_string(wb, "type", "traces");
    }

    buffer_json_finalize(wb);
    return HTTP_RESP_OK;
}

// ----------------------------------------------------------------------------
// The nextCursor of a page of a Function with history leads to the page that
// follows it, in the direction of the request. MCP_UT_PAGES_FN behaves as the
// log functions do: it returns the newest rows first unless it is asked for
// "forward", and only the rows before (or after) the anchor, without the row at
// the anchor itself. Its six rows are 1 microsecond apart, so that a cursor
// with an offset skips one.

#define MCP_UT_PAGES_FN "unittest-mcp-pages"

static char mcp_ut_pages_seen[64]; // the rows of the last page

static int mcp_ut_pages_cb(BUFFER *wb, const char *function,
                           BUFFER *payload, const char *source __maybe_unused) {
    buffer_flush(wb);
    wb->content_type = CT_APPLICATION_JSON;
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_MINIFY);
    buffer_json_member_add_uint64(wb, "v", 3);
    buffer_json_member_add_uint64(wb, "status", HTTP_RESP_OK);
    buffer_json_member_add_string(wb, "type", "table");
    buffer_json_member_add_boolean(wb, "has_history", true);

    if (strstr(function, " info")) {
        buffer_json_member_add_array(wb, "accepted_params");
        buffer_json_add_array_item_string(wb, "last");
        buffer_json_add_array_item_string(wb, "direction");
        buffer_json_array_close(wb);
        buffer_json_member_add_array(wb, "required_params");
        buffer_json_array_close(wb);
        buffer_json_member_add_object(wb, "pagination");
        buffer_json_member_add_boolean(wb, "enabled", true);
        buffer_json_member_add_string(wb, "key", "anchor");
        buffer_json_member_add_string(wb, "column", "timestamp");
        buffer_json_member_add_string(wb, "units", "timestamp_usec");
        buffer_json_object_close(wb);
        buffer_json_finalize(wb);
        return HTTP_RESP_OK;
    }

    struct json_object *request = json_tokener_parse(payload ? buffer_tostring(payload) : "{}"), *obj;
    usec_t anchor = json_object_object_get_ex(request, "anchor", &obj) ? (usec_t)json_object_get_int64(obj) : 0;
    bool forward = json_object_object_get_ex(request, "direction", &obj) && !strcmp(json_object_get_string(obj), "forward");
    json_object_put(request);

    buffer_json_member_add_object(wb, "columns");
    buffer_json_member_add_object(wb, "timestamp");
    buffer_json_member_add_uint64(wb, "index", 0);
    buffer_json_member_add_string(wb, "type", "integer");
    buffer_json_object_close(wb);
    buffer_json_object_close(wb);

    buffer_json_member_add_array(wb, "data");
    mcp_ut_pages_seen[0] = '\0';
    size_t len = 0;
    for (usec_t i = 1, rows = 0; i <= 6 && rows < 2; i++) {
        usec_t row = forward ? i : 7 - i, t = USEC_PER_SEC + row;
        if (anchor && (forward ? t <= anchor : t >= anchor))
            continue;

        buffer_json_add_array_item_array(wb);
        buffer_json_add_array_item_uint64(wb, t);
        buffer_json_array_close(wb);
        rows++;

        len += snprintfz(&mcp_ut_pages_seen[len], sizeof(mcp_ut_pages_seen) - len, "%s%d", len ? "," : "", (int)row);
    }
    buffer_json_array_close(wb);
    buffer_json_finalize(wb);
    return HTTP_RESP_OK;
}

static int mcp_ut_cursor_cases(RRDHOST *host) {
    nrpc_method_register_builtin(&(struct nrpc_builtin_desc) {
        .owner = rrdhost_nrpc_owner(host),
        .name = MCP_UT_PAGES_FN,
        .help = "unittest function with pages",
        .tags = "logs",
        .timeout_s = 10,
        .priority = 0,
        .version = 3,
        .access = HTTP_ACCESS_NONE,
        .handler = mcp_ut_pages_cb,
    });

    struct {
        const char *direction;
        const char *pages[3];
    } cases[] = {
        { NULL, { "6,5", "4,3", "2,1" } },
        { "backward", { "6,5", "4,3", "2,1" } },
        { "forward", { "1,2", "3,4", "5,6" } },
    };

    int errors = 0;
    for (size_t i = 0; i < _countof(cases); i++) {
        const char *direction = cases[i].direction ? cases[i].direction : "no direction";
        char cursor[32] = "";

        for (size_t page = 0; page < _countof(cases[i].pages); page++) {
            MCP_CLIENT *mcpc = mcp_create_client(MCP_TRANSPORT_HTTP, NULL);
            USER_AUTH full;
            memset(&full, 0, sizeof(full));
            full.access = HTTP_ACCESS_ALL;
            mcpc->user_auth = &full;

            struct json_object *params = mcp_ut_params(rrdhost_hostname(host), MCP_UT_PAGES_FN);
            json_object_object_add(params, "after", json_object_new_int(-3600));
            json_object_object_add(params, "limit", json_object_new_int(2));
            if (cases[i].direction)
                json_object_object_add(params, "direction", json_object_new_string(cases[i].direction));
            if (*cursor)
                json_object_object_add(params, "cursor", json_object_new_string(cursor));

            (void) mcp_tool_execute_function_execute(mcpc, params, 0);

            struct json_object *result = json_tokener_parse(buffer_tostring(mcpc->result)), *next = NULL;
            strncpyz(cursor, json_object_object_get_ex(result, "nextCursor", &next) ? json_object_get_string(next) : "",
                     sizeof(cursor) - 1);

            if (strcmp(mcp_ut_pages_seen, cases[i].pages[page]) != 0 || !*cursor) {
                fprintf(stderr, "  FAILED: %s: page %zu has the rows %s and the next cursor '%s', expected the rows %s\n",
                        direction, page + 1, mcp_ut_pages_seen, cursor, cases[i].pages[page]);
                errors++;
            }
            else
                fprintf(stderr, "  OK: %s: page %zu has the rows %s\n", direction, page + 1, mcp_ut_pages_seen);

            if (result)
                json_object_put(result);
            json_object_put(params);
            mcp_free_client(mcpc);
        }
    }

    nrpc_method_unregister(rrdhost_nrpc_owner(host), MCP_UT_PAGES_FN, NRPC_SOURCE_DAEMON);
    return errors;
}

int mcp_execute_function_payload_unittest(void) {
    fprintf(stderr, "\n%s() running...\n", __FUNCTION__);

    RRDHOST *host = localhost;
    if (!host) {
        fprintf(stderr, "  FAILED: localhost is NULL (rrd_init not prepared)\n");
        return 1;
    }

    mcp_functions_registry_init();
    nrpc_inflight_calls_create();

    const char *names[] = { MCP_UT_PAYLOAD_FN, MCP_UT_PAYLOAD_REQUIRED_FN };
    for (size_t i = 0; i < _countof(names); i++)
        nrpc_method_register_builtin(&(struct nrpc_builtin_desc) {
            .owner = rrdhost_nrpc_owner(host),
            .name = names[i],
            .help = "unittest payload function",
            .tags = "traces",
            .timeout_s = 10,
            .priority = 0,
            .version = 3,
            .access = HTTP_ACCESS_NONE,
            .handler = mcp_ut_payload_cb,
        });

    struct {
        const char *function;
        const char *selections;
        const char *expected;
    } cases[] = {
        { MCP_UT_PAYLOAD_FN, NULL, NULL },
        { MCP_UT_PAYLOAD_REQUIRED_FN, "{\"__source\":\"all\"}", "\"selections\":{\"__source\":[\"all\"]}" },
    };

    int errors = 0;
    for (size_t i = 0; i < _countof(cases); i++) {
        MCP_CLIENT *mcpc = mcp_create_client(MCP_TRANSPORT_HTTP, NULL);
        USER_AUTH full;
        memset(&full, 0, sizeof(full));
        full.access = HTTP_ACCESS_ALL;
        mcpc->user_auth = &full;

        struct json_object *params = mcp_ut_params(rrdhost_hostname(host), cases[i].function);
        json_object_object_add(params, "after", json_object_new_int(-3600));
        json_object_object_add(params, "before", json_object_new_int(0));
        json_object_object_add(params, "q", json_object_new_string("checkout"));
        if (cases[i].selections)
            json_object_object_add(params, "selections", json_tokener_parse(cases[i].selections));

        mcp_ut_payload_calls = 0;
        mcp_ut_payload_seen[0] = '\0';
        (void) mcp_tool_execute_function_execute(mcpc, params, 0);

        const char *found = strstr(mcp_ut_payload_seen, "\"selections\"");
        struct json_object *parsed = json_tokener_parse(mcp_ut_payload_seen);
        if (mcp_ut_payload_calls != 1) {
            fprintf(stderr, "  FAILED: %s: the data call ran %d time(s), expected 1\n",
                    cases[i].function, mcp_ut_payload_calls);
            errors++;
        }
        else if (!parsed) {
            fprintf(stderr, "  FAILED: %s: the body is not valid JSON: %s\n",
                    cases[i].function, mcp_ut_payload_seen);
            errors++;
        }
        else if (cases[i].expected ? !strstr(mcp_ut_payload_seen, cases[i].expected) : found != NULL) {
            fprintf(stderr, "  FAILED: %s: unexpected body %s\n", cases[i].function, mcp_ut_payload_seen);
            errors++;
        }
        else
            fprintf(stderr, "  OK: %s: %s\n", cases[i].function, mcp_ut_payload_seen);

        if (parsed)
            json_object_put(parsed);
        json_object_put(params);
        mcp_free_client(mcpc);
    }

    // A malformed condition after a match condition is rejected, and the
    // patterns compiled for the earlier conditions are freed exactly once.
    const char *bad_conditions[] = {
        "[[\"a\",\"match\",\"x\"],[\"b\",\"bogus\",\"y\"]]",
        "[[\"a\",\"match\",\"x\"],[\"b\",\"==\"]]",
        "[[\"a\",\"not match\",\"x\"],[1,\"==\",\"y\"]]",
    };
    for (size_t i = 0; i < _countof(bad_conditions); i++) {
        MCP_CLIENT *mcpc = mcp_create_client(MCP_TRANSPORT_HTTP, NULL);
        USER_AUTH full;
        memset(&full, 0, sizeof(full));
        full.access = HTTP_ACCESS_ALL;
        mcpc->user_auth = &full;

        struct json_object *params = mcp_ut_params(rrdhost_hostname(host), MCP_UT_PAYLOAD_FN);
        json_object_object_add(params, "conditions", json_tokener_parse(bad_conditions[i]));

        mcp_ut_payload_calls = 0;
        MCP_RETURN_CODE rc = mcp_tool_execute_function_execute(mcpc, params, 0);
        if (rc != MCP_RC_INVALID_PARAMS || mcp_ut_payload_calls != 0) {
            fprintf(stderr, "  FAILED: conditions %s: rc %d, data calls %d (expected rejection)\n",
                    bad_conditions[i], (int)rc, mcp_ut_payload_calls);
            errors++;
        }
        else
            fprintf(stderr, "  OK: conditions %s rejected\n", bad_conditions[i]);

        json_object_put(params);
        mcp_free_client(mcpc);
    }

    errors += mcp_ut_cursor_cases(host);

    for (size_t i = 0; i < _countof(names); i++)
        nrpc_method_unregister(rrdhost_nrpc_owner(host), names[i], NRPC_SOURCE_DAEMON);
    mcp_functions_registry_cleanup();

    fprintf(stderr, "%s() %s (%d error%s)\n\n",
            __FUNCTION__, errors ? "FAILED" : "passed", errors, errors == 1 ? "" : "s");
    return errors;
}

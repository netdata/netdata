// SPDX-License-Identifier: GPL-3.0-or-later

#include "api-internal.h"
#include "web/server/web_client_cache.h"

typedef struct {
    const char *name, *target, *payload, *content_type, *expected;
    PROMQL_API_KIND kind;
    int code;
    bool post, fragment, fleet;
    usec_t caller_timeout;
    bool caller_expired, cancel_on_register;
    bool malformed_url;
} API_CASE;

typedef struct { bool cancel; unsigned begins, ends; } OPERATION_HOOK;

static void operation_hook(void *data, uint64_t id) {
    OPERATION_HOOK *hook = data;
    if(id) { hook->begins++; if(hook->cancel) promql_operations_cancel_id(id); }
    else hook->ends++;
}

static int route_request(struct web_client *client, const char *target, HTTP_VALIDATION *validation) {
    *validation = web_client_decode_path_and_query_string(client, target);
    if(*validation == HTTP_VALIDATION_URI_TOO_LONG) return HTTP_RESP_URI_TOO_LONG;
    if(*validation != HTTP_VALIDATION_OK) return HTTP_RESP_BAD_REQUEST;
    char *path = strdupz(buffer_tostring(client->url_path_decoded));
    int code = web_client_api_request_with_node_selection(localhost, client, path);
    freez(path);
    return code;
}

static int handler_case(const API_CASE *test, bool routed) {
    size_t native_memory = 0;
    struct web_client *client = web_client_create(&native_memory);
    buffer_strcat(client->url_as_received, test->target);
    client->mode = test->post ? HTTP_REQUEST_MODE_POST : HTTP_REQUEST_MODE_GET;
    if(test->payload) {
        client->payload = buffer_create(strlen(test->payload) + 1, &native_memory);
        buffer_strcat(client->payload, test->payload);
    }
    if(test->content_type) client->request_content_type = strdupz(test->content_type);
    OPERATION_HOOK hook = {.cancel = test->cancel_on_register};
    client->promql_operation_hook = operation_hook;
    client->promql_operation_hook_data = &hook;
    client->timings.timeout_ut = test->caller_timeout;
    now_monotonic_high_precision_timeval(&client->timings.tv_in);
    if(test->caller_expired) client->timings.tv_in.tv_sec--;
    client->acl = client->port_acl = HTTP_ACL_METRICS;
    client->promql_scoped = !routed && !test->fleet;
    if(client->promql_scoped) memcpy(client->promql_host_guid, localhost->machine_guid, sizeof(client->promql_host_guid));
    int (*const handlers[])(RRDHOST *, struct web_client *, char *) = {
        api_v1_promql_query, api_v1_promql_query_range, api_v1_promql_labels, api_v1_promql_label_values, api_v1_promql_series, api_v1_promql_metadata};
    HTTP_VALIDATION validation = HTTP_VALIDATION_OK;
    int code = routed ? route_request(client, test->target, &validation) : handlers[test->kind](localhost, client, NULL);
    char bytes[PROMQL_BODY_WINDOW + 1];
    PROMQL_BODY *body = client->response.promql_body;
    uint64_t length = body ? promql_body_length(body) : buffer_strlen(client->response.data);
    int errors = code != test->code || client->promql_operation_id || promql_operations_active();
    if(routed && test->malformed_url) {
        // HTTP validates the encoded target before it opens a PromQL operation.
        errors += validation != HTTP_VALIDATION_MALFORMED_URL || body || hook.begins || hook.ends;
    }
    else {
        errors += validation != HTTP_VALIDATION_OK || client->response.code != test->code ||
            !body || !promql_body_is_sealed(body) || promql_body_is_gzip(body) || length >= sizeof(bytes);
        errors += hook.begins != 1 || hook.ends != 1;
        int read_error = 0;
        if(length < sizeof(bytes)) {
            if(body) errors += !promql_body_read(body, 0, bytes, (size_t)length, NULL, &read_error);
            else memcpy(bytes, buffer_tostring(client->response.data), (size_t)length);
            bytes[length] = 0;
            errors += test->fragment ? !strstr(bytes, test->expected) : strcmp(bytes, test->expected) != 0;
            if(code >= 400) errors += strstr(bytes, "\"warnings\":") != NULL || strstr(bytes, "\"infos\":") != NULL;
            if(errors) fprintf(stderr, "API handler fixture %s: code%d expected%d body %s\n", test->name, code, test->code, bytes);
        }
    }
    web_client_free(client);
    errors += native_memory != 0;
    netdata_promql_engine_observations_t observed = {0};
    errors += promql_api_observations(&observed) != NETDATA_PROMQL_OK || observed.active_executions;
    for(size_t i = 0; i < NETDATA_PROMQL_MEMORY_KINDS; i++)
        if(i != NETDATA_PROMQL_MEMORY_ACCOUNTING) errors += observed.memory[i].current != 0;
    printf("{\"%s\":\"%s\",\"errors\":%d,\"code\":%d,\"bytes\":%"PRIu64"}\n",
           routed ? "api_route_case" : "api_handler_case", test->name, errors, code, length);
    return errors;
}

static int cache_release_case(void) {
    struct web_client *client = web_client_get_from_cache();
    buffer_strcat(client->url_as_received, "/api/v1/query?query=1&time=1700002804");
    int errors = api_v1_promql_query(localhost, client, NULL) != 200 || !client->response.promql_body;
    web_client_release_to_cache(client);
    netdata_promql_engine_observations_t observed = {0};
    errors += promql_api_observations(&observed) != NETDATA_PROMQL_OK;
    uint64_t remaining = 0;
    for(size_t i = 0; i < NETDATA_PROMQL_MEMORY_KINDS; i++)
        if(i != NETDATA_PROMQL_MEMORY_ACCOUNTING) remaining += observed.memory[i].current;
    errors += remaining != 0;
    printf("{\"api_handler_case\":\"pooled-release\",\"errors\":%d,\"remaining_query_memory\":%"PRIu64"}\n", errors, remaining);
    return errors;
}

static int interface_case(void) {
    static const char message[] = "PromQL engine interface version mismatch";
    PROMQL_API_ERROR failure = {0};
    int errors = promql_api_interface(NETDATA_PROMQL_ABI_VERSION, &failure) != NETDATA_PROMQL_OK || failure.code;
    errors += promql_api_interface(NETDATA_PROMQL_ABI_VERSION + 1, &failure) != NETDATA_PROMQL_INTERNAL_ERROR ||
              failure.code != HTTP_RESP_INTERNAL_SERVER_ERROR || strcmp(failure.type, "internal") ||
              failure.message.len != sizeof(message) - 1 || memcmp(failure.message.data, message, sizeof(message) - 1);
    printf("{\"api_handler_case\":\"interface-version\",\"errors\":%d}\n", errors);
    return errors;
}

// A request refused before execution names its cause. A refused library takes the same path, but its version
// cannot be changed here, so a stopping Agent drives it. Stopping is permanent: this case runs last.
static int stopping_case(void) {
    static const char expected[] = "{\"status\":\"error\",\"errorType\":\"canceled\",\"error\":\"query canceled\"}";
    promql_api_cleanup();
    size_t native_memory = 0;
    struct web_client *client = web_client_create(&native_memory);
    buffer_strcat(client->url_as_received, "/api/v1/query?query=1&time=1700002804");
    client->mode = HTTP_REQUEST_MODE_GET;
    client->acl = client->port_acl = HTTP_ACL_METRICS;
    int code = api_v1_promql_query(localhost, client, NULL);
    const char *body = buffer_tostring(client->response.data);
    int errors = code != HTTP_RESP_CLIENT_CLOSED_REQUEST || client->response.code != code ||
        client->response.promql_body || client->promql_operation_id || strcmp(body, expected) != 0;
    if(errors) fprintf(stderr, "API handler fixture stopping: code%d body %s\n", code, body);
    web_client_free(client);
    errors += native_memory != 0;
    printf("{\"api_handler_case\":\"stopping\",\"errors\":%d,\"code\":%d}\n", errors, code);
    return errors;
}

int promql_api_fixture(void) {
    static const API_CASE tests[] = {
        {"metadata-alias", "/api/v1/metadata?metric=fixture_provider", NULL, NULL, "{\"status\":\"success\",\"data\":{\"fixture_provider\":[{\"type\":\"counter\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"},{\"type\":\"gauge\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"}]}}", PROMQL_API_METADATA, 200},
        {"metadata-exact", "/api/v1/metadata?metric=fixture.provider", NULL, NULL, "{\"status\":\"success\",\"data\":{\"fixture.provider\":[{\"type\":\"counter\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"},{\"type\":\"gauge\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"}]}}", PROMQL_API_METADATA, 200},
        {"metadata-missing", "/api/v1/metadata?metric=missing", NULL, NULL, "{\"status\":\"success\",\"data\":{}}", PROMQL_API_METADATA, 200},
        {"metadata-zero", "/api/v1/metadata?metric=fixture_provider&limit=0", NULL, NULL, "{\"status\":\"success\",\"data\":{}}", PROMQL_API_METADATA, 200},
        {"metadata-zero-unfiltered", "/api/v1/metadata?limit=0", NULL, NULL, "{\"status\":\"success\",\"data\":{}}", PROMQL_API_METADATA, 200},
        {"metadata-zero-per-invalid", "/api/v1/metadata?limit=0&limit_per_metric=no", NULL, NULL, "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"limit_per_metric must be a number\"}", PROMQL_API_METADATA, 400},
        {"metadata-zero-cancel", "/api/v1/metadata?limit=0", NULL, NULL, "\"errorType\":\"canceled\"", PROMQL_API_METADATA, 499, false, true, false, 0, false, true},
        {"metadata-negative", "/api/v1/metadata?metric=fixture_provider&limit=-1&limit_per_metric=-2", NULL, NULL, "{\"status\":\"success\",\"data\":{\"fixture_provider\":[{\"type\":\"counter\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"},{\"type\":\"gauge\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"}]}}", PROMQL_API_METADATA, 200},
        {"metadata-one", "/api/v1/metadata?metric=fixture_provider&limit=1&limit_per_metric=1", NULL, NULL, "{\"status\":\"success\",\"data\":{\"fixture_provider\":[{\"type\":\"counter\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"}]}}", PROMQL_API_METADATA, 200},
        {"metadata-per-zero", "/api/v1/metadata?metric=fixture_provider&limit_per_metric=0", NULL, NULL, "{\"status\":\"success\",\"data\":{\"fixture_provider\":[{\"type\":\"counter\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"},{\"type\":\"gauge\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"}]}}", PROMQL_API_METADATA, 200},
        {"metadata-ignore-time", "/api/v1/metadata?metric=fixture_provider&start=bad&end=bad&match[]=bad&timeout=bad", NULL, NULL, "{\"status\":\"success\",\"data\":{\"fixture_provider\":[{\"type\":\"counter\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"},{\"type\":\"gauge\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"}]}}", PROMQL_API_METADATA, 200},
        {"metadata-max", "/api/v1/metadata?metric=fixture_provider&limit=9223372036854775807", NULL, NULL, "{\"status\":\"success\",\"data\":{\"fixture_provider\":[{\"type\":\"counter\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"},{\"type\":\"gauge\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"}]}}", PROMQL_API_METADATA, 200},
        {"metadata-min", "/api/v1/metadata?metric=fixture_provider&limit=-9223372036854775808", NULL, NULL, "{\"status\":\"success\",\"data\":{\"fixture_provider\":[{\"type\":\"counter\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"},{\"type\":\"gauge\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"}]}}", PROMQL_API_METADATA, 200},
        {"metadata-plus", "/api/v1/metadata?metric=fixture_provider&limit=%2B1", NULL, NULL, "{\"status\":\"success\",\"data\":{\"fixture_provider\":[{\"type\":\"counter\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"},{\"type\":\"gauge\",\"help\":\"Provider fixture\",\"unit\":\"KiB\"}]}}", PROMQL_API_METADATA, 200},
        {"metadata-duplicate", "/api/v1/metadata?metric=fixture_provider&limit=0&limit=1", NULL, NULL, "{\"status\":\"success\",\"data\":{}}", PROMQL_API_METADATA, 200},
        {"metadata-overflow", "/api/v1/metadata?metric=fixture_provider&limit=9223372036854775808", NULL, NULL, "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"limit must be a number\"}", PROMQL_API_METADATA, 400},
        {"metadata-underflow", "/api/v1/metadata?metric=fixture_provider&limit=-9223372036854775809", NULL, NULL, "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"limit must be a number\"}", PROMQL_API_METADATA, 400},
        {"metadata-invalid", "/api/v1/metadata?metric=fixture_provider&limit=1x", NULL, NULL, "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"limit must be a number\"}", PROMQL_API_METADATA, 400},
        {"metadata-space", "/api/v1/metadata?metric=fixture_provider&limit=+1", NULL, NULL, "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"limit must be a number\"}", PROMQL_API_METADATA, 400},
        {"metadata-nul", "/api/v1/metadata?metric=fixture_provider&limit=1%00", NULL, NULL, "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"limit must be a number\"}", PROMQL_API_METADATA, 400, .malformed_url = true},
        {"metadata-per-invalid", "/api/v1/metadata?metric=fixture_provider&limit_per_metric=no", NULL, NULL, "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"limit_per_metric must be a number\"}", PROMQL_API_METADATA, 400},
        {"metadata-get-only", "/api/v1/metadata", NULL, NULL, "method not allowed", PROMQL_API_METADATA, 405, true, true},
        {"metadata-cancel", "/api/v1/metadata", NULL, NULL, "\"errorType\":\"canceled\"", PROMQL_API_METADATA, 499, false, true, false, 0, false, true},
        {"scalar", "/api/v1/query?query=1%2B2&time=1700002804", NULL, NULL,
         "{\"status\":\"success\",\"data\":{\"resultType\":\"scalar\",\"result\":[1700002804,\"3\"]}}", PROMQL_API_QUERY, 200},
        {"tier-form-priority", "/api/v1/query?tier=99&time=1700002804", "tier=0&query=1", "application/x-www-form-urlencoded",
         "{\"status\":\"success\",\"data\":{\"resultType\":\"scalar\",\"result\":[1700002804,\"1\"]}}", PROMQL_API_QUERY, 200, true},
        {"tier-empty", "/api/v1/query?query=1&tier=", NULL, NULL,
         "invalid parameter \\\"tier\\\": expected a configured storage tier index", PROMQL_API_QUERY, 400, false, true},
        {"tier-negative", "/api/v1/query?query=1&tier=-1", NULL, NULL,
         "invalid parameter \\\"tier\\\"", PROMQL_API_QUERY, 400, false, true},
        {"tier-trailing-byte", "/api/v1/query?query=1&tier=1%00", NULL, NULL,
         "invalid parameter \\\"tier\\\"", PROMQL_API_QUERY, 400, false, true, .malformed_url = true},
        {"tier-out-of-range", "/api/v1/query_range?query=vector(1)&start=1&end=2&step=1&tier=99", NULL, NULL,
         "invalid parameter \\\"tier\\\"", PROMQL_API_RANGE, 400, false, true},
        {"live-gauge", "/api/v1/query?query=scalar(fixture_provider{netdata_dimension_id=\"gauge\"})&time=1700002804", NULL, NULL,
         "{\"status\":\"success\",\"data\":{\"resultType\":\"scalar\",\"result\":[1700002804,\"5\"]}}", PROMQL_API_QUERY, 200},
        {"counter-absolute", "/api/v1/query?query=scalar(fixture_provider{netdata_dimension_id=\"legacy\"})&time=1700002804&options=absolute", NULL, NULL,
         "{\"status\":\"success\",\"data\":{\"resultType\":\"scalar\",\"result\":[1700002804,\"8\"]}}", PROMQL_API_QUERY, 200},
        {"counter-legacy", "/api/v1/query?query=scalar(fixture_provider{netdata_dimension_id=\"legacy\"})&time=1700002804", NULL, NULL,
         "{\"status\":\"success\",\"data\":{\"resultType\":\"scalar\",\"result\":[1700002804,\"-8\"]}}", PROMQL_API_QUERY, 200},
        {"fleet-aliases", "/api/v1/query?query=scalar(sum({__name__=~\"fixture[._]provider\",netdata_dimension_id=\"gauge\"}))&time=1700002804", NULL, NULL,
         "{\"status\":\"success\",\"data\":{\"resultType\":\"scalar\",\"result\":[1700002804,\"10\"]}}", PROMQL_API_QUERY, 200, false, false, true},
        {"form-body-priority", "/api/v1/query?query=2&time=1700002804", "query=1", "application/x-www-form-urlencoded",
         "{\"status\":\"success\",\"data\":{\"resultType\":\"scalar\",\"result\":[1700002804,\"1\"]}}", PROMQL_API_QUERY, 200, true},
        {"range", "/api/v1/query_range?query=vector(1)&start=1700002801&end=1700002803&step=1", NULL, NULL,
         "{\"status\":\"success\",\"data\":{\"resultType\":\"matrix\",\"result\":[{\"metric\":{},\"values\":[[1700002801,\"1\"],[1700002802,\"1\"],[1700002803,\"1\"]]}]}}", PROMQL_API_RANGE, 200},
        {"range-end-order", "/api/v1/query_range?query=vector(1)&start=2&end=1&step=bad", NULL, NULL,
         "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"invalid parameter \\\"end\\\": end timestamp must not be before start time\"}", PROMQL_API_RANGE, 400},
        {"range-zero-step", "/api/v1/query_range?query=vector(1)&start=1&end=2&step=0", NULL, NULL,
         "invalid parameter \\\"step\\\": zero or negative query resolution step widths", PROMQL_API_RANGE, 400, false, true},
        {"range-type", "/api/v1/query_range?query=m[1m]&start=1&end=2&step=1", NULL, NULL,
         "invalid parameter \\\"query\\\": invalid expression type \\\"range vector\\\" for range query, must be Scalar or instant Vector", PROMQL_API_RANGE, 400, false, true},
        {"range-submillisecond", "/api/v1/query_range?query=vector(1)&start=1&end=2&step=0.000001", NULL, NULL,
         "\"errorType\":\"execution\"", PROMQL_API_RANGE, 422, false, true},
        {"empty-query", "/api/v1/query?time=1700002804", NULL, NULL,
         "invalid parameter \\\"query\\\": unknown position: parse error: no expression found in input", PROMQL_API_QUERY, 400, false, true},
        {"time-wrapper", "/api/v1/query?query=1&time=bad", NULL, NULL,
         "invalid parameter \\\"time\\\": invalid time value for 'time': cannot parse \\\"bad\\\" to a valid timestamp", PROMQL_API_QUERY, 400, false, true},
        {"limit-before-time", "/api/v1/query?query=1&limit=-1&time=bad", NULL, NULL,
         "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"invalid parameter \\\"limit\\\": limit must be non-negative\"}", PROMQL_API_QUERY, 400},
        {"timeout-before-lookback", "/api/v1/query?query=1&timeout=bad&lookback_delta=bad", NULL, NULL,
         "invalid parameter \\\"timeout\\\": cannot parse", PROMQL_API_QUERY, 400, false, true},
        {"lookback-unwrapped", "/api/v1/query?query=1&lookback_delta=bad", NULL, NULL,
         "\"error\":\"error parsing lookback delta duration: cannot parse", PROMQL_API_QUERY, 400, false, true},
        {"expired-timeout", "/api/v1/query?query=1&time=1700002804&timeout=0", NULL, NULL,
         "{\"status\":\"error\",\"errorType\":\"timeout\",\"error\":\"query deadline exceeded\"}", PROMQL_API_QUERY, 503},
        {"expired-parse-first", "/api/v1/query?time=1700002804&timeout=0", NULL, NULL,
         "\"errorType\":\"bad_data\"", PROMQL_API_QUERY, 400, false, true},
        {"stats-warning", "/api/v1/query?query=1&time=1700002804&stats=false", NULL, NULL,
         "\"warnings\":[\"value \\\"false\\\" for parameter \\\"stats\\\" is deprecated and will be rejected in the next major release, use \\\"true\\\" or \\\"all\\\"\"]", PROMQL_API_QUERY, 200, false, true},
        {"reject-shaping", "/api/v1/query?query=1&time=1700002804&options=percentage", NULL, NULL,
         "invalid parameter \\\"options\\\": unsupported PromQL option", PROMQL_API_QUERY, 400, false, true},
        {"label-values", "/api/v1/label/netdata_units/values?match[]=fixture_provider", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"KiB\"]}", PROMQL_API_VALUES, 200},
        {"label-unescaped", "/api/v1/label/U__netdata_5f_units/values?match[]=fixture_provider", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"KiB\"]}", PROMQL_API_VALUES, 200},
        {"label-name-before-limit", "/api/v1/label//values?limit=-1", NULL, NULL,
         "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"invalid label name: \\\"\\\"\"}", PROMQL_API_VALUES, 400},
        {"label-nul-rune", "/api/v1/label/U___0_/values?match[]=fixture_provider", NULL, NULL,
         "{\"status\":\"success\",\"data\":[]}", PROMQL_API_VALUES, 200},
        {"label-get-only", "/api/v1/label/netdata_units/values?match[]=fixture_provider", "match[]=fixture_provider",
         "application/x-www-form-urlencoded", "method not allowed", PROMQL_API_VALUES, 405, true, true},
        {"labels-limit", "/api/v1/labels?match[]=fixture_provider&limit=1", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"__name__\"],\"warnings\":[\"results truncated due to limit\"]}", PROMQL_API_LABELS, 200},
        {"values-union", "/api/v1/label/netdata_context/values?match[]=fixture_provider&match[]=fixture_provider", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture.provider\"]}", PROMQL_API_VALUES, 200},
        {"values-sorted", "/api/v1/label/netdata_dimension_id/values?match[]=fixture_provider", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"gauge\",\"legacy\",\"mixed\",\"negative\",\"positive\",\"reset_gap\",\"seam\",\"seam_native\",\"seam_negative\"]}", PROMQL_API_VALUES, 200},
        {"names-regex", "/api/v1/label/__name__/values?match%5B%5D=%7B__name__%3D~%22fixture%5B._%5Dprovider%22%7D", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture.provider\",\"fixture_provider\"]}", PROMQL_API_VALUES, 200},
        {"names-exact", "/api/v1/label/__name__/values?match%5B%5D=fixture_provider", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture_provider\"]}", PROMQL_API_VALUES, 200},
        {"names-original", "/api/v1/label/__name__/values?match%5B%5D=%7B__name__%3D%22fixture.provider%22%7D", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture.provider\"]}", PROMQL_API_VALUES, 200},
        {"names-negative", "/api/v1/label/__name__/values?match%5B%5D=%7B__name__%3D~%22fixture%5B._%5Dprovider%22%2C__name__%21~%22.%2A_.%2A%22%7D", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture.provider\"]}", PROMQL_API_VALUES, 200},
        {"names-conjunction-empty", "/api/v1/label/__name__/values?match%5B%5D=%7B__name__%3D%22fixture.provider%22%2C__name__%3D%22fixture_provider%22%7D", NULL, NULL,
         "{\"status\":\"success\",\"data\":[]}", PROMQL_API_VALUES, 200},
        {"names-union", "/api/v1/label/__name__/values?match%5B%5D=fixture_provider&match%5B%5D=%7B__name__%3D%22fixture.provider%22%7D&match%5B%5D=fixture_provider", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture.provider\",\"fixture_provider\"]}", PROMQL_API_VALUES, 200},
        {"names-limit", "/api/v1/label/__name__/values?match%5B%5D=%7B__name__%3D~%22fixture%5B._%5Dprovider%22%7D&limit=1", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture.provider\"],\"warnings\":[\"results truncated due to limit\"]}", PROMQL_API_VALUES, 200},
        {"names-fallback", "/api/v1/label/__name__/values?match%5B%5D=fixture_provider%7Bnetdata_dimension_id%3D%22gauge%22%7D", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture_provider\"]}", PROMQL_API_VALUES, 200},
        {"names-fallback-empty", "/api/v1/label/__name__/values?match%5B%5D=fixture_provider%7Bnetdata_dimension_id%3D%22absent%22%7D", NULL, NULL,
         "{\"status\":\"success\",\"data\":[]}", PROMQL_API_VALUES, 200},
        {"names-mixed-union", "/api/v1/label/__name__/values?match%5B%5D=%7B__name__%3D%22fixture.provider%22%7D&match%5B%5D=fixture_provider%7Bnetdata_dimension_id%3D%22gauge%22%7D", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture.provider\",\"fixture_provider\"]}", PROMQL_API_VALUES, 200},
        {"names-bounds", "/api/v1/label/__name__/values?match%5B%5D=fixture_provider&start=1700002802&end=1700002802", NULL, NULL,
         "{\"status\":\"success\",\"data\":[\"fixture_provider\"]}", PROMQL_API_VALUES, 200},
        {"names-future", "/api/v1/label/__name__/values?match%5B%5D=fixture_provider&start=1800000000", NULL, NULL,
         "{\"status\":\"success\",\"data\":[]}", PROMQL_API_VALUES, 200},
        {"names-reversed", "/api/v1/label/__name__/values?match%5B%5D=fixture_provider&start=3&end=2", NULL, NULL,
         "{\"status\":\"success\",\"data\":[]}", PROMQL_API_VALUES, 200},
        {"names-subsecond", "/api/v1/label/__name__/values?match%5B%5D=fixture_provider&start=1700002801.1&end=1700002801.9", NULL, NULL,
         "{\"status\":\"success\",\"data\":[]}", PROMQL_API_VALUES, 200},
        {"series-requires-match", "/api/v1/series?limit=-1", NULL, NULL,
         "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"no match[] parameter provided\"}", PROMQL_API_SERIES, 400},
        {"series-limit-before-match", "/api/v1/series?match[]=fixture_provider&limit=-1", NULL, NULL,
         "{\"status\":\"error\",\"errorType\":\"bad_data\",\"error\":\"invalid parameter \\\"limit\\\": limit must be non-negative\"}", PROMQL_API_SERIES, 400},
        {"series-form-error-first", "/api/v1/series?match[]=fixture_provider&limit=-1&unused=%QQ", NULL, NULL,
         "error parsing form values: invalid URL escape \\\"%QQ\\\"", PROMQL_API_SERIES, 400, false, true, .malformed_url = true},
        {"series-empty-guard", "/api/v1/series?match[]={x=\"\"}", NULL, NULL,
         "invalid parameter \\\"match[]\\\": match[] must contain at least one non-empty matcher", PROMQL_API_SERIES, 400, false, true},
        {"labels-empty-guard", "/api/v1/labels?match[]={x=\"\"}", NULL, NULL,
         "\"error\":\"match[] must contain at least one non-empty matcher\"", PROMQL_API_LABELS, 400, false, true},
        {"selector-syntax-before-guard", "/api/v1/labels?match[]={x=\"\"}&match[]=1", NULL, NULL,
         "parse error:", PROMQL_API_LABELS, 400, false, true},
        {"discovery-reversed", "/api/v1/labels?match[]=fixture_provider&start=2&end=1", NULL, NULL,
         "{\"status\":\"success\",\"data\":[]}", PROMQL_API_LABELS, 200},
        {"execution-error-drops-infos", "/api/v1/query?query=rate(fixture_provider[3s])%2Bon(netdata_units)rate(fixture_provider[3s])&time=1700002804", NULL, NULL,
         "found duplicate series for the match group", PROMQL_API_QUERY, 422, false, true},
        {"caller-expired", "/api/v1/query?query=1&time=1700002804", NULL, NULL,
         "\"errorType\":\"timeout\"", PROMQL_API_QUERY, 503, false, true, false, 1, true},
        {"caller-expired-before-parse", "/api/v1/query?time=1700002804", NULL, NULL,
         "\"errorType\":\"timeout\"", PROMQL_API_QUERY, 503, false, true, false, 1, true},
        {"caller-keeps-uri-deadline", "/api/v1/query?query=1&time=1700002804&timeout=0", NULL, NULL,
         "\"errorType\":\"timeout\"", PROMQL_API_QUERY, 503, false, true, false, USEC_PER_SEC * 60},
        {"cancel-on-registration", "/api/v1/query?query=1&time=1700002804", NULL, NULL,
         "\"errorType\":\"canceled\"", PROMQL_API_QUERY, 499, false, true, false, 0, false, true},
    };
    int errors = 0;
    for(size_t i = 0; i < sizeof(tests) / sizeof(tests[0]); i++) {
        errors += handler_case(&tests[i], false);
        errors += handler_case(&tests[i], true);
    }
    errors += cache_release_case();
    errors += interface_case();
    errors += stopping_case();
    return errors;
}

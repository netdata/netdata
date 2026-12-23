// SPDX-License-Identifier: GPL-3.0-or-later

#include "api.h"
#include "body.h"
#include "operations.h"
#include "provider.h"
#include "daemon/config/netdata-conf-profile.h"

static netdata_promql_settings_t settings;
static bool pin_window_pages;

static int64_t configured_duration_ms(const char *name, time_t fallback) {
    time_t value = inicfg_get_duration_seconds(&netdata_config, "promql", name, fallback);
    if(value <= 0) {
        netdata_log_error("PromQL configuration '%s' must be a positive duration, using the default", name);
        value = fallback;
    }
    return (int64_t)value * MSEC_PER_SEC;
}

static bool configured_switch(const char *name) {
    return inicfg_get_boolean(&netdata_config, "promql", name, CONFIG_BOOLEAN_NO);
}

static void read_configuration(void) {
    settings = (netdata_promql_settings_t){
        .experimental_functions = configured_switch("experimental functions"),
        .binary_fill_modifiers = configured_switch("binary fill modifiers"),
        .extended_range_selectors = configured_switch("extended range selectors"),
        .start_timestamps = configured_switch("start timestamps"),
        .delayed_name_removal = configured_switch("delayed metric name removal"),
        .lookback_ms = configured_duration_ms("lookback delta", 5 * 60),
        .subquery_step_ms = configured_duration_ms("default subquery step", 60),
    };
    pin_window_pages = inicfg_get_boolean(&netdata_config, "promql", "pin window pages", netdata_conf_is_parent());
}

typedef struct {
    PROMQL_BODY *body;
    bool gzip;
    PROMQL_READ_FRAME frame;
} RESPONSE_BODY;

static bool response_write(void *context, netdata_promql_bytes_t text, uint64_t timeout_us) {
    RESPONSE_BODY *response = context;
    promql_read_limit(&response->frame, timeout_us);
    response->body = response->gzip ?
        promql_body_create_gzip(text.data, text.len, web_gzip_level, web_gzip_strategy, promql_read_poll, &response->frame) :
        promql_body_create(text.data, text.len);
    return response->body != NULL;
}

static uint64_t time_left(struct web_client *client) {
    usec_t limit = client->timings.timeout_ut;
    if(!limit) return UINT64_MAX;
    struct timeval now;
    now_monotonic_high_precision_timeval(&now);
    usec_t elapsed = dt_usec(&client->timings.tv_in, &now);
    return elapsed < limit ? limit - elapsed : 0;
}

static netdata_promql_bytes_t buffer_bytes(BUFFER *buffer) {
    return (netdata_promql_bytes_t){(const uint8_t *)buffer_tostring(buffer), buffer_strlen(buffer)};
}

// Returns the HTTP status, or 0 without a body.
static int answer(struct web_client *client, netdata_promql_endpoint_t endpoint, const bool *stop,
                  RESPONSE_BODY *response) {
    static pthread_once_t configured = PTHREAD_ONCE_INIT;
    pthread_once(&configured, read_configuration);
    netdata_promql_request_t request = {
        .endpoint = endpoint,
        .method = client->mode == HTTP_REQUEST_MODE_GET ? NETDATA_PROMQL_METHOD_GET :
                  client->mode == HTTP_REQUEST_MODE_POST ? NETDATA_PROMQL_METHOD_POST : NETDATA_PROMQL_METHOD_OTHER,
        .url = buffer_bytes(client->url_as_received),
        .content_type = promql_bytes(client->request_content_type),
        .body = client->payload ? buffer_bytes(client->payload) : (netdata_promql_bytes_t){0},
        .settings = settings,
        .tiers = (uint32_t)nd_profile.storage_tiers,
        .timeout_us = time_left(client),
        .stop = stop,
    };
    PROMQL_PROVIDER provider = {
        .host = client->promql_scoped ? client->promql_host_guid : NULL,
        .anchor_pins = !pin_window_pages,
        .frame = {.stop = stop},
    };
    netdata_promql_reader_t reader = promql_provider(&provider);
    netdata_promql_response_t output = {.context = response, .write = response_write};
    return (int)netdata_promql_respond(&request, &reader, &output);
}

static int respond(struct web_client *client, netdata_promql_endpoint_t endpoint) {
    PROMQL_OPERATION operation;
    RESPONSE_BODY response = {.gzip = client->response.zoutput, .frame = {.stop = &operation.stop}};
    int code = 0;
    bool begun = promql_operation_begin(&operation,
        web_client_check_conn_tcp(client) || web_client_check_conn_unix(client) ? client->fd : -1);
    if(begun) {
        client->promql_operation_id = operation.id;
        if(client->promql_operation_hook)
            client->promql_operation_hook(client->promql_operation_hook_data, operation.id);
        code = answer(client, endpoint, &operation.stop, &response);
    }

    buffer_flush(client->response.data);
    client->response.data->content_type = CT_APPLICATION_JSON;
    buffer_no_cacheable(client->response.data);
    if(code)
        web_client_attach_promql_body(client, response.body);
    else {
        // The Agent stops, the request ended during the compression, or there was no memory for a body.
        // These small errors fit the web client's own buffer.
        promql_body_release(response.body);
        const char *error;
        if(!begun || __atomic_load_n(&operation.stop, __ATOMIC_RELAXED)) {
            code = HTTP_RESP_CLIENT_CLOSED_REQUEST;
            error = "{\"status\":\"error\",\"errorType\":\"canceled\",\"error\":\"query cancelled\"}";
        }
        else if(response.frame.interrupted == NETDATA_PROMQL_STATUS_DEADLINE) {
            code = HTTP_RESP_SERVICE_UNAVAILABLE;
            error = "{\"status\":\"error\",\"errorType\":\"timeout\",\"error\":\"query deadline exceeded\"}";
        }
        else {
            code = HTTP_RESP_INTERNAL_SERVER_ERROR;
            error = "{\"status\":\"error\",\"errorType\":\"internal\",\"error\":\"PromQL response construction failed\"}";
        }
        buffer_strcat(client->response.data, error);
    }

    if(client->promql_operation_hook) client->promql_operation_hook(client->promql_operation_hook_data, 0);
    client->promql_operation_id = 0;
    if(begun) promql_operation_end(&operation);
    client->response.code = code;
    return code;
}

int api_v1_promql_query(RRDHOST *host __maybe_unused, struct web_client *client, char *query_string __maybe_unused) {
    return respond(client, NETDATA_PROMQL_ENDPOINT_QUERY);
}

int api_v1_promql_query_range(RRDHOST *host __maybe_unused, struct web_client *client, char *query_string __maybe_unused) {
    return respond(client, NETDATA_PROMQL_ENDPOINT_QUERY_RANGE);
}

int api_v1_promql_labels(RRDHOST *host __maybe_unused, struct web_client *client, char *query_string __maybe_unused) {
    return respond(client, NETDATA_PROMQL_ENDPOINT_LABELS);
}

int api_v1_promql_label_values(RRDHOST *host __maybe_unused, struct web_client *client, char *query_string __maybe_unused) {
    return respond(client, NETDATA_PROMQL_ENDPOINT_LABEL_VALUES);
}

int api_v1_promql_series(RRDHOST *host __maybe_unused, struct web_client *client, char *query_string __maybe_unused) {
    return respond(client, NETDATA_PROMQL_ENDPOINT_SERIES);
}

int api_v1_promql_metadata(RRDHOST *host __maybe_unused, struct web_client *client, char *query_string __maybe_unused) {
    return respond(client, NETDATA_PROMQL_ENDPOINT_METADATA);
}

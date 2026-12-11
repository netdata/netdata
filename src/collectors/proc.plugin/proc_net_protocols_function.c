// SPDX-License-Identifier: GPL-3.0-or-later

#include "plugin_proc.h"
#include "proc_net_protocols.h"

#define FUNCTION_NAME "network-protocols"
#define FUNCTION_HELP "Linux TCP and UDP statistics for the monitored host network namespace (host PID 1)."

static SPINLOCK sample_lock = SPINLOCK_INITIALIZER;
static PROTOCOL_SAMPLE latest;

void proc_net_protocols_publish(const PROTOCOL_SAMPLE *s) {
    spinlock_lock(&sample_lock);
    latest = *s;
    spinlock_unlock(&sample_lock);
}

static const struct {
    const char *key;
    const char *name;
    const char *units;
    RRDF_FIELD_TYPE type;
} columns[] = {
    {"Transport", "Transport Protocol", NULL, RRDF_FIELD_TYPE_STRING},
    {"Family", "IP Protocol Family", NULL, RRDF_FIELD_TYPE_STRING},
    {"Received", "Received (Segments/Datagrams)", "segments/datagrams/s", RRDF_FIELD_TYPE_FLOAT},
    {"Sent", "Sent (Segments/Datagrams)", "segments/datagrams/s", RRDF_FIELD_TYPE_FLOAT},
    {"Errors", "Receive Errors", "errors/s", RRDF_FIELD_TYPE_FLOAT},
    {"ConnActive", "Active TCP Opens", "opens/s", RRDF_FIELD_TYPE_FLOAT},
    {"ConnEstablished", "TCP Endpoints in ESTABLISHED or CLOSE_WAIT", "connections", RRDF_FIELD_TYPE_INTEGER},
    {"ConnPassive", "Passive TCP Opens", "opens/s", RRDF_FIELD_TYPE_FLOAT},
    {"ConnReset", "TCP Endpoints Closing Directly from ESTABLISHED or CLOSE_WAIT", "resets/s", RRDF_FIELD_TYPE_FLOAT},
    {"SegsTotal", "Received + Sent TCP Segments", "segments/s", RRDF_FIELD_TYPE_FLOAT},
    {"SegsRetransmitted", "Retransmitted Segments", "segments/s", RRDF_FIELD_TYPE_FLOAT},
    {"DatagramsNoPort", "Datagrams with No Port", "datagrams/s", RRDF_FIELD_TYPE_FLOAT},
};

static void protocol_table_schema(BUFFER *wb, const PROTOCOL_SAMPLE *sample) {
    const size_t first_value = _countof(columns) - PROTOCOL_COLUMNS;
    buffer_json_member_add_object(wb, "columns");
    for (size_t i = 0; i < _countof(columns); i++) {
        const bool text = i < first_value;
        double maximum = NAN;
        if (!text) {
            size_t col = i - first_value;
            // fmax keeps a lone measurement and leaves two unavailable cells as NaN.
            maximum = fmax(sample->values[PROTOCOL_TCP][col], sample->values[PROTOCOL_UDP][col]);
        }

        RRDF_FIELD_OPTIONS opts = RRDF_FIELD_OPTS_VISIBLE;
        if (text)
            opts |= RRDF_FIELD_OPTS_STICKY;
        if (i == 0)
            opts |= RRDF_FIELD_OPTS_UNIQUE_KEY;

        buffer_rrdf_table_add_field(wb, i, columns[i].key, columns[i].name, columns[i].type,
                                    RRDF_FIELD_VISUAL_VALUE, text ? RRDF_FIELD_TRANSFORM_NONE : RRDF_FIELD_TRANSFORM_NUMBER,
                                    columns[i].type == RRDF_FIELD_TYPE_FLOAT ? 3 : 0, columns[i].units, maximum,
                                    text ? RRDF_FIELD_SORT_ASCENDING : RRDF_FIELD_SORT_DESCENDING, NULL,
                                    text ? RRDF_FIELD_SUMMARY_COUNT : RRDF_FIELD_SUMMARY_MAX,
                                    text ? RRDF_FIELD_FILTER_MULTISELECT : RRDF_FIELD_FILTER_RANGE, opts, NULL);
    }
    buffer_json_object_close(wb);
    buffer_json_member_add_string(wb, "default_sort_column", "Received");
    buffer_json_member_add_object(wb, "charts");
    buffer_json_member_add_object(wb, "Traffic");
    buffer_json_member_add_string(wb, "name", "Traffic");
    buffer_json_member_add_string(wb, "type", "stacked-bar");
    buffer_json_member_add_array(wb, "columns");
    buffer_json_add_array_item_string(wb, "Received");
    buffer_json_add_array_item_string(wb, "Sent");
    buffer_json_array_close(wb);
    buffer_json_object_close(wb);
    buffer_json_object_close(wb);
    buffer_json_member_add_array(wb, "default_charts");
    buffer_json_add_array_item_array(wb);
    buffer_json_add_array_item_string(wb, "Traffic");
    buffer_json_add_array_item_string(wb, "Transport");
    buffer_json_array_close(wb);
    buffer_json_array_close(wb);
    buffer_json_member_add_object(wb, "group_by");
    buffer_json_member_add_object(wb, "Transport");
    buffer_json_member_add_string(wb, "name", "Transport");
    buffer_json_member_add_array(wb, "columns");
    buffer_json_add_array_item_string(wb, "Transport");
    buffer_json_array_close(wb);
    buffer_json_object_close(wb);
    buffer_json_object_close(wb);
}

static int network_protocols(BUFFER *wb, const char *function, BUFFER *payload __maybe_unused, const char *source __maybe_unused) {
    bool info = false;
    char *command = strdupz(function);
    char *words[MAX_FUNCTION_PARAMETERS];
    size_t count = quoted_strings_splitter_whitespace(command, words, _countof(words));
    for (size_t i = 1; i < count; i++) {
        if (strcmp(words[i], "info") == 0) {
            info = true;
            break;
        }
    }
    freez(command);

    spinlock_lock(&sample_lock);
    PROTOCOL_SAMPLE sample = latest;
    spinlock_unlock(&sample_lock);

    if (!info && !sample.available) {
        int code = nrpc_call_error(wb, "network-protocols: monitored host protocol counters unavailable",
                                   HTTP_RESP_SERVICE_UNAVAILABLE);
        buffer_no_cacheable(wb);
        return code;
    }

    buffer_flush(wb);
    wb->content_type = CT_APPLICATION_JSON;
    buffer_json_initialize(wb, "\"", "\"", 0, true, BUFFER_JSON_OPTIONS_DEFAULT);
    buffer_json_member_add_uint64(wb, "v", 3);
    buffer_json_member_add_uint64(wb, "status", HTTP_RESP_OK);
    buffer_json_member_add_string(wb, "type", "table");
    buffer_json_member_add_boolean(wb, "has_history", false);
    buffer_json_member_add_uint64(wb, "update_every", 10);
    buffer_json_member_add_array(wb, "accepted_params");
    buffer_json_array_close(wb);
    buffer_json_member_add_array(wb, "required_params");
    buffer_json_array_close(wb);

    if (info)
        buffer_json_member_add_string(wb, "help", FUNCTION_HELP);
    else {
        buffer_json_member_add_sprintf(wb, "help", FUNCTION_HELP "%s%s%s TCP counts segments and UDP counts datagrams. "
                                      "Opens, endpoint states, resets and segments apply to TCP only. No-port events apply "
                                      "to UDP only. Blank applicable rates need two comparable counter samples.",
                                      sample.namespace_id[0] ? " Namespace: " : "", sample.namespace_id,
                                      sample.namespace_id[0] ? "." : "");
        buffer_json_member_add_array(wb, "data");
        for (size_t row = 0; row < _countof(sample.values); row++) {
            buffer_json_add_array_item_array(wb);
            buffer_json_add_array_item_string(wb, row == 0 ? "TCP" : "UDP");
            buffer_json_add_array_item_string(wb, sample.family);
            for (size_t i = 0; i < _countof(sample.values[row]); i++)
                buffer_json_add_array_item_double(wb, sample.values[row][i]);
            buffer_json_array_close(wb);
        }
        buffer_json_array_close(wb);
        protocol_table_schema(wb, &sample);
    }

    buffer_no_cacheable(wb);
    buffer_json_finalize(wb);
    return HTTP_RESP_OK;
}

void proc_net_protocols_register(void) {
    proc_net_protocols_publish(&(PROTOCOL_SAMPLE){0});
    nrpc_method_register_builtin(&(struct nrpc_builtin_desc) {
        .owner = rrdhost_nrpc_owner(localhost),
        .name = FUNCTION_NAME,
        .help = FUNCTION_HELP,
        .tags = "top",
        .timeout_s = 60,
        .priority = NRPC_PRIORITY_DEFAULT,
        .version = 3,
        .access = HTTP_ACCESS_SIGNED_ID | HTTP_ACCESS_SAME_SPACE,
        .handler = network_protocols,
    });
}

void proc_net_protocols_unregister(void) {
    nrpc_method_unregister(rrdhost_nrpc_owner(localhost), FUNCTION_NAME, NRPC_SOURCE_DAEMON);
}

int proc_net_protocols_function_unittest(void) {
    CLEAN_BUFFER *wb = buffer_create(0, NULL);
    json_object *field = NULL;

#define CHECK_REPLY(condition) do { \
    if (!(condition)) { \
        fprintf(stderr, "proc_net_protocols_function_unittest line %d failed: %s\n", __LINE__, #condition); \
        return 1; \
    } \
} while (0)

    proc_net_protocols_publish(&(PROTOCOL_SAMPLE){0});
    CHECK_REPLY(network_protocols(wb, FUNCTION_NAME, NULL, NULL) == HTTP_RESP_SERVICE_UNAVAILABLE);
    CLEAN_JSON_OBJECT *error = json_tokener_parse(buffer_tostring(wb));
    CHECK_REPLY(error && json_pointer_get(error, "/status", &field) == 0 && json_object_get_int(field) == 503);

    CHECK_REPLY(network_protocols(wb, FUNCTION_NAME " info", NULL, NULL) == HTTP_RESP_OK);
    CLEAN_JSON_OBJECT *info = json_tokener_parse(buffer_tostring(wb));
    CHECK_REPLY(info && json_pointer_get(info, "/v", &field) == 0 && json_object_get_int(field) == 3);
    CHECK_REPLY(json_pointer_get(info, "/data", &field) != 0);

    PROTOCOL_SAMPLE sample = {.available = true, .family = "IPv4"};
    for (size_t row = 0; row < PROTOCOL_ROWS; row++)
        for (size_t col = 0; col < PROTOCOL_COLUMNS; col++)
            sample.values[row][col] = NAN;

    sample.values[PROTOCOL_TCP][PROTOCOL_RECEIVED] = 0.25;
    sample.values[PROTOCOL_UDP][PROTOCOL_RECEIVED] = 0.75;
    sample.values[PROTOCOL_TCP][PROTOCOL_ESTABLISHED] = 3;
    sample.values[PROTOCOL_UDP][PROTOCOL_NO_PORT] = 0;
    proc_net_protocols_publish(&sample);
    int status = network_protocols(wb, FUNCTION_NAME, NULL, NULL);
    proc_net_protocols_publish(&(PROTOCOL_SAMPLE){0});

    CHECK_REPLY(status == HTTP_RESP_OK);
    CLEAN_JSON_OBJECT *table = json_tokener_parse(buffer_tostring(wb));
    CHECK_REPLY(table && json_pointer_get(table, "/columns/Received/type", &field) == 0 &&
                json_object_is_type(field, json_type_string) && !strcmp(json_object_get_string(field), "float"));
    CHECK_REPLY(json_pointer_get(table, "/data/0/2", &field) == 0 && json_object_get_double(field) == 0.25);
    CHECK_REPLY(json_pointer_get(table, "/data/1", &field) == 0 && json_object_is_type(field, json_type_array));
    CHECK_REPLY(json_object_array_length(field) == 12 && json_object_array_get_idx(field, 6) == NULL);
    CHECK_REPLY(json_pointer_get(table, "/columns/Received/max", &field) == 0 && json_object_get_double(field) == 0.75);
    CHECK_REPLY(json_pointer_get(table, "/columns/ConnEstablished/max", &field) == 0 && json_object_get_int(field) == 3);
    CHECK_REPLY(json_pointer_get(table, "/columns/DatagramsNoPort/max", &field) == 0 && field && json_object_get_double(field) == 0);
    CHECK_REPLY(json_pointer_get(table, "/columns/Sent/max", &field) != 0);

#undef CHECK_REPLY
    return 0;
}

// SPDX-License-Identifier: GPL-3.0-or-later

#include "exporting_engine.h"
#include "graphite/graphite.h"
#include "json/json.h"
#include "opentsdb/opentsdb.h"

#ifdef ENABLE_PROMETHEUS_REMOTE_WRITE
#include "prometheus/remote_write/remote_write.h"
#endif

#if HAVE_KINESIS
#include "aws_kinesis/aws_kinesis.h"
#endif

#ifdef ENABLE_EXPORTING_PUBSUB
#include "pubsub/pubsub.h"
#endif

#ifdef HAVE_MONGOC
#include "mongodb/mongodb.h"
#endif

// Connectors built into this agent, by type. read_exporting_config() rejects the types that are not built.
static const struct {
    const char *name;       // reported by /api/v1/info
    const char *thread_tag;
    int (*init)(struct instance *instance);
} exporting_connectors[EXPORTING_CONNECTOR_TYPE_NUM] = {
    [EXPORTING_CONNECTOR_TYPE_GRAPHITE]       = { "Graphite",     "EXPGRPH", init_graphite_instance },
    [EXPORTING_CONNECTOR_TYPE_GRAPHITE_HTTP]  = { "GraphiteHTTP", "EXPGRPH", init_graphite_instance },
    [EXPORTING_CONNECTOR_TYPE_JSON]           = { "JSON",         "EXPJSON", init_json_instance },
    [EXPORTING_CONNECTOR_TYPE_JSON_HTTP]      = { "JSONHTTP",     "EXPJSON", init_json_http_instance },
    [EXPORTING_CONNECTOR_TYPE_OPENTSDB]       = { "OpenTSDB",     "EXPTSDB", init_opentsdb_telnet_instance },
    [EXPORTING_CONNECTOR_TYPE_OPENTSDB_HTTP]  = { "OpenTSDBHTTP", "EXPTSDB", init_opentsdb_http_instance },
#ifdef ENABLE_PROMETHEUS_REMOTE_WRITE
    [EXPORTING_CONNECTOR_TYPE_PROMETHEUS_REMOTE_WRITE] =
        { "PrometheusRemoteWrite", "EXPPRW", init_prometheus_remote_write_instance },
#endif
#if HAVE_KINESIS
    [EXPORTING_CONNECTOR_TYPE_KINESIS]        = { "Kinesis",      "EXPKINS", init_aws_kinesis_instance },
#endif
#if ENABLE_EXPORTING_PUBSUB
    [EXPORTING_CONNECTOR_TYPE_PUBSUB]         = { "Pubsub",       "EXPPUBS", init_pubsub_instance },
#endif
#ifdef HAVE_MONGOC
    [EXPORTING_CONNECTOR_TYPE_MONGODB]        = { "MongoDB",      "EXPMNG",  init_mongodb_instance },
#endif
};

static bool exporting_connector_is_built(EXPORTING_CONNECTOR_TYPE type)
{
    return type > EXPORTING_CONNECTOR_TYPE_UNKNOWN && type < EXPORTING_CONNECTOR_TYPE_NUM &&
           exporting_connectors[type].init;
}

/**
 * Connector name, as reported by /api/v1/info
 *
 * @param type the connector type.
 * @return the name, or NULL when the type is unknown or not built.
 */
const char *exporting_connector_name(EXPORTING_CONNECTOR_TYPE type)
{
    return exporting_connector_is_built(type) ? exporting_connectors[type].name : NULL;
}

/**
 * Initialize connectors
 *
 * @param engine an engine data structure.
 * @return Returns 0 on success, 1 on failure.
 */
int init_connectors(struct engine *engine)
{
    engine->now = now_realtime_sec();

    for (struct instance *instance = engine->instance_root; instance; instance = instance->next) {
        instance->index = engine->instance_num++;
        instance->after = engine->now;

        if (!exporting_connector_is_built(instance->config.type)) {
            instance->config.thread_tag = "EXPCON";
            netdata_log_error("EXPORTING: unknown exporting connector type");
            return 1;
        }

        instance->config.thread_tag = exporting_connectors[instance->config.type].thread_tag;
        if (exporting_connectors[instance->config.type].init(instance) != 0)
            return 1;

        // dispatch the instance worker thread
        char threadname[ND_THREAD_TAG_MAX + 1];
        snprintfz(threadname, ND_THREAD_TAG_MAX, "%s[%zu]", instance->config.thread_tag, instance->index);
        
        instance->thread = nd_thread_create(threadname, NETDATA_THREAD_OPTION_DEFAULT, instance->worker, instance);
        if (!instance->thread) {
            netdata_log_error("EXPORTING: cannot create thread worker for instance %s", instance->config.name);
            instance->exited = 1;
            return 1;
        }
    }

    return 0;
}

/**
 * Initialize a ring buffer and credentials for a simple connector
 *
 * @param instance an instance data structure.
 */
void simple_connector_init(struct instance *instance)
{
    struct simple_connector_data *connector_specific_data =
        (struct simple_connector_data *)instance->connector_specific_data;

    if (connector_specific_data->first_buffer)
        return;

    // Initialize the active buffers that will be used for sending data
    connector_specific_data->header = buffer_create(0, &netdata_buffers_statistics.buffers_exporters);
    connector_specific_data->buffer = buffer_create(0, &netdata_buffers_statistics.buffers_exporters);
    connector_specific_data->response = buffer_create(4096, &netdata_buffers_statistics.buffers_exporters);

    // create a ring buffer with all buffers initialized
    struct simple_connector_buffer *first_buffer = NULL;

    if (instance->config.buffer_on_failures < 1)
        instance->config.buffer_on_failures = 1;

    for (int i = 0; i < instance->config.buffer_on_failures; i++) {
        struct simple_connector_buffer *current_buffer = callocz(1, sizeof(struct simple_connector_buffer));
        
        // Initialize both header and buffer for each ring buffer entry
        // This ensures we never have NULL pointers during buffer swapping
        current_buffer->header = buffer_create(0, &netdata_buffers_statistics.buffers_exporters);
        current_buffer->buffer = buffer_create(0, &netdata_buffers_statistics.buffers_exporters);

        if (!connector_specific_data->first_buffer)
            first_buffer = current_buffer;
        else
            current_buffer->next = connector_specific_data->first_buffer;

        connector_specific_data->first_buffer = current_buffer;
    }

    first_buffer->next = connector_specific_data->first_buffer;
    connector_specific_data->last_buffer = connector_specific_data->first_buffer;

    if (*instance->config.username || *instance->config.password) {
        BUFFER *auth_string = buffer_create(0, &netdata_buffers_statistics.buffers_exporters);

        buffer_sprintf(auth_string, "%s:%s", instance->config.username, instance->config.password);

        size_t encoded_size = (buffer_strlen(auth_string) / 3 + 1) * 4 + 1;
        unsigned char *encoded_credentials = callocz(1, encoded_size);

        netdata_base64_encode(encoded_credentials, (const unsigned char *)buffer_tostring(auth_string), buffer_strlen(auth_string));

        buffer_flush(auth_string);
        buffer_sprintf(auth_string, "Authorization: Basic %s\n", (const char *)encoded_credentials);

        freez(encoded_credentials);

        connector_specific_data->auth_string = strdupz(buffer_tostring(auth_string));

        buffer_free(auth_string);
    }
}

/**
 * Initialize a simple connector instance
 *
 * @param instance an instance data structure.
 * @param setup what this connector does differently.
 * @return Returns 0 on success, 1 on failure.
 */
int simple_connector_instance_init(struct instance *instance, const struct simple_connector_setup *setup)
{
    instance->worker = simple_connector_worker;

    struct simple_connector_config *connector_specific_config = callocz(1, sizeof(struct simple_connector_config));
    connector_specific_config->default_port = setup->default_port;
    instance->config.connector_specific_config = connector_specific_config;

    struct simple_connector_data *connector_specific_data = callocz(1, sizeof(struct simple_connector_data));
    connector_specific_data->ssl = NETDATA_SSL_UNSET_CONNECTION;
    instance->connector_specific_data = connector_specific_data;

    if (instance->config.options & EXPORTING_OPTION_USE_TLS)
        netdata_ssl_initialize_ctx(NETDATA_SSL_EXPORTING_CTX);

    instance->start_batch_formatting = setup->start_batch_formatting;
    instance->start_host_formatting = setup->start_host_formatting;
    instance->start_chart_formatting = setup->start_chart_formatting;

    if (EXPORTING_OPTIONS_DATA_SOURCE(instance->config.options) == EXPORTING_SOURCE_DATA_AS_COLLECTED)
        instance->metric_formatting = setup->metric_formatting_as_collected;
    else
        instance->metric_formatting = setup->metric_formatting_stored;

    instance->end_chart_formatting = NULL;
    instance->variables_formatting = NULL;
    instance->end_host_formatting = flush_host_labels;
    instance->end_batch_formatting = setup->end_batch_formatting;

    instance->prepare_header = setup->prepare_header;
    instance->check_response = exporting_discard_response;

    instance->buffer = buffer_create(0, &netdata_buffers_statistics.buffers_exporters);

    simple_connector_init(instance);

    if (netdata_mutex_init(&instance->mutex))
        return 1;
    if (netdata_cond_init(&instance->cond_var))
        return 1;

    return 0;
}

// ----------------------------------------------------------------------------
// unit test: what the simple connector initializers set up, and the HTTP header bytes they produce

struct simple_connector_init_unittest_case {
    const char *name;
    EXPORTING_CONNECTOR_TYPE type;
    EXPORTING_OPTIONS options;
    int (*init)(struct instance *instance);
    int default_port;
    int (*start_batch)(struct instance *instance);
    int (*start_host)(struct instance *instance, RRDHOST *host);
    int (*start_chart)(struct instance *instance, RRDSET *st);
    int (*metric)(struct instance *instance, RRDDIM *rd);
    int (*end_batch)(struct instance *instance);
    const char *content_type; // NULL when the connector sends no HTTP header
};

static int simple_connector_init_unittest_header(
    const struct simple_connector_init_unittest_case *c, const char *username, const char *password, const char *auth)
{
    struct instance instance = { 0 };
    instance.config.type = c->type;
    instance.config.options = c->options;
    instance.config.name = strdupz("unittest");
    instance.config.destination = strdupz("collector.example:8080");
    instance.config.username = strdupz(username);
    instance.config.password = strdupz(password);
    instance.config.buffer_on_failures = 2;

    int errors = 0;
    if (c->init(&instance) != 0) {
        // init failed part-way (mutex or condition variable): leak the instance rather than clean up a partial one
        fprintf(stderr, "%s: init failed\n", c->name);
        return 1;
    }

    struct simple_connector_config *config = instance.config.connector_specific_config;
    struct simple_connector_data *data = instance.connector_specific_data;

    if (config->default_port != c->default_port || instance.worker != simple_connector_worker ||
        instance.start_batch_formatting != c->start_batch || instance.start_host_formatting != c->start_host ||
        instance.start_chart_formatting != c->start_chart || instance.metric_formatting != c->metric ||
        instance.end_chart_formatting != NULL || instance.variables_formatting != NULL ||
        instance.end_host_formatting != flush_host_labels || instance.end_batch_formatting != c->end_batch ||
        instance.check_response != exporting_discard_response || !instance.buffer ||
        data->ssl.conn != NULL || SSL_connection(&data->ssl) ||
        (c->content_type == NULL) != (instance.prepare_header == NULL)) {
        fprintf(stderr, "%s: unexpected connector setup\n", c->name);
        errors++;
    }

    char expected_auth[200] = "";
    if (auth)
        snprintfz(expected_auth, sizeof(expected_auth), "Authorization: Basic %s\n", auth);
    if (strcmp(data->auth_string ? data->auth_string : "", expected_auth) != 0) {
        fprintf(stderr, "%s: auth string\n  expected: '%s'\n  got:      '%s'\n",
                c->name, expected_auth, data->auth_string ? data->auth_string : "");
        errors++;
    }

    if (c->content_type && instance.prepare_header) {
        buffer_strcat(data->last_buffer->buffer, "0123456789");
        instance.prepare_header(&instance);

        char expected[512];
        snprintfz(expected, sizeof(expected),
                  "POST /api/put HTTP/1.1\r\n"
                  "Host: collector.example:8080\r\n"
                  "%s"
                  "Content-Type: %s\r\n"
                  "Content-Length: 10\r\n"
                  "\r\n",
                  expected_auth, c->content_type);

        if (strcmp(buffer_tostring(data->last_buffer->header), expected) != 0) {
            fprintf(stderr, "%s: HTTP header\n  expected: '%s'\n  got:      '%s'\n",
                    c->name, expected, buffer_tostring(data->last_buffer->header));
            errors++;
        }
    }

    simple_connector_cleanup(&instance);
    netdata_mutex_destroy(&instance.mutex);
    clean_instance(&instance);
    return errors;
}

int exporting_simple_connector_init_unittest(void)
{
    const struct simple_connector_init_unittest_case cases[] = {
        { "graphite", EXPORTING_CONNECTOR_TYPE_GRAPHITE, EXPORTING_SOURCE_DATA_AVERAGE, init_graphite_instance, 2003,
          NULL, format_host_labels_graphite_plaintext, format_chart_graphite_plaintext,
          format_dimension_stored_graphite_plaintext, simple_connector_end_batch, NULL },
        { "graphite:http", EXPORTING_CONNECTOR_TYPE_GRAPHITE_HTTP, EXPORTING_SOURCE_DATA_AS_COLLECTED,
          init_graphite_instance, 2003,
          NULL, format_host_labels_graphite_plaintext, format_chart_graphite_plaintext,
          format_dimension_collected_graphite_plaintext, simple_connector_end_batch, "application/graphite" },
        { "json", EXPORTING_CONNECTOR_TYPE_JSON, EXPORTING_SOURCE_DATA_AS_COLLECTED, init_json_instance, 5448,
          NULL, format_host_labels_json_plaintext, format_chart_json_plaintext,
          format_dimension_collected_json_plaintext, simple_connector_end_batch, NULL },
        { "json:http", EXPORTING_CONNECTOR_TYPE_JSON_HTTP, EXPORTING_SOURCE_DATA_AVERAGE, init_json_http_instance, 5448,
          open_batch_json_http, format_host_labels_json_plaintext, format_chart_json_plaintext,
          format_dimension_stored_json_plaintext, close_batch_json_http, "application/json" },
        { "opentsdb", EXPORTING_CONNECTOR_TYPE_OPENTSDB, EXPORTING_SOURCE_DATA_AS_COLLECTED,
          init_opentsdb_telnet_instance, 4242,
          NULL, format_host_labels_opentsdb_telnet, format_chart_opentsdb,
          format_dimension_collected_opentsdb_telnet, simple_connector_end_batch, NULL },
        { "opentsdb:http", EXPORTING_CONNECTOR_TYPE_OPENTSDB_HTTP, EXPORTING_SOURCE_DATA_AVERAGE,
          init_opentsdb_http_instance, 4242,
          open_batch_json_http, format_host_labels_opentsdb_http, format_chart_opentsdb,
          format_dimension_stored_opentsdb_http, close_batch_json_http, "application/json" },
    };

    // credentials covering the three base64 remainders, and one longer than a 48-byte encoder line
    const struct { const char *username, *password, *auth; } credentials[] = {
        { "", "", NULL },
        { "u", "p", "dTpw" },
        { "us", "p", "dXM6cA==" },
        { "use", "p", "dXNlOnA=" },
        { "exporter-user-with-a-long-name", "a-long-password-0123456789!@#",
          "ZXhwb3J0ZXItdXNlci13aXRoLWEtbG9uZy1uYW1lOmEtbG9uZy1wYXNzd29yZC0wMTIzNDU2Nzg5IUAj" },
    };

    int errors = 0;
    for (size_t i = 0; i < _countof(cases); i++)
        for (size_t j = 0; j < _countof(credentials); j++)
            errors += simple_connector_init_unittest_header(
                &cases[i], credentials[j].username, credentials[j].password, credentials[j].auth);

    fprintf(stderr, "exporting simple connector init: %s (%d errors)\n", errors ? "FAILED" : "OK", errors);
    return errors ? 1 : 0;
}

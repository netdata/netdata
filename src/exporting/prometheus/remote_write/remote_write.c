// SPDX-License-Identifier: GPL-3.0-or-later

#include "remote_write.h"

/**
 * Prepare HTTP header
 *
 * @param instance an instance data structure.
 */
void prometheus_remote_write_prepare_header(struct instance *instance)
{
    struct prometheus_remote_write_specific_config *connector_specific_config =
        instance->config.connector_specific_config;
    struct simple_connector_data *simple_connector_data = instance->connector_specific_data;

    buffer_sprintf(
        simple_connector_data->last_buffer->header,
        "POST %s HTTP/1.1\r\n"
        "Host: %s\r\n"
        "Accept: */*\r\n"
        "%s"
        "Content-Encoding: snappy\r\n"
        "Content-Type: application/x-protobuf\r\n"
        "X-Prometheus-Remote-Write-Version: 0.1.0\r\n"
        "Content-Length: %zu\r\n"
        "\r\n",
        connector_specific_config->remote_write_path,
        simple_connector_data->connected_to,
        simple_connector_data->auth_string ? simple_connector_data->auth_string : "",
        buffer_strlen(simple_connector_data->last_buffer->buffer));
}

/**
 * Process a response received after Prometheus remote write connector had sent data
 *
 * @param buffer a response from a remote service.
 * @param instance an instance data structure.
 * @return Returns 0 on success, 1 on failure.
 */
int process_prometheus_remote_write_response(BUFFER *buffer, struct instance *instance)
{
    if (unlikely(!buffer))
        return 1;

    const char *s = buffer_tostring(buffer);
    int len = buffer_strlen(buffer);

    // do nothing with HTTP responses 200 or 204

    while (!isspace((uint8_t)*s) && len) {
        s++;
        len--;
    }
    s++;
    len--;

    if (likely(len > 4 && (!strncmp(s, "200 ", 4) || !strncmp(s, "204 ", 4)))) {
        buffer_flush(buffer);
        return 0;
    } else
        return exporting_discard_response(buffer, instance);
}

/**
 * Release specific data allocated.
 *
 * @param instance an instance data structure.
 */
void clean_prometheus_remote_write(struct instance *instance)
{
    struct simple_connector_data *simple_connector_data = instance->connector_specific_data;
    freez(simple_connector_data->connector_specific_data);

    struct prometheus_remote_write_specific_config *connector_specific_config =
        instance->config.connector_specific_config;
    freez(connector_specific_config->remote_write_path);
}

/**
 * Initialize Prometheus Remote Write connector instance
 *
 * @param instance an instance data structure.
 * @return Returns 0 on success, 1 on failure.
 */
int init_prometheus_remote_write_instance(struct instance *instance)
{
    instance->worker = simple_connector_worker;

    instance->start_batch_formatting = NULL;
    instance->start_host_formatting = format_host_prometheus_remote_write;
    instance->start_chart_formatting = format_chart_prometheus_remote_write;
    instance->metric_formatting = format_dimension_prometheus_remote_write;
    instance->end_chart_formatting = NULL;
    instance->variables_formatting = format_variables_prometheus_remote_write;
    instance->end_host_formatting = NULL;
    instance->end_batch_formatting = format_batch_prometheus_remote_write;

    instance->prepare_header = prometheus_remote_write_prepare_header;
    instance->check_response = process_prometheus_remote_write_response;

    instance->buffer = (void *)buffer_create(0, &netdata_buffers_statistics.buffers_exporters);

    if (netdata_mutex_init(&instance->mutex))
        return 1;
    if (netdata_cond_init(&instance->cond_var))
        return 1;

    struct simple_connector_data *simple_connector_data = callocz(1, sizeof(struct simple_connector_data));
    instance->connector_specific_data = simple_connector_data;

    simple_connector_data->ssl = NETDATA_SSL_UNSET_CONNECTION;
    if (instance->config.options & EXPORTING_OPTION_USE_TLS) {
        netdata_ssl_initialize_ctx(NETDATA_SSL_EXPORTING_CTX);
    }

    struct prometheus_remote_write_specific_data *connector_specific_data =
        callocz(1, sizeof(struct prometheus_remote_write_specific_data));
    simple_connector_data->connector_specific_data = (void *)connector_specific_data;

    simple_connector_init(instance);

    connector_specific_data->write_request = init_write_request();

    instance->engine->protocol_buffers_initialized = 1;

    return 0;
}

struct format_remote_write_label_callback {
    struct instance *instance;
    void *write_request;
};

static int format_remote_write_label_callback(const char *name, const char *value, RRDLABEL_SRC ls __maybe_unused, void *data)
{
    struct format_remote_write_label_callback *d = (struct format_remote_write_label_callback *)data;

    if (!should_send_label(d->instance, ls)) return 0;
    char k[PROMETHEUS_ELEMENT_MAX + 1];
    char v[PROMETHEUS_ELEMENT_MAX + 1];

    prometheus_name_copy(k, name, sizeof(k));
    prometheus_label_copy(v, value, sizeof(v));
    add_label(d->write_request, k, v);
    return 1;
}

/**
 * Format host data for Prometheus Remote Write connector
 *
 * @param instance an instance data structure.
 * @param host a data collecting host.
 * @return Always returns 0.
 */
int format_host_prometheus_remote_write(struct instance *instance, RRDHOST *host)
{
    struct simple_connector_data *simple_connector_data =
        (struct simple_connector_data *)instance->connector_specific_data;
    struct prometheus_remote_write_specific_data *connector_specific_data =
        (struct prometheus_remote_write_specific_data *)simple_connector_data->connector_specific_data;

    if (!instance->metric_prefix_buffer)
        instance->metric_prefix_buffer = buffer_create(0, &netdata_buffers_statistics.buffers_exporters);
    else
        buffer_flush(instance->metric_prefix_buffer);

    RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
    const char *output_hostname =
        (host == localhost) ? instance->config.hostname : string2str(identity.hostname);
    buffer_strcat(instance->metric_prefix_buffer, output_hostname);

    char hostname[PROMETHEUS_ELEMENT_MAX + 1];
    prometheus_label_copy(hostname, output_hostname, sizeof(hostname));

    add_host_info(
        connector_specific_data->write_request,
        "netdata_info", hostname, string2str(identity.prog_name), string2str(identity.prog_version),
        now_realtime_usec() / USEC_PER_MS);
    rrdhost_identity_release(&identity);
    
    if (unlikely(sending_labels_configured(instance))) {
        struct format_remote_write_label_callback tmp = {
            .write_request = connector_specific_data->write_request,
            .instance = instance
        };
        rrdlabels_walkthrough_read(host->rrdlabels, format_remote_write_label_callback, &tmp);
    }

    return 0;
}

/**
 * Format chart data for Prometheus Remote Write connector
 *
 * @param instance an instance data structure.
 * @param st a chart.
 * @return Always returns 0.
 */
int format_chart_prometheus_remote_write(struct instance *instance, RRDSET *st)
{
    struct simple_connector_data *simple_connector_data =
        (struct simple_connector_data *)instance->connector_specific_data;
    struct prometheus_remote_write_specific_data *connector_specific_data =
        (struct prometheus_remote_write_specific_data *)simple_connector_data->connector_specific_data;

    prometheus_label_copy(
        connector_specific_data->chart,
        (instance->config.options & EXPORTING_OPTION_SEND_NAMES && st->name) ? rrdset_name(st) : rrdset_id(st),
        sizeof(connector_specific_data->chart));
    prometheus_label_copy(connector_specific_data->family, rrdset_family(st), sizeof(connector_specific_data->family));
    prometheus_name_copy(connector_specific_data->context, rrdset_context(st), sizeof(connector_specific_data->context));

    connector_specific_data->units[0] = '\0';
    connector_specific_data->as_collected =
        (EXPORTING_OPTIONS_DATA_SOURCE(instance->config.options) == EXPORTING_SOURCE_DATA_AS_COLLECTED);
    connector_specific_data->homogeneous = 1;
    if (connector_specific_data->as_collected) {
        if (rrdset_flag_check(st, RRDSET_FLAG_HOMOGENEOUS_CHECK))
            rrdset_update_heterogeneous_flag(st);

        if (rrdset_flag_check(st, RRDSET_FLAG_HETEROGENEOUS))
            connector_specific_data->homogeneous = 0;
    } else {
        if (EXPORTING_OPTIONS_DATA_SOURCE(instance->config.options) == EXPORTING_SOURCE_DATA_AVERAGE)
            prometheus_units_copy(connector_specific_data->units, rrdset_units(st), PROMETHEUS_ELEMENT_MAX, 0);
    }

    return 0;
}

/**
 * Format dimension data for Prometheus Remote Write connector
 *
 * @param instance an instance data structure.
 * @param rd a dimension.
 * @return Always returns 0.
 */
int format_dimension_prometheus_remote_write(struct instance *instance, RRDDIM *rd)
{
    struct simple_connector_data *simple_connector_data =
        (struct simple_connector_data *)instance->connector_specific_data;
    struct prometheus_remote_write_specific_data *connector_specific_data =
        (struct prometheus_remote_write_specific_data *)simple_connector_data->connector_specific_data;

    if (rd->collector.counter && !rrddim_flag_check(rd, RRDDIM_FLAG_OBSOLETE)) {
        char name[PROMETHEUS_LABELS_MAX + 1];
        char dimension[PROMETHEUS_ELEMENT_MAX + 1];
        char *suffix = "";

        if (connector_specific_data->as_collected) {
            // we need as-collected / raw data

            if (unlikely(rd->collector.last_collected_time.tv_sec < instance->after)) {
#ifdef NETDATA_INTERNAL_CHECKS
                if(unlikely(debug_flags & D_EXPORTING)) {
                    RRDHOST *host = rd->rrdset->rrdhost;
                    RRDHOST_IDENTITY identity = { 0 };
                    const char *host_name;

                    if(host == localhost)
                        host_name = instance->config.hostname;
                    else {
                        identity = rrdhost_identity_acquire(host);
                        host_name = string2str(identity.hostname);
                    }

                    netdata_log_debug(
                        D_EXPORTING,
                        "EXPORTING: not sending dimension '%s' of chart '%s' from host '%s', "
                        "its last data collection (%lu) is not within our timeframe (%lu to %lu)",
                        rrddim_id(rd), rrdset_id(rd->rrdset), host_name,
                        (unsigned long)rd->collector.last_collected_time.tv_sec,
                        (unsigned long)instance->after,
                        (unsigned long)instance->before);
                    rrdhost_identity_release(&identity);
                }
#endif
                return 0;
            }

            if (rd->algorithm == RRD_ALGORITHM_INCREMENTAL || rd->algorithm == RRD_ALGORITHM_PCENT_OVER_DIFF_TOTAL) {
                if (strcmp(rrdset_module_name(rd->rrdset), "prometheus"))
                    suffix = "_total";
            }

            if (connector_specific_data->homogeneous) {
                // all the dimensions of the chart, has the same algorithm, multiplier and divisor
                // we add all dimensions as labels

                prometheus_label_copy(
                    dimension,
                    (instance->config.options & EXPORTING_OPTION_SEND_NAMES && rd->name) ? rrddim_name(rd) : rrddim_id(rd),
                    sizeof(dimension));
                snprintf(name, PROMETHEUS_LABELS_MAX, "%s_%s%s", instance->config.prefix, connector_specific_data->context, suffix);

                add_metric(
                        connector_specific_data->write_request,
                        name, connector_specific_data->chart, connector_specific_data->family, dimension,
                    buffer_tostring(instance->metric_prefix_buffer),
                        rrddim_last_collected_as_double(rd), timeval_msec(&rd->collector.last_collected_time));
            } else {
                // the dimensions of the chart, do not have the same algorithm, multiplier or divisor
                // we create a metric per dimension

                prometheus_name_copy(
                    dimension,
                    (instance->config.options & EXPORTING_OPTION_SEND_NAMES && rd->name) ? rrddim_name(rd) : rrddim_id(rd),
                    sizeof(dimension));
                snprintf(
                    name, sizeof(name), "%s_%s_%s%s", instance->config.prefix, connector_specific_data->context, dimension,
                    suffix);

                add_metric(
                        connector_specific_data->write_request,
                        name, connector_specific_data->chart, connector_specific_data->family, NULL,
                    buffer_tostring(instance->metric_prefix_buffer),
                        rrddim_last_collected_as_double(rd), timeval_msec(&rd->collector.last_collected_time));
            }
        } else {
            // we need average or sum of the data

            time_t last_t = instance->before;
            NETDATA_DOUBLE value = exporting_calculate_value_from_stored_data(instance, rd, &last_t);

            if (!isnan(value) && !isinf(value)) {
                if (EXPORTING_OPTIONS_DATA_SOURCE(instance->config.options) == EXPORTING_SOURCE_DATA_AVERAGE)
                    suffix = "_average";
                else if (EXPORTING_OPTIONS_DATA_SOURCE(instance->config.options) == EXPORTING_SOURCE_DATA_SUM)
                    suffix = "_sum";

                prometheus_label_copy(
                    dimension,
                    (instance->config.options & EXPORTING_OPTION_SEND_NAMES && rd->name) ? rrddim_name(rd) : rrddim_id(rd),
                    sizeof(dimension));
                snprintf(
                    name, PROMETHEUS_LABELS_MAX, "%s_%s%s%s", instance->config.prefix, connector_specific_data->context,
                    connector_specific_data->units, suffix);

                add_metric(
                    connector_specific_data->write_request,
                    name, connector_specific_data->chart, connector_specific_data->family, dimension,
                    buffer_tostring(instance->metric_prefix_buffer),
                    value, last_t * MSEC_PER_SEC);
            }
        }
    }

    return 0;
}

static int format_variable_prometheus_remote_write_callback(const DICTIONARY_ITEM *item __maybe_unused, void *rv_ptr __maybe_unused, void *data) {
    const RRDVAR_ACQUIRED *rv = (const RRDVAR_ACQUIRED *)item;

    struct prometheus_remote_write_variables_callback_options *opts = data;

    struct instance *instance = opts->instance;
    struct simple_connector_data *simple_connector_data =
        (struct simple_connector_data *)instance->connector_specific_data;
    struct prometheus_remote_write_specific_data *connector_specific_data =
        (struct prometheus_remote_write_specific_data *)simple_connector_data->connector_specific_data;

    char name[PROMETHEUS_LABELS_MAX + 1];
    char variable[PROMETHEUS_ELEMENT_MAX + 1];
    char *suffix = "";

    prometheus_name_copy(variable, rrdvar_name(rv), sizeof(variable));
    snprintf(name, sizeof(name), "%s_%s%s", instance->config.prefix, variable, suffix);

    NETDATA_DOUBLE value = rrdvar2number(rv);
    add_variable(connector_specific_data->write_request, name,
        buffer_tostring(instance->metric_prefix_buffer), value, opts->now / USEC_PER_MS);

    return 0;
}

/**
 * Format a variable for Prometheus Remote Write connector
 * 
 * @param rv a variable.
 * @param instance an instance data structure.
 * @return Always returns 0.
 */ 
int format_variables_prometheus_remote_write(struct instance *instance, RRDHOST *host)
{
    struct prometheus_remote_write_variables_callback_options opt = {
        .instance = instance,
        .now = now_realtime_usec(),
    };

    return rrdvar_walkthrough_read(host->rrdvars, format_variable_prometheus_remote_write_callback, &opt);
}

/**
 * Format a batch for Prometheus Remote Write connector
 *
 * @param instance an instance data structure.
 * @return Returns 0 on success, 1 on failure.
 */
int format_batch_prometheus_remote_write(struct instance *instance)
{
    struct simple_connector_data *simple_connector_data =
        (struct simple_connector_data *)instance->connector_specific_data;
    struct prometheus_remote_write_specific_data *connector_specific_data =
        (struct prometheus_remote_write_specific_data *)simple_connector_data->connector_specific_data;

    size_t data_size = get_write_request_size(connector_specific_data->write_request);

    if (unlikely(!data_size)) {
        netdata_log_error("EXPORTING: write request size is out of range");
        return 1;
    }

    BUFFER *buffer = instance->buffer;

    buffer_need_bytes(buffer, data_size);
    if (unlikely(pack_and_clear_write_request(connector_specific_data->write_request, buffer->buffer, &data_size))) {
        netdata_log_error("EXPORTING: cannot pack write request");
        return 1;
    }
    buffer->len = data_size;

    simple_connector_end_batch(instance);

    return 0;
}

// Two remote write instances that differ only in "send names instead of ids" format the same chart.
// The engine formats the chart for every instance before it formats the dimensions, so each instance
// must keep its own chart state.
static int remote_write_unittest_output(struct instance *instance, char *text, size_t size) {
    struct simple_connector_data *simple_connector_data = instance->connector_specific_data;
    struct prometheus_remote_write_specific_data *connector_specific_data = simple_connector_data->connector_specific_data;

    size_t data_size = get_write_request_size(connector_specific_data->write_request);
    char *packed = mallocz(data_size);
    memset(text, 0, size);
    int ret = pack_and_clear_write_request(connector_specific_data->write_request, packed, &data_size) ||
              convert_write_request_to_string(packed, data_size, text, size - 1);
    freez(packed);
    return ret;
}

int exporting_prometheus_remote_write_unittest(void) {
    int errors = 0;

    RRDSET st = { 0 };
    st.id = string_strdupz("chart_id");
    st.name = string_strdupz("chart_name");
    st.family = string_strdupz("family");
    st.context = string_strdupz("context");

    RRDDIM rd = { 0 };
    rd.rrdset = &st;
    rd.id = string_strdupz("dim_id");
    rd.name = string_strdupz("dim_name");
    rd.collector.counter = 1;
    rd.collector.collected.i.last_collected_value = 42;
    rd.collector.last_collected_time.tv_sec = 1700000000;

    struct prometheus_remote_write_specific_data specific[2] = { 0 };
    struct simple_connector_data simple[2] = { 0 };
    struct instance instances[2] = { 0 };
    const char *prefixes[2] = { "names", "ids" };
    for (int i = 0; i < 2; i++) {
        specific[i].write_request = init_write_request();
        simple[i].connector_specific_data = &specific[i];
        instances[i].connector_specific_data = &simple[i];
        instances[i].config.prefix = prefixes[i];
        instances[i].metric_prefix_buffer = buffer_create(0, NULL);
        buffer_strcat(instances[i].metric_prefix_buffer, "host");
    }
    instances[0].config.options = EXPORTING_SOURCE_DATA_AS_COLLECTED | EXPORTING_OPTION_SEND_NAMES;
    instances[1].config.options = EXPORTING_SOURCE_DATA_AS_COLLECTED;

    for (int i = 0; i < 2; i++)
        format_chart_prometheus_remote_write(&instances[i], &st);
    for (int i = 0; i < 2; i++)
        format_dimension_prometheus_remote_write(&instances[i], &rd);

    const char *expected[2][2] = {
        { "value: \"names_context\"", "value: \"chart_name\"" },
        { "value: \"ids_context\"", "value: \"chart_id\"" },
    };
    char text[4096];
    for (int i = 0; i < 2; i++) {
        if (remote_write_unittest_output(&instances[i], text, sizeof(text))) {
            fprintf(stderr, "Prometheus remote write: cannot unpack the write request of instance '%s'\n", prefixes[i]);
            errors++;
            continue;
        }
        if (!strstr(text, expected[i][0]) || !strstr(text, expected[i][1])) {
            fprintf(stderr, "Prometheus remote write: instance '%s' expected %s and %s, got:\n%s\n",
                    prefixes[i], expected[i][0], expected[i][1], text);
            errors++;
        }
    }

    for (int i = 0; i < 2; i++)
        buffer_free(instances[i].metric_prefix_buffer);
    string_freez(rd.id);
    string_freez(rd.name);
    string_freez(st.id);
    string_freez(st.name);
    string_freez(st.family);
    string_freez(st.context);

    fprintf(stderr, "Prometheus remote write unittest: %s\n", errors ? "FAILED" : "OK");
    return errors;
}

// SPDX-License-Identifier: GPL-3.0-or-later

#include "ad_charts.h"
#include "ml_config.h"

// Creates one of the ML anomaly-detection charts: ML plugin, the agent's update_every, flagged ANOMALY_DETECTION.
static RRDSET *ml_chart_create(
    RRDHOST *rh, const char *type, const char *id, const char *name, const char *family, const char *context,
    const char *title, const char *units, const char *module, long priority, RRDSET_TYPE chart_type)
{
    RRDSET *st = rrdset_create(
        rh, type, id, name, family, context, title, units,
        NETDATA_ML_PLUGIN, module, priority, localhost->rrd_update_every, chart_type);
    rrdset_flag_set(st, RRDSET_FLAG_ANOMALY_DETECTION);
    return st;
}

// A per-host ML chart: id "<prefix>_on_<machine guid>", name "<prefix>_on_<hostname>", both of localhost.
static RRDSET *ml_host_chart_create(
    ml_host_t *host, const char *type, const char *prefix, const char *family, const char *context,
    const char *title, const char *units, const char *module, long priority, RRDSET_TYPE chart_type)
{
    char id_buf[1024];
    char name_buf[1024];

    snprintfz(id_buf, sizeof(id_buf), "%s_on_%s", prefix, localhost->machine_guid);
    snprintfz(name_buf, sizeof(name_buf), "%s_on_%s", prefix, rrdhost_hostname(localhost));

    return ml_chart_create(
        host->rh, type, id_buf, name_buf, family, context, title, units, module, priority, chart_type);
}

void ml_update_dimensions_chart(ml_host_t *host, const ml_machine_learning_stats_t &mls) {

    if(__atomic_load_n(&host->reset_pointers, __ATOMIC_RELAXED)) {
        __atomic_store_n(&host->reset_pointers, false, __ATOMIC_RELAXED);

        host->ml_running_rs = nullptr;
        host->ml_running_rd = nullptr;
        host->machine_learning_status_rs = nullptr;
        host->machine_learning_status_enabled_rd = nullptr;
        host->machine_learning_status_disabled_sp_rd = nullptr;
        host->metric_type_rs = nullptr;
        host->metric_type_constant_rd = nullptr;
        host->metric_type_variable_rd = nullptr;
        host->training_status_rs = nullptr;
        host->training_status_untrained_rd = nullptr;
        host->training_status_pending_without_model_rd = nullptr;
        host->training_status_trained_rd = nullptr;
        host->training_status_pending_with_model_rd = nullptr;
        host->training_status_silenced_rd = nullptr;
        host->training_status_with_model_rd = nullptr;
        host->dimensions_rs = nullptr;
        host->dimensions_anomalous_rd = nullptr;
        host->dimensions_normal_rd = nullptr;
        host->anomaly_rate_rs = nullptr;
        host->anomaly_rate_rd = nullptr;
        host->detector_events_rs = nullptr;
        host->detector_events_above_threshold_rd = nullptr;
        host->detector_events_new_anomaly_event_rd = nullptr;
        host->context_anomaly_rate_rs = nullptr;
    }

    /*
     * Machine learning status
    */
    if (Cfg.enable_statistics_charts) {
        if (!host->machine_learning_status_rs) {
            host->machine_learning_status_rs = ml_host_chart_create(
                host, "netdata", "machine_learning_status",
                NETDATA_ML_CHART_FAMILY, "netdata.ml_status",
                "Machine learning status", "dimensions",
                NETDATA_ML_MODULE_TRAINING, NETDATA_ML_CHART_PRIO_MACHINE_LEARNING_STATUS, RRDSET_TYPE_LINE);

            host->machine_learning_status_enabled_rd =
                rrddim_add(host->machine_learning_status_rs, "enabled", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            host->machine_learning_status_disabled_sp_rd =
                rrddim_add(host->machine_learning_status_rs, "disabled-sp", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        rrddim_set_by_pointer(host->machine_learning_status_rs,
                              host->machine_learning_status_enabled_rd, mls.num_machine_learning_status_enabled);
        rrddim_set_by_pointer(host->machine_learning_status_rs,
                              host->machine_learning_status_disabled_sp_rd, mls.num_machine_learning_status_disabled_sp);

        rrdset_done(host->machine_learning_status_rs);
    }

    /*
     * Metric type
    */
    if (Cfg.enable_statistics_charts) {
        if (!host->metric_type_rs) {
            host->metric_type_rs = ml_host_chart_create(
                host, "netdata", "metric_types",
                NETDATA_ML_CHART_FAMILY, "netdata.ml_metric_types",
                "Dimensions by metric type", "dimensions",
                NETDATA_ML_MODULE_TRAINING, NETDATA_ML_CHART_PRIO_METRIC_TYPES, RRDSET_TYPE_LINE);

            host->metric_type_constant_rd =
                rrddim_add(host->metric_type_rs, "constant", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            host->metric_type_variable_rd =
                rrddim_add(host->metric_type_rs, "variable", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        rrddim_set_by_pointer(host->metric_type_rs,
                              host->metric_type_constant_rd, mls.num_metric_type_constant);
        rrddim_set_by_pointer(host->metric_type_rs,
                              host->metric_type_variable_rd, mls.num_metric_type_variable);

        rrdset_done(host->metric_type_rs);
    }

    /*
     * Training status
    */
    if (Cfg.enable_statistics_charts) {
        if (!host->training_status_rs) {
            host->training_status_rs = ml_host_chart_create(
                host, "netdata", "training_status",
                NETDATA_ML_CHART_FAMILY, "netdata.ml_training_status",
                "Training status of dimensions", "dimensions",
                NETDATA_ML_MODULE_TRAINING, NETDATA_ML_CHART_PRIO_TRAINING_STATUS, RRDSET_TYPE_LINE);

            host->training_status_untrained_rd =
                rrddim_add(host->training_status_rs, "untrained", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            host->training_status_pending_without_model_rd =
                rrddim_add(host->training_status_rs, "pending-without-model", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            host->training_status_trained_rd =
                rrddim_add(host->training_status_rs, "trained", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            host->training_status_pending_with_model_rd =
                rrddim_add(host->training_status_rs, "pending-with-model", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            host->training_status_silenced_rd =
                rrddim_add(host->training_status_rs, "silenced", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            host->training_status_with_model_rd =
                rrddim_add(host->training_status_rs, "with-model", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        rrddim_set_by_pointer(host->training_status_rs,
                              host->training_status_untrained_rd, mls.num_training_status_untrained);
        rrddim_set_by_pointer(host->training_status_rs,
                              host->training_status_pending_without_model_rd, mls.num_training_status_pending_without_model);
        rrddim_set_by_pointer(host->training_status_rs,
                              host->training_status_trained_rd, mls.num_training_status_trained);
        rrddim_set_by_pointer(host->training_status_rs,
                              host->training_status_pending_with_model_rd, mls.num_training_status_pending_with_model);
        rrddim_set_by_pointer(host->training_status_rs,
                              host->training_status_silenced_rd, mls.num_training_status_silenced);
        rrddim_set_by_pointer(host->training_status_rs,
                              host->training_status_with_model_rd, mls.num_dimensions_with_models);

        rrdset_done(host->training_status_rs);
    }

    /*
     * Prediction status
    */
    {
        if (!host->dimensions_rs) {
            host->dimensions_rs = ml_host_chart_create(
                host, "anomaly_detection", "dimensions",
                "dimensions", "anomaly_detection.dimensions",
                "Anomaly detection dimensions", "dimensions",
                NETDATA_ML_MODULE_TRAINING, ML_CHART_PRIO_DIMENSIONS, RRDSET_TYPE_LINE);

            host->dimensions_anomalous_rd =
                rrddim_add(host->dimensions_rs, "anomalous", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            host->dimensions_normal_rd =
                rrddim_add(host->dimensions_rs, "normal", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        rrddim_set_by_pointer(host->dimensions_rs,
                              host->dimensions_anomalous_rd, mls.num_anomalous_dimensions);
        rrddim_set_by_pointer(host->dimensions_rs,
                              host->dimensions_normal_rd, mls.num_normal_dimensions);

        rrdset_done(host->dimensions_rs);
    }

    // ML running
    {
        if (!host->ml_running_rs) {
            host->ml_running_rs = ml_host_chart_create(
                host, "anomaly_detection", "ml_running",
                "anomaly_detection", "anomaly_detection.ml_running",
                "ML running", "boolean",
                NETDATA_ML_MODULE_DETECTION, NETDATA_ML_CHART_RUNNING, RRDSET_TYPE_LINE);

            host->ml_running_rd =
                rrddim_add(host->ml_running_rs, "ml_running", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        rrddim_set_by_pointer(host->ml_running_rs,
                              host->ml_running_rd, ml_running_load(host->rh));
        rrdset_done(host->ml_running_rs);
    }
}

void ml_update_host_and_detection_rate_charts(ml_host_t *host, collected_number anomaly_rate, ONEWAYALLOC *owa) {
    /*
     * Host anomaly rate
    */
    {
        if (!host->anomaly_rate_rs) {
            host->anomaly_rate_rs = ml_host_chart_create(
                host, "anomaly_detection", "anomaly_rate",
                "anomaly_rate", "anomaly_detection.anomaly_rate",
                "Percentage of anomalous dimensions", "percentage",
                NETDATA_ML_MODULE_DETECTION, ML_CHART_PRIO_ANOMALY_RATE, RRDSET_TYPE_LINE);

            host->anomaly_rate_rd =
                rrddim_add(host->anomaly_rate_rs, "anomaly_rate", NULL, 1, 100, RRD_ALGORITHM_ABSOLUTE);
        }

        rrddim_set_by_pointer(host->anomaly_rate_rs, host->anomaly_rate_rd, anomaly_rate);

        rrdset_done(host->anomaly_rate_rs);
    }

    /*
     * Context anomaly rate
    */
    {
        if (!host->context_anomaly_rate_rs) {
            host->context_anomaly_rate_rs = ml_host_chart_create(
                host, "anomaly_detection", "context_anomaly_rate",
                "anomaly_rate", "anomaly_detection.context_anomaly_rate",
                "Percentage of anomalous dimensions by context", "percentage",
                NETDATA_ML_MODULE_DETECTION, ML_CHART_PRIO_CONTEXT_ANOMALY_RATE, RRDSET_TYPE_STACKED);
        }

        spinlock_lock(&host->context_anomaly_rate_spinlock);
        for (auto &entry : host->context_anomaly_rate) {
            ml_context_anomaly_rate_t &context_anomaly_rate = entry.second;

            if (!context_anomaly_rate.rd)
                context_anomaly_rate.rd = rrddim_add(host->context_anomaly_rate_rs, string2str(entry.first), NULL, 1, 100, RRD_ALGORITHM_ABSOLUTE);

            double ar = 0.0;
            size_t n = context_anomaly_rate.anomalous_dimensions + context_anomaly_rate.normal_dimensions;
            if (n)
                ar = static_cast<double>(context_anomaly_rate.anomalous_dimensions) / n;

            rrddim_set_by_pointer(host->context_anomaly_rate_rs, context_anomaly_rate.rd, ar * 10000.0);

            context_anomaly_rate.anomalous_dimensions = 0;
            context_anomaly_rate.normal_dimensions = 0;
        }
        spinlock_unlock(&host->context_anomaly_rate_spinlock);

        rrdset_done(host->context_anomaly_rate_rs);
    }

    /*
     * Detector Events
    */
    {
        if (!host->detector_events_rs) {
            host->detector_events_rs = ml_host_chart_create(
                host, "anomaly_detection", "anomaly_detection",
                "anomaly_detection", "anomaly_detection.detector_events",
                "Anomaly detection events", "status",
                NETDATA_ML_MODULE_DETECTION, ML_CHART_PRIO_DETECTOR_EVENTS, RRDSET_TYPE_LINE);

            host->detector_events_above_threshold_rd =
                rrddim_add(host->detector_events_rs, "above_threshold", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            host->detector_events_new_anomaly_event_rd =
                rrddim_add(host->detector_events_rs, "new_anomaly_event", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        /*
         * Compute the values of the dimensions based on the host rate chart
        */
        if (ml_running_load(host->rh)) {
            // Reclaim the previous host's query scratch before starting the
            // next one. Cheap no-op on the first iteration of a fresh arena.
            onewayalloc_reset(owa);

            time_t Now = now_realtime_sec();
            time_t Before = Now - host->rh->rrd_update_every;
            time_t After = Before - Cfg.anomaly_detection_query_duration;
            RRDR_OPTIONS Options = static_cast<RRDR_OPTIONS>(0x00000000);

            RRDR *R = rrd2rrdr_legacy(
                    owa,
                    host->anomaly_rate_rs,
                    1 /* points wanted */,
                    After,
                    Before,
                    Cfg.anomaly_detection_grouping_method,
                    0 /* resampling time */,
                    Options, "anomaly_rate",
                    NULL /* group options */,
                    0, /* timeout */
                    0, /* tier */
                    QUERY_SOURCE_ML,
                    STORAGE_PRIORITY_SYNCHRONOUS
            );

            if (R) {
                if (R->d == 1 && R->n == 1 && R->rows == 1) {
                    static thread_local bool prev_above_threshold = false;
                    bool above_threshold = R->v[0] >= Cfg.host_anomaly_rate_threshold;
                    bool new_anomaly_event = above_threshold && !prev_above_threshold;
                    prev_above_threshold = above_threshold;

                    rrddim_set_by_pointer(host->detector_events_rs,
                                          host->detector_events_above_threshold_rd, above_threshold);
                    rrddim_set_by_pointer(host->detector_events_rs,
                                          host->detector_events_new_anomaly_event_rd, new_anomaly_event);

                    rrdset_done(host->detector_events_rs);
                }

                rrdr_free(owa, R);
            }
        } else {
            rrddim_set_by_pointer(host->detector_events_rs,
                                  host->detector_events_above_threshold_rd, 0);
            rrddim_set_by_pointer(host->detector_events_rs,
                                  host->detector_events_new_anomaly_event_rd, 0);
            rrdset_done(host->detector_events_rs);
        }
    }
}

// The charts of the training queue all training threads share: one instance each, updated by the detection thread.
static RRDSET *queue_stats_rs = nullptr;
static RRDDIM *queue_stats_num_create_new_model_requests_rd = nullptr;
static RRDDIM *queue_stats_num_create_new_model_requests_completed_rd = nullptr;
static RRDDIM *queue_stats_num_add_existing_model_requests_rd = nullptr;
static RRDDIM *queue_stats_num_add_existing_model_requests_completed_rd = nullptr;

static RRDSET *queue_size_rs = nullptr;
static RRDDIM *queue_size_rd = nullptr;

static RRDSET *training_pass_rs = nullptr;
static RRDDIM *training_pass_entries_rd = nullptr;
static RRDDIM *training_pass_key0_entries_rd = nullptr;

void ml_update_training_queue_charts(const ml_queue_stats_t &stats, const ml_queue_size_t &qs) {
    /*
     * queue stats
    */
    {
        if (!queue_stats_rs) {
            queue_stats_rs = ml_chart_create(
                localhost, "netdata", "training_queue_ops", "training_queue_ops",
                NETDATA_ML_CHART_FAMILY, "netdata.ml_queue_ops",
                "Training queue operations", "count",
                NETDATA_ML_MODULE_TRAINING, NETDATA_ML_CHART_PRIO_QUEUE_STATS, RRDSET_TYPE_LINE);

            queue_stats_num_create_new_model_requests_rd =
                rrddim_add(queue_stats_rs, "pushed create model", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            queue_stats_num_create_new_model_requests_completed_rd =
                rrddim_add(queue_stats_rs, "popped create model", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);

            queue_stats_num_add_existing_model_requests_rd =
                rrddim_add(queue_stats_rs, "pushed add model", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);

            queue_stats_num_add_existing_model_requests_completed_rd =
                rrddim_add(queue_stats_rs, "popped add models", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
        }

        rrddim_set_by_pointer(queue_stats_rs,
                              queue_stats_num_create_new_model_requests_rd, stats.total_create_new_model_requests_pushed);
        rrddim_set_by_pointer(queue_stats_rs,
                              queue_stats_num_create_new_model_requests_completed_rd, stats.total_create_new_model_requests_popped);

        rrddim_set_by_pointer(queue_stats_rs,
                              queue_stats_num_add_existing_model_requests_rd, stats.total_add_existing_model_requests_pushed);
        rrddim_set_by_pointer(queue_stats_rs,
                              queue_stats_num_add_existing_model_requests_completed_rd, stats.total_add_existing_model_requests_popped);

        rrdset_done(queue_stats_rs);
    }

    {
        if (!queue_size_rs) {
            queue_size_rs = ml_chart_create(
                localhost, "netdata", "training_queue_size", "training_queue_size",
                NETDATA_ML_CHART_FAMILY, "netdata.ml_queue_size",
                "Training queue size", "count",
                NETDATA_ML_MODULE_TRAINING, NETDATA_ML_CHART_PRIO_QUEUE_STATS, RRDSET_TYPE_LINE);

            queue_size_rd =
                rrddim_add(queue_size_rs, "items", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        collected_number cn = qs.add_exisiting_model + qs.create_new_model;

        rrddim_set_by_pointer(queue_size_rs, queue_size_rd, cn);
        rrdset_done(queue_size_rs);
    }

    /*
     * training pass: entries of the last sorted pass and how many had key 0 (no open page, not a dbengine
     * dimension, or not resolvable);
     * nothing is reported before the first pass is sorted, as there is no last pass yet
    */
    if (stats.passes_sorted) {
        if (!training_pass_rs) {
            training_pass_rs = ml_chart_create(
                localhost, "netdata", "training_queue_pass", "training_queue_pass",
                NETDATA_ML_CHART_FAMILY, "netdata.ml_training_pass",
                "Training pass", "dimensions",
                NETDATA_ML_MODULE_TRAINING, NETDATA_ML_CHART_PRIO_TRAINING_PASS, RRDSET_TYPE_LINE);

            training_pass_entries_rd =
                rrddim_add(training_pass_rs, "entries", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
            training_pass_key0_entries_rd =
                rrddim_add(training_pass_rs, "key-0 entries", NULL, 1, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        rrddim_set_by_pointer(training_pass_rs,
                              training_pass_entries_rd, (collected_number)stats.pass_entries);
        rrddim_set_by_pointer(training_pass_rs,
                              training_pass_key0_entries_rd, (collected_number)stats.pass_key0_entries);

        rrdset_done(training_pass_rs);
    }
}

void ml_update_training_statistics_chart(ml_worker_t *worker, const ml_worker_stats_t &stats) {
    /*
     * training stats
    */
    {
        if (!worker->training_time_stats_rs) {
            char id_buf[1024];
            snprintfz(id_buf, sizeof(id_buf), "training_queue_%zu_time_stats", worker->id);

            worker->training_time_stats_rs = ml_chart_create(
                localhost, "netdata", id_buf, id_buf,
                NETDATA_ML_CHART_FAMILY, "netdata.ml_training_time_stats",
                "Training time stats", "microseconds",
                NETDATA_ML_MODULE_TRAINING, NETDATA_ML_CHART_PRIO_TRAINING_TIME_STATS, RRDSET_TYPE_LINE);

            worker->training_time_stats_allotted_rd =
                rrddim_add(worker->training_time_stats_rs, "allotted", NULL, 1, 1000, RRD_ALGORITHM_INCREMENTAL);
            worker->training_time_stats_consumed_rd =
                rrddim_add(worker->training_time_stats_rs, "consumed", NULL, 1, 1000, RRD_ALGORITHM_INCREMENTAL);
            worker->training_time_stats_remaining_rd =
                rrddim_add(worker->training_time_stats_rs, "remaining", NULL, 1, 1000, RRD_ALGORITHM_INCREMENTAL);
            worker->training_time_stats_pass_resolve_rd =
                rrddim_add(worker->training_time_stats_rs, "pass resolve", NULL, 1, 1000, RRD_ALGORITHM_INCREMENTAL);
            worker->training_time_stats_pass_sort_rd =
                rrddim_add(worker->training_time_stats_rs, "pass sort", NULL, 1, 1000, RRD_ALGORITHM_INCREMENTAL);
        }

        rrddim_set_by_pointer(worker->training_time_stats_rs,
                              worker->training_time_stats_allotted_rd, stats.allotted_ut);
        rrddim_set_by_pointer(worker->training_time_stats_rs,
                              worker->training_time_stats_consumed_rd, stats.consumed_ut);
        rrddim_set_by_pointer(worker->training_time_stats_rs,
                              worker->training_time_stats_remaining_rd, stats.remaining_ut);
        rrddim_set_by_pointer(worker->training_time_stats_rs,
                              worker->training_time_stats_pass_resolve_rd, stats.pass_resolve_ut);
        rrddim_set_by_pointer(worker->training_time_stats_rs,
                              worker->training_time_stats_pass_sort_rd, stats.pass_sort_ut);

        rrdset_done(worker->training_time_stats_rs);
    }

    /*
     * training result stats
    */
    {
        if (!worker->training_results_rs) {
            char id_buf[1024];
            snprintfz(id_buf, sizeof(id_buf), "training_queue_%zu_results", worker->id);

            worker->training_results_rs = ml_chart_create(
                localhost, "netdata", id_buf, id_buf,
                NETDATA_ML_CHART_FAMILY, "netdata.ml_training_results",
                "Training results", "events",
                NETDATA_ML_MODULE_TRAINING, NETDATA_ML_CHART_PRIO_TRAINING_RESULTS, RRDSET_TYPE_LINE);

            worker->training_results_ok_rd =
                rrddim_add(worker->training_results_rs, "ok", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            worker->training_results_invalid_query_time_range_rd =
                rrddim_add(worker->training_results_rs, "invalid-queries", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            worker->training_results_not_enough_collected_values_rd =
                rrddim_add(worker->training_results_rs, "not-enough-values", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            worker->training_results_null_acquired_dimension_rd =
                rrddim_add(worker->training_results_rs, "null-acquired-dimensions", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            worker->training_results_chart_under_replication_rd =
                rrddim_add(worker->training_results_rs, "chart-under-replication", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
        }

        rrddim_set_by_pointer(worker->training_results_rs,
                              worker->training_results_ok_rd, stats.item_result_ok);
        rrddim_set_by_pointer(worker->training_results_rs,
                              worker->training_results_invalid_query_time_range_rd, stats.item_result_invalid_query_time_range);
        rrddim_set_by_pointer(worker->training_results_rs,
                              worker->training_results_not_enough_collected_values_rd, stats.item_result_not_enough_collected_values);
        rrddim_set_by_pointer(worker->training_results_rs,
                              worker->training_results_null_acquired_dimension_rd, stats.item_result_null_acquired_dimension);
        rrddim_set_by_pointer(worker->training_results_rs,
                              worker->training_results_chart_under_replication_rd, stats.item_result_chart_under_replication);

        rrdset_done(worker->training_results_rs);
    }
}

void ml_update_global_statistics_charts(uint64_t models_consulted,
                                        uint64_t models_received,
                                        uint64_t models_sent,
                                        uint64_t models_ignored,
                                        uint64_t models_deserialization_failures,
                                        uint64_t memory_consumption,
                                        uint64_t memory_new,
                                        uint64_t memory_delete,
                                        uint64_t memory_unmatched_free)
{
    if (!Cfg.enable_statistics_charts)
        return;

    {
        static RRDSET *st = NULL;
        static RRDDIM *rd = NULL;

        if (unlikely(!st)) {
            st = rrdset_create_localhost(
                    "netdata" // type
                    , "ml_models_consulted" // id
                    , NULL // name
                    , NETDATA_ML_CHART_FAMILY // family
                    , NULL // context
                    , "KMeans models used for prediction" // title
                    , "models" // units
                    , NETDATA_ML_PLUGIN // plugin
                    , NETDATA_ML_MODULE_DETECTION // module
                    , NETDATA_ML_CHART_PRIO_MACHINE_LEARNING_STATUS // priority
                    , pulse_update_every() // update_every: fed by the pulse thread
                    , RRDSET_TYPE_AREA // chart_type
            );

            rd = rrddim_add(st, "num_models_consulted", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
        }

        rrddim_set_by_pointer(st, rd, (collected_number) models_consulted);

        rrdset_done(st);
    }

    {
        static RRDSET *st = NULL;
        static RRDDIM *rd_received = NULL;
        static RRDDIM *rd_sent = NULL;
        static RRDDIM *rd_ignored = NULL;
        static RRDDIM *rd_deserialization_failures = NULL;

        if (unlikely(!st)) {
            st = rrdset_create_localhost(
                    "netdata" // type
                    , "ml_models_streamed" // id
                    , NULL // name
                    , NETDATA_ML_CHART_FAMILY // family
                    , NULL // context
                    , "KMeans models streamed" // title
                    , "models" // units
                    , NETDATA_ML_PLUGIN // plugin
                    , NETDATA_ML_MODULE_DETECTION // module
                    , NETDATA_ML_CHART_PRIO_MACHINE_LEARNING_STATUS // priority
                    , pulse_update_every() // update_every: fed by the pulse thread
                    , RRDSET_TYPE_LINE // chart_type
            );

            rd_received = rrddim_add(st, "received", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            rd_sent = rrddim_add(st, "sent", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            rd_ignored = rrddim_add(st, "ignored", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            rd_deserialization_failures = rrddim_add(st, "deserialization failures", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
        }

        rrddim_set_by_pointer(st, rd_received, (collected_number) models_received);
        rrddim_set_by_pointer(st, rd_sent, (collected_number) models_sent);
        rrddim_set_by_pointer(st, rd_ignored, (collected_number) models_ignored);
        rrddim_set_by_pointer(st, rd_deserialization_failures, (collected_number) models_deserialization_failures);

        rrdset_done(st);
    }

    {
        static RRDSET *st = NULL;
        static RRDDIM *rd_memory_consumption = NULL;

        if (unlikely(!st)) {
            st = rrdset_create_localhost(
                    "netdata" // type
                    , "ml_memory_used" // id
                    , NULL // name
                    , NETDATA_ML_CHART_FAMILY // family
                    , NULL // context
                    , "ML memory usage" // title
                    , "bytes" // units
                    , NETDATA_ML_PLUGIN // plugin
                    , NETDATA_ML_MODULE_DETECTION // module
                    , NETDATA_ML_CHART_PRIO_MACHINE_LEARNING_STATUS // priority
                    , pulse_update_every() // update_every: fed by the pulse thread
                    , RRDSET_TYPE_LINE // chart_type
            );

            rd_memory_consumption = rrddim_add(st, "used", NULL, 1024, 1, RRD_ALGORITHM_ABSOLUTE);
        }

        rrddim_set_by_pointer(st, rd_memory_consumption, (collected_number) memory_consumption / (1024));
        rrdset_done(st);
    }

    {
        static RRDSET *st = NULL;
        static RRDDIM *rd_memory_new = NULL;
        static RRDDIM *rd_memory_delete = NULL;
        static RRDDIM *rd_memory_unmatched_free = NULL;

        if (unlikely(!st)) {
            st = rrdset_create_localhost(
                    "netdata" // type
                    , "ml_memory_ops" // id
                    , NULL // name
                    , NETDATA_ML_CHART_FAMILY // family
                    , NULL // context
                    , "ML memory operations" // title
                    , "count" // units
                    , NETDATA_ML_PLUGIN // plugin
                    , NETDATA_ML_MODULE_DETECTION // module
                    , NETDATA_ML_CHART_PRIO_MACHINE_LEARNING_STATUS // priority
                    , pulse_update_every() // update_every: fed by the pulse thread
                    , RRDSET_TYPE_LINE // chart_type
            );

            rd_memory_new = rrddim_add(st, "new", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            rd_memory_delete = rrddim_add(st, "delete", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
            rd_memory_unmatched_free = rrddim_add(st, "unmatched_free", NULL, 1, 1, RRD_ALGORITHM_INCREMENTAL);
        }

        rrddim_set_by_pointer(st, rd_memory_new, (collected_number) memory_new);
        rrddim_set_by_pointer(st, rd_memory_delete, (collected_number) memory_delete);
        rrddim_set_by_pointer(st, rd_memory_unmatched_free, (collected_number) memory_unmatched_free);
        rrdset_done(st);
    }
}

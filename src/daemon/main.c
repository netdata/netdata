// SPDX-License-Identifier: GPL-3.0-or-later

#include "common.h"
#include "buildinfo.h"
#include "daemon-shutdown-watcher.h"
#include "status-file.h"
#include "static_threads.h"
#include "web/api/queries/backfill.h"
#include "web/mcp/mcp.h"

#include "database/engine/page_test.h"
#include "database/rrdset-slots.h"
#include <curl/curl.h>

#ifdef OS_WINDOWS
#include "win_system-info.h"
#endif

#ifdef ENABLE_SENTRY
#include "sentry-native/sentry-native.h"
#endif

#if defined(ENV32BIT)
#warning COMPILING 32BIT NETDATA
#endif

bool unittest_running = false;

int libuv_worker_threads = MIN_LIBUV_WORKER_THREADS;
bool ieee754_doubles = false;
time_t netdata_start_time = 0;
struct netdata_static_thread *static_threads;

static void set_nofile_limit(struct rlimit *rl) {
    // get the num files allowed
    if(getrlimit(RLIMIT_NOFILE, rl) != 0) {
        netdata_log_error("getrlimit(RLIMIT_NOFILE) failed");
        return;
    }

    netdata_log_info("resources control: allowed file descriptors: soft = %zu, max = %zu",
                     (size_t) rl->rlim_cur, (size_t) rl->rlim_max);

    // make the soft/hard limits equal
    rl->rlim_cur = rl->rlim_max;
    if (setrlimit(RLIMIT_NOFILE, rl) != 0) {
        netdata_log_error("setrlimit(RLIMIT_NOFILE, { %zu, %zu }) failed", (size_t)rl->rlim_cur, (size_t)rl->rlim_max);
    }

    // sanity check to make sure we have enough file descriptors available to open
    if (getrlimit(RLIMIT_NOFILE, rl) != 0) {
        netdata_log_error("getrlimit(RLIMIT_NOFILE) failed");
        return;
    }

    if (rl->rlim_cur < 1024)
        netdata_log_error("Number of open file descriptors allowed for this process is too low (RLIMIT_NOFILE=%zu)", (size_t)rl->rlim_cur);
}

static void start_static_thread(struct netdata_static_thread *st) {
    if(!st->enabled || st->thread)
        return;

    st->thread = nd_thread_create(st->name, NETDATA_THREAD_OPTION_DEFAULT, st->start_routine, st);
}

static const struct option_def {
    const char val;
    const char *description;
    const char *arg_name;
    const char *default_value;
} option_definitions[] = {
    {'c', "Configuration file to load.", "filename", CONFIG_DIR "/" CONFIG_FILENAME},
    {'D', "Do not fork. Run in the foreground.", NULL, "run in the background"},
    {'d', "Fork. Run in the background.", NULL, "run in the background"},
    {'h', "Display this help message.", NULL, NULL},
    {'P', "File to save a pid while running.", "filename", "do not save pid to a file"},
    {'i', "The IP address to listen to.", "IP", "all IP addresses IPv4 and IPv6"},
    {'p', "API/Web port to use.", "port", "19999"},
    {'s', "Prefix for /proc and /sys (for containers).", "path", "no prefix"},
    {'t', "The internal clock of netdata.", "seconds", "1"},
    {'u', "Run as user.", "username", "netdata"},
    {'v', "Print netdata version and exit.", NULL, NULL},
    {'V', "Print netdata version and exit.", NULL, NULL},
    {'W', "See Advanced options below.", "options", NULL},
};

int help(int exitcode) {
    FILE *stream;
    if(exitcode == 0)
        stream = stdout;
    else
        stream = stderr;

    int num_opts = sizeof(option_definitions) / sizeof(struct option_def);
    int i;
    int max_len_arg = 0;

    // Compute maximum argument length
    for( i = 0; i < num_opts; i++ ) {
        if(option_definitions[i].arg_name) {
            int len_arg = (int)strlen(option_definitions[i].arg_name);
            if(len_arg > max_len_arg) max_len_arg = len_arg;
        }
    }

    if(max_len_arg > 30) max_len_arg = 30;
    if(max_len_arg < 20) max_len_arg = 20;

    fprintf(stream, "%s", "\n"
            " ^\n"
            " |.-.   .-.   .-.   .-.   .  Netdata, full-stack observability               \n"
            " |   '-'   '-'   '-'   '-'   the AI SRE that learns your stack!              \n"
            " +----+-----+-----+-----+-----+-----+-----+-----+-----+-----+-----+-----+--->\n"
            "\n"
            " Copyright 2018-2025 Netdata Inc.\n"
            " Released under GNU General Public License v3 or later.\n"
            "\n"
            " Home Page  : https://netdata.cloud\n"
            " Source Code: https://github.com/netdata/netdata\n"
            " Docs       : https://learn.netdata.cloud\n"
            " Support    : https://github.com/netdata/netdata/issues\n"
            " License    : https://github.com/netdata/netdata/blob/master/LICENSE.md\n"
            "\n"
            " Twitter    : https://twitter.com/netdatahq\n"
            " LinkedIn   : https://linkedin.com/company/netdata-cloud/\n"
            " Facebook   : https://facebook.com/linuxnetdata/\n"
            "\n"
            "\n"
    );

    fprintf(stream, " SYNOPSIS: netdata [options]\n");
    fprintf(stream, "\n");
    fprintf(stream, " Options:\n\n");

    // Output options description.
    for( i = 0; i < num_opts; i++ ) {
        fprintf(stream, "  -%c %-*s  %s", option_definitions[i].val, max_len_arg, option_definitions[i].arg_name ? option_definitions[i].arg_name : "", option_definitions[i].description);
        if(option_definitions[i].default_value) {
            fprintf(stream, "\n   %c %-*s  Default: %s\n", ' ', max_len_arg, "", option_definitions[i].default_value);
        } else {
            fprintf(stream, "\n");
        }
        fprintf(stream, "\n");
    }

    fprintf(stream, "\n Advanced options:\n\n"
            "  -W stacksize=N           Set the stacksize (in bytes).\n\n"
            "  -W unittest              Run internal unittests and exit.\n\n"
            "  -W sqlite-meta-recover   Run recovery on the metadata database and exit.\n\n"
            "  -W sqlite-compact        Reclaim metadata database unused space and exit.\n\n"
            "  -W sqlite-analyze        Run update statistics and exit.\n\n"
            "  -W sqlite-alert-cleanup  Perform maintenance on the alerts table.\n\n"
#ifdef ENABLE_UNITTESTS
            "  -W sqlite-lease-test     Test that a slow SQLite connection does not block unrelated\n"
            "                           SQLite users and that teardown waits for running SQLite\n"
            "                           operations, and exit.\n\n"
#ifdef ENABLE_DBENGINE
            "  -W dbenginetest          Run the full DB engine test (several minutes) and exit.\n\n"
            "  -W createdataset=N       Create a DB engine dataset of N seconds and exit.\n\n"
            "  -W stresstest=A,B,C,D,E,F,G\n"
            "                           Run a DB engine stress test for A seconds,\n"
            "                           with B writers and C readers, with a ramp up\n"
            "                           time of D seconds for writers, a page cache\n"
            "                           size of E MiB, an optional disk space limit\n"
            "                           of F MiB, G libuv workers (default 16) and exit.\n\n"
#endif
            "  -W prd-array-stress      Run PRD_ARRAY refcount stress test and exit.\n\n"
#endif // ENABLE_UNITTESTS
            "  -W set section option value\n"
            "                           set netdata.conf option from the command line.\n\n"
            "  -W buildinfo             Print the version, the configure options,\n"
            "                           a list of optional features, and whether they\n"
            "                           are enabled or not.\n\n"
            "  -W buildinfojson         Print the version, the configure options,\n"
            "                           a list of optional features, and whether they\n"
            "                           are enabled or not, in JSON format.\n\n"
            "  -W cmakecache            Print the cmake cache used for building this agent\n"
            "  -W simple-pattern pattern string\n"
            "                           Check if string matches pattern and exit.\n\n"
#ifdef OS_WINDOWS
            "  -W perflibdump [key] [-perflibfile FILENAME]\n"
            "                           Dump the Windows Performance Counters Registry in JSON.\n"
            "                           Prints to stdout, or to FILENAME when -perflibfile is given.\n\n"
#endif
    );

    fprintf(stream, "\n Signals netdata handles:\n\n"
            "  - HUP                    Close and reopen log files.\n"
            "  - USR2                   Reload health configuration.\n"
            "\n"
    );

    fflush(stream);
    return exitcode;
}

/* Any config setting that can be accessed without a default value i.e. configget(...,...,NULL) *MUST*
   be set in this procedure to be called in all the relevant code paths.
*/

#if defined(FSANITIZE_ADDRESS)
#define LOG_TO_STDERR(...) fprintf(stdout, __VA_ARGS__)
#else
#define LOG_TO_STDERR(...)
#endif

#define delta_startup_time(msg)                                     \
    do {                                                            \
        usec_t now_ut = now_monotonic_usec();                       \
        if(prev_msg) {                                              \
            netdata_log_info("NETDATA STARTUP: in %7llu ms, %s - next: %s", (now_ut - last_ut) / USEC_PER_MS, prev_msg, msg); \
            LOG_TO_STDERR(" > startup: in %7llu ms, %s - next: %s\n", (now_ut - last_ut) / USEC_PER_MS, prev_msg, msg); \
        }                                                           \
        else {                                                      \
            netdata_log_info("NETDATA STARTUP: next: %s", msg);     \
            LOG_TO_STDERR(" > startup: next: %s\n", msg);           \
        }                                                           \
        last_ut = now_ut;                                           \
        prev_msg = msg;                                             \
        daemon_status_file_startup_step("startup(" msg ")");        \
    } while(0)

int buffer_unittest(void);
int url_unittest(void);
int ringbuffer_unittest(void);
int nd_work_queue_unittest(void);
int onewayalloc_unittest(void);
int log_stack_unittest(void);
int clocks_unittest(void);
int gorilla_unittest(void);
int ws_client_unittest(void);
int mqtt_ng_unittest(void);
int aclk_timeout_unittest(void);
int aclk_backoff_unittest(void);
int aclk_otp_unittest(void);
int aclk_http_msg_unittest(void);
int https_client_timeout_unittest(void);
int https_client_chunked_unittest(void);
int mqtt_wss_client_timeout_unittest(void);
int pgc_unittest(void);
int mrg_unittest(unsigned stress_ms);
int pagecache_flush_drop_unittest(void);
int pluginsd_parser_unittest(void);
int pluginsd_vnodes_unittest(void);
int pluginsd_sample_times_unittest(void);
int pluginsd_obsolete_dimension_unittest(void);
int websocket_compression_unittest(void);
int websocket_client_removal_unittest(void);
int web_client_registry_cookie_unittest(void);
int web_client_header_parsing_unittest(void);
int web_client_request_size_unittest(void);
int web_client_forwarded_for_unittest(void);
int web_client_transaction_id_unittest(void);
int web_client_static_redirect_unittest(void);
int web_client_host_selection_unittest(void);
int rrdhost_machine_guid_unittest(void);
void replication_initialize(void);
void bearer_tokens_init(void);
int unittest_stream_compressions(void);
int stream_conf_unittest(void);
int replication_sender_unittest(void);
int stream_sender_commit_unittest(void);
int uuid_unittest(void);
int progress_unittest(void);
int dyncfg_unittest(void);
int nrpc_access_unittest(void);
int nrpc_manifest_unittest(void);
int nrpc_manifest_pacer_unittest(void);
int nrpc_del_unittest(void);
int nrpc_registry_unittest(void);
int pluginsd_functions_unittest(void);
int nrpc_catalog_unittest(void);
int mcp_execute_function_access_unittest(void);
int mcp_jsonrpc_batch_unittest(void);
int mcp_execute_function_payload_unittest(void);
int eval_unittest(void);
int duration_unittest(void);
int statistical_unittest(void);
int health_config_unittest(void);
int utf8_sanitizer_unittest(void);
int yaml_unittest(void);
int json_c_parser_unittest(void);
int stream_path_json_unittest(void);
#ifdef OS_WINDOWS
int perflib_storage_unittest(void);
int perflib_processor_unittest(void);
int perflib_msmq_unittest(void);
int perflib_object_scope_unittest(void);
int perflib_rrd_unittest(void);
#endif
int query_plan_unittest(void);
int api_v1_allmetrics_json_unittest(void);
int rrdr2csv_unittest(void);
int exporting_json_connector_unittest(void);
int exporting_graphite_unittest(void);
int exporting_opentsdb_http_unittest(void);
int exporting_opentsdb_telnet_unittest(void);
int exporting_simple_connector_init_unittest(void);
#ifdef ENABLE_PROMETHEUS_REMOTE_WRITE
int exporting_prometheus_remote_write_unittest(void);
#endif
#ifdef ENABLE_ML
int ml_unittest(void);
#endif
bool netdata_random_session_id_generate(void);

#ifdef OS_WINDOWS
int windows_perflib_dump(const char *key, const char *filename);
#endif

#ifdef ENABLE_UNITTESTS
int unittest_prepare_rrd(const char **user) {
    netdata_conf_section_global_run_as_user(user);
    netdata_conf_section_global();
    nd_profile.update_every = 1;
    default_rrd_memory_mode = RRD_DB_MODE_RAM;
    health_plugin_disable();
    nd_profile.storage_tiers = 1;
    registry_init();
    if(rrd_init("unittest", NULL, true)) {
        fprintf(stderr, "rrd_init failed for unittest\n");
        return 1;
    }
    stream_send.enabled = false;

    return 0;
}

// Library bring-up every `-W` option that creates an RRDHOST needs. Without the
// rrdlabels ARAL, the first rrdlabels_create() inside rrdhost_create() crashes.
static int unittest_libs_init(void) {
    unittest_running = true;

    if(sqlite_library_init())
        return 1;
    rrdlabels_aral_init(false);

    return 0;
}

static void unittest_libs_shutdown(void) {
    sqlite_close_databases();
    sqlite_library_shutdown();
    rrdlabels_aral_destroy(false);
}

// how long each concurrency stress test runs: short in `-W unittest`, long in its own `-W <name>`
#define UNITTEST_STRESS_MS 500
#define UNITTEST_STRESS_LONG_MS 5000

// Standalone `-W <name>` unittest driver: bring up sqlite + RRD, run one test,
// tear everything down, and return the test's exit code.
static int unittest_run_with_rrd(int (*test_fn)(void)) {
    if(unittest_libs_init())
        return 1;

    const char *user = NULL;
    int rc = unittest_prepare_rrd(&user);
    if(!rc)
        rc = test_fn();

    unittest_libs_shutdown();
    return rc;
}

#ifdef ENABLE_ML
// -1 for all the cases, or the number of one
static int ml_node_removal_case = -1;
static int ml_node_removal_unittest_run(void) {
    return ml_node_removal_unittest(ml_node_removal_case);
}
#endif

static int health_config_unittest_with_dyncfg(void) {
    nrpc_inflight_calls_create();
    dyncfg_init(false);
    int rc = health_config_unittest();
    dyncfg_shutdown();
    return rc;
}
#endif // ENABLE_UNITTESTS

static void fatal_status_file_save(void) {
    daemon_status_file_update_status(DAEMON_STATUS_NONE);
    exit(1);
}


int netdata_main(int argc, char **argv) {
    libjudy_malloc_init();
    string_init();
    nd_log_initialize_mutexes();

    // Register the daemon's per-thread cleanup callback. Each subsystem
    // should own the registration of its own cleanups; this one lives in
    // the daemon because service_exits is a daemon-layer concern. The
    // rest are currently registered together in rrd_init() and should be
    // moved to their respective subsystems in a follow-up.
    nd_thread_register_cleanup(service_exits);

    netdata_start_time = now_realtime_sec();
    usec_t started_ut = now_monotonic_usec();
    usec_t last_ut = started_ut;
    const char *prev_msg = NULL;

    int i;
    int config_loaded = 0;
    bool close_open_fds = true; (void)close_open_fds;
    const char *user = NULL;

#ifdef OS_WINDOWS
    int dont_fork = 1;
#else
    int dont_fork = 0;
#endif

    static_threads = static_threads_get();

    netdata_ready_store(false);
    // set the name for logging
    program_name = "netdata";

    curl_global_init(CURL_GLOBAL_ALL);

    // parse options
    {
        int num_opts = sizeof(option_definitions) / sizeof(struct option_def);
        char optstring[(sizeof(option_definitions) / sizeof(option_definitions[0]) * 2) + 1];

        int string_i = 0;
        for( i = 0; i < num_opts; i++ ) {
            optstring[string_i] = option_definitions[i].val;
            string_i++;
            if(option_definitions[i].arg_name) {
                optstring[string_i] = ':';
                string_i++;
            }
        }
        // terminate optstring
        optstring[string_i] ='\0';
        optstring[(num_opts *2)] ='\0';

        int opt;
        while( (opt = getopt(argc, argv, optstring)) != -1 ) {
            switch(opt) {
                case 'c':
                    if(!netdata_conf_load(optarg, 1, &user)) {
                        netdata_log_error("Cannot load configuration file %s.", optarg);
                        return 1;
                    }
                    else {
                        cloud_conf_load(1);
                        config_loaded = 1;
                    }
                    break;
                case 'D':
                    dont_fork = 1;
                    break;
                case 'd':
                    dont_fork = 0;
                    break;
                case 'h':
                    return help(0);
                case 'i':
                    inicfg_set(&netdata_config, CONFIG_SECTION_WEB, "bind to", optarg);
                    break;
                case 'P':
                    pidfile = strdupz(optarg);
                    break;
                case 'p':
                    inicfg_set(&netdata_config, CONFIG_SECTION_GLOBAL, "default port", optarg);
                    break;
                case 's':
                    inicfg_set(&netdata_config, CONFIG_SECTION_GLOBAL, "host access prefix", optarg);
                    break;
                case 't':
                    inicfg_set(&netdata_config, CONFIG_SECTION_GLOBAL, "update every", optarg);
                    break;
                case 'u':
                    inicfg_set(&netdata_config, CONFIG_SECTION_GLOBAL, "run as user", optarg);
                    break;
                case 'v':
                case 'V':
                    printf("%s %s\n", program_name, NETDATA_VERSION);
                    return 0;
                case 'W':
                    {
                        char* stacksize_string = "stacksize=";
#if defined(ENABLE_DBENGINE) && defined(ENABLE_UNITTESTS)
                        char* createdataset_string = "createdataset=";
                        char* stresstest_string = "stresstest=";

                        if(strcmp(optarg, "pgd-tests") == 0) {
                            return pgd_test(argc, argv);
                        }
#endif

                        if(strcmp(optarg, "sqlite-meta-recover") == 0) {
                            return sql_init_meta_database(DB_CHECK_RECOVER, 0) ? 1 : 0;
                        }

                        if(strcmp(optarg, "sqlite-compact") == 0) {
                            sql_init_meta_database(DB_CHECK_RECLAIM_SPACE, 0);
                            return 0;
                        }

                        if(strcmp(optarg, "sqlite-analyze") == 0) {
                            sql_init_meta_database(DB_CHECK_ANALYZE, 0);
                            return 0;
                        }

                        if(strcmp(optarg, "sqlite-alert-cleanup") == 0) {
                            sql_alert_cleanup(true);
                            return 0;
                        }

#ifdef ENABLE_UNITTESTS
                        if(strcmp(optarg, "jsonctest") == 0) {
                            unittest_running = true;
                            if (json_c_parser_unittest()) return 1;
                            if (stream_path_json_unittest())
                                return 1;
                            fprintf(stderr, "\n\nJSON-C PARSER TESTS PASSED\n\n");
                            return 0;
                        }

                        if(strcmp(optarg, "yamltest") == 0) {
                            unittest_running = true;
                            if (yaml_unittest()) return 1;
                            fprintf(stderr, "\n\nYAML TESTS PASSED\n\n");
                            return 0;
                        }

#ifdef ENABLE_ML
                        if(strcmp(optarg, "mllifecycletest") == 0)
                            return unittest_run_with_rrd(ml_lifecycle_unittest);

                        // mlnoderemovaltest=N runs only case N: a sanitizer ends the process at the first error
                        if(strncmp(optarg, "mlnoderemovaltest", 17) == 0) {
                            if(optarg[17] == '=')
                                ml_node_removal_case = str2i(&optarg[18]);
                            return unittest_run_with_rrd(ml_node_removal_unittest_run);
                        }
#endif

                        if(strcmp(optarg, "mltest") == 0) {
#ifdef ENABLE_ML
                            unittest_running = true;
                            if (ml_unittest()) return 1;
                            fprintf(stderr, "\n\nML TESTS PASSED\n\n");
                            return 0;
#else
                            fprintf(stderr, "ML support is disabled in this build.\n");
                            return 1;
#endif
                        }

                        if(strcmp(optarg, "unittest") == 0) {
                            unittest_running = true;

                            // set defaults for dbegnine unittest
                            inicfg_set(&netdata_config, CONFIG_SECTION_DB, "dbengine page type", "gorilla");
#ifdef ENABLE_DBENGINE
                            default_rrdeng_disk_quota_mb = default_multidb_disk_quota_mb = 256;
#endif

                            if (sqlite_library_init())
                                return 1;
                            rrdlabels_aral_init(false);

                            // first: its drain joins every exited thread, so run it before other tests start threads
                            if (threads_unittest()) return 1;
                            if (os_system_memory_unittest()) return 1;
                            if (mallocz_out_of_memory_unittest()) return 1;
                            if (pluginsd_parser_unittest()) return 1;
                            if (websocket_compression_unittest()) return 1;
                            if (websocket_client_removal_unittest()) return 1;
                            if (web_client_registry_cookie_unittest()) return 1;
                            if (web_client_header_parsing_unittest()) return 1;
                            if (web_client_request_size_unittest()) return 1;
                            if (web_client_forwarded_for_unittest()) return 1;
                            if (web_client_transaction_id_unittest()) return 1;
                            if (web_client_static_redirect_unittest()) return 1;
                            if (rrdhost_machine_guid_unittest()) return 1;
                            if (stream_conf_unittest()) return 1;
                            if (replication_sender_unittest()) return 1;
                            if (stream_sender_commit_unittest()) return 1;
                            if (unit_test_static_threads()) return 1;
                            if (unit_test_buffer()) return 1;
                            if (unit_test_str2ld()) return 1;
                            if (buffer_unittest()) return 1;
                            if (simple_pattern_unittest()) return 1;
                            if (url_unittest()) return 1;
                            if (command_argument_sanitization_tests()) return 1;
                            if (api_v1_allmetrics_json_unittest()) return 1;
                            if (rrdr2csv_unittest()) return 1;
                            if (exporting_json_connector_unittest()) return 1;
                            if (exporting_graphite_unittest()) return 1;
                            if (exporting_opentsdb_http_unittest()) return 1;
                            if (exporting_opentsdb_telnet_unittest()) return 1;
                            if (exporting_simple_connector_init_unittest()) return 1;
#ifdef ENABLE_PROMETHEUS_REMOTE_WRITE
                            if (exporting_prometheus_remote_write_unittest()) return 1;
#endif
                            if (ringbuffer_unittest()) return 1;
                            if (nd_work_queue_unittest()) return 1;
                            if (onewayalloc_unittest()) return 1;
                            if (timezone_windows_mapping_unittest()) return 1;
                            if (log_stack_unittest()) return 1;
                            if (clocks_unittest()) return 1;
                            if (gorilla_unittest()) return 1;
                            if (ws_client_unittest()) return 1;
                            if (mqtt_ng_unittest()) return 1;
                            if (aclk_http_msg_unittest()) return 1;
                            // summed, not short-circuited: this is the path CI runs, so one
                            // failing suite must not hide the others
                            if (aclk_timeout_unittest() + aclk_backoff_unittest() + aclk_otp_unittest() +
                                https_client_timeout_unittest() + https_client_chunked_unittest() +
                                mqtt_wss_client_timeout_unittest()) return 1;
#ifdef OS_WINDOWS
                            if (command_pipe_security_unittest()) return 1;
                            if (os_windows_path_translation_unittest()) return 1;
                            if (unit_test_windows_os_version()) return 1;
                            if (unit_test_windows_virt_normalize()) return 1;
                            if (unit_test_windows_virt_resolution()) return 1;
                            if (unit_test_windows_container()) return 1;
                            if (perflib_storage_unittest()) return 1;
                            if (perflib_processor_unittest()) return 1;
                            if (perflib_msmq_unittest()) return 1;
                            if (perflib_object_scope_unittest()) return 1;
#endif

                            // No call to load the config file on this code-path
                            if (unittest_prepare_rrd(&user)) return 1;
                            if (web_client_host_selection_unittest()) return 1;
#ifdef OS_WINDOWS
                            if (perflib_rrd_unittest()) return 1;
#endif
                            if (run_all_mockup_tests()) return 1;
                            if (unit_test_storage()) return 1;
#ifdef ENABLE_DBENGINE
                            if (test_dbengine()) return 1;
#endif
                            if (test_sqlite()) return 1;
                            if (string_unittest(10000, UNITTEST_STRESS_MS)) return 1;
                            if (dictionary_unittest(10000, UNITTEST_STRESS_MS)) return 1;
                            if (aral_unittest(10000)) return 1;
                            if (judy_unittest()) return 1;
                            if (rrdlabels_unittest()) return 1;
                            if (rrdhost_labels_unittest()) return 1;
                            if (rrdhost_system_info_unittest()) return 1;
                            if (build_info_system_info_unittest()) return 1;
                            if (ctx_unittest()) return 1;
                            if (query_plan_unittest()) return 1;
                            if (query_scope_unittest()) return 1;
                            if (uuid_unittest()) return 1;
                            if (os_socket_egress_interface_unittest()) return 1;
                            if (dyncfg_unittest()) return 1;
                            if (nrpc_access_unittest()) return 1;
                            if (nrpc_manifest_unittest()) return 1;
                            if (nrpc_manifest_pacer_unittest()) return 1;
                            if (nrpc_del_unittest()) return 1;
                            if (nrpc_registry_unittest()) return 1;
                            if (pluginsd_functions_unittest()) return 1;
                            if (pluginsd_vnodes_unittest()) return 1;
#ifdef ENABLE_ML
                            if (ml_lifecycle_unittest()) return 1;
                            if (ml_node_removal_unittest(-1)) return 1;
#endif
                            if (aclk_node_id_unittest()) return 1;
                            if (pluginsd_sample_times_unittest()) return 1;
                            if (pluginsd_obsolete_dimension_unittest()) return 1;
                            if (pluginsd_ipmi_unittest()) return 1;
                            if (nrpc_catalog_unittest()) return 1;
                            if (mcp_execute_function_access_unittest()) return 1;
                            if (mcp_jsonrpc_batch_unittest()) return 1;
                            if (mcp_execute_function_payload_unittest()) return 1;
                            if (eval_unittest()) return 1;
                            if (duration_unittest()) return 1;
                            if (statistical_unittest()) return 1;
                            if (utf8_sanitizer_unittest()) return 1;
                            if (health_config_unittest()) return 1;
                            if (yaml_unittest()) return 1;
                            if (json_c_parser_unittest()) return 1;
                            if (stream_path_json_unittest())
                                return 1;
                            if (unittest_waiting_queue(UNITTEST_STRESS_MS)) return 1;
                            if (rw_spinlock_unittest()) return 1;
                            if (uuidmap_unittest(UNITTEST_STRESS_MS)) return 1;
#ifdef ENABLE_DBENGINE
                            if (mrg_unittest(UNITTEST_STRESS_MS)) return 1;
                            if (pagecache_flush_drop_unittest()) return 1;
#endif
                            if (paths_unittest()) return 1;
#ifdef HAVE_STACKTRACE
                            if (stacktrace_unittest()) return 1;
#endif
                            if (test_cmd_pool_fifo()) return 1;
#ifdef OS_WINDOWS
                            if (perflibnamestest_main()) return 1;
                            if (cached_sid_username_unittest()) return 1;
                            if (netdata_registry_unittest()) return 1;
#endif
                            // MUST stay last: it runs the real sqlite_close_databases() and
                            // sqlite_library_shutdown(), after which no SQLite work is admitted
                            if (sqlite_lease_teardown_unittest()) return 1;
                            rrdlabels_aral_destroy(false);
                            fprintf(stderr, "\n\nALL TESTS PASSED\n\n");
                            return 0;
                        }
                        else if(strcmp(optarg, "escapetest") == 0) {
                            return command_argument_sanitization_tests();
                        }
                        else if(strcmp(optarg, "alertqueuetest") == 0) {
                            unittest_running = true;
                            return alert_queue_unittest();
                        }
                        else if(strcmp(optarg, "queryscopetest") == 0) {
                            unittest_running = true;
                            return query_scope_unittest();
                        }
                        else if(strcmp(optarg, "dicttest") == 0) {
                            unittest_running = true;
                            return dictionary_unittest(10000, UNITTEST_STRESS_LONG_MS);
                        }
                        else if(strcmp(optarg, "dicttest-benchmark") == 0) {
                            unittest_running = true;
                            return dictionary_unittest_benchmark();
                        }
                        else if(strcmp(optarg, "araltest") == 0) {
                            unittest_running = true;
                            return aral_unittest(10000);
                        }
                        else if(strcmp(optarg, "judytest") == 0) {
                            unittest_running = true;
                            return judy_unittest();
                        }
                        else if(strcmp(optarg, "aralconcurrency") == 0) {
                            unittest_running = true;
#ifdef NETDATA_INTERNAL_CHECKS
                            return aral_unittest_concurrency();
#else
                            fprintf(stderr, "aralconcurrency requires NETDATA_INTERNAL_CHECKS\n");
                            return 1;
#endif
                        }
                        else if(strcmp(optarg, "waitqtest") == 0) {
                            unittest_running = true;
                            return unittest_waiting_queue(UNITTEST_STRESS_LONG_MS);
                        }
                        else if(strcmp(optarg, "uuidmaptest") == 0) {
                            unittest_running = true;
                            return uuidmap_unittest(UNITTEST_STRESS_LONG_MS);
                        }
                        else if(strcmp(optarg, "threadstest") == 0) {
                            unittest_running = true;
                            return threads_unittest();
                        }
                        else if(strcmp(optarg, "lockstest") == 0) {
                            unittest_running = true;
                            return locks_stress_test();
                        }
                        else if(strcmp(optarg, "rwlockstest") == 0) {
                            unittest_running = true;
                            return rwlocks_stress_test();
                        }
                        else if(strcmp(optarg, "rwspinlocktest") == 0) {
                            unittest_running = true;
                            return rw_spinlock_unittest();
                        }
                        else if(strcmp(optarg, "prd-array-stress") == 0) {
                            unittest_running = true;
                            return prd_array_stress_test();
                        }
                        else if(strcmp(optarg, "logfwtest") == 0)  {
                            unittest_running = true;
                            return log_forwarder_unittest();
                        }
                        else if(strcmp(optarg, "replicationsendertest") == 0)  {
                            unittest_running = true;
                            return replication_sender_unittest();
                        }
                        else if(strcmp(optarg, "stringtest") == 0)  {
                            unittest_running = true;
                            return string_unittest(10000, UNITTEST_STRESS_LONG_MS);
                        }
                        else if(strcmp(optarg, "rrdlabelstest") == 0) {
                            unittest_running = true;
                            rrdlabels_aral_init(true);
                            int rc = rrdlabels_unittest();
                            rrdlabels_aral_destroy(true);
                            return rc;
                        }
                        else if(strcmp(optarg, "systeminfotest") == 0) {
                            unittest_running = true;
                            rrdlabels_aral_init(true);
                            int rc = rrdhost_system_info_unittest();
                            rc += build_info_system_info_unittest();
                            rrdlabels_aral_destroy(true);
                            return rc;
                        }
                        else if(strcmp(optarg, "rrdhostlabelstest") == 0) {
                            unittest_running = true;
                            rrdlabels_aral_init(true);
                            int rc = rrdhost_labels_unittest();
                            rrdlabels_aral_destroy(true);
                            return rc;
                        }
                        else if(strcmp(optarg, "buffertest") == 0) {
                            unittest_running = true;
                            return buffer_unittest();
                        }
                        else if(strcmp(optarg, "simplepatterntest") == 0) {
                            unittest_running = true;
                            return simple_pattern_unittest();
                        }
                        else if(strcmp(optarg, "ringbuffertest") == 0) {
                            unittest_running = true;
                            return ringbuffer_unittest();
                        }
                        else if(strcmp(optarg, "workqueuetest") == 0) {
                            unittest_running = true;
                            return nd_work_queue_unittest();
                        }
                        else if(strcmp(optarg, "owatest") == 0) {
                            unittest_running = true;
                            return onewayalloc_unittest();
                        }
                        else if(strcmp(optarg, "timezonemaptest") == 0) {
                            unittest_running = true;
                            return timezone_windows_mapping_unittest();
                        }
                        else if(strcmp(optarg, "wsclienttest") == 0) {
                            unittest_running = true;
                            return ws_client_unittest();
                        }
                        else if(strcmp(optarg, "mqttngtest") == 0) {
                            unittest_running = true;
                            return mqtt_ng_unittest();
                        }
                        else if(strcmp(optarg, "aclkhttpmsgtest") == 0) {
                            unittest_running = true;
                            return aclk_http_msg_unittest() ? 1 : 0;
                        }
                        else if(strcmp(optarg, "aclkchunkedtest") == 0) {
                            unittest_running = true;
                            return https_client_chunked_unittest() ? 1 : 0;
                        }
                        else if(strcmp(optarg, "aclktimeouttest") == 0) {
                            unittest_running = true;
                            // run all three and report the total, so one failure does not
                            // hide the others
                            int errors = aclk_timeout_unittest();
                            errors += https_client_timeout_unittest();
                            errors += mqtt_wss_client_timeout_unittest();
                            return errors ? 1 : 0;
                        }
                        else if(strcmp(optarg, "aclkbackofftest") == 0) {
                            unittest_running = true;
                            return aclk_backoff_unittest() ? 1 : 0;
                        }
                        else if(strcmp(optarg, "aclkotptest") == 0) {
                            unittest_running = true;
                            return aclk_otp_unittest() ? 1 : 0;
                        }
                        else if(strcmp(optarg, "test_cmd_pool_fifo") == 0) {
                            unittest_running = true;
                            return test_cmd_pool_fifo();
                        }
                        else if(strcmp(optarg, "uuidtest") == 0) {
                            unittest_running = true;
                            return uuid_unittest();
                        }
                        else if(strcmp(optarg, "aclknodeidtest") == 0)
                            return unittest_run_with_rrd(aclk_node_id_unittest);
                        else if(strcmp(optarg, "pluginsd-vnodes") == 0)
                            return unittest_run_with_rrd(pluginsd_vnodes_unittest);
                        else if(strcmp(optarg, "pluginsd-sample-times") == 0)
                            return unittest_run_with_rrd(pluginsd_sample_times_unittest);
                        else if(strcmp(optarg, "pluginsd-obsolete-dimension") == 0)
                            return unittest_run_with_rrd(pluginsd_obsolete_dimension_unittest);
                        else if(strcmp(optarg, "pluginsd-ipmi") == 0) {
                            unittest_running = true;
                            return pluginsd_ipmi_unittest();
                        }
                        else if(strcmp(optarg, "sqlite-lease-test") == 0) {
                            unittest_running = true;
                            // the same SQLite setup as -W unittest; the teardown test runs the real teardown,
                            // so it goes last, in this process only
                            if (sqlite_library_init())
                                return 1;
                            int errors = sqlite_lease_unittest();
                            errors += sqlite_lease_teardown_unittest();
                            return errors ? 1 : 0;
                        }
#ifdef HAVE_STACKTRACE
                        else if(strcmp(optarg, "stacktracetest") == 0) {
                            unittest_running = true;
                            return stacktrace_unittest();
                        }
#endif
#ifdef OS_WINDOWS
                        else if(strcmp(optarg, "perflibnamestest") == 0) {
                            unittest_running = true;
                            return perflibnamestest_main();
                        }
                        else if(strcmp(optarg, "sidcachetest") == 0) {
                            unittest_running = true;
                            return cached_sid_username_unittest();
                        }
                        else if(strcmp(optarg, "registrytest") == 0) {
                            unittest_running = true;
                            return netdata_registry_unittest();
                        }
                        else if(strcmp(optarg, "perflibrrdtest") == 0)
                            return unittest_run_with_rrd(perflib_rrd_unittest);
#endif
                        else if(strcmp(optarg, "utf8sanitizertest") == 0) {
                            unittest_running = true;
                            return utf8_sanitizer_unittest();
                        }
                        else if(strcmp(optarg, "queryplantest") == 0) {
                            unittest_running = true;
                            return query_plan_unittest();
                        }
                        else if(strcmp(optarg, "streamsendercommittest") == 0) {
                            unittest_running = true;
                            return stream_sender_commit_unittest();
                        }
#ifdef ENABLE_DBENGINE
                        else if(strcmp(optarg, "dbenginetest") == 0) {
                            inicfg_set(&netdata_config, CONFIG_SECTION_DB, "dbengine page type", "gorilla");
                            return unittest_run_with_rrd(test_dbengine_full);
                        }
                        else if(strcmp(optarg, "mctest") == 0) {
                            unittest_running = true;
                            return mc_unittest();
                        }
                        else if(strcmp(optarg, "ctxtest") == 0) {
                            unittest_running = true;
                            rrdlabels_aral_init(true);
                            return ctx_unittest();
                        }
                        else if(strcmp(optarg, "metatest") == 0) {
                            unittest_running = true;
                            return metadata_unittest();
                        }
                        else if(strcmp(optarg, "pgctest") == 0) {
                            unittest_running = true;
                            return pgc_unittest();
                        }
                        else if(strcmp(optarg, "mrgtest") == 0) {
                            unittest_running = true;
                            return mrg_unittest(UNITTEST_STRESS_LONG_MS);
                        }
                        else if(strcmp(optarg, "dbengineplatformtest") == 0) {
                            unittest_running = true;
                            if (sqlite_library_init())
                                return 1;
                            rrdlabels_aral_init(false);

                            int rc = unittest_prepare_rrd(&user);
                            if (!rc)
                                rc = dbengine_platform_unittest();

                            sqlite_close_databases();
                            sqlite_library_shutdown();
                            rrdlabels_aral_destroy(false);
                            return rc;
                        }
                        else if(strcmp(optarg, "pagecachetest") == 0) {
                            unittest_running = true;
                            return pagecache_flush_drop_unittest();
                        }
                        else if(strcmp(optarg, "mrgretentionbench") == 0) {
                            unittest_running = true;
                            return mrg_retention_benchmark();
                        }
                        else if(strcmp(optarg, "parsertest") == 0) {
                            unittest_running = true;
                            return pluginsd_parser_unittest();
                        }
                        else if(strcmp(optarg, "websockettest") == 0) {
                            unittest_running = true;
                            if (websocket_compression_unittest()) return 1;
                            return websocket_client_removal_unittest();
                        }
                        else if(strcmp(optarg, "stream_compressions_test") == 0) {
                            unittest_running = true;
                            return unittest_stream_compressions();
                        }
                        else if(strcmp(optarg, "progresstest") == 0) {
                            unittest_running = true;
                            return progress_unittest();
                        }
                        else if(strcmp(optarg, "evaltest") == 0) {
                            unittest_running = true;
                            return eval_unittest();
                        }
                        else if(strcmp(optarg, "durationtest") == 0) {
                            unittest_running = true;
                            return duration_unittest();
                        }
                        else if(strcmp(optarg, "healthconfigtest") == 0)
                            return unittest_run_with_rrd(health_config_unittest_with_dyncfg);
                        else if(strcmp(optarg, "dyncfgtest") == 0)
                            return unittest_run_with_rrd(dyncfg_unittest);
                        else if(strcmp(optarg, "functionsaccesstest") == 0)
                            return unittest_run_with_rrd(nrpc_access_unittest);
                        else if(strcmp(optarg, "functionsmanifesttest") == 0)
                            return unittest_run_with_rrd(nrpc_manifest_unittest);
                        else if(strcmp(optarg, "functionsmanifestpacertest") == 0)
                            return unittest_run_with_rrd(nrpc_manifest_pacer_unittest);
                        else if(strcmp(optarg, "functionsdeltest") == 0)
                            return unittest_run_with_rrd(nrpc_del_unittest);
                        else if(strcmp(optarg, "functionsregistrytest") == 0)
                            return unittest_run_with_rrd(nrpc_registry_unittest);
                        else if(strcmp(optarg, "functionstransporttest") == 0)
                            return unittest_run_with_rrd(pluginsd_functions_unittest);
                        else if(strcmp(optarg, "functionsemitterstest") == 0)
                            return unittest_run_with_rrd(nrpc_catalog_unittest);
                        else if(strcmp(optarg, "mcpfunctionaccesstest") == 0)
                            return unittest_run_with_rrd(mcp_execute_function_access_unittest);
                        else if(strcmp(optarg, "mcpfunctionpayloadtest") == 0)
                            return unittest_run_with_rrd(mcp_execute_function_payload_unittest);
                        else if(strncmp(optarg, createdataset_string, strlen(createdataset_string)) == 0) {
                            optarg += strlen(createdataset_string);
                            unsigned history_seconds = strtoul(optarg, NULL, 0);

                            if(unittest_libs_init())
                                return 1;

                            int rc = unittest_prepare_rrd(&user);
                            if(!rc)
                                generate_dbengine_dataset(history_seconds);

                            unittest_libs_shutdown();
                            return rc;
                        }
                        else if(strncmp(optarg, stresstest_string, strlen(stresstest_string)) == 0) {
                            char *endptr;
                            unsigned test_duration_sec = 0, dset_charts = 0, query_threads = 0, ramp_up_seconds = 0,
                            page_cache_mb = 0, disk_space_mb = 0, workers = 16;

                            optarg += strlen(stresstest_string);
                            test_duration_sec = (unsigned)strtoul(optarg, &endptr, 0);
                            if (',' == *endptr)
                                dset_charts = (unsigned)strtoul(endptr + 1, &endptr, 0);
                            if (',' == *endptr)
                                query_threads = (unsigned)strtoul(endptr + 1, &endptr, 0);
                            if (',' == *endptr)
                                ramp_up_seconds = (unsigned)strtoul(endptr + 1, &endptr, 0);
                            if (',' == *endptr)
                                page_cache_mb = (unsigned)strtoul(endptr + 1, &endptr, 0);
                            if (',' == *endptr)
                                disk_space_mb = (unsigned)strtoul(endptr + 1, &endptr, 0);
                            if (',' == *endptr)
                                workers = (unsigned)strtoul(endptr + 1, &endptr, 0);

                            if (workers > 1024)
                                workers = 1024;

                            char workers_str[16];
                            snprintf(workers_str, 15, "%u", workers);
                            setenv("UV_THREADPOOL_SIZE", workers_str, 1);

                            if(unittest_libs_init())
                                return 1;

                            int rc = unittest_prepare_rrd(&user);
                            if(!rc)
                                dbengine_stress_test(test_duration_sec, dset_charts, query_threads, ramp_up_seconds,
                                                     page_cache_mb, disk_space_mb);

                            unittest_libs_shutdown();
                            return rc;
                        }
#endif
                        else if(strcmp(optarg, "mcpbatchtest") == 0)
                            return mcp_jsonrpc_batch_unittest();
                        else
#else
                        if(strcmp(optarg, "unittest") == 0) {
                            fprintf(stderr, "The unit tests are not available, this agent was built with ENABLE_UNITTESTS turned off.\n");
                            return 1;
                        }
                        else
#endif // ENABLE_UNITTESTS
                        if(strcmp(optarg, "simple-pattern") == 0) {
                            if(optind + 2 > argc) {
                                fprintf(stderr, "%s", "\nUSAGE: -W simple-pattern 'pattern' 'string'\n\n"
                                        " Checks if 'pattern' matches the given 'string'.\n"
                                        " - 'pattern' can be one or more space separated words.\n"
                                        " - each 'word' can contain one or more asterisks.\n"
                                        " - words starting with '!' give negative matches.\n"
                                        " - words are processed left to right\n"
                                        "\n"
                                        "Examples:\n"
                                        "\n"
                                        " > match all veth interfaces, except veth0:\n"
                                        "\n"
                                        "   -W simple-pattern '!veth0 veth*' 'veth12'\n"
                                        "\n"
                                        "\n"
                                        " > match all *.ext files directly in /path/:\n"
                                        "   (this will not match *.ext files in a subdir of /path/)\n"
                                        "\n"
                                        "   -W simple-pattern '!/path/*/*.ext /path/*.ext' '/path/test.ext'\n"
                                        "\n"
                                );
                                return 1;
                            }

                            const char *haystack = argv[optind];
                            const char *needle = argv[optind + 1];
                            size_t len = strlen(needle) + 1;
                            CLEAN_CHAR_P *wildcarded = mallocz(len);

                            SIMPLE_PATTERN *p = simple_pattern_create(haystack, NULL, SIMPLE_PATTERN_EXACT, true);
                            SIMPLE_PATTERN_RESULT ret = simple_pattern_matches_extract(p, needle, wildcarded, len);
                            simple_pattern_free(p);

                            if(ret == SP_MATCHED_POSITIVE) {
                                fprintf(stdout, "RESULT: POSITIVE MATCHED - pattern '%s' matches '%s', wildcarded '%s'\n", haystack, needle, wildcarded);
                                return 0;
                            }
                            else if(ret == SP_MATCHED_NEGATIVE) {
                                fprintf(stdout, "RESULT: NEGATIVE MATCHED - pattern '%s' matches '%s', wildcarded '%s'\n", haystack, needle, wildcarded);
                                return 0;
                            }
                            else {
                                fprintf(stdout, "RESULT: NOT MATCHED - pattern '%s' does not match '%s', wildcarded '%s'\n", haystack, needle, wildcarded);
                                return 1;
                            }
                        }
#ifdef OS_WINDOWS
                        else if(strcmp(optarg, "perflibdump") == 0) {
                            // -W perflibdump [key] [-perflibfile FILENAME]
                            // without -perflibfile the dump goes to stdout
                            const char *key = NULL;
                            const char *filename = NULL;
                            for(int a = optind; a < argc; a++) {
                                if(strcmp(argv[a], "-perflibfile") == 0) {
                                    if(a + 1 >= argc) {
                                        fprintf(stderr, "Option -perflibfile requires a filename argument.\n");
                                        return 1;
                                    }
                                    filename = argv[++a];
                                }
                                else
                                    key = argv[a];
                            }
                            return windows_perflib_dump(key, filename);
                        }
#endif
                        else if(strncmp(optarg, stacksize_string, strlen(stacksize_string)) == 0) {
                            optarg += strlen(stacksize_string);
                            inicfg_set(&netdata_config, CONFIG_SECTION_GLOBAL, "pthread stack size", optarg);
                        }
                        else if(strcmp(optarg, "set") == 0) {
                            if(optind + 3 > argc) {
                                fprintf(stderr, "%s", "\nUSAGE: -W set 'section' 'key' 'value'\n\n"
                                        " Overwrites settings of netdata.conf.\n"
                                        "\n"
                                        " These options interact with: -c netdata.conf\n"
                                        " If -c netdata.conf is given on the command line,\n"
                                        " before -W set... the user may overwrite command\n"
                                        " line parameters at netdata.conf\n"
                                        " If -c netdata.conf is given after (or missing)\n"
                                        " -W set... the user cannot overwrite the command line\n"
                                        " parameters."
                                        "\n"
                                );
                                return 1;
                            }
                            const char *section = argv[optind];
                            const char *key = argv[optind + 1];
                            const char *value = argv[optind + 2];
                            optind += 3;

                            // set this one as the default
                            // only if it is not already set in the config file
                            // so the caller can use -c netdata.conf before or
                            // after this parameter to prevent or allow overwriting
                            // variables at netdata.conf
                            inicfg_set_default_raw_value(&netdata_config, section, key, value);

                            // fprintf(stderr, "SET section '%s', key '%s', value '%s'\n", section, key, value);
                        }
                        else if(strcmp(optarg, "set2") == 0) {
                            if(optind + 4 > argc) {
                                fprintf(stderr, "%s", "\nUSAGE: -W set 'conf_file' 'section' 'key' 'value'\n\n"
                                        " Overwrites settings of netdata.conf or cloud.conf\n"
                                        "\n"
                                        " These options interact with: -c netdata.conf\n"
                                        " If -c netdata.conf is given on the command line,\n"
                                        " before -W set... the user may overwrite command\n"
                                        " line parameters at netdata.conf\n"
                                        " If -c netdata.conf is given after (or missing)\n"
                                        " -W set... the user cannot overwrite the command line\n"
                                        " parameters."
                                        " conf_file can be \"cloud\" or \"netdata\".\n"
                                        "\n"
                                );
                                return 1;
                            }
                            const char *conf_file = argv[optind]; /* "cloud" is cloud.conf, otherwise netdata.conf */
                            struct config *tmp_config = strcmp(conf_file, "cloud") ? &netdata_config : &cloud_config;
                            const char *section = argv[optind + 1];
                            const char *key = argv[optind + 2];
                            const char *value = argv[optind + 3];
                            optind += 4;

                            // set this one as the default
                            // only if it is not already set in the config file
                            // so the caller can use -c netdata.conf before or
                            // after this parameter to prevent or allow overwriting
                            // variables at netdata.conf
                            inicfg_set_default_raw_value(tmp_config, section, key, value);

                            // fprintf(stderr, "SET section '%s', key '%s', value '%s'\n", section, key, value);
                        }
                        else if(strcmp(optarg, "get") == 0) {
                            if(optind + 3 > argc) {
                                fprintf(stderr, "%s", "\nUSAGE: -W get 'section' 'key' 'value'\n\n"
                                        " Prints settings of netdata.conf.\n"
                                        "\n"
                                        " These options interact with: -c netdata.conf\n"
                                        " -c netdata.conf has to be given before -W get.\n"
                                        "\n"
                                );
                                return 1;
                            }

                            if(!config_loaded) {
                                fprintf(stderr, "warning: no configuration file has been loaded. Use -c CONFIG_FILE, before -W get. Using default config.\n");
                                netdata_conf_load(NULL, 0, &user);
                            }

                            netdata_conf_section_global();

                            const char *section = argv[optind];
                            const char *key = argv[optind + 1];
                            const char *def = argv[optind + 2];
                            const char *value = inicfg_get(&netdata_config, section, key, def);
                            printf("%s\n", value);
                            return 0;
                        }
                        else if(strcmp(optarg, "get2") == 0) {
                            if(optind + 4 > argc) {
                                fprintf(stderr, "%s", "\nUSAGE: -W get2 'conf_file' 'section' 'key' 'value'\n\n"
                                        " Prints settings of netdata.conf or cloud.conf\n"
                                        "\n"
                                        " These options interact with: -c netdata.conf\n"
                                        " -c netdata.conf has to be given before -W get2.\n"
                                        " conf_file can be \"cloud\" or \"netdata\".\n"
                                        "\n"
                                );
                                return 1;
                            }

                            if(!config_loaded) {
                                fprintf(stderr, "warning: no configuration file has been loaded. Use -c CONFIG_FILE, before -W get. Using default config.\n");
                                netdata_conf_load(NULL, 0, &user);
                                cloud_conf_load(1);
                            }

                            netdata_conf_section_global();

                            const char *conf_file = argv[optind]; /* "cloud" is cloud.conf, otherwise netdata.conf */
                            struct config *tmp_config = strcmp(conf_file, "cloud") ? &netdata_config : &cloud_config;
                            const char *section = argv[optind + 1];
                            const char *key = argv[optind + 2];
                            const char *def = argv[optind + 3];
                            const char *value = inicfg_get(tmp_config, section, key, def);
                            printf("%s\n", value);
                            return 0;
                        }
                        else if(strcmp(optarg, "buildinfo") == 0) {
                            print_build_info();
                            return 0;
                        }
                        else if(strcmp(optarg, "buildinfojson") == 0) {
                            print_build_info_json();
                            return 0;
                        }
                        else if(strcmp(optarg, "cmakecache") == 0) {
#ifdef RECORD_BUILD_ENVIRONMENT
                            print_build_info_cmake_cache();
                            return 0;
#else
                            fprintf(stderr, "The CMake cache is not available, this agent was built with RECORD_BUILD_ENVIRONMENT turned off.\n");
                            return 1;
#endif
                        }
                        else if(strcmp(optarg, "keepopenfds") == 0) {
                            // Internal dev option to skip closing inherited
                            // open FDs. Useful, when we want to run the agent
                            // under profiling tools that open/maintain their
                            // own FDs.
                            close_open_fds = false;
                        } else {
                            fprintf(stderr, "Unknown -W parameter '%s'\n", optarg);
                            return help(1);
                        }
                    }
                    break;

                default: /* ? */
                    fprintf(stderr, "Unknown parameter '%c'\n", opt);
                    return help(1);
            }
        }
    }

#if !defined(FSANITIZE_ADDRESS) && !defined(OS_WINDOWS)
    if (close_open_fds == true) {
        // close all open file descriptors, except the standard ones
        // the caller may have left open files (lxc-attach has this issue)
        os_close_all_non_std_open_fds_except(NULL, 0, 0);
    }
#elif defined(FSANITIZE_ADDRESS)
    fprintf(stderr, "Running with a Sanitizer, custom allocators are disabled.\n");
    fprintf(stderr, "Running with a Sanitizer, not closing open fds.\n");
#endif

    if(!config_loaded) {
        netdata_conf_load(NULL, 0, &user);
        cloud_conf_load(0);
    }

    // ----------------------------------------------------------------------------------------------------------------
    // initialize the logging system
    // IMPORTANT: KEEP THIS FIRST SO THAT THE REST OF NETDATA WILL LOG PROPERLY

    netdata_conf_section_directories();
    netdata_conf_section_logs();
    nd_log_limits_unlimited();
    nd_log_initialize();

    // ----------------------------------------------------------------------------------------------------------------
    // this MUST be before anything else - to load the old status file before saving a new one

    daemon_status_file_init(); // this loads the old file
    machine_guid_get(); // after loading the old daemon status file - we may need the machine guid from it
    nd_log_register_fatal_hook_cb(daemon_status_file_register_fatal);
    nd_log_register_fatal_final_cb(fatal_status_file_save);
    exit_initiated_init();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("signals");

    signals_block_all_except_deadly();
    nd_initialize_signals(false); // catches deadly signals and stores them in the status file

    // ----------------------------------------------------------------------------------------------------------------

    netdata_conf_section_global(); // get hostname, host prefix, profile, etc
    registry_init(); // for machine_guid, must be after netdata_conf_section_global()

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("run dir");

    {
        const char *run_dir = os_run_dir(true);
        if(!run_dir) {
            netdata_log_error("Cannot get/create a run directory.");
            exit(1);
        }
        netdata_log_info("Netdata run directory is '%s'", run_dir);

//        char lock_file[FILENAME_MAX];
//        snprintfz(lock_file, sizeof(lock_file), "%s/netdata.lock", run_dir);
//        FILE_LOCK lock = file_lock_get(lock_file);
//        if(!FILE_LOCK_OK(lock)) {
//            netdata_log_error("Cannot get exclusive lock on file '%s'. Is Netdata already running?", lock_file);
//            exit(1);
//        }
    }

    nd_profile_setup();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("crash reports");

    daemon_status_file_check_crash();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("temp spawn server");
    netdata_main_spawn_server_init("init", argc, (const char **)argv);

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("ssl");

    netdata_ssl_initialize_openssl();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("environment for plugins");

    // prepare configuration environment variables for the plugins
    set_environment_for_plugins_and_scripts();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("cd to user config dir");

    // cd into config_dir to allow the plugins refer to their config files using relative filenames
#if defined(OS_WINDOWS)
    // netdata_configured_user_config_dir is in POSIX/MSYS2 form (/c/...).
    // UCRT64's chdir() calls SetCurrentDirectoryA() directly without POSIX
    // translation — /c/... would resolve to C:\c\... which does not exist.
    // Convert to Windows-native form first so SetCurrentDirectoryA() succeeds.
    {
        char win_config_dir[FILENAME_MAX + 1];
        os_translate_path(win_config_dir, netdata_configured_user_config_dir, FILENAME_MAX);
        if(chdir(win_config_dir) == -1)
            fatal("Cannot cd to '%s'", netdata_configured_user_config_dir);
    }
#else
    if(chdir(netdata_configured_user_config_dir) == -1)
        fatal("Cannot cd to '%s'", netdata_configured_user_config_dir);
#endif

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("timezone");

    get_system_timezone();
    rrdlabels_aral_init(true);

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("pulse");

#ifdef NETDATA_INTERNAL_CHECKS
    pulse_enabled = true;
    pulse_extended_enabled = true;
#endif

    pulse_extended_enabled =
        inicfg_get_boolean(&netdata_config, CONFIG_SECTION_PULSE, "extended", pulse_extended_enabled);

    if(pulse_extended_enabled)
        // this has to run before starting any other threads that use workers
        workers_utilization_enable();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("replication");

    replication_initialize();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("inflight functions");

    nrpc_inflight_calls_create();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("silencers");

    health_set_silencers_filename();
    health_initialize_global_silencers();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("static threads");

    for (i = 0; static_threads[i].name != NULL ; i++) {
        struct netdata_static_thread *st = &static_threads[i];

        if(st->enable_routine)
            st->enabled = st->enable_routine();

        if(st->config_name)
            st->enabled = inicfg_get_boolean(&netdata_config, st->config_section, st->config_name, st->enabled);

        if(st->enabled && st->init_routine) {
            st->init_routine();
        }

        if(st->env_name)
            nd_setenv(st->env_name, st->enabled?"YES":"NO", 1);

        if(st->global_variable)
            *st->global_variable = (st->enabled) ? true : false;
    }

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("web server api");

    // get the certificate and start security
    netdata_conf_web_security_init();
    nd_web_api_init();
    mcp_initialize_subsystem();
    web_server_threading_selection();
#ifdef OS_WINDOWS
    netdata_conf_section_web();
#endif

    delta_startup_time("web server sockets");
    if(web_server_mode != WEB_SERVER_MODE_NONE) {
        web_server_listen_sockets_setup();
    }

#ifdef OS_WINDOWS
    set_nofile_limit(&rlimit_nofile);

    // Windows does not fork later, so static dashboard files can be served while runtime initialization continues.
    for (i = 0; static_threads[i].name != NULL; i++) {
        struct netdata_static_thread *st = &static_threads[i];

        if(st->start_routine == socket_listen_main_static_threaded)
            start_static_thread(st);
    }
#endif

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("sqlite");

    if (sqlite_library_init())
        fatal("Failed to initialize sqlite library");

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("ML");

    ml_init();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("resource limits");

#ifndef OS_WINDOWS
    set_nofile_limit(&rlimit_nofile);
#endif

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("stop temporary spawn server");
    // stop the old server and later start a new one under the new permissions
    netdata_main_spawn_server_cleanup();

// ----------------------------------------------------------------------------------------------------------------

#if defined(OS_LINUX) || defined(OS_MACOS) || defined(OS_FREEBSD)
    delta_startup_time("become daemon");

    // fork, switch user, create the pid file, set process priority
    if(become_daemon(dont_fork, user) == -1)
        fatal("Cannot daemonize myself.");
#else
    (void)dont_fork;
#endif

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("plugins spawn server");

    netdata_main_spawn_server_init("plugins", argc, (const char **)argv);

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("system memory sampler");

    // after the forks above: a thread started before them would not exist in this process
    os_system_memory_sampler_start();

#ifdef ENABLE_SENTRY
    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("sentry");

    nd_sentry_init();
#endif

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("home");

    // The "HOME" env var points to the root's home dir because Netdata starts as root. Can't use "HOME".
    struct passwd *pw = getpwuid(getuid());
    if (inicfg_exists(&netdata_config, CONFIG_SECTION_DIRECTORIES, "home") || !pw || !pw->pw_dir) {
        netdata_configured_home_dir = inicfg_get_path(&netdata_config, CONFIG_SECTION_DIRECTORIES, "home", netdata_configured_home_dir);
    }
    else
        netdata_configured_home_dir = inicfg_get_path(&netdata_config, CONFIG_SECTION_DIRECTORIES, "home", pw->pw_dir);

    nd_setenv("HOME", netdata_configured_home_dir, 1);

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("dyncfg");

    dyncfg_init(true);

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("threads after fork");

    netdata_conf_reset_stack_size();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("registry");

    registry_load();
    cloud_conf_init_after_registry();
    netdata_random_session_id_generate();

#ifdef ENABLE_SENTRY
    nd_sentry_set_user(machine_guid_get_txt());
#endif

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("system info");

    struct rrdhost_system_info *system_info = rrdhost_system_info_create();
    rrdhost_system_info_detect(system_info);

    get_install_type(system_info);

    info_fields_buildinfo_init();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("commands liveness support");

    commands_init();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("RRD structures");

    abort_on_fatal_disable();
    if (rrd_init(netdata_configured_hostname, system_info, false))
        fatal("Cannot initialize localhost instance with name '%s'.", netdata_configured_hostname);

    abort_on_fatal_enable();
    system_info = NULL; // system_info is now freed by rrd_init

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("localhost labels");

    reload_host_labels();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("saved bearer tokens");

    bearer_tokens_init();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("claiming info");

    load_claiming_state();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("static threads");

    nd_log_limits_reset();

    // the previous session's shutdown duration is kept in the status file (shutdown does not write SQLite);
    // import it before the medians are cached
    usec_t last_shutdown_ut = daemon_status_file_last_shutdown_duration_ut();
    if(last_shutdown_ut)
        add_agent_event(EVENT_AGENT_SHUTDOWN_TIME, (int64_t)last_shutdown_ut);

    get_agent_event_time_median_init();

#ifndef OS_WINDOWS
    netdata_conf_section_web();
#endif

    for (i = 0; static_threads[i].name != NULL ; i++) {
        struct netdata_static_thread *st = &static_threads[i];
        start_static_thread(st);
    }
    ml_start_threads();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("commands full API");

    commands_init();

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("agent start timings");

    usec_t ready_ut = now_monotonic_usec();
    add_agent_event(EVENT_AGENT_START_TIME, (int64_t ) (ready_ut - started_ut));
    usec_t median_start_time = get_agent_event_time_median(EVENT_AGENT_START_TIME);
    netdata_log_info(
        "NETDATA STARTUP: version '%s', sqlite '%s', completed in %llu ms (median start up time is %llu ms). "
        "Netdata, full-stack observability: the AI SRE that learns your stack!",
        NETDATA_VERSION, sqlite3_libversion(),
        (ready_ut - started_ut) / USEC_PER_MS, median_start_time / USEC_PER_MS);

    cleanup_agent_event_log();
    netdata_ready_store(true);

#ifdef OS_WINDOWS
    // WMI can block for minutes while connecting. All non-WMI discovery remains
    // before plugin startup; refresh only WMI virtualization after the API is ready.
    nd_log(NDLS_DAEMON, NDLP_INFO,
           "SYSTEM INFO: collecting Windows WMI virtualization metadata after startup readiness.");

    spinlock_lock(&localhost->rrdhost_update_lock);
    struct rrdhost_system_info *windows_system_info = rrdhost_system_info_dup(localhost->system_info);
    spinlock_unlock(&localhost->rrdhost_update_lock);

    if(windows_system_info) {
        netdata_windows_get_wmi_system_info(windows_system_info);

        spinlock_lock(&localhost->rrdhost_update_lock);
        // WMI only refines virtualization. Merge those fields into the current
        // object instead of swapping the stale snapshot over concurrent updates.
        rrdhost_system_info_copy_virtualization(localhost->system_info, windows_system_info);
        rrdhost_flag_set(localhost, RRDHOST_FLAG_METADATA_INFO | RRDHOST_FLAG_METADATA_UPDATE);
        spinlock_unlock(&localhost->rrdhost_update_lock);

        rrdhost_system_info_free(windows_system_info);
        reload_host_labels();
    }
#endif

    // ----------------------------------------------------------------------------------------------------------------

    delta_startup_time("notification methods");

    {
        // one-shot probe for /api/v1/info, kept off the startup path
        for (i = 0; static_threads[i].name != NULL; i++) {
            if (!strcmp(static_threads[i].name, "NOTIFY-METHODS")) {
                struct netdata_static_thread *st = &static_threads[i];
                st->enabled = 1;
                st->thread = nd_thread_create(st->name, NETDATA_THREAD_OPTION_DEFAULT, st->start_routine, st);
            }
        }
    }

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("mrg cleanup");

#ifdef ENABLE_DBENGINE
    mrg_metric_prepopulate_cleanup(main_mrg);
#endif

    // ----------------------------------------------------------------------------------------------------------------
    delta_startup_time("done");

    nd_log_register_fatal_final_cb(netdata_exit_fatal);
    daemon_status_file_startup_step(NULL);
    daemon_status_file_update_status(DAEMON_STATUS_RUNNING);
    return 10;
}

#ifndef OS_WINDOWS
int main(int argc, char *argv[])
{
    int rc = netdata_main(argc, argv);
    if (rc != 10)
        return rc;

#if defined(FSANITIZE_ADDRESS)
    fprintf(stdout, "STDOUT: Sanitizers mode enabled...\n");
    fprintf(stderr, "STDERR: Sanitizers mode enabled...\n");
#endif

    nd_process_signals();
    return 1;
}
#endif

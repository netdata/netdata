// SPDX-License-Identifier: GPL-3.0-or-later

#include "database/rrd.h"
#include "stream-receiver-internals.h"
#include "stream-sender-internals.h"
#include "stream-replication-sender.h"

static struct config stream_config = APPCONFIG_INITIALIZER;

/**
 * Free stream configuration
 * 
 * Free all memory associated with the stream configuration.
 * Called during shutdown to prevent memory leaks.
 */
void stream_config_free(void) {
    // Free the configuration
    inicfg_free(&stream_config);
    
    // Free the allocated strings in stream_send structure
    string_freez(stream_send.api_key);
    string_freez(stream_send.send_charts_matching);
    string_freez(stream_send.parents.destination);
    string_freez(stream_send.parents.ssl_ca_path);
    string_freez(stream_send.parents.ssl_ca_file);
    
    // Reset the pointers to NULL
    stream_send.api_key = NULL;
    stream_send.send_charts_matching = NULL;
    stream_send.parents.destination = NULL;
    stream_send.parents.ssl_ca_path = NULL;
    stream_send.parents.ssl_ca_file = NULL;
}

struct _stream_send stream_send = {
    .enabled = false,
    .api_key = NULL,
    .send_charts_matching = NULL,
    .initial_clock_resync_iterations = 60,

    .buffer_max_size = CBUFFER_INITIAL_MAX_SIZE,

    .replication = {
        .prefetch = 0,
        .threads = 0,
    },

    .parents = {
        .destination = NULL,
        .default_port = 19999,
        .timeout_s = 300,
        .reconnect_delay_s = 15,
        .ssl_ca_path = NULL,
        .ssl_ca_file = NULL,
    },

    .compression = {
        .enabled = true,
        .levels = {
            [COMPRESSION_ALGORITHM_NONE]    = 0,
            [COMPRESSION_ALGORITHM_ZSTD]    = 3,    // 1 (faster)  - 22 (smaller)
            [COMPRESSION_ALGORITHM_LZ4]     = 1,    // 1 (smaller) -  9 (faster)
            [COMPRESSION_ALGORITHM_BROTLI]  = 3,    // 0 (faster)  - 11 (smaller)
            [COMPRESSION_ALGORITHM_GZIP]    = 3,    // 1 (faster)  -  9 (smaller)
        }
    },
};

struct _stream_receive stream_receive = {
    .replication = {
        .enabled = true,
        .period = 86400,
        .step = 3600,
    }
};

typedef struct {
    bool enabled;
    bool automatic;
    uint32_t idle_s;
} STREAM_RECEIVER_KEEPALIVE_CONFIG;

static bool stream_conf_duration_is_explicit_zero(const char *value) {
    const char *s = value;
    while(isspace((uint8_t)*s))
        s++;

    if(!strcasecmp(s, "off") || !strcasecmp(s, "never"))
        return true;

    bool parsed_number = false;
    while(*s) {
        while(isspace((uint8_t)*s))
            s++;
        if(!*s || !strcasecmp(s, "ago"))
            break;

        char *end;
        (void)str2ndd(s, &end);
        if(end == s)
            return false;

        parsed_number = true;
        for(const char *p = s; p < end && *p != 'e' && *p != 'E'; p++) {
            if(*p >= '1' && *p <= '9')
                return false;
        }

        s = end;
        while(isspace((uint8_t)*s))
            s++;
        while(isalpha((uint8_t)*s))
            s++;
    }

    return parsed_number;
}

static bool stream_conf_duration_has_ago_suffix(const char *value) {
    const char *end = value + strlen(value);
    while(end > value && isspace((uint8_t)end[-1]))
        end--;

    return end - value >= 3 && !strncasecmp(end - 3, "ago", 3);
}

static STREAM_RECEIVER_KEEPALIVE_CONFIG stream_conf_parse_receiver_keepalive(const char *value) {
    STREAM_RECEIVER_KEEPALIVE_CONFIG parsed = {
        .enabled = true,
        .automatic = true,
    };

    if(!value || !strcasecmp(value, "auto"))
        return parsed;

    const char *trimmed = value;
    while(isspace((uint8_t)*trimmed))
        trimmed++;

    int64_t ns;
    if(*trimmed == '-' || !duration_parse(value, &ns, "s", "ns") || ns < 0)
        return parsed;

    bool explicit_zero = ns == 0 && stream_conf_duration_is_explicit_zero(value);
    if(ns == 0 && !explicit_zero && stream_conf_duration_has_ago_suffix(value))
        return parsed;

    parsed.automatic = false;
    if(explicit_zero) {
        parsed.enabled = false;
        return parsed;
    }

    uint64_t seconds = ns > 0 ? 1 + ((uint64_t)ns - 1) / NSEC_PER_SEC : 1;
    parsed.idle_s = (uint32_t)MIN(
        MAX(seconds, STREAM_RECEIVER_KEEPALIVE_IDLE_MIN_SECONDS),
        STREAM_RECEIVER_KEEPALIVE_IDLE_MAX_SECONDS);
    return parsed;
}

static STREAM_RECEIVER_KEEPALIVE_CONFIG stream_conf_resolve_receiver_keepalive(
    struct config *config,
    const char *api_key,
    const char *machine_guid) {

    const char *section = inicfg_exists(config, machine_guid, "tcp keepalive idle") ? machine_guid :
        inicfg_exists(config, api_key, "tcp keepalive idle") ? api_key : NULL;
    const char *value = section ? inicfg_get(config, section, "tcp keepalive idle", "auto") : "auto";
    return stream_conf_parse_receiver_keepalive(value);
}

static void stream_conf_resolve_sender_compression_levels(
    struct config *config,
    ND_COMPRESSION_PROFILE profile,
    int levels[COMPRESSION_ALGORITHM_MAX]) {

    switch(profile) {
        default:
        case ND_COMPRESSION_DEFAULT:
            levels[COMPRESSION_ALGORITHM_ZSTD]      = 3;
            levels[COMPRESSION_ALGORITHM_LZ4]       = 1;
            levels[COMPRESSION_ALGORITHM_BROTLI]    = 3;
            levels[COMPRESSION_ALGORITHM_GZIP]      = 3;
            break;

        case ND_COMPRESSION_FASTEST:
            levels[COMPRESSION_ALGORITHM_ZSTD]      = 1;
            levels[COMPRESSION_ALGORITHM_LZ4]       = 9;
            levels[COMPRESSION_ALGORITHM_BROTLI]    = 1;
            levels[COMPRESSION_ALGORITHM_GZIP]      = 1;
            break;
    }

    levels[COMPRESSION_ALGORITHM_BROTLI] = (int)inicfg_get_number(
        config, CONFIG_SECTION_STREAM, "brotli compression level", levels[COMPRESSION_ALGORITHM_BROTLI]);
    levels[COMPRESSION_ALGORITHM_ZSTD] = (int)inicfg_get_number(
        config, CONFIG_SECTION_STREAM, "zstd compression level", levels[COMPRESSION_ALGORITHM_ZSTD]);
    levels[COMPRESSION_ALGORITHM_LZ4] = (int)inicfg_get_number(
        config, CONFIG_SECTION_STREAM, "lz4 compression acceleration", levels[COMPRESSION_ALGORITHM_LZ4]);
    levels[COMPRESSION_ALGORITHM_GZIP] = (int)inicfg_get_number(
        config, CONFIG_SECTION_STREAM, "gzip compression level", levels[COMPRESSION_ALGORITHM_GZIP]);
}

void stream_conf_set_sender_compression_levels(ND_COMPRESSION_PROFILE profile) {
    stream_conf_resolve_sender_compression_levels(&stream_config, profile, stream_send.compression.levels);
}

int stream_conf_unittest(void) {
    int errors = 0;

    struct config config = APPCONFIG_INITIALIZER;
    int levels[COMPRESSION_ALGORITHM_MAX] = { 0 };
    stream_conf_resolve_sender_compression_levels(&config, ND_COMPRESSION_FASTEST, levels);
    if(levels[COMPRESSION_ALGORITHM_ZSTD] != 1 || levels[COMPRESSION_ALGORITHM_LZ4] != 9 ||
       levels[COMPRESSION_ALGORITHM_BROTLI] != 1 || levels[COMPRESSION_ALGORITHM_GZIP] != 1)
        errors++;

    inicfg_set(&config, CONFIG_SECTION_STREAM, "zstd compression level", "19");
    stream_conf_resolve_sender_compression_levels(&config, ND_COMPRESSION_FASTEST, levels);
    if(levels[COMPRESSION_ALGORITHM_ZSTD] != 19 || levels[COMPRESSION_ALGORITHM_LZ4] != 9)
        errors++;

    static const struct {
        const char *value;
        bool enabled;
        bool automatic;
        uint32_t idle_s;
    } keepalive_tests[] = {
        { "auto", true, true, 0 },
        { "0", false, false, 0 },
        { "0ms", false, false, 0 },
        { "off", false, false, 0 },
        { "never", false, false, 0 },
        { "0.1ns", true, false, 30 },
        { "-0.1ns", true, true, 0 },
        { "0.1ns ago", true, true, 0 },
        { "0.1nsago", true, true, 0 },
        { "1e-400ns", true, false, 30 },
        { "1e-400ns ago", true, true, 0 },
        { "0e-400ns", false, false, 0 },
        { "1ms", true, false, 30 },
        { "2m", true, false, 120 },
        { "2h", true, false, 3600 },
        { "invalid", true, true, 0 },
    };

    for(size_t i = 0; i < _countof(keepalive_tests); i++) {
        STREAM_RECEIVER_KEEPALIVE_CONFIG keepalive = stream_conf_parse_receiver_keepalive(keepalive_tests[i].value);
        if(keepalive.enabled != keepalive_tests[i].enabled ||
           keepalive.automatic != keepalive_tests[i].automatic ||
           keepalive.idle_s != keepalive_tests[i].idle_s)
            errors++;
    }

    inicfg_set(&config, "api", "tcp keepalive idle", "2m");
    inicfg_set(&config, "machine", "tcp keepalive idle", "3m");
    STREAM_RECEIVER_KEEPALIVE_CONFIG keepalive =
        stream_conf_resolve_receiver_keepalive(&config, "api", "machine");
    if(keepalive.automatic || !keepalive.enabled || keepalive.idle_s != 180)
        errors++;

    inicfg_free(&config);

    // api keys that are not UUIDs: only enabled api sections count, never [stream]
    struct config keys = APPCONFIG_INITIALIZER;
    inicfg_set(&keys, CONFIG_SECTION_STREAM, "enabled", "yes");
    inicfg_set(&keys, "11111111-2222-3333-4444-555555555555", "enabled", "yes");
    inicfg_set(&keys, "my-parent-key", "enabled", "yes");
    inicfg_set(&keys, "typed-key", "type", "api");
    inicfg_set(&keys, "typed-key", "enabled", "yes");
    inicfg_set(&keys, "disabled-key", "enabled", "no");
    inicfg_set(&keys, "no-enabled-key", "allow from", "*");
    inicfg_set(&keys, "machine-section", "type", "machine");
    inicfg_set(&keys, "machine-section", "enabled", "yes");
    size_t not_uuid = stream_conf_api_keys_not_uuid(&keys);
    if(not_uuid != 2) {
        fprintf(stderr, "stream_conf_api_keys_not_uuid() returned %zu, expected 2\n", not_uuid);
        errors++;
    }
    if(!stream_conf_has_api_enabled(&keys))
        errors++;
    if(!inicfg_section_exists(&keys, "my-parent-key") || inicfg_section_exists(&keys, "unknown-key"))
        errors++;
    if(!stream_conf_api_key_is_reserved(CONFIG_SECTION_STREAM) ||
       stream_conf_api_key_is_reserved("Stream") || stream_conf_api_key_is_reserved("my-parent-key"))
        errors++;
    inicfg_free(&keys);

    if(errors)
        fprintf(stderr, "STREAM CONF TESTS FAILED: %d error(s)\n", errors);
    else
        fprintf(stderr, "STREAM CONF TESTS PASSED\n");

    return errors;
}

static void stream_conf_load_internal() {
    errno_clear();
    char *filename = filename_from_path_entry_strdupz(netdata_configured_user_config_dir, "stream.conf");
    if(!inicfg_load(&stream_config, filename, 0, NULL)) {
        nd_log_daemon(NDLP_NOTICE, "CONFIG: cannot load user config '%s'. Will try stock config.", filename);
        freez(filename);

        filename = filename_from_path_entry_strdupz(netdata_configured_stock_config_dir, "stream.conf");
        if(!inicfg_load(&stream_config, filename, 0, NULL))
            nd_log_daemon(NDLP_NOTICE, "CONFIG: cannot load stock config '%s'. Running with internal defaults.", filename);
    }

    freez(filename);

    inicfg_move(&stream_config,
                   CONFIG_SECTION_STREAM, "timeout seconds",
                   CONFIG_SECTION_STREAM, "timeout");

    inicfg_move(&stream_config,
                   CONFIG_SECTION_STREAM, "reconnect delay seconds",
                   CONFIG_SECTION_STREAM, "reconnect delay");

    inicfg_move_everywhere(&stream_config, "default memory mode", "db");
    inicfg_move_everywhere(&stream_config, "memory mode", "db");
    inicfg_move_everywhere(&stream_config, "db mode", "db");
    inicfg_move_everywhere(&stream_config, "default history", "retention");
    inicfg_move_everywhere(&stream_config, "history", "retention");
    inicfg_move_everywhere(&stream_config, "default proxy enabled", "proxy enabled");
    inicfg_move_everywhere(&stream_config, "default proxy destination", "proxy destination");
    inicfg_move_everywhere(&stream_config, "default proxy api key", "proxy api key");
    inicfg_move_everywhere(&stream_config, "default proxy send charts matching", "proxy send charts matching");
    inicfg_move_everywhere(&stream_config, "default health log history", "health log retention");
    inicfg_move_everywhere(&stream_config, "health log history", "health log retention");
    inicfg_move_everywhere(&stream_config, "seconds to replicate", "replication period");
    inicfg_move_everywhere(&stream_config, "seconds per replication step", "replication step");
    inicfg_move_everywhere(&stream_config, "default postpone alarms on connect seconds", "postpone alerts on connect");
    inicfg_move_everywhere(&stream_config, "postpone alarms on connect seconds", "postpone alerts on connect");
    inicfg_move_everywhere(&stream_config, "health enabled by default", "health enabled");
    inicfg_move_everywhere(&stream_config, "buffer size bytes", "buffer size");
}

bool stream_conf_receiver_needs_dbengine(void) {
    return stream_conf_needs_dbengine(&stream_config);
}

void stream_conf_load() {
    FUNCTION_RUN_ONCE();

    stream_conf_load_internal();
    check_local_streaming_capabilities();

    stream_send.enabled =
        inicfg_get_boolean(&stream_config, CONFIG_SECTION_STREAM, "enabled", stream_send.enabled);

    stream_send.parents.destination =
        string_strdupz(inicfg_get(&stream_config, CONFIG_SECTION_STREAM, "destination", ""));

    stream_send.api_key =
        string_strdupz(inicfg_get(&stream_config, CONFIG_SECTION_STREAM, "api key", ""));

    stream_send.send_charts_matching =
        string_strdupz(inicfg_get(&stream_config, CONFIG_SECTION_STREAM, "send charts matching", "*"));

    stream_receive.replication.enabled =
        inicfg_get_boolean(&netdata_config, CONFIG_SECTION_DB, "enable replication",
                           stream_receive.replication.enabled);

    stream_receive.replication.period =
        inicfg_get_duration_seconds(&netdata_config, CONFIG_SECTION_DB, "replication period",
                                    stream_receive.replication.period);

    stream_receive.replication.step =
        inicfg_get_duration_seconds(&netdata_config, CONFIG_SECTION_DB, "replication step",
                                    stream_receive.replication.step);

    stream_send.replication.threads = inicfg_get_number_range(
        &netdata_config, CONFIG_SECTION_DB, "replication threads",
        replication_threads_default(), 1, MAX_REPLICATION_THREADS);

    stream_send.replication.prefetch = inicfg_get_number_range(
        &netdata_config, CONFIG_SECTION_DB, "replication prefetch",
        replication_prefetch_default(), 1, MAX_REPLICATION_PREFETCH);

    stream_send.buffer_max_size = (size_t)inicfg_get_size_bytes(
        &stream_config, CONFIG_SECTION_STREAM, "buffer size",
        stream_send.buffer_max_size);

    stream_send.parents.reconnect_delay_s = (unsigned int)inicfg_get_duration_seconds(
        &stream_config, CONFIG_SECTION_STREAM, "reconnect delay",
        stream_send.parents.reconnect_delay_s);
    if(stream_send.parents.reconnect_delay_s < SENDER_MIN_RECONNECT_DELAY)
        stream_send.parents.reconnect_delay_s = SENDER_MIN_RECONNECT_DELAY;

    stream_send.compression.enabled =
        inicfg_get_boolean(&stream_config, CONFIG_SECTION_STREAM, "enable compression",
                              stream_send.compression.enabled);

    stream_send.parents.timeout_s = (int)inicfg_get_duration_seconds(
        &stream_config, CONFIG_SECTION_STREAM, "timeout",
        stream_send.parents.timeout_s);

    stream_send.buffer_max_size = (size_t)inicfg_get_number(
        &stream_config, CONFIG_SECTION_STREAM, "buffer size bytes",
        stream_send.buffer_max_size);

    stream_send.parents.default_port = (int)inicfg_get_number(
        &stream_config, CONFIG_SECTION_STREAM, "default port",
        stream_send.parents.default_port);

    stream_send.initial_clock_resync_iterations = (unsigned int)inicfg_get_number(
        &stream_config, CONFIG_SECTION_STREAM, "initial clock resync iterations",
        stream_send.initial_clock_resync_iterations); // TODO: REMOVE FOR SLEW / GAPFILLING

    netdata_ssl_validate_certificate_sender = !inicfg_get_boolean(
        &stream_config, CONFIG_SECTION_STREAM, "ssl skip certificate verification",
        !netdata_ssl_validate_certificate);

    if(!netdata_ssl_validate_certificate_sender)
        nd_log_daemon(NDLP_NOTICE, "SSL: streaming senders will skip SSL certificates verification.");

    stream_send.parents.ssl_ca_path = string_strdupz(inicfg_get_path(&stream_config, CONFIG_SECTION_STREAM, "CApath", NULL));
    stream_send.parents.ssl_ca_file = string_strdupz(inicfg_get_filename(&stream_config, CONFIG_SECTION_STREAM, "CAfile", NULL));

    if(stream_send.enabled && (!stream_send.parents.destination || !stream_send.api_key)) {
        nd_log_daemon(
            NDLP_ERR,
            "STREAM [send]: cannot enable sending thread - missing required fields (destination: %s, api key: %s)",
            stream_send.parents.destination ? "present" : "missing",
            stream_send.api_key ? "present" : "missing");
        stream_send.enabled = false;
    }

    // the key is a shared secret and the section name is the key, so only the count is logged
    size_t not_uuid = stream_conf_api_keys_not_uuid(&stream_config);
    if(not_uuid)
        nd_log_daemon(
            NDLP_WARNING,
            "STREAM [receive]: %zu enabled API key(s) in stream.conf are not UUIDs. Streaming remains enabled; "
            "to replace a key, generate one with uuidgen and update the parent and its children.",
            not_uuid);

    stream_conf_is_parent(true);
}

bool stream_conf_is_parent(bool recheck) {
    static bool rc = false, queried = false;
    if(!recheck && queried)
        return rc;

    rc = stream_conf_has_api_enabled(&stream_config);
    queried = true;

    return rc;
}

bool stream_conf_is_child(void) {
    return stream_send.enabled;
}

void stream_conf_receiver_config(struct receiver_state *rpt, struct stream_receiver_config *config, const char *api_key, const char *machine_guid) {
    config->mode = rrd_memory_mode_id(
        inicfg_get(&stream_config, machine_guid, "db",
        inicfg_get(&stream_config, api_key, "db",
        rrd_memory_mode_name(default_rrd_memory_mode))));

    if (unlikely(config->mode == RRD_DB_MODE_DBENGINE && !dbengine_enabled)) {
        netdata_log_error("STREAM RCV '%s' [from [%s]:%s]: "
                          "dbengine is not enabled, falling back to default."
                          , rpt->hostname
                          , rpt->remote_ip, rpt->remote_port);
        config->mode = default_rrd_memory_mode;
    }

    config->history = (int)
        inicfg_get_number(&stream_config, machine_guid, "retention",
        inicfg_get_number(&stream_config, api_key, "retention",
        default_rrd_history_entries));
    if(config->history < 5) config->history = 5;

    config->health.enabled =
        inicfg_get_boolean_ondemand(&stream_config, machine_guid, "health enabled",
        inicfg_get_boolean_ondemand(&stream_config, api_key, "health enabled",
        health_plugin_enabled()));

    config->health.delay =
        inicfg_get_duration_seconds(&stream_config, machine_guid, "postpone alerts on connect",
        inicfg_get_duration_seconds(&stream_config, api_key, "postpone alerts on connect",
        60));

    config->update_every = (int)inicfg_get_duration_seconds(&stream_config, machine_guid, "update every", config->update_every);
    if(config->update_every < 0) config->update_every = 1;

    config->health.history =
        inicfg_get_duration_seconds(&stream_config, machine_guid, "health log retention",
        inicfg_get_duration_seconds(&stream_config, api_key, "health log retention",
        HEALTH_LOG_RETENTION_DEFAULT));

    config->send.enabled =
        inicfg_get_boolean(&stream_config, machine_guid, "proxy enabled",
        inicfg_get_boolean(&stream_config, api_key, "proxy enabled",
        stream_send.enabled));

    config->send.parents = string_strdupz(
        inicfg_get(&stream_config, machine_guid, "proxy destination",
        inicfg_get(&stream_config, api_key, "proxy destination",
        string2str(stream_send.parents.destination))));

    config->send.api_key = string_strdupz(
        inicfg_get(&stream_config, machine_guid, "proxy api key",
        inicfg_get(&stream_config, api_key, "proxy api key",
        string2str(stream_send.api_key))));

    config->send.charts_matching = string_strdupz(
        inicfg_get(&stream_config, machine_guid, "proxy send charts matching",
        inicfg_get(&stream_config, api_key, "proxy send charts matching",
        string2str(stream_send.send_charts_matching))));

    config->replication.enabled =
        inicfg_get_boolean(&stream_config, machine_guid, "enable replication",
        inicfg_get_boolean(&stream_config, api_key, "enable replication",
        stream_receive.replication.enabled));

    config->replication.period =
        inicfg_get_duration_seconds(&stream_config, machine_guid, "replication period",
        inicfg_get_duration_seconds(&stream_config, api_key, "replication period",
        stream_receive.replication.period));

    config->replication.step =
        inicfg_get_duration_seconds(&stream_config, machine_guid, "replication step",
        inicfg_get_duration_seconds(&stream_config, api_key, "replication step",
        stream_receive.replication.step));

    config->compression.enabled =
        inicfg_get_boolean(&stream_config, machine_guid, "enable compression",
        inicfg_get_boolean(&stream_config, api_key, "enable compression",
        stream_send.compression.enabled));

    if(config->compression.enabled) {
        stream_parse_compression_order(
            config,
            inicfg_get(
                &stream_config, machine_guid, "compression algorithms order",
                inicfg_get(&stream_config, api_key, "compression algorithms order", STREAM_COMPRESSION_ALGORITHMS_ORDER)));
    }

    STREAM_RECEIVER_KEEPALIVE_CONFIG keepalive =
        stream_conf_resolve_receiver_keepalive(&stream_config, api_key, machine_guid);
    config->tcp_keepalive.enabled = keepalive.enabled;
    config->tcp_keepalive.automatic = keepalive.automatic;
    config->tcp_keepalive.idle_s = keepalive.idle_s;
}

// the API key a child sends names a stream.conf section; [stream] configures this agent's own sending,
// so it is never an API key
bool stream_conf_api_key_is_reserved(const char *api_key) {
    return strcmp(api_key, CONFIG_SECTION_STREAM) == 0;
}

// a key without a section cannot be enabled; checking first keeps the getters below
// from creating a section for every key a client sends
bool stream_conf_api_key_is_configured(const char *api_key) {
    return inicfg_section_exists(&stream_config, api_key);
}

bool stream_conf_is_key_type(const char *api_key, const char *type) {
    const char *api_key_type = inicfg_get(&stream_config, api_key, "type", type);
    if(!api_key_type || !*api_key_type) api_key_type = "unknown";
    return strcmp(api_key_type, type) == 0;
}

bool stream_conf_api_key_is_enabled(const char *api_key, bool enabled) {
    return inicfg_get_boolean(&stream_config, api_key, "enabled", enabled);
}

bool stream_conf_api_key_allows_client(const char *api_key, const char *client_ip) {
    SIMPLE_PATTERN *key_allow_from = simple_pattern_create(
        inicfg_get(&stream_config, api_key, "allow from", "*"),
        NULL, SIMPLE_PATTERN_EXACT, true);

    bool rc = true;

    if(key_allow_from) {
        rc = simple_pattern_matches(key_allow_from, client_ip);
        simple_pattern_free(key_allow_from);
    }

    return rc;
}

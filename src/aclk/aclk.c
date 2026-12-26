// SPDX-License-Identifier: GPL-3.0-or-later

#include "aclk.h"

#include "mqtt_websockets/mqtt_wss_client.h"
#include "mqtt_websockets/aclk_mqtt_workers.h"
#include "aclk_otp.h"
#include "aclk_tx_msgs.h"
#include "aclk_query.h"
#include "aclk_query_queue.h"
#include "aclk_util.h"
#include "aclk_rx_msgs.h"
#include "https_client.h"
#include "schema-wrappers/schema_wrappers.h"
#include "aclk_capas.h"
#include "aclk_proxy.h"

#ifdef ACLK_LOG_CONVERSATION_DIR
#include <sys/types.h>
#include <sys/stat.h>
#include <fcntl.h>
#endif

#define MQTT_DEFAULT_MAX_BUF_SIZE  (25 * 1024 * 1024)

int aclk_pubacks_per_conn = 0; // How many PubAcks we got since MQTT conn est.
int aclk_rcvd_cloud_msgs = 0;
int aclk_connection_counter = 0;

mqtt_wss_client mqttwss_client;

static bool aclk_connected = false;

// PUBACK timeouts counted for the life of the MQTT client, cached here so a reader does not have
// to reach mqttwss_client for them. That pointer belongs to the ACLK thread, which frees it on
// exit without clearing the global, while aclk_state_json() runs on web and command threads - and
// shutdown reaps the ACLK thread before it waits for those, so reading through it off-thread is a
// use-after-free. Updated below on the ACLK thread while the client is still alive.
static uint32_t aclk_pubacks_timed_out_since_start = 0;

static inline void aclk_set_connected(void) {
    // RELEASE for the same reason as the store in aclk_set_disconnected(): a reader that observes
    // us online goes on to reach mqttwss_client and the state built behind it, and this is what
    // publishes those writes to it.
    __atomic_store_n(&aclk_connected, true, __ATOMIC_RELEASE);

    daemon_status_file_update_status(DAEMON_STATUS_NONE);
}
// Copy the live counter into the cache. ACLK thread only: it reaches mqttwss_client, so it must
// run while that client is still alive. The counter only ever grows, so a later call cannot lower
// what a reader already saw.
static inline void aclk_cache_pubacks_timed_out(void) {
    if(!mqttwss_client)
        return;

    struct mqtt_wss_stats stats = mqtt_wss_get_stats(mqttwss_client);
    __atomic_store_n(&aclk_pubacks_timed_out_since_start,
                     (uint32_t)stats.mqtt.packets_timed_out, __ATOMIC_RELAXED);
}

static inline void aclk_set_disconnected(void) {
    // Refresh the cache BEFORE going offline. A reader that saw offline first would fall back to
    // the cache while it still held the previous disconnection's value - a "since start" count
    // going backwards. (mqtt_wss_reset_stats() below does not clear this counter - it lives in the
    // mqtt_ng client, which outlives the connection - but the cache is still taken here, because
    // this is where we know the client is reachable.)
    aclk_cache_pubacks_timed_out();

    if(mqttwss_client)
        mqtt_wss_reset_stats(mqttwss_client);

    // RELEASE, paired with the ACQUIRE in aclk_online(): it publishes the cache store above. With
    // both relaxed, a weakly ordered CPU could let a reader see us offline while the cache still
    // held the previous disconnection's value, which is the backwards-going count this ordering
    // exists to prevent.
    __atomic_store_n(&aclk_connected, false, __ATOMIC_RELEASE);

    daemon_status_file_update_status(DAEMON_STATUS_NONE);
}

inline bool aclk_online(void) {
    return __atomic_load_n(&aclk_connected, __ATOMIC_ACQUIRE);
}

bool aclk_online_for_contexts(void) {
    return aclk_online() && aclk_query_scope_has(HTTP_ACL_METRICS);
}

bool aclk_online_for_alerts(void) {
    return aclk_online() && aclk_query_scope_has(HTTP_ACL_ALERTS);
}

bool aclk_online_for_nodes(void) {
    return aclk_online() && aclk_query_scope_has(HTTP_ACL_NODES);
}

int aclk_ctx_based = 0;
int aclk_disable_runtime = 0;

ACLK_DISCONNECT_ACTION disconnect_req = ACLK_NO_DISCONNECT;

time_t last_conn_time_mqtt = 0;
time_t last_conn_time_appl = 0;
time_t last_disconnect_time = 0;
time_t next_connection_attempt = 0;
float last_backoff_value = 0;

time_t aclk_block_until = 0;

struct mqtt_wss_stats aclk_statistics(void) {
    if(mqttwss_client)
        return mqtt_wss_get_stats(mqttwss_client);
    else
        return (struct mqtt_wss_stats) { 0 };
}

struct aclk_shared_state aclk_shared_state = {
    .mqtt_shutdown_msg_id = -1,
    .mqtt_shutdown_msg_rcvd = 0
};

#ifdef MQTT_WSS_DEBUG
#include <openssl/ssl.h>
#define DEFAULT_SSKEYLOGFILE_NAME "SSLKEYLOGFILE"
const char *ssl_log_filename = NULL;
FILE *ssl_log_file = NULL;
static void aclk_ssl_keylog_cb(const SSL *ssl, const char *line)
{
    (void)ssl;
    if (!ssl_log_file)
        ssl_log_file = fopen(ssl_log_filename, "a");
    if (!ssl_log_file) {
        netdata_log_error("ACLK: Couldn't open ssl_log file (%s) for append.", ssl_log_filename);
        return;
    }
    fputs(line, ssl_log_file);
    putc('\n', ssl_log_file);
    fflush(ssl_log_file);
}
#endif

#if OPENSSL_VERSION_NUMBER >= OPENSSL_VERSION_300
EVP_PKEY *aclk_private_key = NULL;
#else
static RSA *aclk_private_key = NULL;
#endif
static int load_private_key()
{
    if (aclk_private_key != NULL) {
#if OPENSSL_VERSION_NUMBER >= OPENSSL_VERSION_300
        EVP_PKEY_free(aclk_private_key);
#else
        RSA_free(aclk_private_key);
#endif
    }
    aclk_private_key = NULL;
    char filename[FILENAME_MAX + 1];
    snprintfz(filename, FILENAME_MAX, "%s/cloud.d/private.pem", netdata_configured_varlib_dir);

    char *private_key = read_by_filename(filename, NULL);
    if (!private_key) {
        netdata_log_error("ACLK: Claimed agent cannot establish ACLK - unable to load private key '%s' failed.", filename);
        return 1;
    }

    int rc = 1;
    BIO *key_bio = BIO_new_mem_buf(private_key, -1);
    if (key_bio==NULL) {
        netdata_log_error("ACLK: Claimed agent cannot establish ACLK - failed to create BIO for key");
        goto cleanup;
    }

#if OPENSSL_VERSION_NUMBER >= OPENSSL_VERSION_300
    OSSL_DECODER_CTX *dctx = OSSL_DECODER_CTX_new_for_pkey(&aclk_private_key, "PEM", NULL,
                                                          "RSA",
                                                          OSSL_KEYMGMT_SELECT_PRIVATE_KEY,
                                                          NULL, NULL);

    if (!dctx) {
        netdata_log_error("ACLK: Loading private key (from claiming) failed - no OpenSSL Decoders found");
        goto cleanup;
    }

    // this is necesseary to avoid RSA key with wrong size
    int decoded = OSSL_DECODER_from_bio(dctx, key_bio);
    OSSL_DECODER_CTX_free(dctx);
    if (!decoded) {
        netdata_log_error("ACLK: Decoding private key (from claiming) failed - invalid format.");
        goto cleanup;
    }
#else
    aclk_private_key = PEM_read_bio_RSAPrivateKey(key_bio, NULL, NULL, NULL);
    BIO_free(key_bio);
    key_bio = NULL;
#endif
    if (aclk_private_key!=NULL)
        rc = 0;
    else {
        char err[512];
        ERR_error_string_n(ERR_get_error(), err, sizeof(err));
        netdata_log_error("ACLK: Claimed agent cannot establish ACLK - cannot create private key: %s", err);
    }

cleanup:
    if (key_bio)
        BIO_free(key_bio);
    if (rc && aclk_private_key) {
#if OPENSSL_VERSION_NUMBER >= OPENSSL_VERSION_300
        EVP_PKEY_free(aclk_private_key);
#else
        RSA_free(aclk_private_key);
#endif
        aclk_private_key = NULL;
    }
    freez(private_key);
    return rc;
}

/**
 * Will block until agent is claimed. Returns only if agent claimed
 * or if agent needs to shutdown.
 * 
 * @return `0` if agent has been claimed, 
 * `1` if interrupted due to agent shutting down
 */
static int wait_till_agent_claimed(void)
{
    ND_UUID uuid = claim_id_get_uuid();
    while (likely(UUIDiszero(uuid))) {
        sleep_usec(USEC_PER_SEC * 1);
        if (!service_running(SERVICE_ACLK))
            return 1;
        uuid = claim_id_get_uuid();
    }
    return 0;
}

/**
 * Checks everything is ready for connection
 * agent claimed, cloud url set and private key available
 * 
 * @param aclk_hostname points to location where string pointer to hostname will be set
 * @param aclk_port port to int where port will be saved
 * 
 * @return If non 0 returned irrecoverable error happened (or exit_initiated) and ACLK should be terminated
 */
static int wait_till_agent_claim_ready()
{
    url_t url;
    while (service_running(SERVICE_ACLK)) {
        if (wait_till_agent_claimed())
            return 1;

        // The NULL return means the value was never initialised, but this value has been initialized in post_conf_load.
        // We trap the impossible NULL here to keep the linter happy without using a fatal() in the code.
        const char *cloud_base_url = cloud_config_url_get();
        if (cloud_base_url == NULL) {
            netdata_log_error("ACLK: Do not move the \"url\" out of netdata_conf_section_global_run_as_user!!");
            return 1;
        }

        // We just check configuration is valid here
        // TODO make it without malloc/free
        memset(&url, 0, sizeof(url_t));
        if (url_parse(cloud_base_url, &url)) {
            netdata_log_error("ACLK: Agent is claimed but the URL in configuration key \"url\" is invalid, please fix");
            url_t_destroy(&url);
            sleep(5);
            continue;
        }
        url_t_destroy(&url);

        if (!load_private_key())
            return 0;

        sleep(5);
    }

    return 1;
}

static void msg_callback(const char *topic, const void *msg, size_t msglen, int qos)
{
    UNUSED(qos);
    __atomic_add_fetch(&aclk_rcvd_cloud_msgs, 1, __ATOMIC_RELAXED);


    if (aclk_shared_state.mqtt_shutdown_msg_id > 0) {
        netdata_log_error("ACLK: Link is shutting down. Ignoring incoming message.");
        return;
    }

    const char *msgtype = strrchr(topic, '/');
    if (unlikely(!msgtype)) {
        error_report("Cannot get message type from topic. Ignoring message from topic \"%s\"", topic);
        return;
    }
    msgtype++;
    if (unlikely(!*msgtype)) {
        error_report("Message type empty. Ignoring message from topic \"%s\"", topic);
        return;
    }

#ifdef ACLK_LOG_CONVERSATION_DIR
#define FN_MAX_LEN 512
    char filename[FN_MAX_LEN];
    int logfd;
    snprintf(filename, FN_MAX_LEN, ACLK_LOG_CONVERSATION_DIR "/%010d-rx-%s.bin", ACLK_GET_CONV_LOG_NEXT(), msgtype);
    logfd = open(filename, O_CREAT | O_TRUNC | O_WRONLY, S_IRUSR | S_IWUSR );
    if(logfd < 0)
        netdata_log_error("ACLK: Error opening ACLK Conversation logfile \"%s\" for RX message.", filename);
    write(logfd, msg, msglen);
    close(logfd);
#endif

    aclk_handle_new_cloud_msg(msgtype, msg, msglen, topic);
}

static void puback_callback(uint16_t packet_id)
{
    if (__atomic_add_fetch(&aclk_pubacks_per_conn, 1, __ATOMIC_RELAXED) == ACLK_PUBACKS_CONN_STABLE) {
        __atomic_store_n(&last_conn_time_appl, now_realtime_sec(), __ATOMIC_RELAXED);
        aclk_tbeb_reset();
    }

//#ifdef NETDATA_INTERNAL_CHECKS
//    aclk_stats_msg_puback(packet_id);
//#endif

    if (aclk_shared_state.mqtt_shutdown_msg_id == (int)packet_id) {
        nd_log(NDLS_DAEMON, NDLP_DEBUG,
               "Shutdown message has been acknowledged by the cloud. Exiting gracefully");

        aclk_shared_state.mqtt_shutdown_msg_rcvd = 1;
    }
}

void aclk_graceful_disconnect(mqtt_wss_client client);

// Single source for MQTT_WSS_ERR_* -> status, so a drop reports the same cause whether it happens
// while waiting for CONNACK or on an established connection. Non-static so it can be unit tested;
// declared in aclk.h with a plain int so the header needs no mqtt_wss dependency.
ACLK_STATUS aclk_status_from_mqtt_wss_rc(int rc)
{
    switch (rc) {
        case MQTT_WSS_ERR_REMOTE_CLOSED:   return ACLK_STATUS_OFFLINE_CLOSED_BY_REMOTE;
        case MQTT_WSS_ERR_PROTO_MQTT:      return ACLK_STATUS_OFFLINE_MQTT_PROTOCOL_ERROR;
        case MQTT_WSS_ERR_PROTO_WS:        return ACLK_STATUS_OFFLINE_WS_PROTOCOL_ERROR;
        case MQTT_WSS_ERR_MSG_TOO_BIG:     return ACLK_STATUS_OFFLINE_MESSAGE_TOO_BIG;
        case MQTT_WSS_ERR_POLL_FAILED:     return ACLK_STATUS_OFFLINE_POLL_ERROR;
        case MQTT_WSS_ERR_NO_IO_PROGRESS:  return ACLK_STATUS_OFFLINE_NO_IO_PROGRESS;
        case MQTT_WSS_ERR_CONNECT_TIMEOUT: return ACLK_STATUS_OFFLINE_CONNECT_TIMEOUT;
        default:                           return ACLK_STATUS_OFFLINE_SOCKET_ERROR;
    }
}

bool schedule_node_update = false;
/* Keeps connection alive and handles all network communications.
 * Returns on error or when netdata is shutting down.
 * @param client instance of mqtt_wss_client
 * @returns  0 - Netdata Exits. The connection is still open.
 *          >0 - Error happened. The connection is closed. Reconnect and start over.
 */
static int handle_connection(mqtt_wss_client client)
{
    while (service_running(SERVICE_ACLK)) {
        // timeout 1000 to check at least once a second
        // for exit_initiated
        int rc = mqtt_wss_service(client, 1000);
        if (rc < 0){
            worker_is_busy(WORKER_ACLK_DISCONNECTED);
            error_report("Connection Error or Dropped");

            // Close it now: the reconnect logs in to the cloud before it opens a new socket, and the
            // cloud refuses the login while it still sees this connection.
            mqtt_wss_drop(client);

            aclk_status_set(aclk_status_from_mqtt_wss_rc(rc));

            return 1;
        }

        ACLK_DISCONNECT_ACTION action = __atomic_load_n(&disconnect_req, __ATOMIC_RELAXED);
        if (action != ACLK_NO_DISCONNECT) {
            action = __atomic_exchange_n(&disconnect_req, ACLK_NO_DISCONNECT, __ATOMIC_RELAXED);
            const char *reason;
            switch (action) {
                case ACLK_CLOUD_DISCONNECT:
                    worker_is_busy(WORKER_ACLK_CMD_DISCONNECT);
                    reason = "cloud request";
                    aclk_status_set(ACLK_STATUS_OFFLINE_CLOUD_REQUESTED_DISCONNECT);
                    break;
                case ACLK_PING_TIMEOUT:
                    worker_is_busy(WORKER_ACLK_CMD_TIMEOUT);
                    reason = "ping timeout";
                    schedule_node_update = true;
                    aclk_status_set(ACLK_STATUS_OFFLINE_PING_TIMEOUT);
                    break;
                case ACLK_RELOAD_CONF:
                    worker_is_busy(WORKER_ACLK_CMD_RELOAD_CONF);
                    reason = "reclaim";
                    aclk_status_set(ACLK_STATUS_OFFLINE_RELOADING_CONFIG);
                    break;
                default:
                    worker_is_busy(WORKER_ACLK_CMD_UNKNOWN);
                    reason = "unknown";
                    aclk_status_set(ACLK_STATUS_OFFLINE);
                    break;
            }

            nd_log(NDLS_DAEMON, NDLP_NOTICE, "Going to restart connection due to \"%s\"", reason);

            aclk_graceful_disconnect(client);
            aclk_shared_state.mqtt_shutdown_msg_id = -1;
            aclk_shared_state.mqtt_shutdown_msg_rcvd = 0;
            return 1;
        }
    }
    return 0;
}

static inline void mqtt_connected_actions(mqtt_wss_client client)
{
    char *topic = (char*)aclk_get_topic(ACLK_TOPICID_COMMAND);

    if (!topic)
        netdata_log_error("ACLK: Unable to fetch topic for COMMAND (to subscribe)");
    else
        mqtt_wss_subscribe(client, topic, 1);

    topic = (char*)aclk_get_topic(ACLK_TOPICID_CMD_NG_V1);
    if (!topic)
        netdata_log_error("ACLK: Unable to fetch topic for protobuf COMMAND (to subscribe)");
    else
        mqtt_wss_subscribe(client, topic, 1);

    aclk_set_connected();
    __atomic_store_n(&aclk_pubacks_per_conn, 0, __ATOMIC_RELAXED);
    __atomic_store_n(&aclk_rcvd_cloud_msgs, 0, __ATOMIC_RELAXED);
    __atomic_add_fetch(&aclk_connection_counter, 1, __ATOMIC_RELAXED);

    size_t iter = 0;
    while ((topic = (char*)aclk_topic_cache_iterate(&iter)) != NULL)
        mqtt_wss_set_topic_alias(client, topic);

    aclk_send_agent_connection_update(client, 1);
}

void aclk_graceful_disconnect(mqtt_wss_client client)
{
    nd_log(NDLS_DAEMON, NDLP_DEBUG,
           "Preparing to gracefully shutdown ACLK connection");

    aclk_shared_state.mqtt_shutdown_msg_id = aclk_send_agent_connection_update(client, 0);

    time_t t = now_monotonic_sec();
    while (!mqtt_wss_service(client, 100)) {
        if (now_monotonic_sec() - t >= 2) {
            netdata_log_error("ACLK: Wasn't able to gracefully shutdown ACLK in time!");
            break;
        }
        if (aclk_shared_state.mqtt_shutdown_msg_rcvd) {
            nd_log(NDLS_DAEMON, NDLP_DEBUG,
                   "MQTT App Layer `disconnect` message sent successfully");
            break;
        }
    }

    nd_log(NDLS_DAEMON, NDLP_WARNING, "ACLK link is down");
    nd_log(NDLS_ACCESS, NDLP_WARNING, "ACLK DISCONNECTED");

    __atomic_store_n(&last_disconnect_time, now_realtime_sec(), __ATOMIC_RELAXED);
    aclk_set_disconnected();

    nd_log(NDLS_DAEMON, NDLP_DEBUG,
           "Attempting to gracefully shutdown the MQTT/WSS connection");

    // Split four ways inside mqtt_wss_disconnect(), so 1s per phase, bounding how long we keep
    // flushing whatever is still queued in the WebSocket write buffer. It returns immediately
    // when the buffer is already empty, which is the normal case.
    //
    // Worst case this plus the loop above is ~6s. That overruns the 3s that
    // service_wait_exit(SERVICE_ACLK, ...) allows in daemon-shutdown.c, which does not truncate
    // us - it logs and moves on, and the following service_wait_exit(~0, 20s) reaps us - but the
    // remaining teardown then runs concurrently with this thread, and the time still counts
    // toward the 135s cumulative limit after which the shutdown watcher abort()s the process.
    // So keep this bounded; do not grow it without re-checking those two limits.
    mqtt_wss_disconnect(client, 4000);
}

static unsigned long aclk_reconnect_delay() {
    unsigned long recon_delay;
    time_t now;

    if (__atomic_load_n(&aclk_disable_runtime, __ATOMIC_RELAXED)) {
        aclk_tbeb_reset();
        return 60 * MSEC_PER_SEC;
    }

    now = now_monotonic_sec();
    if (aclk_block_until) {
        if (now < aclk_block_until) {
            recon_delay = aclk_block_until - now;
            recon_delay *= MSEC_PER_SEC;
            aclk_block_until = 0;
            aclk_tbeb_reset();
            return recon_delay;
        }
        aclk_block_until = 0;
    }

    if (!aclk_env || !aclk_env->backoff.base)
        return aclk_tbeb_delay(0, 2, 0, 1024);

    return aclk_tbeb_delay(0, aclk_env->backoff.base, aclk_env->backoff.min_s, aclk_env->backoff.max_s);
}

/* Block till aclk_reconnect_delay is satisfied or exit_initiated is signalled
 * @return 0 - Go ahead and connect (delay expired)
 *         1 - exit_initiated
 */
#define NETDATA_EXIT_POLL_MS (MSEC_PER_SEC/4)
static int aclk_block_till_recon_allowed() {
    unsigned long recon_delay = aclk_reconnect_delay();

    time_t next_attempt = now_realtime_sec() + (time_t)(recon_delay / MSEC_PER_SEC);
    __atomic_store_n(&next_connection_attempt, next_attempt, __ATOMIC_RELAXED);

    float backoff_value = (float)recon_delay / MSEC_PER_SEC;
    __atomic_store(&last_backoff_value, &backoff_value, __ATOMIC_RELAXED);

    nd_log(NDLS_DAEMON, NDLP_DEBUG,
           "Wait before attempting to reconnect in %.3f seconds", recon_delay / (float)MSEC_PER_SEC);

    // we want to wake up from time to time to check exit_initiated
    worker_is_busy(WORKER_ACLK_WAITING_TO_CONNECT);
    while (recon_delay)
    {
        if (!service_running(SERVICE_ACLK))
            return 1;
        if (recon_delay > NETDATA_EXIT_POLL_MS) {
            sleep_usec(NETDATA_EXIT_POLL_MS * USEC_PER_MS);
            recon_delay -= NETDATA_EXIT_POLL_MS;
            continue;
        }
        sleep_usec(recon_delay * USEC_PER_MS);
        recon_delay = 0;
    }

    worker_is_busy(WORKER_ACLK_CONNECT);
    return !service_running(SERVICE_ACLK);
}

#ifndef ACLK_DISABLE_CHALLENGE
/* Cloud returns transport list ordered with highest
 * priority first. This function selects highest prio
 * transport that we can actually use (support)
 */
static int aclk_get_transport_idx(aclk_env_t *env) {
    for (size_t i = 0; i < env->transport_count; i++) {
        // currently we support only MQTT 5
        // therefore select first transport that matches
        if (env->transports[i]->type == ACLK_TRP_MQTT_5) {
            return i;
        }
    }
    return -1;
}
#endif

ACLK_STATUS aclk_status = ACLK_STATUS_OFFLINE;

const char *aclk_status_to_string(void) {
    ACLK_STATUS status = __atomic_load_n(&aclk_status, __ATOMIC_RELAXED);

    if(status == ACLK_STATUS_CONNECTED)
        return "connected";

    if((int)status < (int)ND_SOCK_ERR_MAX)
        return ND_SOCK_ERROR_2str((ND_SOCK_ERROR)status);

    if((int)status < (int)HTTPS_CLIENT_RESP_MAX)
        return https_client_resp_t_2str((https_client_resp_t)status);

    switch(status) {
        case ACLK_STATUS_OFFLINE:
            return "offline";

        case ACLK_STATUS_DISABLED:
            return "disabled";

        case ACLK_STATUS_CANT_CONNECT_NO_CLOUD_URL:
            return "configuration error, no cloud url";

        case ACLK_STATUS_CANT_CONNECT_INVALID_CLOUD_URL:
            return "configuration error, invalid cloud url";

        case ACLK_STATUS_BLOCKED:
            return "agent is blocked";

        case ACLK_STATUS_NO_OLD_PROTOCOL:
            return "can't connect, old protocol not supported";

        case ACLK_STATUS_NO_PROTOCOL_CAPABILITY:
            return "can't connect, protocol capability not supported";

        case ACLK_STATUS_INVALID_ENV_AUTH_URL:
            return "can't connect, invalid /env auth url";

        case ACLK_STATUS_INVALID_ENV_TRANSPORT_IDX:
            return "can't connect, invalid /env transport idx";

        case ACLK_STATUS_INVALID_ENV_TRANSPORT_URL:
            return "can't connect, invalid /env transport URL";

        case ACLK_STATUS_NO_LWT_TOPIC:
            return "can't connect, no LWT topic";

        case ACLK_STATUS_OFFLINE_CLOUD_REQUESTED_DISCONNECT:
            return "disconnected, due to remote request";

        case ACLK_STATUS_OFFLINE_PING_TIMEOUT:
            return "disconnected, ping timed out";

        case ACLK_STATUS_OFFLINE_RELOADING_CONFIG:
            return "disconnected, to reload config";

        case ACLK_STATUS_OFFLINE_POLL_ERROR:
            return "disconnected, poll() failed";

        case ACLK_STATUS_OFFLINE_NO_IO_PROGRESS:
            return "disconnected, no I/O progress on a ready socket";

        case ACLK_STATUS_OFFLINE_CONNECT_TIMEOUT:
            return "disconnected, timed out waiting for CONNACK";

        case ACLK_STATUS_OFFLINE_CLOSED_BY_REMOTE:
            return "disconnected, closed by remote end";

        case ACLK_STATUS_OFFLINE_SOCKET_ERROR:
            return "disconnected, socket error";

        case ACLK_STATUS_OFFLINE_MQTT_PROTOCOL_ERROR:
            return "disconnected, MQTT protocol error";

        case ACLK_STATUS_OFFLINE_WS_PROTOCOL_ERROR:
            return "disconnected, WebSockets protocol error";

        case ACLK_STATUS_OFFLINE_MESSAGE_TOO_BIG:
            return "disconnected, message too big";

        default:
            return "unknown status";
    }
}

void aclk_status_set(ACLK_STATUS status) {
    __atomic_store_n(&aclk_status, status, __ATOMIC_RELAXED);

    ND_LOG_STACK lgs[] = {
        ND_LOG_FIELD_UUID(NDF_MESSAGE_ID, &aclk_connection_msgid),
        ND_LOG_FIELD_END(),
    };
    ND_LOG_STACK_PUSH(lgs);

    nd_log(NDLS_DAEMON, status == ACLK_STATUS_CONNECTED ? NDLP_INFO : NDLP_ERR,
           "Netdata Cloud, ACLK connection status: %s", aclk_status_to_string());
}

const char *aclk_cloud_base_url = NULL;

/* Attempts to make a connection to MQTT broker over WSS
 * @param client instance of mqtt_wss_client
 * @return  0 - Successful Connection,
 *          <0 - Irrecoverable Error -> Kill ACLK,
 *          >0 - exit_initiated
 */
#define CLOUD_BASE_URL_READ_RETRY 30
#ifndef ACLK_DISABLE_CHALLENGE
// the MQTT credentials from the OTP exchange: heap-owned, the password wiped
static void aclk_otp_credentials_free(char **client_id, char **username, char **password)
{
    freez(*client_id);
    *client_id = NULL;
    freez(*username);
    *username = NULL;
    aclk_sensitive_free(password);
}
#endif

static int aclk_attempt_to_connect(mqtt_wss_client client)
{
    https_client_resp_t rc;

    url_t base_url;

#ifndef ACLK_DISABLE_CHALLENGE
    url_t auth_url;
    url_t mqtt_url;
#endif

    bool fallback_ipv4 = false;
    while (service_running(SERVICE_ACLK)) {
        aclk_cloud_base_url = cloud_config_url_get();
        if (aclk_cloud_base_url == NULL) {
            error_report("ACLK: cloud base URL is empty.");
            aclk_status_set(ACLK_STATUS_CANT_CONNECT_NO_CLOUD_URL);
            return -1;
        }

        if (aclk_block_till_recon_allowed()) {
            aclk_status_set(ACLK_STATUS_BLOCKED);
            return 1;
        }

        nd_log(NDLS_DAEMON, NDLP_DEBUG, "ACLK: attempting to connect now");

        memset(&base_url, 0, sizeof(url_t));
        if (url_parse(aclk_cloud_base_url, &base_url)) {
            aclk_status_set(ACLK_STATUS_CANT_CONNECT_INVALID_CLOUD_URL);
            error_report("ACLK: base URL '%s' cannot be parsed.", aclk_cloud_base_url);
            sleep(CLOUD_BASE_URL_READ_RETRY);
            url_t_destroy(&base_url);
            continue;
        }

        struct mqtt_connect_params mqtt_conn_params = {
            .clientid   = "anon",
            .username   = "anon",
            .password   = "anon",
            .will_topic = "lwt",
            .will_msg   = NULL,
            .will_flags = MQTT_WSS_PUB_QOS2,
            .keep_alive = 60,
            .drop_on_publish_fail = 1
        };

#ifndef ACLK_DISABLE_CHALLENGE
        if (aclk_env) {
            aclk_env_t_destroy(aclk_env);
            freez(aclk_env);
        }
        aclk_env = callocz(1, sizeof(aclk_env_t));

        rc = aclk_get_env(aclk_env, base_url.host, base_url.port, &fallback_ipv4);
        url_t_destroy(&base_url);
        if (rc != HTTPS_CLIENT_RESP_OK) {
            aclk_status_set((ACLK_STATUS)rc);
            aclk_env_t_destroy(aclk_env);
            freez(aclk_env);
            aclk_env = NULL;
            continue;
        }

        if (!service_running(SERVICE_ACLK)) {
            aclk_status_set(ACLK_STATUS_DISABLED);
            return 1;
        }

        if (aclk_env->encoding != ACLK_ENC_PROTO) {
            aclk_status_set(ACLK_STATUS_NO_OLD_PROTOCOL);
            error_report("ACLK: this agent can only use the new cloud protocol but cloud requested old one.");
            continue;
        }

        if (!aclk_env_has_capa("proto")) {
            aclk_status_set(ACLK_STATUS_NO_PROTOCOL_CAPABILITY);
            error_report("ACLK: can't use encoding=proto without at least \"proto\" capability.");
            continue;
        }

        nd_log(NDLS_DAEMON, NDLP_DEBUG,
               "ACLK: new ACLK protobuf protocol negotiated successfully (/env response).");

        memset(&auth_url, 0, sizeof(url_t));
        if (url_parse(aclk_env->auth_endpoint, &auth_url)) {
            aclk_status_set(ACLK_STATUS_INVALID_ENV_AUTH_URL);
            error_report("ACLK: parsing URL returned by env endpoint for authentication failed. \"%s\"", aclk_env->auth_endpoint);
            url_t_destroy(&auth_url);
            continue;
        }

        char *otp_client_id = NULL, *otp_username = NULL, *otp_password = NULL;
        rc = aclk_get_mqtt_otp(aclk_private_key, &otp_client_id, &otp_username, &otp_password, &auth_url, &fallback_ipv4);
        url_t_destroy(&auth_url);
        if (rc != HTTPS_CLIENT_RESP_OK) {
            aclk_status_set((ACLK_STATUS)rc);
            error_report("ACLK: error passing Challenge/Response to get OTP");
            continue;
        }
        mqtt_conn_params.clientid = otp_client_id;
        mqtt_conn_params.username = otp_username;
        mqtt_conn_params.password = otp_password;

        // aclk_get_topic moved here as during OTP we
        // generate the topic cache
        mqtt_conn_params.will_topic = aclk_get_topic(ACLK_TOPICID_AGENT_CONN);

        if (!mqtt_conn_params.will_topic) {
            aclk_status_set(ACLK_STATUS_NO_LWT_TOPIC);
            error_report("ACLK: couldn't get LWT topic. Will not send LWT.");
            aclk_otp_credentials_free(&otp_client_id, &otp_username, &otp_password);
            continue;
        }

        // Do the MQTT connection
        int trp = aclk_get_transport_idx(aclk_env);
        if (trp < 0) {
            aclk_status_set(ACLK_STATUS_INVALID_ENV_TRANSPORT_IDX);
            error_report("ACLK: cloud /env endpoint didn't return any transport usable by this agent.");
            aclk_otp_credentials_free(&otp_client_id, &otp_username, &otp_password);
            continue;
        }

        memset(&mqtt_url, 0, sizeof(url_t));
        if (url_parse(aclk_env->transports[trp]->endpoint, &mqtt_url)){
            aclk_status_set(ACLK_STATUS_INVALID_ENV_TRANSPORT_URL);
            error_report("ACLK: failed to parse target URL for /env trp idx %d \"%s\"", trp, aclk_env->transports[trp]->endpoint);
            url_t_destroy(&mqtt_url);
            aclk_otp_credentials_free(&otp_client_id, &otp_username, &otp_password);
            continue;
        }
#endif

        aclk_session_store(now_realtime_usec());

        mqtt_conn_params.will_msg = aclk_generate_lwt(&mqtt_conn_params.will_msg_len);

        int ssl_flags = cloud_config_insecure_get() ? MQTT_WSS_SSL_ALLOW_SELF_SIGNED : MQTT_WSS_SSL_CERT_CHECK_FULL;

        struct mqtt_wss_proxy proxy_conf = { .host = NULL, .port = 0, .username = NULL, .password = NULL, .proxy_destination = NULL, .type = MQTT_WSS_DIRECT };
        aclk_set_proxy(
            (char **)&proxy_conf.host,
            &proxy_conf.port,
            (char **)&proxy_conf.username,
            (char **)&proxy_conf.password,
            (char **)&proxy_conf.proxy_destination,
            &proxy_conf.type);

        int mqtt_service_rc = 0;
#ifdef ACLK_DISABLE_CHALLENGE
        int mqtt_rc = mqtt_wss_connect(client, base_url.host, base_url.port, &mqtt_conn_params, ssl_flags, &proxy_conf, &fallback_ipv4, &mqtt_service_rc);
        url_t_destroy(&base_url);
#else
        int mqtt_rc = mqtt_wss_connect(client, mqtt_url.host, mqtt_url.port, &mqtt_conn_params, ssl_flags, &proxy_conf, &fallback_ipv4, &mqtt_service_rc);
        url_t_destroy(&mqtt_url);

        aclk_otp_credentials_free(&otp_client_id, &otp_username, &otp_password);
#endif

        freez((char*)mqtt_conn_params.will_msg);
        freez((char*)proxy_conf.host);
        freez((char*)proxy_conf.username);
        char *proxy_password = (char *)proxy_conf.password;
        aclk_sensitive_free(&proxy_password);

        if (!mqtt_rc) {
            __atomic_store_n(&last_conn_time_mqtt, now_realtime_sec(), __ATOMIC_RELAXED);
            nd_log(NDLS_DAEMON, NDLP_INFO, "ACLK: connection successfully established");
            aclk_status_set(ACLK_STATUS_CONNECTED);
            nd_log(NDLS_ACCESS, NDLP_INFO, "ACLK CONNECTED");
            mqtt_connected_actions(client);
            fallback_ipv4 = false;
            return 0;
        }

        // A failure inside the service loop (watchdog drop, poll error, protocol error) carries a
        // specific cause; without this the status kept whatever the previous disconnect set.
        // Only that class is covered: the earlier setup failures (TCP connect, proxy, SSL setup,
        // SNI, mqtt_ng_connect) return via mqtt_rc and still leave a stale status.
        //
        // Note the ACLK_STATUS_OFFLINE_* strings all read "disconnected, ..." even though we never
        // reached a connection here. Log the phase explicitly so diagnosis is not misled; the
        // status strings themselves are left alone because Netdata Cloud may match on them.
        if (mqtt_service_rc) {
            aclk_status_set(aclk_status_from_mqtt_wss_rc(mqtt_service_rc));
            nd_log(NDLS_DAEMON, NDLP_ERR,
                   "ACLK: connection attempt failed before the link was established: %s",
                   aclk_status_to_string());
        }

        error_report("ACLK: connection failed");
    }

    aclk_status_set(ACLK_STATUS_DISABLED);
    return 1;
}

/**
 * Main agent cloud link thread
 *
 * This thread will simply call the main event loop that handles
 * pending requests - both inbound and outbound
 *
 * @param ptr is a pointer to the netdata_static_thread structure.
 *
 * @return It always returns NULL
 */
void aclk_main(void *ptr)
{
    struct netdata_static_thread *static_thread = ptr;

    worker_register("ACLK");
    worker_register_job_name(WORKER_ACLK_WAIT_CLAIMING, "wait claim");
    worker_register_job_name(WORKER_ACLK_CONNECT, "connect");
    worker_register_job_name(WORKER_ACLK_NODE_UPDATE, "node update");
    worker_register_job_name(WORKER_ACLK_HANDLE_CONNECTION, "handle connection");
    worker_register_job_name(WORKER_ACLK_DISCONNECTED, "disconnected");
    worker_register_job_name(WORKER_ACLK_CMD_DISCONNECT, "cmd disconnect");
    worker_register_job_name(WORKER_ACLK_CMD_TIMEOUT, "cmd timeout");
    worker_register_job_name(WORKER_ACLK_CMD_RELOAD_CONF, "cmd reload");
    worker_register_job_name(WORKER_ACLK_CMD_UNKNOWN, "cmd unknown");
    worker_register_job_name(WORKER_ACLK_SENT_PING, "sent ping");
    worker_register_job_name(WORKER_ACLK_POLL_ERROR, "poll error");
    worker_register_job_name(WORKER_ACLK_POLL_OK, "poll ok");
    worker_register_job_name(WORKER_ACLK_RX, "rx");
    worker_register_job_name(WORKER_ACLK_RX_ERROR, "rx error");
    worker_register_job_name(WORKER_ACLK_PROCESS_RAW, "p-raw");
    worker_register_job_name(WORKER_ACLK_PROCESS_HANDSHAKE, "p-handshake");
    worker_register_job_name(WORKER_ACLK_PROCESS_ESTABLISHED, "p-established");
    worker_register_job_name(WORKER_ACLK_PROCESS_ERROR, "p-error");
    worker_register_job_name(WORKER_ACLK_PROCESS_CLOSED_GRACEFULLY, "p-closed");
    worker_register_job_name(WORKER_ACLK_PROCESS_UNKNOWN, "p-unknown");
    worker_register_job_name(WORKER_ACLK_HANDLE_MQTT_INTERNAL, "mqtt internal");
    worker_register_job_name(WORKER_ACLK_TX, "tx");
    worker_register_job_name(WORKER_ACLK_TX_ERROR, "tx error");
    worker_register_job_name(WORKER_ACLK_TRY_SEND_ALL, "try send all");
    worker_register_job_name(WORKER_ACLK_HANDLE_INCOMING, "handle incoming");
    worker_register_job_name(WORKER_ACLK_CPT_CONNACK, "cpt connack");
    worker_register_job_name(WORKER_ACLK_CPT_PUBACK, "cpt puback");
    worker_register_job_name(WORKER_ACLK_CPT_PINGRESP, "cpt pingresp");
    worker_register_job_name(WORKER_ACLK_CPT_SUBACK, "cpt suback");
    worker_register_job_name(WORKER_ACLK_CPT_PUBLISH, "cpt publish");
    worker_register_job_name(WORKER_ACLK_CPT_DISCONNECT, "cpt disconnect");
    worker_register_job_name(WORKER_ACLK_CPT_UNKNOWN, "cpt unknown");
    worker_register_job_name(WORKER_ACLK_SEND_FRAGMENT, "send fragment");
    worker_register_job_name(WORKER_ACLK_MSG_CALLBACK, "msg callback");
    worker_register_job_name(WORKER_ACLK_WAITING_TO_CONNECT, "conn wait");
    worker_register_job_name(WORKER_ACLK_RECLAIM_MEMORY, "reclaim");
    worker_register_job_name(WORKER_ACLK_BUFFER_COMPACT, "compact");

    aclk_init_rx_msg_handlers();

    worker_is_busy(WORKER_ACLK_WAIT_CLAIMING);
    if (wait_till_agent_claim_ready())
        goto exit;

    if (!((mqttwss_client = mqtt_wss_new(msg_callback, puback_callback)))) {
        netdata_log_error("ACLK: Couldn't initialize MQTT_WSS network library");
        goto exit;
    }

#ifdef MQTT_WSS_DEBUG
    size_t default_ssl_log_filename_size = strlen(netdata_configured_log_dir) + strlen(DEFAULT_SSKEYLOGFILE_NAME) + 2;
    char *default_ssl_log_filename = mallocz(default_ssl_log_filename_size);
    snprintfz(default_ssl_log_filename, default_ssl_log_filename_size, "%s/%s", netdata_configured_log_dir, DEFAULT_SSKEYLOGFILE_NAME);
    ssl_log_filename = inicfg_get(&netdata_config, CONFIG_SECTION_CLOUD, "aclk ssl keylog file", default_ssl_log_filename);
    freez(default_ssl_log_filename);
    if (ssl_log_filename) {
        error_report("SSLKEYLOGFILE active (path:\"%s\")!", ssl_log_filename);
        mqtt_wss_set_SSL_CTX_keylog_cb(mqttwss_client, aclk_ssl_keylog_cb);
    }
#endif

    // Enable MQTT buffer growth if necessary
    size_t max_buf_size = MQTT_DEFAULT_MAX_BUF_SIZE;
    mqtt_wss_set_max_buf_size(mqttwss_client, max_buf_size);

    // Keep reconnecting and talking until our time has come
    // and the Grim Reaper (exit_initiated) calls
    netdata_log_info("ACLK: Starting ACLK query event loop");
    aclk_mqtt_client_set(mqttwss_client);
    bool client_to_reset = true;
    bool link_is_down;
    do {
        worker_is_busy(WORKER_ACLK_CONNECT);
        if (aclk_attempt_to_connect(mqttwss_client))
            goto exit_full;

        if (schedule_node_update) {
            worker_is_busy(WORKER_ACLK_NODE_UPDATE);
            schedule_node_state_update(localhost, 10);
            schedule_node_update = false;
        }

        worker_is_busy(WORKER_ACLK_HANDLE_CONNECTION);
        link_is_down = handle_connection(mqttwss_client) != 0;
        if (link_is_down) {
            worker_is_busy(WORKER_ACLK_DISCONNECTED);
            __atomic_store_n(&last_disconnect_time, now_realtime_sec(), __ATOMIC_RELAXED);
            aclk_set_disconnected();
            nd_log(NDLS_ACCESS, NDLP_WARNING, "ACLK DISCONNECTED");
        }
    } while (service_running(SERVICE_ACLK));
    aclk_mqtt_client_reset();
    // No need to reset the client again when exiting
    client_to_reset = false;
    worker_is_busy(WORKER_ACLK_DISCONNECTED);
    if (!link_is_down)
        aclk_graceful_disconnect(mqttwss_client);

#ifdef MQTT_WSS_DEBUG
    if (ssl_log_file)
        fclose(ssl_log_file);
#endif

exit_full:
    free_topic_cache();
    if (client_to_reset)
        aclk_mqtt_client_reset();
    // Last chance to read the counter: the graceful disconnect above kept servicing the connection
    // for a few seconds, and PUBACKs timing out in that window landed after the snapshot taken
    // when we went offline.
    aclk_cache_pubacks_timed_out();

    mqtt_wss_destroy(mqttwss_client);
exit:
    if (aclk_env) {
        aclk_env_t_destroy(aclk_env);
        freez(aclk_env);
    }
    static_thread->enabled = NETDATA_MAIN_THREAD_EXITED;
}

bool aclk_host_state_update_auto(RRDHOST *host) {
    int live;
    switch(rrdhost_ingestion_status(host)) {
        default:
        case RRDHOST_INGEST_STATUS_ARCHIVED:
        case RRDHOST_INGEST_STATUS_INITIALIZING:
        case RRDHOST_INGEST_STATUS_OFFLINE:
            live = 0;
            break;

        case RRDHOST_INGEST_STATUS_REPLICATING:
            // receiving replication
            // no need to send this to NC
            return false;

        case RRDHOST_INGEST_STATUS_ONLINE:
            // currently collecting data
            live = 1;
            break;
    }
    aclk_host_state_update(host, live, 1, NULL);
    return true;
}

void aclk_create_node_instance_job(RRDHOST *host)
{
    if (unlikely(!host))
        return;

    CLAIM_ID claim_id = claim_id_get();
    if (!claim_id_is_set(claim_id))
        return;

    aclk_query_t *query = aclk_query_new(REGISTER_NODE);
    int32_t hops =  rrdhost_ingestion_hops(host);
    RRDHOST_IDENTITY identity = rrdhost_identity_acquire(host);
    node_instance_creation_t node_instance_creation = {
        .hops = hops,
        .hostname = string2str(identity.hostname),
        .machine_guid = host->machine_guid,
        .claim_id = claim_id.str
    };

    query->data.bin_payload.topic = ACLK_TOPICID_CREATE_NODE;
    query->data.bin_payload.msg_name = "CreateNodeInstance";
    query->data.bin_payload.payload = generate_node_instance_creation(&query->data.bin_payload.size, &node_instance_creation);
    rrdhost_identity_release(&identity);

    if (unlikely(!query->data.bin_payload.payload)) {
        nd_log_daemon(NDLP_ERR, "ACLK: failed to generate CreateNodeInstance payload for host=%s", host->machine_guid);
        aclk_query_free(query);
        return;
    }

    nd_log_daemon(NDLP_DEBUG, "Queuing registration for host=%s, hops=%d", host->machine_guid, hops);

    aclk_add_job(query);
}

void aclk_update_node_instance_job(RRDHOST *host, int live, int queryable, struct aclk_sync_completion *sync_completion)
{
    if (unlikely(!host)) {
        if (sync_completion)
            aclk_sync_completion_signal(sync_completion);
        return;
    }

    CLAIM_ID claim_id = claim_id_get();
    if (!claim_id_is_set(claim_id)) {
        if (sync_completion)
            aclk_sync_completion_signal(sync_completion);
        return;
    }

    aclk_query_t *query = aclk_query_new(NODE_STATE_UPDATE);
    query->sync_completion = sync_completion;

    int32_t hops = rrdhost_ingestion_hops(host);
    node_instance_connection_t node_state_update = {
        .claim_id = claim_id.str,
        .hops = hops,
        .live = live,
        .queryable = queryable,
        .session_id = aclk_session_load()};

    char node_id[UUID_STR_LEN];
    uuid_unparse_lower(host->node_id.uuid, node_id);

    node_state_update.node_id = node_id;
    node_state_update.capabilities = aclk_get_node_instance_capas(host);

    query->data.bin_payload.topic = ACLK_TOPICID_NODE_CONN;
    query->data.bin_payload.msg_name = "UpdateNodeInstanceConnection";
    query->data.bin_payload.payload = generate_node_instance_connection(&query->data.bin_payload.size, &node_state_update);
    freez((void *)node_state_update.capabilities);

    if (unlikely(!query->data.bin_payload.payload)) {
        nd_log_daemon(NDLP_ERR, "ACLK: failed to generate UpdateNodeInstanceConnection payload for node=%s", node_id);
        aclk_query_free(query); // also signals query->sync_completion
        return;
    }

    nd_log_daemon(
        NDLP_DEBUG,
        "Queuing status update for node=%s, live=%d, hops=%d, queryable=%d",
        (char *)node_state_update.node_id,
        live,
        hops,
        queryable);

    aclk_add_job(query);
}

void aclk_host_state_update(RRDHOST *host, int live, int queryable, struct aclk_sync_completion *sync_completion)
{
    if (!aclk_online()) {
        if (sync_completion)
            aclk_sync_completion_signal(sync_completion);
        return;
    }

    if (uuid_is_null(host->node_id.uuid)) {
        aclk_create_node_instance_job(host);
        if (sync_completion)
            aclk_sync_completion_signal(sync_completion);
    }
    else
        aclk_update_node_instance_job(host, live, queryable, sync_completion);
}

void aclk_send_node_instances()
{
    RRDHOST *host;
    dfe_start_reentrant(rrdhost_root_index, host)
    {
        int live = rrdhost_ingestion_status(host) == RRDHOST_INGEST_STATUS_ONLINE ? 1 : 0;
        aclk_host_state_update(host, live, 1, NULL);
    }
    dfe_done(host);
}

int aclk_send_bin_msg(char *msg, size_t msg_len, enum aclk_topics subtopic, const char *msgname)
{
    return aclk_send_bin_message_subtopic_pid(mqttwss_client, msg, msg_len, subtopic, msgname, NULL);
}

static void fill_alert_status_for_host(BUFFER *wb, RRDHOST *host)
{
    struct aclk_sync_cfg_t *aclk_host_config = __atomic_load_n(&host->aclk_host_config, __ATOMIC_ACQUIRE);
    if (!aclk_host_config)
        return;

    buffer_sprintf(
        wb,
        "\n\t\tUpdates: %d"
        "\n\t\tCheckpoints: %d"
        "\n\t\tAlert count: %d"
        "\n\t\tAlert snapshot count: %d",
        aclk_alert_streaming_enabled(aclk_host_config),
        aclk_host_config->checkpoint_count,
        aclk_host_config->alert_count,
        aclk_host_config->snapshot_count);
}


extern usec_t publish_latency;

char *aclk_state(void)
{
    BUFFER *wb = buffer_create(1024, &netdata_buffers_statistics.buffers_aclk);
    struct tm *tmptr, tmbuf;
    char *ret;

    buffer_strcat(wb,
        "ACLK Available: Yes\n"
        "ACLK Version: 2\n"
        "Protocols Supported: Protobuf\n"
    );
    buffer_sprintf(wb, "Protocol Used: Protobuf\nMQTT Version: %d\nClaimed: ", 5);

    CLAIM_ID claim_id = claim_id_get();
    if (!claim_id_is_set(claim_id))
        buffer_strcat(wb, "No\n");
    else {
        const char *cloud_base_url = cloud_config_url_get();

        char proxy_display[512];
        aclk_proxy_get_full_display(proxy_display, sizeof(proxy_display));

        usec_t latency = __atomic_load_n(&publish_latency, __ATOMIC_RELAXED);
        char latency_str[64];
        duration_snprintf(latency_str, sizeof(latency_str), (int64_t) latency, "us", true);
        buffer_sprintf(wb, "Yes\nClaimed Id: %s\nCloud URL: %s\nACLK Proxy: %s\nPublish Latency: %s\n", claim_id.str, cloud_base_url ? cloud_base_url : "null", proxy_display, latency_str);
    }

    bool aclk_is_online = aclk_online();

    struct mqtt_wss_stats aclk_stats;
    if (aclk_is_online)
        aclk_stats = aclk_statistics();

    int connection_counter = __atomic_load_n(&aclk_connection_counter, __ATOMIC_RELAXED);
    time_t last_conn_time_mqtt_snapshot = __atomic_load_n(&last_conn_time_mqtt, __ATOMIC_RELAXED);
    time_t last_conn_time_appl_snapshot = __atomic_load_n(&last_conn_time_appl, __ATOMIC_RELAXED);
    time_t last_disconnect_time_snapshot = __atomic_load_n(&last_disconnect_time, __ATOMIC_RELAXED);
    time_t next_connection_attempt_snapshot = __atomic_load_n(&next_connection_attempt, __ATOMIC_RELAXED);
    float last_backoff_value_snapshot;
    __atomic_load(&last_backoff_value, &last_backoff_value_snapshot, __ATOMIC_RELAXED);
    bool disable_runtime = __atomic_load_n(&aclk_disable_runtime, __ATOMIC_RELAXED);

    buffer_sprintf(wb, "Online: %s\nReconnect count: %d\nBanned By Cloud: %s\n", aclk_is_online ? "Yes" : "No", connection_counter > 0 ? (connection_counter - 1) : 0, disable_runtime ? "Yes" : "No");
    if (last_conn_time_mqtt_snapshot && ((tmptr = localtime_r(&last_conn_time_mqtt_snapshot, &tmbuf))) ) {
        char timebuf[26];
        strftime(timebuf, 26, "%Y-%m-%d %H:%M:%S", tmptr);
        buffer_sprintf(wb, "Last Connection Time: %s\n", timebuf);
    }
    if (last_conn_time_appl_snapshot && ((tmptr = localtime_r(&last_conn_time_appl_snapshot, &tmbuf))) ) {
        char timebuf[26];
        strftime(timebuf, 26, "%Y-%m-%d %H:%M:%S", tmptr);
        buffer_sprintf(wb, "Last Connection Time + %d PUBACKs received: %s\n", ACLK_PUBACKS_CONN_STABLE, timebuf);
    }
    if (last_disconnect_time_snapshot && ((tmptr = localtime_r(&last_disconnect_time_snapshot, &tmbuf))) ) {
        char timebuf[26];
        strftime(timebuf, 26, "%Y-%m-%d %H:%M:%S", tmptr);
        buffer_sprintf(wb, "Last Disconnect Time: %s\n", timebuf);
    }
    if (!aclk_is_online && next_connection_attempt_snapshot && ((tmptr = localtime_r(&next_connection_attempt_snapshot, &tmbuf))) ) {
        char timebuf[26];
        strftime(timebuf, 26, "%Y-%m-%d %H:%M:%S", tmptr);
        buffer_sprintf(wb, "Next Connection Attempt At: %s\nLast Backoff: %.3f", timebuf, last_backoff_value_snapshot);
    }

    if (aclk_is_online) {
        int rcvd_cloud_msgs = __atomic_load_n(&aclk_rcvd_cloud_msgs, __ATOMIC_RELAXED);
        int pubacks_per_conn = __atomic_load_n(&aclk_pubacks_per_conn, __ATOMIC_RELAXED);
        // the first three are per-connection; the timeout counter is not reset on reconnect,
        // so it is labelled to say so rather than reading as another current-connection value
        buffer_sprintf(wb, "Received Cloud MQTT Messages: %d\nMQTT Messages Confirmed by Remote Broker (PUBACKs): %d\nPending PUBACKS: %d\nMQTT Messages Dropped Without a PUBACK (since start): %d\nServer Receive Maximum: %u\n",
                       rcvd_cloud_msgs, pubacks_per_conn, aclk_stats.mqtt.packets_waiting_puback,
                       aclk_stats.mqtt.packets_timed_out,
                       (unsigned)aclk_stats.mqtt.rx_maximum);

        RRDHOST *host;
        rrd_rdlock();
        rrdhost_foreach_read(host) {
            buffer_sprintf(wb, "\n\n> Node Instance for mGUID: \"%s\" hostname \"%s\"\n", host->machine_guid, rrdhost_hostname(host));

            buffer_strcat(wb, "\tClaimed ID: ");
            claim_id = rrdhost_claim_id_get(host);
            if(claim_id_is_set(claim_id))
                buffer_strcat(wb, claim_id.str);
            else
                buffer_strcat(wb, "null");

            if (UUIDiszero(host->node_id))
                buffer_strcat(wb, "\n\tNode ID: null\n");
            else {
                char node_id_str[UUID_STR_LEN];
                uuid_unparse_lower(host->node_id.uuid, node_id_str);
                buffer_sprintf(wb, "\n\tNode ID: %s\n", node_id_str);
            }

            buffer_sprintf(wb, "\tStreaming Hops: %d\n\tRelationship: %s",
                           rrdhost_ingestion_hops(host),
                           host == localhost ? "self" : "child");

            if (host != localhost)
                buffer_sprintf(wb, "\n\tStreaming Connection Live: %s", host->receiver ? "true" : "false");

            buffer_strcat(wb, "\n\tAlert Streaming Status:");
            fill_alert_status_for_host(wb, host);
        }
        rrd_rdunlock();
    }
    else {
        // Offline, the per-connection values above describe a connection that is gone and are
        // omitted rather than printed as zeros, which would read as current readings. The timeout
        // counter is cumulative though, so it is still reported - from the cache, for the same
        // reason aclk_state_json() does. Leading newline because the offline branch above ends
        // without one.
        buffer_sprintf(wb, "\nMQTT Messages Dropped Without a PUBACK (since start): %u\n",
                       (unsigned)__atomic_load_n(&aclk_pubacks_timed_out_since_start, __ATOMIC_RELAXED));
    }

    ret = strdupz(buffer_tostring(wb));
    buffer_free(wb);
    return ret;
}

static void fill_alert_status_for_host_json(json_object *obj, RRDHOST *host)
{
    struct aclk_sync_cfg_t *aclk_host_config = __atomic_load_n(&host->aclk_host_config, __ATOMIC_ACQUIRE);
    if (!aclk_host_config)
        return;

    json_object *tmp = json_object_new_int(aclk_alert_streaming_enabled(aclk_host_config));
    json_object_object_add(obj, "updates", tmp);

    tmp = json_object_new_int(aclk_host_config->checkpoint_count);
    json_object_object_add(obj, "checkpoint-count", tmp);

    tmp = json_object_new_int(aclk_host_config->alert_count);
    json_object_object_add(obj, "alert-count", tmp);

    tmp = json_object_new_int(aclk_host_config->snapshot_count);
    json_object_object_add(obj, "alert-snapshot-count", tmp);
    tmp = json_object_new_int64(calculate_node_alert_version(aclk_host_config->host));
    json_object_object_add(obj, "alert-version", tmp);
}

static json_object *timestamp_to_json(const time_t *t)
{
    struct tm *tmptr, tmbuf;
    if (*t && ((tmptr = gmtime_r(t, &tmbuf))) ) {
        char timebuf[26];
        strftime(timebuf, 26, "%Y-%m-%d %H:%M:%S", tmptr);
        return json_object_new_string(timebuf);
    }
    return NULL;
}

char *aclk_state_json(void)
{

    bool aclk_is_online = aclk_online();

    // Only read the live stats while online - see aclk_pubacks_timed_out_since_start for why the
    // offline path must not reach mqttwss_client. Offline, every gauge published below describes a
    // connection that no longer exists and must read 0 anyway.
    struct mqtt_wss_stats aclk_stats;

    if (aclk_is_online)
        aclk_stats = aclk_statistics();
    else
        memset(&aclk_stats, 0, sizeof(aclk_stats));

    json_object *tmp, *grp, *msg = json_object_new_object();

    tmp = json_object_new_boolean(1);
    json_object_object_add(msg, "aclk-available", tmp);

    tmp = json_object_new_int(2);
    json_object_object_add(msg, "aclk-version", tmp);

    grp = json_object_new_array();
    tmp = json_object_new_string("Protobuf");
    json_object_array_add(grp, tmp);
    json_object_object_add(msg, "protocols-supported", grp);

    CLAIM_ID claim_id = claim_id_get();
    tmp = json_object_new_boolean(claim_id_is_set(claim_id));
    json_object_object_add(msg, "agent-claimed", tmp);

    if (claim_id_is_set(claim_id))
        tmp = json_object_new_string(claim_id.str);
    else
        tmp = NULL;
    json_object_object_add(msg, "claimed-id", tmp);

    const char *cloud_base_url = cloud_config_url_get();
    tmp = cloud_base_url ? json_object_new_string(cloud_base_url) : NULL;
    json_object_object_add(msg, "cloud-url", tmp);

    {
        char proxy_display[512];
        aclk_proxy_get_full_display(proxy_display, sizeof(proxy_display));
        tmp = json_object_new_string(proxy_display);
        json_object_object_add(msg, "aclk_proxy", tmp);
    }

    usec_t latency = __atomic_load_n(&publish_latency, __ATOMIC_RELAXED);
    tmp =json_object_new_int64((int64_t) latency);
    json_object_object_add(msg, "publish_latency_us", tmp);

    tmp = json_object_new_boolean(aclk_is_online);
    json_object_object_add(msg, "online", tmp);

    tmp = json_object_new_string("Protobuf");
    json_object_object_add(msg, "used-cloud-protocol", tmp);

    tmp = json_object_new_int(5);
    json_object_object_add(msg, "mqtt-version", tmp);

    tmp = json_object_new_int(__atomic_load_n(&aclk_rcvd_cloud_msgs, __ATOMIC_RELAXED));
    json_object_object_add(msg, "received-app-layer-msgs", tmp);

    tmp = json_object_new_int(__atomic_load_n(&aclk_pubacks_per_conn, __ATOMIC_RELAXED));
    json_object_object_add(msg, "received-mqtt-pubacks", tmp);

    tmp = json_object_new_int((int32_t) aclk_stats.mqtt.packets_waiting_puback);
    json_object_object_add(msg, "pending-mqtt-pubacks", tmp);

    // Cumulative, so it must survive a disconnect: zeroing it with the rest would report no PUBACK
    // timeouts at all exactly when an operator reads this to find out why the link dropped.
    uint32_t pubacks_timed_out = aclk_is_online ?
        (uint32_t)aclk_stats.mqtt.packets_timed_out :
        __atomic_load_n(&aclk_pubacks_timed_out_since_start, __ATOMIC_RELAXED);
    tmp = json_object_new_int((int32_t) pubacks_timed_out);
    json_object_object_add(msg, "timed-out-mqtt-pubacks-since-start", tmp);

    tmp = json_object_new_int((int32_t) aclk_stats.mqtt.rx_maximum);
    json_object_object_add(msg, "server-receive-maximum", tmp);

    int connection_counter = __atomic_load_n(&aclk_connection_counter, __ATOMIC_RELAXED);
    tmp = json_object_new_int(connection_counter > 0 ? (connection_counter - 1) : 0);
    json_object_object_add(msg, "reconnect-count", tmp);

    time_t last_conn_time_mqtt_snapshot = __atomic_load_n(&last_conn_time_mqtt, __ATOMIC_RELAXED);
    time_t last_conn_time_appl_snapshot = __atomic_load_n(&last_conn_time_appl, __ATOMIC_RELAXED);
    time_t last_disconnect_time_snapshot = __atomic_load_n(&last_disconnect_time, __ATOMIC_RELAXED);
    time_t next_connection_attempt_snapshot = __atomic_load_n(&next_connection_attempt, __ATOMIC_RELAXED);
    json_object_object_add(msg, "last-connect-time-utc", timestamp_to_json(&last_conn_time_mqtt_snapshot));
    json_object_object_add(msg, "last-connect-time-puback-utc", timestamp_to_json(&last_conn_time_appl_snapshot));
    json_object_object_add(msg, "last-disconnect-time-utc", timestamp_to_json(&last_disconnect_time_snapshot));
    json_object_object_add(msg, "next-connection-attempt-utc", !aclk_is_online ? timestamp_to_json(&next_connection_attempt_snapshot) : NULL);
    tmp = NULL;
    float last_backoff_value_snapshot;
    __atomic_load(&last_backoff_value, &last_backoff_value_snapshot, __ATOMIC_RELAXED);
    if (!aclk_is_online && last_backoff_value_snapshot)
        tmp = json_object_new_double(last_backoff_value_snapshot);
    json_object_object_add(msg, "last-backoff-value", tmp);

    tmp = json_object_new_boolean(__atomic_load_n(&aclk_disable_runtime, __ATOMIC_RELAXED));
    json_object_object_add(msg, "banned-by-cloud", tmp);

    grp = json_object_new_array();

    RRDHOST *host;
    rrd_rdlock();
    rrdhost_foreach_read(host) {
        json_object *nodeinstance = json_object_new_object();

        tmp = json_object_new_string(rrdhost_hostname(host));
        json_object_object_add(nodeinstance, "hostname", tmp);

        tmp = json_object_new_string(host->machine_guid);
        json_object_object_add(nodeinstance, "mguid", tmp);

        claim_id = rrdhost_claim_id_get(host);
        if(claim_id_is_set(claim_id)) {
            tmp = json_object_new_string(claim_id.str);
            json_object_object_add(nodeinstance, "claimed_id", tmp);
        } else
            json_object_object_add(nodeinstance, "claimed_id", NULL);

        if (UUIDiszero(host->node_id)) {
            json_object_object_add(nodeinstance, "node-id", NULL);
        } else {
            char node_id_str[UUID_STR_LEN];
            uuid_unparse_lower(host->node_id.uuid, node_id_str);
            tmp = json_object_new_string(node_id_str);
            json_object_object_add(nodeinstance, "node-id", tmp);
        }

        tmp = json_object_new_int(rrdhost_ingestion_hops(host));
        json_object_object_add(nodeinstance, "streaming-hops", tmp);

        tmp = json_object_new_string(host == localhost ? "self" : "child");
        json_object_object_add(nodeinstance, "relationship", tmp);

        tmp = json_object_new_boolean((host->receiver || host == localhost));
        json_object_object_add(nodeinstance, "streaming-online", tmp);

        tmp = json_object_new_object();
        fill_alert_status_for_host_json(tmp, host);
        json_object_object_add(nodeinstance, "alert-sync-status", tmp);

        json_object_array_add(grp, nodeinstance);
    }
    rrd_rdunlock();
    json_object_object_add(msg, "node-instances", grp);

    char *str = strdupz(json_object_to_json_string_ext(msg, JSON_C_TO_STRING_PLAIN));
    json_object_put(msg);
    return str;
}

void add_aclk_host_labels(RRDLABELS *labels) {
    rrdlabels_add(labels, "_aclk_available", "true", RRDLABEL_SRC_AUTO|RRDLABEL_SRC_ACLK);
    ACLK_PROXY_TYPE aclk_proxy;
    char *proxy_str;
    aclk_get_proxy(&aclk_proxy, false);

    switch(aclk_proxy) {
        case PROXY_TYPE_SOCKS5:
            proxy_str = "SOCKS5";
            break;
        case PROXY_TYPE_SOCKS5H:
            proxy_str = "SOCKS5H";
            break;
        case PROXY_TYPE_HTTP:
            proxy_str = "HTTP";
            break;
        default:
            proxy_str = "none";
            break;
    }

    rrdlabels_add(labels, "_mqtt_version", "5", RRDLABEL_SRC_AUTO);
    rrdlabels_add(labels, "_aclk_proxy", proxy_str, RRDLABEL_SRC_AUTO);
    rrdlabels_add(labels, "_aclk_ng_new_cloud_protocol", "true", RRDLABEL_SRC_AUTO|RRDLABEL_SRC_ACLK);
}

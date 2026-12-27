// SPDX-License-Identifier: GPL-3.0-or-later

#include "common_public.h"

#define MQTT_NG_MSGGEN_OK         0
// MQTT_NG_MSGGEN_USER_ERROR means parameters given to this function
// do not make sense or are out of MQTT specs
#define MQTT_NG_MSGGEN_USER_ERROR  1
#define MQTT_NG_MSGGEN_BUFFER_OOM  2
#define MQTT_NG_MSGGEN_MSG_TOO_BIG 3

struct mqtt_ng_client;

/* Converts integer to MQTT Variable Byte Integer as per 1.5.5 of MQTT 5 specs
 * @param input value to be converted
 * @param output pointer to memory where output will be written to. Must allow up to 4 bytes to be written.
 * @return number of bytes written to output or <= 0 if error in which case contents of output are undefined
 */
int uint32_to_mqtt_vbi(uint32_t input, unsigned char *output);

struct mqtt_lwt_properties {
    char *will_topic;
    free_fnc_t will_topic_free;

    void *will_message;
    free_fnc_t will_message_free;
    size_t will_message_size;

    int will_qos;
    int will_retain;
};

struct mqtt_auth_properties {
    char *client_id;
    free_fnc_t client_id_free;
    char *username;
    free_fnc_t username_free;
    char *password;
    free_fnc_t password_free;
};

int mqtt_ng_connect(struct mqtt_ng_client *client,
                    struct mqtt_auth_properties *auth,
                    struct mqtt_lwt_properties *lwt,
                    uint16_t keep_alive);

/* Publish an MQTT message.
 *
 * Ownership and cleanup on return:
 *  - MQTT_NG_MSGGEN_OK: msg is attached to the transaction buffer and freed
 *    via msg_free after the packet is ack'd; *packet_id is set to the queued
 *    packet id. The caller must not free msg.
 *  - Any non-OK return (MQTT_NG_MSGGEN_MSG_TOO_BIG, MQTT_NG_MSGGEN_BUFFER_OOM,
 *    ...): msg is NOT consumed -- ownership stays with the caller, who must
 *    invoke msg_free. *packet_id must be treated as undefined: the generator
 *    may have written a transient value before rolling back, so callers that
 *    care should reset it to a sentinel (e.g. 0) on the failure path.
 *
 * topic_free: ownership of topic is handled internally by the transaction
 *  buffer on the success path. On failure the topic may or may not have been
 *  attached depending on where generation failed; current callers must pass
 *  topic_free=NULL until the rollback path is made symmetric.
 */
int mqtt_ng_publish(struct mqtt_ng_client *client,
                    char *topic,
                    free_fnc_t topic_free,
                    void *msg,
                    free_fnc_t msg_free,
                    size_t msg_len,
                    uint8_t publish_flags,
                    uint16_t *packet_id);

/* QoS1 complete-topic publication; source is consumed only on OK, including its window and release callback.
 * A failed enqueue leaves it wholly with the caller. packet_id is required. No topic alias state is changed.
 */
int mqtt_ng_publish_source(struct mqtt_ng_client *client, const char *topic, struct mqtt_payload_source *source,
                            uint8_t publish_flags, uint16_t *packet_id);
bool mqtt_ng_payload_failed(const struct mqtt_ng_client *client);
int mqtt_ng_source_unittest(void);

struct mqtt_sub {
    char *topic;
    // Pass NULL. Rollback may free the topic before a generation retry.
    free_fnc_t topic_free;
    uint8_t options;
};

int mqtt_ng_subscribe(struct mqtt_ng_client *client, struct mqtt_sub *subscriptions, size_t subscription_count);

// Queues a PINGREQ and records the monotonic time it was requested.
int mqtt_ng_ping(struct mqtt_ng_client *client);

// Monotonic time the outstanding PINGREQ was requested, or 0 when none is waiting for its PINGRESP.
usec_t mqtt_ng_ping_requested_ut(struct mqtt_ng_client *client);

// Monotonic time the outstanding PINGREQ was completely handed to the WebSocket layer, or 0 while
// it is still queued (or none is outstanding).
usec_t mqtt_ng_ping_submitted_ut(struct mqtt_ng_client *client);

// Forgets the outstanding PINGREQ, including one still queued for sending.
void mqtt_ng_ping_reset(struct mqtt_ng_client *client);

typedef ssize_t (*mqtt_ng_send_fnc_t)(void *user_ctx, const void* buf, size_t len);

struct mqtt_ng_init {
    rbuf_t data_in;
    mqtt_ng_send_fnc_t data_out_fnc;
    void *user_ctx;

    void (*puback_callback)(uint16_t packet_id);
    void (*connack_callback)(void* user_ctx, int connack_reply);
    void (*msg_callback)(const char *topic, const void *msg, size_t msglen, int qos);
};

struct mqtt_ng_client *mqtt_ng_init(struct mqtt_ng_init *settings);

void mqtt_ng_destroy(struct mqtt_ng_client *client);

int mqtt_ng_disconnect(struct mqtt_ng_client *client, uint8_t reason_code);

int mqtt_ng_sync(struct mqtt_ng_client *client);

// Monotonic time the last complete MQTT message was written.
usec_t mqtt_ng_last_send_ut(struct mqtt_ng_client *client);

void mqtt_ng_set_max_mem(struct mqtt_ng_client *client, size_t bytes);

void mqtt_ng_get_stats(struct mqtt_ng_client *client, struct mqtt_ng_stats *stats);

int mqtt_ng_set_topic_alias(struct mqtt_ng_client *client, const char *topic);

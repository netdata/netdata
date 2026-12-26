// SPDX-License-Identifier: GPL-3.0-or-later

#include "libnetdata/libnetdata.h"

#include "ws_client.h"
#include "common_internal.h"
#include "aclk_mqtt_workers.h"

const char *websocket_upgrage_hdr = "GET /mqtt HTTP/1.1\x0D\x0A"
                              "Host: %s\x0D\x0A"
                              "Upgrade: websocket\x0D\x0A"
                              "Connection: Upgrade\x0D\x0A"
                              "Sec-WebSocket-Key: %s\x0D\x0A"
                              "Origin: \x0D\x0A"
                              "Sec-WebSocket-Protocol: mqtt\x0D\x0A"
                              "Sec-WebSocket-Version: 13\x0D\x0A\x0D\x0A";

const char *mqtt_protoid = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11";

#define DEFAULT_RINGBUFFER_SIZE (1024*128)
#define MAX_MQTT_INPUT_BUFFER_SIZE (16*1024*1024)

ws_client *ws_client_new(size_t buf_size, char **host)
{
    if(!host)
        return NULL;

    ws_client *client = callocz(1, sizeof(ws_client));
    client->host = host;

    size_t size = buf_size ? buf_size : DEFAULT_RINGBUFFER_SIZE;
    size_t mqtt_input_size = (size > MAX_MQTT_INPUT_BUFFER_SIZE) ? MAX_MQTT_INPUT_BUFFER_SIZE : size;

    // Fixed: raw WebSocket read staging; dynamic growth is only needed after payload decoding.
    client->buf_read = rbuf_create(size, size);
    // Fixed: staging for outgoing frames. ws_client_send() writes only what fits and
    // reports a short count, which the caller turns into back-pressure (POLLOUT), so
    // growth would only add memory.
    client->buf_write = rbuf_create(size, size);
    client->buf_to_mqtt = rbuf_create(mqtt_input_size, MAX_MQTT_INPUT_BUFFER_SIZE);

    return client;
}

void ws_client_free_headers(ws_client *client)
{
    struct http_header *ptr = client->hs.headers;

    while (ptr) {
        struct http_header *tmp = ptr;
        ptr = ptr->next;
        freez(tmp);
    }

    client->hs.headers = NULL;
    client->hs.headers_tail = NULL;
    client->hs.hdr_count = 0;
}

static void ws_client_rx_free_specific_data(ws_client *client)
{
    switch (client->rx.opcode) {
        case WS_OP_CONNECTION_CLOSE:
            freez(client->rx.specific_data.op_close.reason);
            break;
        case WS_OP_PING:
            freez(client->rx.specific_data.ping_msg);
            break;
        default:
            break;
    }

    // clear all of it: the members share storage and the next frame can be of another type
    memset(&client->rx.specific_data, 0, sizeof(client->rx.specific_data));
}

void ws_client_destroy(ws_client *client)
{
    ws_client_free_headers(client);
    ws_client_rx_free_specific_data(client);
    freez(client->hs.nonce_reply);
    freez(client->hs.http_reply_msg);
    rbuf_free(client->buf_read);
    rbuf_free(client->buf_write);
    rbuf_free(client->buf_to_mqtt);
    freez(client);
}

void ws_client_reset(ws_client *client)
{
    ws_client_free_headers(client);
    ws_client_rx_free_specific_data(client);
    freez(client->hs.nonce_reply);
    client->hs.nonce_reply = NULL;

    freez(client->hs.http_reply_msg);
    client->hs.http_reply_msg = NULL;
    client->hs.http_code = 0;
    client->hs.http_11 = false;

    rbuf_flush(client->buf_read);
    rbuf_flush(client->buf_write);
    rbuf_flush(client->buf_to_mqtt);

    client->state = WS_RAW;
    client->hs.hdr_state = WS_HDR_HTTP;
    // Reconnect can happen mid-frame, so clear partial RX frame state too.
    client->rx.parse_state = WS_FIRST_2BYTES;
    client->rx.opcode = 0;
    client->rx.remote_closed = false;
    client->rx.payload_length = 0;
    client->rx.payload_processed = 0;
}

#define MAX_HTTP_HDR_COUNT 128
int ws_client_add_http_header(ws_client *client, struct http_header *hdr)
{
    if (client->hs.hdr_count > MAX_HTTP_HDR_COUNT) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Too many HTTP response header fields");
        return -1;
    }

    if (client->hs.headers)
        client->hs.headers_tail->next = hdr;
    else
        client->hs.headers = hdr;

    client->hs.headers_tail = hdr;
    client->hs.hdr_count++;

    return 0;
}

int ws_client_want_write(const ws_client *client)
{
    return rbuf_bytes_available(client->buf_write);
}

#define WEBSOCKET_NONCE_SIZE 16
#define TEMP_BUF_SIZE 4096
int ws_client_start_handshake(ws_client *client)
{
    unsigned char nonce[WEBSOCKET_NONCE_SIZE];
    char nonce_b64[256];
    char second[TEMP_BUF_SIZE];
    unsigned int md_len;
    unsigned char digest[EVP_MAX_MD_SIZE];  // EVP_MAX_MD_SIZE ensures enough space
    EVP_MD_CTX *md_ctx;
    const EVP_MD *md;
    int rc = 1;

    client->rx.remote_closed = false;

    if(!client->host || !*client->host) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Hostname has not been set. We should not be able to come here!");
        return 1;
    }

    // Generate a random 16-byte nonce
    os_random_bytes(nonce, sizeof(nonce));

    // Initialize the digest context
#if (OPENSSL_VERSION_NUMBER < OPENSSL_VERSION_110)
    md_ctx = EVP_MD_CTX_create();
#else
    md_ctx = EVP_MD_CTX_new();
#endif
    if (md_ctx == NULL) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Can't create EVP_MD context");
        return 1;
    }

    md = EVP_sha1();  // Use SHA-1 for WebSocket handshake
    if (!md) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Unknown message digest SHA-1");
        goto exit_with_error;
    }

    (void) netdata_base64_encode((unsigned char *) nonce_b64, nonce, WEBSOCKET_NONCE_SIZE);

    // Format and push the upgrade header to the write buffer
    int bytes = snprintf(second, TEMP_BUF_SIZE, websocket_upgrage_hdr, *client->host, nonce_b64);
    if (bytes < 0 || bytes >= TEMP_BUF_SIZE) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: The WebSocket upgrade request does not fit in %d bytes.", TEMP_BUF_SIZE);
        goto exit_with_error;
    }
    if(rbuf_bytes_free(client->buf_write) < (size_t)bytes) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Write buffer capacity too low.");
        goto exit_with_error;
    }
    rbuf_push(client->buf_write, second, bytes);

    client->state = WS_HANDSHAKE;

    // Create the expected Sec-WebSocket-Accept value
    bytes = snprintf(second, TEMP_BUF_SIZE, "%s%s", nonce_b64, mqtt_protoid);

    if (!EVP_DigestInit_ex(md_ctx, md, NULL)) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Failed to initialize digest context");
        goto exit_with_error;
    }

    if (!EVP_DigestUpdate(md_ctx, second, bytes)) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Failed to update digest");
        goto exit_with_error;
    }

    if (!EVP_DigestFinal_ex(md_ctx, digest, &md_len)) {
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Failed to finalize digest");
        goto exit_with_error;
    }

    (void) netdata_base64_encode((unsigned char *) nonce_b64, digest, md_len);

    freez(client->hs.nonce_reply);
    client->hs.nonce_reply = strdupz(nonce_b64);
    rc = 0;

exit_with_error:
#if (OPENSSL_VERSION_NUMBER < OPENSSL_VERSION_110)
    EVP_MD_CTX_destroy(md_ctx);
#else
    EVP_MD_CTX_free(md_ctx);
#endif

    return rc;
}

#define BUF_READ_CHECK_AT_LEAST(x)                                                                                     \
    if (rbuf_bytes_available(client->buf_read) < x)                                                                    \
        return WS_CLIENT_NEED_MORE_BYTES;

#define MAX_HTTP_LINE_LENGTH (1024 * 4)
#define HTTP_SC_LENGTH 4 // "XXX " http status code as C string
#define WS_CLIENT_HTTP_HDR "HTTP/1.1 "
#define WS_CLIENT_HTTP_HDR_10 "HTTP/1.0 " // same length as WS_CLIENT_HTTP_HDR
#define WS_CONN_ACCEPT "sec-websocket-accept"
#define HTTP_HDR_SEPARATOR ":"
#define WS_NONCE_STRLEN_B64 28
#define WS_HTTP_NEWLINE "\r\n"
#define HTTP_HEADER_NAME_MAX_LEN 256
#if HTTP_HEADER_NAME_MAX_LEN > MAX_HTTP_LINE_LENGTH
#error "Buffer too small"
#endif
#if WS_NONCE_STRLEN_B64 > MAX_HTTP_LINE_LENGTH
#error "Buffer too small"
#endif

#define HTTP_HDR_LINE_CHECK_LIMIT(x)                                                                                   \
    if ((x) >= MAX_HTTP_LINE_LENGTH) {                                                                                 \
        nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: HTTP line received is too long. Maximum is %zu", (size_t)MAX_HTTP_LINE_LENGTH);                         \
        return WS_CLIENT_PROTOCOL_ERROR;                                                                               \
    }

// Copies a peer-supplied string for logging: at most dst_size - 1 bytes, anything but printable ASCII replaced by '?'.
// Non-ASCII is masked too, so C1 controls (raw or UTF-8 encoded) never reach the log and truncation cannot split a
// UTF-8 sequence.
static const char *ws_client_log_safe(char *dst, size_t dst_size, const char *src)
{
    size_t i = 0;
    for (; src && i < dst_size - 1 && src[i]; i++) {
        unsigned char c = (unsigned char)src[i];
        dst[i] = (c < 0x20 || c > 0x7e) ? '?' : (char)c;
    }
    dst[i] = '\0';
    return dst;
}

#define WS_LOG_VALUE_MAX 128

// Decides a fully parsed upgrade reply: 0 when it completes the handshake, otherwise -1 with the
// reason in err. The status is checked first: an ingress or proxy that does not upgrade answers
// with its own status and usually no accept header, and that status is what explains the failure.
int ws_client_check_handshake_reply(const ws_client *client, char *err, size_t err_size)
{
    char v1[WS_LOG_VALUE_MAX], v2[WS_LOG_VALUE_MAX];

    if (client->hs.http_code != 101) {
        const char *server = NULL;
        for (const struct http_header *h = client->hs.headers; h && !server; h = h->next)
            if (!strcmp(h->key, "server"))
                server = h->value;

        snprintfz(err, err_size, "HTTP return code not 101. Received %d with msg \"%s\"%s%s%s.",
                  client->hs.http_code,
                  ws_client_log_safe(v1, sizeof(v1), client->hs.http_reply_msg),
                  server ? " (server: \"" : "",
                  server ? ws_client_log_safe(v2, sizeof(v2), server) : "",
                  server ? "\")" : "");
        return -1;
    }

    // an upgrade exists only in HTTP/1.1
    if (!client->hs.http_11) {
        snprintfz(err, err_size, "Received HTTP/1.0 101 reply; a WebSocket upgrade requires HTTP/1.1");
        return -1;
    }

    // every accept header must match; a reply without one is not an upgrade
    bool accepted = false;
    for (const struct http_header *h = client->hs.headers; h; h = h->next) {
        if (strcmp(h->key, WS_CONN_ACCEPT))
            continue;

        if (strcmp(client->hs.nonce_reply, h->value)) {
            snprintfz(err, err_size, "Received NONCE \"%s\" does not match expected nonce of \"%s\"",
                      ws_client_log_safe(v1, sizeof(v1), h->value), client->hs.nonce_reply);
            return -1;
        }
        accepted = true;
    }

    if (!accepted) {
        snprintfz(err, err_size, "Missing " WS_CONN_ACCEPT " header");
        return -1;
    }

    return 0;
}

int ws_client_parse_handshake_resp(ws_client *client)
{
    char buf[HTTP_SC_LENGTH];
    size_t idx_crlf, idx_sep;
    char *ptr;
    size_t bytes;

    switch (client->hs.hdr_state) {
        case WS_HDR_HTTP:
            // a proxy may answer an HTTP/1.1 request with an HTTP/1.0 error; parse it so its status is reported
            BUF_READ_CHECK_AT_LEAST(strlen(WS_CLIENT_HTTP_HDR))
            if (!rbuf_memcmp_n(client->buf_read, WS_CLIENT_HTTP_HDR, strlen(WS_CLIENT_HTTP_HDR)))
                client->hs.http_11 = true;
            else if (!rbuf_memcmp_n(client->buf_read, WS_CLIENT_HTTP_HDR_10, strlen(WS_CLIENT_HTTP_HDR_10)))
                client->hs.http_11 = false;
            else {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Expected \"HTTP/1.1\" or \"HTTP/1.0\" status line");
                rbuf_flush(client->buf_read);
                return WS_CLIENT_PROTOCOL_ERROR;
            }
            rbuf_bump_tail(client->buf_read, strlen(WS_CLIENT_HTTP_HDR));
            client->hs.hdr_state = WS_HDR_RC;
            break;

        case WS_HDR_RC:
            BUF_READ_CHECK_AT_LEAST(HTTP_SC_LENGTH); // "XXX " http return code
            rbuf_pop(client->buf_read, buf, HTTP_SC_LENGTH);
            if (buf[HTTP_SC_LENGTH - 1] != 0x20) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: HTTP status code received is not terminated by space (0x20)");
                return WS_CLIENT_PROTOCOL_ERROR;
            }
            buf[HTTP_SC_LENGTH - 1] = 0;
            client->hs.http_code = atoi(buf);
            if (client->hs.http_code < 100 || client->hs.http_code >= 600) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: HTTP status code received not in valid range 100-600");
                return WS_CLIENT_PROTOCOL_ERROR;
            }
            client->hs.hdr_state = WS_HDR_ENDLINE;
            break;

        case WS_HDR_ENDLINE:
            ptr = rbuf_find_bytes(client->buf_read, WS_HTTP_NEWLINE, strlen(WS_HTTP_NEWLINE), &idx_crlf);
            if (!ptr) {
                bytes = rbuf_bytes_available(client->buf_read);
                HTTP_HDR_LINE_CHECK_LIMIT(bytes);
                return WS_CLIENT_NEED_MORE_BYTES;
            }
            HTTP_HDR_LINE_CHECK_LIMIT(idx_crlf);

            client->hs.http_reply_msg = mallocz(idx_crlf+1);
            rbuf_pop(client->buf_read, client->hs.http_reply_msg, idx_crlf);
            client->hs.http_reply_msg[idx_crlf] = 0;
            rbuf_bump_tail(client->buf_read, strlen(WS_HTTP_NEWLINE));
            client->hs.hdr_state = WS_HDR_PARSE_HEADERS;
            break;

        case WS_HDR_PARSE_HEADERS:
            ptr = rbuf_find_bytes(client->buf_read, WS_HTTP_NEWLINE, strlen(WS_HTTP_NEWLINE), &idx_crlf);
            if (!ptr) {
                bytes = rbuf_bytes_available(client->buf_read);
                HTTP_HDR_LINE_CHECK_LIMIT(bytes);
                return WS_CLIENT_NEED_MORE_BYTES;
            }
            HTTP_HDR_LINE_CHECK_LIMIT(idx_crlf);

            if (!idx_crlf) { // empty line, header end
                rbuf_bump_tail(client->buf_read, strlen(WS_HTTP_NEWLINE));
                client->hs.hdr_state = WS_HDR_PARSE_DONE;
                return 0;
            }

            // field-name ":" OWS field-value OWS (RFC 9112 5): the value may be empty and the
            // whitespace around it is optional, so a proxy's "Server:" line does not fail the
            // handshake before its status is reported
            ptr = rbuf_find_bytes(client->buf_read, HTTP_HDR_SEPARATOR, strlen(HTTP_HDR_SEPARATOR), &idx_sep);
            if (!ptr || idx_sep > idx_crlf) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Expected HTTP hdr field key/value separator \":\" before endline in non empty HTTP header line");
                return WS_CLIENT_PROTOCOL_ERROR;
            }

            if (idx_sep > HTTP_HEADER_NAME_MAX_LEN) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: HTTP header too long (%zu)", idx_sep);
                return WS_CLIENT_PROTOCOL_ERROR;
            }

            size_t value_len = idx_crlf - idx_sep - strlen(HTTP_HDR_SEPARATOR);

            // key, its \0, value, its \0
            struct http_header *hdr = callocz(1, sizeof(struct http_header) + idx_sep + 1 + value_len + 1);
            hdr->key = ((char*)hdr) + sizeof(struct http_header);
            hdr->value = hdr->key + idx_sep + 1;

            rbuf_pop(client->buf_read, hdr->key, idx_sep);
            rbuf_bump_tail(client->buf_read, strlen(HTTP_HDR_SEPARATOR));

            rbuf_pop(client->buf_read, hdr->value, value_len);
            rbuf_bump_tail(client->buf_read, strlen(WS_HTTP_NEWLINE));

            size_t ows = 0;
            while (ows < value_len && (hdr->value[ows] == ' ' || hdr->value[ows] == '\t'))
                ows++;
            while (value_len > ows && (hdr->value[value_len - 1] == ' ' || hdr->value[value_len - 1] == '\t'))
                value_len--;
            memmove(hdr->value, hdr->value + ows, value_len - ows);
            hdr->value[value_len - ows] = '\0';

            for (int i = 0; hdr->key[i]; i++)
                hdr->key[i] = tolower((uint8_t)hdr->key[i]);

            if (ws_client_add_http_header(client, hdr)) {
                freez(hdr);
                return WS_CLIENT_PROTOCOL_ERROR;
            }

            break;

        case WS_HDR_PARSE_DONE: {
            char err[512];
            if (ws_client_check_handshake_reply(client, err, sizeof(err))) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: %s", err);
                return WS_CLIENT_PROTOCOL_ERROR;
            }

            client->state = WS_ESTABLISHED;
            client->hs.hdr_state = WS_HDR_ALL_DONE;
            nd_log(NDLS_DAEMON, NDLP_INFO, "ACLK: Websocket Connection Accepted By Server");
            return WS_CLIENT_PARSING_DONE;
        }

        case WS_HDR_ALL_DONE:
            nd_log(NDLS_DAEMON, NDLP_CRIT, "ACLK: This is error we should never come here!");
            return WS_CLIENT_PROTOCOL_ERROR;
    }
    return 0;
}

#define BYTE_MSB          0x80
#define WS_FINAL_FRAG     BYTE_MSB
#define WS_RESERVED_BITS  0x70
#define WS_OPCODE_MASK    0x0f
#define WS_OPCODE_CONTROL 0x08 // set in the opcodes of control frames
#define WS_MAX_CONTROL_PAYLOAD 125 // RFC 6455 5.5
#define WS_PAYLOAD_MASKED BYTE_MSB

static size_t get_ws_hdr_size(size_t payload_size)
{
    size_t hdr_len = 2 + 4 /*mask*/;
    if(payload_size > 125)
        hdr_len += 2;
    if(payload_size > 65535)
        hdr_len += 6;
    return hdr_len;
}

// Copy `len` bytes from `src` to `dst`, applying the client-to-server mask [RFC6455 5.3].
// `stream_pos` is the offset of src[0] inside the frame payload; it selects the mask byte
// to start from, so a payload split across a ringbuffer wrap keeps the mask phase.
//
// Copying and masking in one pass, at word width, matters more than it looks: this runs
// inside the mqtt_ng hdr-buffer lock, which mqtt_ng_sync() holds across the whole send
// path while every query thread waits to publish.
static void ws_mask_copy(char *dst, const char *src, size_t len, const char mask[4], size_t stream_pos)
{
    // the mask repeats every 4 bytes and 4 divides sizeof(uint64_t), so one mask word
    // built at stream_pos stays valid for every 8-byte block after it
    uint8_t mask_bytes[sizeof(uint64_t)];
    for (size_t i = 0; i < sizeof(mask_bytes); i++)
        mask_bytes[i] = (uint8_t)mask[(stream_pos + i) & 3];

    uint64_t mask_word;
    memcpy(&mask_word, mask_bytes, sizeof(mask_word));

    size_t i = 0;
    for (; i + sizeof(uint64_t) <= len; i += sizeof(uint64_t)) {
        uint64_t word;
        // memcpy for the unaligned load/store: compilers turn these into single
        // instructions, and it keeps the code endian- and alignment-agnostic
        memcpy(&word, &src[i], sizeof(word));
        word ^= mask_word;
        memcpy(&dst[i], &word, sizeof(word));
    }

    for (; i < len; i++)
        dst[i] = src[i] ^ mask[(stream_pos + i) & 3];
}

#define MAX_POSSIBLE_HDR_LEN 14
int ws_client_send(const ws_client *client, enum websocket_opcode frame_type, const char *data, size_t size)
{
    // TODO maybe? implement fragmenting, it is not necessary though
    // as both tested MQTT brokers have no reuirement of one MQTT envelope
    // be equal to one WebSockets envelope. Therefore there is no need to send
    // one big MQTT message as single fragmented WebSocket envelope
    char hdr[MAX_POSSIBLE_HDR_LEN];
    char *ptr = hdr;

    size_t w_buff_free = rbuf_bytes_free(client->buf_write);
    size_t hdr_len = get_ws_hdr_size(size);

    if (w_buff_free < hdr_len * 2)
        return 0;

    if (w_buff_free < (hdr_len + size)) {
        size = w_buff_free - hdr_len;
        hdr_len = get_ws_hdr_size(size);
        // the actual needed header size might decrease if we cut number of bytes
        // if decrease of size crosses 65535 or 125 boundary
        // but I can live with that at least for now
        // worst case is we have 6 more bytes we could have written
        // no bigus dealus
    }

    *ptr++ = frame_type | WS_FINAL_FRAG;

    //generate length
    *ptr = WS_PAYLOAD_MASKED;
    if (size > 65535) {
        *ptr++ |= 0x7f;
        uint64_t be = htobe64(size);
        memcpy(ptr, (void *)&be, sizeof(be));
        ptr += sizeof(be);
    } else if (size > 125) {
        *ptr++ |= 0x7e;
        uint16_t be = htobe16(size);
        memcpy(ptr, (void *)&be, sizeof(be));
        ptr += sizeof(be);
    } else
        *ptr++ |= size;

    char *mask = ptr;
    uint32_t mask32 = os_random32() + 1;
    memcpy(mask, &mask32, sizeof(mask32));

    rbuf_push(client->buf_write, hdr, hdr_len);

    if (!size)
        return 0;

    // copy and mask data into the write ringbuffer
    size_t size_written = 0;
    while (size_written < size) {
        size_t writable_bytes;
        char *w_ptr = rbuf_get_linear_insert_range(client->buf_write, &writable_bytes);
        if(!w_ptr || !writable_bytes)
            break;

        // the linear range can be larger than what is left of the payload, and after a
        // wrap it can also be larger than what is left while still being <= size
        if (writable_bytes > size - size_written)
            writable_bytes = size - size_written;

        ws_mask_copy(w_ptr, &data[size_written], writable_bytes, mask, size_written);
        rbuf_bump_head(client->buf_write, writable_bytes);

        size_written += writable_bytes;
    }
    return (int)size_written;
}

static int check_opcode(enum websocket_opcode oc)
{
    switch(oc) {
        case WS_OP_BINARY_FRAME:
        case WS_OP_CONNECTION_CLOSE:
        case WS_OP_PING:
            return 0;
        case WS_OP_CONTINUATION_FRAME:
            nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: WS_OP_CONTINUATION_FRAME NOT IMPLEMENTED YET!!!!");
            return WS_CLIENT_PROTOCOL_ERROR;
        case WS_OP_TEXT_FRAME:
            nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: WS_OP_TEXT_FRAME NOT IMPLEMENTED YET!!!!");
            return 0;
        case WS_OP_PONG:
            nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: WS_OP_PONG NOT IMPLEMENTED YET!!!!");
            return 0;
        default:
            return WS_CLIENT_PROTOCOL_ERROR;
    }
}

static void ws_client_rx_post_hdr_state(ws_client *client)
{
    switch(client->rx.opcode) {
        case WS_OP_BINARY_FRAME:
            client->rx.parse_state = WS_PAYLOAD_DATA;
            break;
        case WS_OP_CONNECTION_CLOSE:
            client->rx.parse_state = WS_PAYLOAD_CONNECTION_CLOSE;
            break;
        case WS_OP_PING:
            client->rx.parse_state = WS_PAYLOAD_PING_REQ_PAYLOAD;
            break;
        default:
            client->rx.parse_state = WS_PAYLOAD_SKIP_UNKNOWN_PAYLOAD;
            break;
    }
}

#define LONGEST_POSSIBLE_HDR_PART 8
int ws_client_process_rx_ws(ws_client *client)
{
    char buf[LONGEST_POSSIBLE_HDR_PART];
    size_t size;
    switch (client->rx.parse_state) {
        case WS_FIRST_2BYTES:
            BUF_READ_CHECK_AT_LEAST(2);
            rbuf_pop(client->buf_read, buf, 2);
            client->rx.opcode = buf[0] & WS_OPCODE_MASK;

            if (buf[0] & WS_RESERVED_BITS) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: WebSocket frame with reserved bits set, no extension was negotiated");
                return WS_CLIENT_PROTOCOL_ERROR;
            }

            if (!(buf[0] & WS_FINAL_FRAG)) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Not supporting fragmented messages yet!");
                return WS_CLIENT_PROTOCOL_ERROR;
            }

            if (check_opcode(client->rx.opcode) == WS_CLIENT_PROTOCOL_ERROR)
                return WS_CLIENT_PROTOCOL_ERROR;

            if (buf[1] & (char)WS_PAYLOAD_MASKED) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Mask is not allowed in Server->Client Websocket direction.");
                return WS_CLIENT_PROTOCOL_ERROR;
            }

            if ((client->rx.opcode & WS_OPCODE_CONTROL) && buf[1] > WS_MAX_CONTROL_PAYLOAD) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: WebSocket control frame (opcode %d) payload too big, maximum allowed %d bytes",
                       (int)client->rx.opcode, WS_MAX_CONTROL_PAYLOAD);
                return WS_CLIENT_PROTOCOL_ERROR;
            }

            switch (buf[1]) {
                case 127:
                    client->rx.parse_state = WS_PAYLOAD_EXTENDED_64;
                    break;
                case 126:
                    client->rx.parse_state = WS_PAYLOAD_EXTENDED_16;
                    break;
                default:
                    client->rx.payload_length = buf[1];
                    ws_client_rx_post_hdr_state(client);
            }
            break;
        case WS_PAYLOAD_EXTENDED_16:
            BUF_READ_CHECK_AT_LEAST(2);
            rbuf_pop(client->buf_read, buf, 2);
            uint16_t payload_length16;
            memcpy(&payload_length16, buf, sizeof(payload_length16));
            client->rx.payload_length = be16toh(payload_length16);
            ws_client_rx_post_hdr_state(client);
            break;
        case WS_PAYLOAD_EXTENDED_64:
            BUF_READ_CHECK_AT_LEAST(LONGEST_POSSIBLE_HDR_PART);
            rbuf_pop(client->buf_read, buf, LONGEST_POSSIBLE_HDR_PART);
            uint64_t payload_length64;
            memcpy(&payload_length64, buf, sizeof(payload_length64));
            client->rx.payload_length = be64toh(payload_length64);
            ws_client_rx_post_hdr_state(client);
            break;
        case WS_PAYLOAD_DATA:
            // TODO not pretty?
            while (client->rx.payload_processed < client->rx.payload_length) {
                uint64_t remaining = client->rx.payload_length - client->rx.payload_processed;
                if (!rbuf_bytes_available(client->buf_read))
                    return WS_CLIENT_NEED_MORE_BYTES;
                char *insert = rbuf_get_linear_insert_range(client->buf_to_mqtt, &size);
                if (!insert) {
                    nd_log(NDLS_DAEMON, NDLP_ERR,
                           "ACLK: inbound WebSocket MQTT buffer full! Cannot process payload of %"PRIu64" bytes "
                           "(processed %"PRIu64"/%"PRIu64"). Buffer capacity: %zu bytes, max capacity: %zu bytes",
                           remaining, client->rx.payload_processed, client->rx.payload_length,
                           rbuf_get_capacity(client->buf_to_mqtt), rbuf_get_max_capacity(client->buf_to_mqtt));
                    return WS_CLIENT_BUFFER_FULL;
                }
                size = (size_t)MIN((uint64_t)size, remaining);
                size = rbuf_pop(client->buf_read, insert, size);
                rbuf_bump_head(client->buf_to_mqtt, size);
                client->rx.payload_processed += size;
            }
            client->rx.parse_state = WS_PACKET_DONE;
            break;
        case WS_PAYLOAD_CONNECTION_CLOSE:
            // for WS_OP_CONNECTION_CLOSE allowed is
            // a) empty payload
            // b) 2byte reason code
            // c) 2byte reason code followed by message
            if (client->rx.payload_length == 1) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: WebScoket CONNECTION_CLOSE can't have payload of size 1");
                return WS_CLIENT_PROTOCOL_ERROR;
            }
            client->rx.remote_closed = true;
            if (!client->rx.payload_length) {
                nd_log(NDLS_DAEMON, NDLP_INFO, "ACLK: WebSocket server closed the connection without giving reason.");
                client->rx.parse_state = WS_PACKET_DONE;
                break;
            }
            client->rx.parse_state = WS_PAYLOAD_CONNECTION_CLOSE_EC;
            break;
        case WS_PAYLOAD_CONNECTION_CLOSE_EC:
            BUF_READ_CHECK_AT_LEAST(sizeof(uint16_t));

            rbuf_pop(client->buf_read, buf, sizeof(uint16_t));
            uint16_t close_code;
            memcpy(&close_code, buf, sizeof(close_code));
            client->rx.specific_data.op_close.ec = be16toh(close_code);
            client->rx.payload_processed += sizeof(uint16_t);

            client->rx.remote_closed = true;
            if(client->rx.payload_processed == client->rx.payload_length) {
                nd_log(NDLS_DAEMON, NDLP_INFO, "ACLK: WebSocket server closed the connection with EC=%d. Without message.",
                    client->rx.specific_data.op_close.ec);
                client->rx.parse_state = WS_PACKET_DONE;
                break;
            }
            client->rx.parse_state = WS_PAYLOAD_CONNECTION_CLOSE_MSG;
            break;
        case WS_PAYLOAD_CONNECTION_CLOSE_MSG: {
            size_t close_reason_length = (size_t)(client->rx.payload_length - sizeof(uint16_t));
            if (!client->rx.specific_data.op_close.reason)
                client->rx.specific_data.op_close.reason = mallocz(close_reason_length + 1);

            while (client->rx.payload_processed < client->rx.payload_length) {
                if (!rbuf_bytes_available(client->buf_read))
                    return WS_CLIENT_NEED_MORE_BYTES;
                client->rx.payload_processed += rbuf_pop(client->buf_read,
                                                         &client->rx.specific_data.op_close.reason[client->rx.payload_processed - sizeof(uint16_t)],
                                                         client->rx.payload_length - client->rx.payload_processed);
            }
            client->rx.specific_data.op_close.reason[close_reason_length] = 0;
            nd_log(NDLS_DAEMON, NDLP_INFO, "ACLK: WebSocket server closed the connection with EC=%d and reason \"%s\"",
                client->rx.specific_data.op_close.ec,
                client->rx.specific_data.op_close.reason);
            freez(client->rx.specific_data.op_close.reason);
            client->rx.remote_closed = true;
            client->rx.specific_data.op_close.reason = NULL;
            client->rx.parse_state = WS_PACKET_DONE;
            break;
        }
        case WS_PAYLOAD_SKIP_UNKNOWN_PAYLOAD:
            // the payload may be larger than buf_read, so drop it as it arrives
            size = (size_t)MIN(client->rx.payload_length - client->rx.payload_processed,
                               (uint64_t)rbuf_bytes_available(client->buf_read));
            rbuf_bump_tail(client->buf_read, size);
            client->rx.payload_processed += size;
            if (client->rx.payload_processed < client->rx.payload_length)
                return WS_CLIENT_NEED_MORE_BYTES;
            nd_log(NDLS_DAEMON, NDLP_WARNING, "ACLK: Skipping Websocket Packet of unsupported/unknown type");
            client->rx.parse_state = WS_PACKET_DONE;
            return WS_CLIENT_PARSING_DONE;
        case WS_PAYLOAD_PING_REQ_PAYLOAD:
            if (client->rx.payload_length > rbuf_get_capacity(client->buf_read) / 2) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Ping payload too big! Received %"PRIu64" bytes, maximum allowed %zu bytes (buffer capacity: %zu bytes)",
                       client->rx.payload_length, rbuf_get_capacity(client->buf_read) / 2, rbuf_get_capacity(client->buf_read));
                return WS_CLIENT_INTERNAL_ERROR;
            }
            BUF_READ_CHECK_AT_LEAST(client->rx.payload_length);
            client->rx.specific_data.ping_msg = mallocz(client->rx.payload_length);
            rbuf_pop(client->buf_read, client->rx.specific_data.ping_msg, client->rx.payload_length);
            // TODO schedule this instead of sending right away
            // then attempt to send as soon as buffer space clears up
            size = ws_client_send(client, WS_OP_PONG, client->rx.specific_data.ping_msg, client->rx.payload_length);
            ws_client_rx_free_specific_data(client);
            if (size != client->rx.payload_length) {
                nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Unable to send the PONG as one packet back. Closing connection.");
                return WS_CLIENT_PROTOCOL_ERROR;
            }
            client->rx.parse_state = WS_PACKET_DONE;
            return WS_CLIENT_PARSING_DONE;
        case WS_PACKET_DONE:
            client->rx.parse_state = WS_FIRST_2BYTES;
            client->rx.payload_processed = 0;
            if (client->rx.opcode == WS_OP_CONNECTION_CLOSE) {
                if(client->rx.remote_closed)
                    return WS_CLIENT_CONNECTION_REMOTE_CLOSED;
                else
                    return WS_CLIENT_CONNECTION_CLOSED;
            }
            return WS_CLIENT_PARSING_DONE;
        default:
            nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Unknown parse state");
            return WS_CLIENT_INTERNAL_ERROR;
    }
    return 0;
}

int ws_client_process(ws_client *client)
{
    int ret;
    switch(client->state) {
        case WS_RAW:
            worker_is_busy(WORKER_ACLK_PROCESS_RAW);
            if (ws_client_start_handshake(client))
                return WS_CLIENT_INTERNAL_ERROR;
            return WS_CLIENT_NEED_MORE_BYTES;
        case WS_HANDSHAKE:
            worker_is_busy(WORKER_ACLK_PROCESS_HANDSHAKE);
            do {
                ret = ws_client_parse_handshake_resp(client);
                if (ret == WS_CLIENT_PROTOCOL_ERROR)
                    client->state = WS_ERROR;
                if (ret == WS_CLIENT_PARSING_DONE && client->state == WS_ESTABLISHED)
                    ret = WS_CLIENT_NEED_MORE_BYTES;
            } while (!ret);
            break;
        case WS_ESTABLISHED:
            worker_is_busy(WORKER_ACLK_PROCESS_ESTABLISHED);
            do {
                ret = ws_client_process_rx_ws(client);
                switch(ret) {
                    case WS_CLIENT_PROTOCOL_ERROR:
                        client->state = WS_ERROR;
                        break;
                    case WS_CLIENT_CONNECTION_REMOTE_CLOSED:
                        client->state = WS_CONN_CLOSED_GRACEFUL_BY_REMOTE;
                        break;
                    case WS_CLIENT_CONNECTION_CLOSED:
                        client->state = WS_CONN_CLOSED_GRACEFUL;
                        break;
                    default:
                        break;
                }
                // if ret == 0 we can continue parsing
                // if ret == WS_CLIENT_PARSING_DONE we processed
                //    one websocket packet and attempt processing
                //    next one if data available in the buffer
            } while (!ret || ret == WS_CLIENT_PARSING_DONE);
            break;
        case WS_ERROR:
            worker_is_busy(WORKER_ACLK_PROCESS_ERROR);
            nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: ws_client is in error state. Restart the connection!");
            return WS_CLIENT_PROTOCOL_ERROR;
        case WS_CONN_CLOSED_GRACEFUL:
            worker_is_busy(WORKER_ACLK_PROCESS_CLOSED_GRACEFULLY);
            nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Connection has been gracefully closed.");
            return WS_CLIENT_CONNECTION_CLOSED;
        case WS_CONN_CLOSED_GRACEFUL_BY_REMOTE:
            worker_is_busy(WORKER_ACLK_PROCESS_CLOSED_GRACEFULLY);
            nd_log(NDLS_DAEMON, NDLP_ERR, "ACLK: Connection has been gracefully closed by remote end.");
            return WS_CLIENT_CONNECTION_REMOTE_CLOSED;
        default:
            worker_is_busy(WORKER_ACLK_PROCESS_UNKNOWN);
            nd_log(NDLS_DAEMON, NDLP_CRIT, "ACLK: Unknown connection state! Probably memory corruption.");
            return WS_CLIENT_INTERNAL_ERROR;
    }
    return ret;
}

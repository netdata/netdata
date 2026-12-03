// SPDX-License-Identifier: GPL-3.0-or-later

#include "daemon/daemon-service.h"
#include "websocket-internal.h"

// Ask for the removal of a client. The client is freed by websocket_thread_remove_requested_clients(),
// so it is safe to call this while processing the client, or while iterating the clients of the thread.
//
// This must not use the command pipe: the websocket thread is its only reader,
// so when the pipe is full, the thread would wait for itself.
void websocket_thread_request_client_removal(WS_CLIENT *wsc) {
    WEBSOCKET_THREAD *wth = wsc->wth;

    internal_fatal(wth->tid != gettid_cached(), "Function %s() should only be used by the websocket thread", __FUNCTION__ );

    if(wsc->remove_requested)
        return;

    wsc->remove_requested = true;
    wsc->remove_next = wth->clients_to_remove;
    wth->clients_to_remove = wsc;
}

static void websocket_thread_client_socket_error(WEBSOCKET_THREAD *wth __maybe_unused, WS_CLIENT *wsc) {
    internal_fatal(wth->tid != gettid_cached(), "Function %s() should only be used by the websocket thread", __FUNCTION__ );

    worker_is_busy(WORKERS_WEBSOCKET_SOCK_ERROR);

    // Note: on_disconnect will be called in websocket_thread_remove_client
    websocket_thread_request_client_removal(wsc);
}

// Add a client to a thread's poll
static bool websocket_thread_add_client(WEBSOCKET_THREAD *wth, WS_CLIENT *wsc) {
    internal_fatal(wth->tid != gettid_cached(), "Function %s() should only be used by the websocket thread", __FUNCTION__ );

    // Initialize compression with the parsed options
    websocket_compression_init(wsc);
    websocket_decompression_init(wsc);

    // Add client to the poll - use the socket fd directly
    bool added = nd_poll_add(wth->ndpl, wsc->sock.fd, ND_POLL_READ, wsc);
    if(!added) {
        websocket_error(wsc, "Failed to add client to poll");
        return false;
    }

    // Add client to the thread's client list
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(wth->clients, wsc, prev, next);

    return true;
}

static void websocket_thread_remove_client(WEBSOCKET_THREAD *wth, WS_CLIENT *wsc, bool have_lock) {
    internal_fatal(wth->tid != gettid_cached(), "Function %s() should only be used by the websocket thread", __FUNCTION__ );

    // Notify the protocol handler that the client is being disconnected
    if (wsc->on_disconnect) {
        wsc->on_disconnect(wsc);
    }

    // send a close frame (it won't do it if not allowed by the protocol)
    websocket_protocol_send_close(wsc, WS_CLOSE_NORMAL, "Connection closed by server");

    // If already in a closing state, just flush any pending data
    websocket_write_data(wsc);

    // Remove client from the poll - use socket fd directly
    nd_poll_del(wth->ndpl, wsc->sock.fd);

    websocket_decompression_cleanup(wsc);
    websocket_compression_cleanup(wsc);

    // Remove client from the thread's client list
    DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(wth->clients, wsc, prev, next);

    // Lock the thread clients
    if(!have_lock)
        spinlock_lock(&wth->clients_spinlock);

    if(wth->clients_current > 0)
        wth->clients_current--;

    // Release the thread clients lock
    if(!have_lock)
        spinlock_unlock(&wth->clients_spinlock);

    websocket_client_free(wsc);
}

// Remove the clients websocket_thread_request_client_removal() has been called for
static void websocket_thread_remove_requested_clients(WEBSOCKET_THREAD *wth) {
    while(wth->clients_to_remove) {
        worker_is_busy(WORKERS_WEBSOCKET_CMD_DEL);

        // remove_requested stays set, so that the client cannot be added again to the list while it is being removed
        WS_CLIENT *wsc = wth->clients_to_remove;
        wth->clients_to_remove = wsc->remove_next;
        wsc->remove_next = NULL;

        websocket_thread_remove_client(wth, wsc, false);
    }
}

// Update a client's poll event flags
bool websocket_thread_update_client_poll_flags(WS_CLIENT *wsc) {
    if(!wsc || !wsc->wth || wsc->sock.fd < 0)
        return false;

    internal_fatal(wsc->wth->tid != gettid_cached(), "Function %s() should only be used by the websocket thread", __FUNCTION__ );

    nd_poll_event_t events = wsc->flush_and_remove_client ? 0 : ND_POLL_READ;
    if(cbuffer_next_unsafe(&wsc->out_buffer, NULL) > 0)
        events |= ND_POLL_WRITE;

    // Update poll events
    bool updated = nd_poll_upd(wsc->wth->ndpl, wsc->sock.fd, events);
    if(!updated)
        websocket_error(wsc, "Failed to update poll events for client");

    return updated;
}

struct pipe_header {
    uint8_t cmd;
    union {
        uint32_t id;
        uint32_t len;
    };
};

_Static_assert(sizeof(struct pipe_header) == 8, "websocket command header layout changed");

static void websocket_thread_close_command_pipe(WEBSOCKET_THREAD *wth) {
    if(wth->cmd.pipe[PIPE_READ] != -1) {
        if(wth->ndpl && !nd_poll_del(wth->ndpl, wth->cmd.pipe[PIPE_READ]))
            netdata_log_error("WEBSOCKET[%zu]: Failed to remove command socket from poll", wth->id);

#if defined(OS_WINDOWS)
        sock_close(wth->cmd.pipe[PIPE_READ]);
#else
        close(wth->cmd.pipe[PIPE_READ]);
#endif
        wth->cmd.pipe[PIPE_READ] = -1;
    }

    if(wth->cmd.pipe[PIPE_WRITE] != -1) {
#if defined(OS_WINDOWS)
        sock_close(wth->cmd.pipe[PIPE_WRITE]);
#else
        close(wth->cmd.pipe[PIPE_WRITE]);
#endif
        wth->cmd.pipe[PIPE_WRITE] = -1;
    }
    wth->cmd.partial_header_bytes = 0;
}

static void websocket_thread_close_command_pipe_write(WEBSOCKET_THREAD *wth) {
    if(wth->cmd.pipe[PIPE_WRITE] != -1) {
#if defined(OS_WINDOWS)
        sock_close(wth->cmd.pipe[PIPE_WRITE]);
#else
        close(wth->cmd.pipe[PIPE_WRITE]);
#endif
        wth->cmd.pipe[PIPE_WRITE] = -1;
    }
}

static ssize_t websocket_wakeup_send(int fd, const void *buffer, size_t size) {
#if defined(OS_WINDOWS)
    if (size > INT_MAX)
        return -1;
    int rc = send((SOCKET)(uintptr_t)(unsigned)fd, buffer, (int)size, 0);
    if (rc == SOCKET_ERROR) {
        int error = WSAGetLastError();
        errno = error == WSAEWOULDBLOCK ? EAGAIN : error == WSAEINTR ? EINTR : EIO;
        return -1;
    }
    return rc;
#else
    return write(fd, buffer, size);
#endif
}

static ssize_t websocket_wakeup_recv(int fd, void *buffer, size_t size) {
#if defined(OS_WINDOWS)
    if (size > INT_MAX)
        size = INT_MAX;
    int rc = recv((SOCKET)(uintptr_t)(unsigned)fd, buffer, (int)size, 0);
    if (rc == SOCKET_ERROR) {
        int error = WSAGetLastError();
        errno = error == WSAEWOULDBLOCK ? EAGAIN : error == WSAEINTR ? EINTR : EIO;
        return -1;
    }
    return rc;
#else
    return read(fd, buffer, size);
#endif
}

static ssize_t write_pipe_block(int fd, const void *buffer, size_t size) {
    const char *buf = buffer;
    ssize_t total_written = 0;

    while (total_written < (ssize_t) size) {
        ssize_t bytes = websocket_wakeup_send(fd, buf + total_written, size - total_written);

        if (bytes < 0) {
            if (errno == EINTR)
                continue;
            if (errno == EAGAIN || errno == EWOULDBLOCK)
                return total_written;
            return -1;
        }
        else if (bytes == 0)
            return total_written;

        total_written += bytes;
    }

    return total_written;
}

// Send command to a thread
bool websocket_thread_send_command(WEBSOCKET_THREAD *wth, uint8_t cmd, uint32_t id) {
    if(!wth || wth->cmd.pipe[PIPE_WRITE] == -1) {
        netdata_log_error("WEBSOCKET[%zu]: Failed to send command - pipe is not initialized", wth ? wth->id : 0);
        return false;
    }

    // Prepare command
    struct pipe_header header = {
        .cmd = cmd,
        .id = id,
    };

    // Lock command pipe for writing
    spinlock_lock(&wth->spinlock);

    // Write command header
    ssize_t bytes = write_pipe_block(wth->cmd.pipe[PIPE_WRITE], &header, sizeof(header));
    if(bytes != (ssize_t)sizeof(header)) {
        netdata_log_error("WEBSOCKET[%zu]: Failed to write command header to pipe", wth->id);
        spinlock_unlock(&wth->spinlock);
        return false;
    }

    // Release command pipe
    spinlock_unlock(&wth->spinlock);

    return true;
}

bool websocket_thread_send_broadcast(WEBSOCKET_THREAD *wth, WEBSOCKET_OPCODE opcode, const char *message) {
    if(!wth || !message || wth->cmd.pipe[PIPE_WRITE] == -1) {
        netdata_log_error("WEBSOCKET[%zu]: Failed to send command - pipe is not initialized", wth ? wth->id : 0);
        return false;
    }

    size_t message_len_sz = strlen(message);
    if(message_len_sz > UINT32_MAX || message_len_sz > WS_MAX_OUTGOING_FRAME_SIZE) {
        netdata_log_error("WEBSOCKET[%zu]: Broadcast message too large: %zu bytes", wth ? wth->id : 0, message_len_sz);
        return false;
    }
    uint32_t message_len = (uint32_t)message_len_sz;

    // Prepare command
    struct pipe_header header = {
        .cmd = WEBSOCKET_THREAD_CMD_BROADCAST,
        .len = sizeof(opcode) + message_len,
    };

    // Lock command pipe for writing
    spinlock_lock(&wth->spinlock);

    // Write command header
    ssize_t bytes = write_pipe_block(wth->cmd.pipe[PIPE_WRITE], &header, sizeof(header));
    if(bytes != (ssize_t)sizeof(header)) {
        netdata_log_error("WEBSOCKET[%zu]: Failed to write command header to pipe", wth->id);
        if(bytes > 0)
            websocket_thread_close_command_pipe_write(wth);
        spinlock_unlock(&wth->spinlock);
        return false;
    }

    // Write the opcode
    bytes = write_pipe_block(wth->cmd.pipe[PIPE_WRITE], &opcode, sizeof(opcode));
    if(bytes != (ssize_t)sizeof(opcode)) {
        netdata_log_error("WEBSOCKET[%zu]: Failed to write broadcast opcode to pipe", wth->id);
        websocket_thread_close_command_pipe_write(wth);
        spinlock_unlock(&wth->spinlock);
        return false;
    }

    // Write the message
    bytes = write_pipe_block(wth->cmd.pipe[PIPE_WRITE], message, message_len);
    if(bytes != (ssize_t)message_len) {
        netdata_log_error("WEBSOCKET[%zu]: Failed to write broadcast message to pipe", wth->id);
        websocket_thread_close_command_pipe_write(wth);
        spinlock_unlock(&wth->spinlock);
        return false;
    }

    // Release command pipe
    spinlock_unlock(&wth->spinlock);

    return true;
}

static ssize_t read_pipe_block(int fd, void *buffer, size_t size) {
    char *buf = buffer;
    ssize_t total_read = 0;

    while (total_read < (ssize_t) size) {
        ssize_t bytes = websocket_wakeup_recv(fd, buf + total_read, size - total_read);

        if (bytes < 0) {
            if (errno == EAGAIN || errno == EWOULDBLOCK) {
                // Non-blocking case, return what we've read so far
                return total_read;
            }

            // Real error occurred
            return -1;

        }
        else if (bytes == 0)
            return total_read;

        total_read += bytes;
    }

    return total_read;
}

static ssize_t read_pipe_available(int fd, void *buffer, size_t size) {
    for(;;) {
        ssize_t bytes = websocket_wakeup_recv(fd, buffer, size);
        if(bytes < 0 && errno == EINTR)
            continue;

        return bytes;
    }
}

static void websocket_thread_reset_pending_broadcast(WEBSOCKET_THREAD *wth) {
    wth->cmd.broadcast_pending = false;
    wth->cmd.broadcast_payload_size = 0;
    wth->cmd.broadcast_payload_read = 0;
}

static bool websocket_thread_drain_command_payload(WEBSOCKET_THREAD *wth, uint32_t payload_size) {
    char drain_buf[4096];
    uint32_t remaining = payload_size;

    while(remaining > 0) {
        size_t chunk = (remaining < sizeof(drain_buf)) ? remaining : sizeof(drain_buf);
        ssize_t drained = read_pipe_block(wth->cmd.pipe[PIPE_READ], drain_buf, chunk);
        if(drained <= 0) {
            netdata_log_error(
                "WEBSOCKET[%zu]: Failed to fully drain invalid command payload, closing command pipe to avoid desynchronization",
                wth->id);
            websocket_thread_close_command_pipe(wth);
            return false;
        }

        remaining -= (uint32_t)drained;
    }

    return true;
}

static bool websocket_thread_process_pending_broadcast(WEBSOCKET_THREAD *wth) {
    while(wth->cmd.broadcast_payload_read < wth->cmd.broadcast_payload_size) {
        ssize_t bytes = read_pipe_available(
            wth->cmd.pipe[PIPE_READ],
            wth->cmd.buffer + wth->cmd.broadcast_payload_read,
            wth->cmd.broadcast_payload_size - wth->cmd.broadcast_payload_read);

        if(bytes < 0) {
            if(errno == EAGAIN || errno == EWOULDBLOCK)
                return false;

            netdata_log_error(
                "WEBSOCKET[%zu]: Failed to read broadcast payload from pipe: %s",
                wth->id, strerror(errno));
            websocket_thread_reset_pending_broadcast(wth);
            websocket_thread_close_command_pipe(wth);
            return false;
        }

        if(bytes == 0) {
            netdata_log_error(
                "WEBSOCKET[%zu]: Command pipe closed while reading broadcast payload (%u/%u bytes)",
                wth->id, wth->cmd.broadcast_payload_read, wth->cmd.broadcast_payload_size);
            websocket_thread_reset_pending_broadcast(wth);
            websocket_thread_close_command_pipe(wth);
            return false;
        }

        wth->cmd.broadcast_payload_read += (uint32_t)bytes;
    }

    WEBSOCKET_OPCODE opcode;
    memcpy(&opcode, wth->cmd.buffer, sizeof(opcode));

    uint32_t message_len = wth->cmd.broadcast_payload_size - sizeof(opcode);
    char *message = wth->cmd.buffer + sizeof(opcode);
    message[message_len] = '\0';

    websocket_thread_reset_pending_broadcast(wth);

    // Send to all clients in this thread
    spinlock_lock(&wth->clients_spinlock);

    WS_CLIENT *wsc = wth->clients;
    while(wsc) {
        if(wsc->state == WS_STATE_OPEN) {
            websocket_send_message(wsc, message, message_len, opcode);
        }
        wsc = wsc->next;
    }

    spinlock_unlock(&wth->clients_spinlock);

    return true;
}

// Process a thread's command pipe
static void websocket_thread_process_commands(WEBSOCKET_THREAD *wth) {
    internal_fatal(wth->tid != gettid_cached(), "Function %s() should only be used by the websocket thread", __FUNCTION__ );

    struct pipe_header header;

    // Read all available commands
    for(;;) {
        if(wth->cmd.broadcast_pending) {
            if(websocket_thread_process_pending_broadcast(wth))
                continue;

            break;
        }

        // Read command header

        worker_is_busy(WORKERS_WEBSOCKET_CMD_READ);

        ssize_t bytes = read_pipe_available(
            wth->cmd.pipe[PIPE_READ],
            wth->cmd.partial_header + wth->cmd.partial_header_bytes,
            sizeof(header) - wth->cmd.partial_header_bytes);
        if(bytes < 0) {
            if(errno != EAGAIN && errno != EWOULDBLOCK) {
                netdata_log_error("WEBSOCKET[%zu]: Failed to read command header from pipe", wth->id);
            }
            break;
        }

        if(bytes == 0) {
            if(wth->cmd.partial_header_bytes) {
                netdata_log_error("WEBSOCKET[%zu]: Command pipe closed during a partial header (%zu/%zu bytes)",
                                  wth->id, wth->cmd.partial_header_bytes, sizeof(header));
                websocket_thread_close_command_pipe(wth);
            }
            break;
        }

        wth->cmd.partial_header_bytes += (size_t)bytes;
        if(wth->cmd.partial_header_bytes != sizeof(header))
            break;

        memcpy(&header, wth->cmd.partial_header, sizeof(header));
        wth->cmd.partial_header_bytes = 0;

        // Process command
        switch(header.cmd) {
            case WEBSOCKET_THREAD_CMD_EXIT:
                worker_is_busy(WORKERS_WEBSOCKET_CMD_EXIT);
                netdata_log_info("WEBSOCKET[%zu] received exit command", wth->id);
                return;

            case WEBSOCKET_THREAD_CMD_ADD_CLIENT: {
                worker_is_busy(WORKERS_WEBSOCKET_CMD_ADD);
                WS_CLIENT *wsc = websocket_client_find_by_id(header.id);
                if(!wsc) {
                    netdata_log_error("WEBSOCKET[%zu]: Client %u not found for add command", wth->id, header.id);
                    continue;
                }
                internal_fatal(wsc->wth != wth, "Client %u added to wrong thread", header.id);
                wsc->wth = wth;
                if (websocket_thread_add_client(wth, wsc)) {
                    // Call the on_connect callback if provided to notify protocol handler of new client
                    if (wsc->on_connect) {
                        wsc->on_connect(wsc);
                    }
                }
                break;
            }

            case WEBSOCKET_THREAD_CMD_BROADCAST: {
                worker_is_busy(WORKERS_WEBSOCKET_CMD_BROADCAST);

                if(header.len < sizeof(WEBSOCKET_OPCODE)) {
                    netdata_log_error("WEBSOCKET[%zu]: Broadcast command header.len %u is too small", wth->id, header.len);
                    websocket_thread_close_command_pipe(wth);
                    return;
                }
                uint32_t message_len = header.len - sizeof(WEBSOCKET_OPCODE);
                if(message_len > WS_MAX_OUTGOING_FRAME_SIZE) {
                    netdata_log_error("WEBSOCKET[%zu]: Broadcast message too large: %u bytes", wth->id, message_len);
                    if(!websocket_thread_drain_command_payload(wth, header.len))
                        return;
                    continue;
                }
                if(header.len + 1 > wth->cmd.buffer_size) {
                    wth->cmd.buffer = reallocz(wth->cmd.buffer, header.len + 1);
                    wth->cmd.buffer_size = header.len + 1;
                }

                wth->cmd.broadcast_pending = true;
                wth->cmd.broadcast_payload_size = header.len;
                wth->cmd.broadcast_payload_read = 0;

                if(!websocket_thread_process_pending_broadcast(wth))
                    return;

                break;
            }

            default:
                worker_is_busy(WORKERS_WEBSOCKET_CMD_UNKNOWN);
                netdata_log_error("WEBSOCKET[%zu]: Unknown command %u", wth->id, header.cmd);
                break;
        }
    }
}

// Thread main function
void websocket_thread(void *ptr) {
    WEBSOCKET_THREAD *wth = (WEBSOCKET_THREAD *)ptr;
    wth->tid = gettid_uncached();

    worker_register("WEBSOCKET");
    worker_register_job_name(WORKERS_WEBSOCKET_POLL, "poll");
    worker_register_job_name(WORKERS_WEBSOCKET_CMD_READ, "cmd read");
    worker_register_job_name(WORKERS_WEBSOCKET_CMD_EXIT, "cmd exit");
    worker_register_job_name(WORKERS_WEBSOCKET_CMD_ADD, "cmd add");
    worker_register_job_name(WORKERS_WEBSOCKET_CMD_DEL, "cmd del");
    worker_register_job_name(WORKERS_WEBSOCKET_CMD_BROADCAST, "cmd bcast");
    worker_register_job_name(WORKERS_WEBSOCKET_CMD_UNKNOWN, "cmd unknown");
    worker_register_job_name(WORKERS_WEBSOCKET_SOCK_RECEIVE, "ws rcv");
    worker_register_job_name(WORKERS_WEBSOCKET_SOCK_SEND, "ws snd");
    worker_register_job_name(WORKERS_WEBSOCKET_SOCK_ERROR, "ws err");
    worker_register_job_name(WORKERS_WEBSOCKET_CLIENT_TIMEOUT, "client timeout");
    worker_register_job_name(WORKERS_WEBSOCKET_SEND_PING, "send ping");
    worker_register_job_name(WORKERS_WEBSOCKET_CLIENT_STUCK, "client stuck");
    worker_register_job_name(WORKERS_WEBSOCKET_INCOMPLETE_FRAME, "incomplete frame");
    worker_register_job_name(WORKERS_WEBSOCKET_COMPLETE_FRAME, "complete frame");
    worker_register_job_name(WORKERS_WEBSOCKET_MESSAGE, "message");
    worker_register_job_name(WORKERS_WEBSOCKET_MSG_PING, "rx ping");
    worker_register_job_name(WORKERS_WEBSOCKET_MSG_PONG, "rx pong");
    worker_register_job_name(WORKERS_WEBSOCKET_MSG_CLOSE, "rx close");
    worker_register_job_name(WORKERS_WEBSOCKET_MSG_INVALID, "rx invalid");

    time_t last_cleanup = now_monotonic_sec();

    // Main thread loop
    while(service_running(SERVICE_STREAMING) && !nd_thread_signaled_to_cancel()) {

        // All the iterations pass from here, including the ones that end with continue
        websocket_thread_remove_requested_clients(wth);

        worker_is_idle();

        // Poll for events
        nd_poll_result_t ev;
        int rc = nd_poll_wait(wth->ndpl, 100, &ev); // 100ms timeout

        worker_is_busy(WORKERS_WEBSOCKET_POLL);

        if(rc < 0) {
            if(errno == EAGAIN || errno == EINTR)
                continue;

            netdata_log_error("WEBSOCKET[%zu]: Poll error: %s", wth->id, strerror(errno));
            break;
        }

        // Process poll events
        if(rc > 0) {
            // Handle command pipe
            if(ev.data == &wth->cmd) {
                if(ev.events & ND_POLL_READ) {
                    // Read and process commands
                    websocket_thread_process_commands(wth);
                }
                continue;
            }

            // Handle client events
            WS_CLIENT *wsc = (WS_CLIENT *)ev.data;
            if(!wsc) {
                netdata_log_error("WEBSOCKET[%zu]: Poll event with NULL client data", wth->id);
                continue;
            }

            // Push client connection info to log stack for all subsequent logs
            ND_LOG_STACK lgs[] = {
                ND_LOG_FIELD_U64(NDF_CONNECTION_ID, wsc->id),
                ND_LOG_FIELD_TXT(NDF_SRC_IP, wsc->client_ip),
                ND_LOG_FIELD_TXT(NDF_SRC_PORT, wsc->client_port),
                ND_LOG_FIELD_END(),
            };
            ND_LOG_STACK_PUSH(lgs);

            // Check for errors
            if(ev.events & ND_POLL_HUP) {
                websocket_thread_client_socket_error(wth, wsc);
                continue;
            }
            if(ev.events & ND_POLL_ERROR) {
                websocket_thread_client_socket_error(wth, wsc);
                continue;
            }

            // Process read events
            if(ev.events & ND_POLL_READ) {
                if(websocket_receive_data(wsc) < 0) {
                    websocket_thread_client_socket_error(wth, wsc);
                    continue;
                }
            }

            // Process write events
            if(ev.events & ND_POLL_WRITE) {
                if(websocket_write_data(wsc) < 0) {
                    websocket_thread_client_socket_error(wth, wsc);
                    continue;
                }

                // Check if this client is waiting to be closed after flushing outgoing data
                if(wsc->flush_and_remove_client && cbuffer_used_size_unsafe(&wsc->out_buffer) == 0) {
                    // All data flushed - remove client
                    websocket_thread_request_client_removal(wsc);
                }
            }
        }

        worker_is_idle();

        // Periodic cleanup and health checks (every 30 seconds)
        time_t now = now_monotonic_sec();
        if(now - last_cleanup > 30) {
            // Iterate through all clients in this thread
            spinlock_lock(&wth->clients_spinlock);

            WS_CLIENT *wsc = wth->clients;
            while(wsc) {
                WS_CLIENT *next = wsc->next; // Save next in case we remove this client

                if(wsc->state == WS_STATE_OPEN) {
                    // Check if client is idle (no activity for over WS_IDLE_CHECK_INTERVAL seconds)
                    if(now - wsc->last_activity_t > WS_IDLE_CHECK_INTERVAL) {
                        // Client is idle - send a ping to check if it's still alive
                        worker_is_busy(WORKERS_WEBSOCKET_SEND_PING);
                        websocket_protocol_send_ping(wsc, NULL, 0);

                        // If no activity for over WS_INACTIVITY_TIMEOUT seconds, consider it dead
                        if(now - wsc->last_activity_t > WS_INACTIVITY_TIMEOUT) {
                            worker_is_busy(WORKERS_WEBSOCKET_CLIENT_TIMEOUT);
                            websocket_error(wsc, "Client timed out (no activity for over %d minutes)", WS_INACTIVITY_TIMEOUT / 60);
                            websocket_protocol_exception(wsc, WS_CLOSE_GOING_AWAY, "Timeout - no activity");
                        }
                    }
                    // For normal clients, send periodic pings (every WS_PERIODIC_PING_INTERVAL seconds)
                    else if(now - wsc->last_activity_t > WS_PERIODIC_PING_INTERVAL) {
                        worker_is_busy(WORKERS_WEBSOCKET_SEND_PING);
                        websocket_protocol_send_ping(wsc, NULL, 0);
                    }
                }
                else if(wsc->state == WS_STATE_CLOSING_SERVER || wsc->state == WS_STATE_CLOSING_CLIENT) {
                    // If a client is in any CLOSING state for more than WS_CLOSING_STATE_TIMEOUT seconds, force close it
                    if(now - wsc->last_activity_t > WS_CLOSING_STATE_TIMEOUT) {
                        worker_is_busy(WORKERS_WEBSOCKET_CLIENT_STUCK);
                        websocket_error(wsc, "Forcing close (stuck in %s state)",
                                        wsc->state == WS_STATE_CLOSING_SERVER ? "CLOSING_SERVER" : "CLOSING_CLIENT");
                        websocket_thread_request_client_removal(wsc);
                    }
                }

                wsc = next;
            }

            spinlock_unlock(&wth->clients_spinlock);

            last_cleanup = now;
        }
    }

    netdata_log_info("WEBSOCKET[%zu] exiting", wth->id);

    // Clean up any remaining clients
    spinlock_lock(&wth->clients_spinlock);

    // Close all clients in this thread
    WS_CLIENT *wsc = wth->clients;

    // SHUTDOWN MODE: Fast cleanup with timeouts to avoid blocking
    usec_t cleanup_start = now_monotonic_usec();
    usec_t max_cleanup_time = 5 * USEC_PER_SEC;
    size_t clients_closed = 0, clients_skipped = 0;

    while(wsc) {
        WS_CLIENT *next = wsc->next;

        // This loop removes all the clients, so they must not be added to the removal list
        wsc->remove_requested = true;

        // Cache elapsed time to avoid repeated syscalls
        usec_t elapsed = now_monotonic_usec() - cleanup_start;

        if(elapsed < max_cleanup_time && wsc->sock.fd >= 0) {
            bool skip_client = false;

            // Ensure socket is non-blocking
            int flags = fcntl(wsc->sock.fd, F_GETFL, 0);
            if(flags >= 0 && !(flags & O_NONBLOCK)) {
                if(fcntl(wsc->sock.fd, F_SETFL, flags | O_NONBLOCK) < 0) {
                    skip_client = true;
                }
            }

            if(!skip_client) {
                // Set send timeout: 100ms max per client
                struct timeval timeout = { .tv_sec = 0, .tv_usec = 100000 };
                // non-critical: continue even if it fails
                (void)setsockopt(wsc->sock.fd, SOL_SOCKET, SO_SNDTIMEO, &timeout, sizeof(timeout));

                // Try to send close frame (won't block due to O_NONBLOCK + SO_SNDTIMEO)
                websocket_protocol_send_close(wsc, WS_CLOSE_GOING_AWAY, "Server shutting down");
                websocket_write_data(wsc);
                clients_closed++;
            }
            else {
                clients_skipped++;
            }
        }
        else {
            clients_skipped++;
        }

        websocket_thread_remove_client(wth, wsc, true);
        wsc = next;
    }

    netdata_log_info("WEBSOCKET[%zu] shutdown cleanup complete: %zu clients closed gracefully, %zu skipped",
                     wth->id, clients_closed, clients_skipped);

    if(clients_skipped > 0 && clients_skipped > clients_closed) {
        nd_log_daemon(NDLP_WARNING, "WEBSOCKET[%zu] skipped more clients (%zu) than closed gracefully (%zu) - "
                            "possible network issues or timeout reached",
                            wth->id, clients_skipped, clients_closed);
    }

    // Reset thread's client list
    wth->clients = NULL;
    wth->clients_to_remove = NULL;
    wth->clients_current = 0;

    spinlock_unlock(&wth->clients_spinlock);

    // Cleanup poll resources
    if(wth->ndpl) {
        nd_poll_destroy(wth->ndpl);
        wth->ndpl = NULL;
    }

    // Cleanup command pipe
    websocket_thread_close_command_pipe(wth);

    freez(wth->cmd.buffer);
    wth->cmd.buffer = NULL;
    wth->cmd.buffer_size = 0;
    websocket_thread_reset_pending_broadcast(wth);

    // Mark thread as not running
    spinlock_lock(&wth->spinlock);
    wth->running = false;
    spinlock_unlock(&wth->spinlock);
}

// --------------------------------------------------------------------------------------------------------------------
// unit test

static size_t ws_removal_test_disconnects = 0;

static void ws_removal_test_on_disconnect(WS_CLIENT *wsc __maybe_unused) {
    ws_removal_test_disconnects++;
}

static WS_CLIENT *ws_removal_test_client_create(WEBSOCKET_THREAD *wth, int *peer_fd) {
    int fds[2];
    if(socketpair(AF_UNIX, SOCK_STREAM, 0, fds) != 0)
        return NULL;

    if(fcntl(fds[0], F_SETFL, O_NONBLOCK) == -1 || fcntl(fds[1], F_SETFL, O_NONBLOCK) == -1) {
        close(fds[0]);
        close(fds[1]);
        return NULL;
    }

    WS_CLIENT *wsc = websocket_client_create();
    wsc->sock.fd = fds[0];
    wsc->state = WS_STATE_OPEN;
    wsc->on_disconnect = ws_removal_test_on_disconnect;

    if(!websocket_client_register(wsc)) {
        websocket_client_free(wsc);
        close(fds[1]);
        return NULL;
    }

    wsc->wth = wth;
    if(!websocket_thread_add_client(wth, wsc)) {
        websocket_client_free(wsc);
        close(fds[1]);
        return NULL;
    }

    wth->clients_current++;
    *peer_fd = fds[1];
    return wsc;
}

#define WS_REMOVAL_TEST_CHECK(condition, msg) do {                      \
    if(!(condition)) {                                                  \
        fprintf(stderr, "  FAILED %s\n", msg);                          \
        errors++;                                                       \
    }                                                                   \
} while(0)

int websocket_client_removal_unittest(void) {
    fprintf(stderr, "%s() running...\n", __FUNCTION__);

    int errors = 0;
    ws_removal_test_disconnects = 0;

    WEBSOCKET_THREAD wth = {
        .tid = gettid_cached(),
        .cmd.pipe = { -1, -1 },
    };
    spinlock_init(&wth.spinlock);
    spinlock_init(&wth.clients_spinlock);

    // In production the write end of the pipe is blocking.
    // Here it is not, so that a thread that fills its own pipe fails the test, instead of blocking it.
    wth.ndpl = nd_poll_create();
    if(!wth.ndpl || pipe(wth.cmd.pipe) != 0 ||
        fcntl(wth.cmd.pipe[PIPE_READ], F_SETFL, O_NONBLOCK) == -1 ||
        fcntl(wth.cmd.pipe[PIPE_WRITE], F_SETFL, O_NONBLOCK) == -1) {
        fprintf(stderr, "  FAILED setup (thread)\n");
        errors++;
        goto cleanup;
    }

    int peers[3] = { -1, -1, -1 };
    WS_CLIENT *clients[3] = { NULL, NULL, NULL };
    uint32_t ids[3] = { 0, 0, 0 };
    for(size_t i = 0; i < 3; i++) {
        clients[i] = ws_removal_test_client_create(&wth, &peers[i]);
        if(!clients[i]) {
            fprintf(stderr, "  FAILED setup (client %zu)\n", i);
            errors++;
            goto cleanup_clients;
        }
        ids[i] = clients[i]->id;
    }

    // Case 1: frames after a removal request are not processed, the client is removed once,
    // and the thread does not write to its own command pipe.
    {
        static const char frame[3] = { (char)0x88, 0x01, 'A' };
        char data[64 * sizeof(frame)];
        for(size_t i = 0; i < sizeof(data); i += sizeof(frame))
            memcpy(&data[i], frame, sizeof(frame));

        WS_REMOVAL_TEST_CHECK(write(peers[0], data, sizeof(data)) == (ssize_t)sizeof(data), "case 1: write to the socket");
        WS_REMOVAL_TEST_CHECK(websocket_receive_data(clients[0]) == (ssize_t)sizeof(data), "case 1: receive the frames");
        WS_REMOVAL_TEST_CHECK(cbuffer_used_size_unsafe(&clients[0]->in_buffer) == sizeof(data) - sizeof(frame),
                              "case 1: frames processed after the removal was requested");

        struct pollfd pfd = { .fd = wth.cmd.pipe[PIPE_READ], .events = POLLIN };
        WS_REMOVAL_TEST_CHECK(poll(&pfd, 1, 0) == 0, "case 1: the thread wrote to its own command pipe");

        // the client is still valid, until the thread removes it
        WS_REMOVAL_TEST_CHECK(ws_removal_test_disconnects == 0 && websocket_client_find_by_id(ids[0]) == clients[0],
                              "case 1: client removed while it was being processed");
    }

    // Case 2: repeated requests for the same client (the first client must be removed without asking again)
    websocket_thread_request_client_removal(clients[1]);
    websocket_thread_request_client_removal(clients[1]);

    // Case 3: there is no space for the close frame, so sending it asks again for the removal of the client,
    // while the client is being removed
    clients[2]->out_buffer.max_size = 1;
    websocket_thread_request_client_removal(clients[2]);

    // each round must find nothing left from the previous one
    for(size_t round = 0; round < 2; round++) {
        websocket_thread_remove_requested_clients(&wth);

        WS_REMOVAL_TEST_CHECK(ws_removal_test_disconnects == 3, "removal: each client must be disconnected once");
        WS_REMOVAL_TEST_CHECK(!wth.clients && wth.clients_current == 0, "removal: clients left in the thread");
        for(size_t i = 0; i < 3; i++)
            WS_REMOVAL_TEST_CHECK(!websocket_client_find_by_id(ids[i]), "removal: client still registered");
    }

cleanup_clients:
    while(wth.clients)
        websocket_thread_remove_client(&wth, wth.clients, false);

    for(size_t i = 0; i < 3; i++)
        if(peers[i] != -1)
            close(peers[i]);

cleanup:
    websocket_thread_close_command_pipe(&wth);
    if(wth.ndpl)
        nd_poll_destroy(wth.ndpl);

    if(errors)
        fprintf(stderr, "%s() FAILED with %d error(s)\n", __FUNCTION__, errors);
    else
        fprintf(stderr, "%s() passed\n", __FUNCTION__);

    return errors ? 1 : 0;
}

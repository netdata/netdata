// SPDX-License-Identifier: GPL-3.0-or-later

#include "stream-thread.h"
#include "stream-replication-sender.h"

static __thread struct sender_buffer commit___thread = { 0 };

void sender_buffer_destroy(struct sender_buffer *commit) {
    buffer_free(commit->wb);
    commit->wb = NULL;
    commit->used = false;
    commit->discard = false;
    commit->reused = 0;
    commit->our_recreates = 0;
    commit->sender_recreates = 0;
    commit->last_function = NULL;
}

void sender_thread_buffer_free(void) {
    sender_buffer_destroy(&commit___thread);
}

void sender_host_buffer_free(RRDHOST *host) {
    sender_buffer_destroy(&host->stream.snd.commit);
}

// The upstream session of the host ended (called by the dispatcher of the host).
// The receiver of the host runs on the same dispatcher and may have the host buffer checked out
// between BEGIN2 and END2, across socket reads: then it is freed when the receiver releases it.
void sender_host_buffer_session_ended(RRDHOST *host) {
    struct sender_buffer *commit = &host->stream.snd.commit;
    if(commit->used)
        commit->discard = true;
    else
        sender_buffer_destroy(commit);
}

// The receiver of the host is exiting with an update it never finished: release its checkout.
void sender_host_buffer_abandon(RRDHOST *host, BUFFER *wb) {
    struct sender_buffer *commit = &host->stream.snd.commit;
    if(wb && wb == commit->wb && commit->used)
        sender_buffer_destroy(commit);
}

// Collector thread starting a transmission
static BUFFER *sender_commit_start_with_trace(struct sender_state *s, struct sender_buffer *commit, size_t default_size, const char *func) {
    if(unlikely(commit->used))
        fatal("STREAM SND '%s' [to %s]: thread buffer is used multiple times concurrently (%u). "
              "It is already being used by '%s()', and now is called by '%s()'",
              rrdhost_hostname(s->host), s->remote_ip,
              (unsigned)commit->used,
              commit->last_function ? commit->last_function : "(null)",
              func ? func : "(null)");

    pid_t receiver_tid = __atomic_load_n(&commit->receiver_tid, __ATOMIC_RELAXED);
    if(unlikely(receiver_tid && receiver_tid != gettid_cached()))
        fatal("STREAM SND '%s' [to %s]: thread buffer is reserved for tid %d, but it used by thread %d function '%s()'.",
              rrdhost_hostname(s->host), s->remote_ip,
              receiver_tid, gettid_cached(), func ? func : "(null)");

    if(unlikely(commit->wb &&
                 commit->wb->size > default_size &&
                 commit->our_recreates != commit->sender_recreates)) {
        buffer_free(commit->wb);
        commit->wb = NULL;
    }

    if(unlikely(!commit->wb)) {
        commit->wb = buffer_create(default_size, &netdata_buffers_statistics.buffers_streaming);
        commit->our_recreates = commit->sender_recreates;
    }

    commit->used = true;

    if(!commit->reused)
        buffer_flush(commit->wb);

    return commit->wb;
}

BUFFER *sender_thread_buffer_with_trace(struct sender_state *s, size_t default_size, const char *func) {
    return sender_commit_start_with_trace(s, &commit___thread, default_size, func);
}

BUFFER *sender_host_buffer_with_trace(struct rrdhost *host, const char *func) {
    return sender_commit_start_with_trace(host->sender, &host->stream.snd.commit, HOST_THREAD_BUFFER_INITIAL_SIZE, func);
}

// Collector thread finishing a transmission
// returns true when the whole payload was queued for sending
bool sender_buffer_commit(struct sender_state *s, BUFFER *wb, struct sender_buffer *commit, STREAM_TRAFFIC_TYPE type) {
    struct stream_opcode msg;

    char *src = (char *)buffer_tostring(wb);
    size_t src_len = buffer_strlen(wb);

    if (unlikely(!src || !src_len))
        return false;

    waitq_acquire(&s->waitq, (rrdhost_is_this_a_stream_thread(s->host)) ? WAITQ_PRIO_HIGH : WAITQ_PRIO_NORMAL);
    stream_sender_lock(s);

    // copy the sequence number of sender buffer recreates, while having our lock
    STREAM_CIRCULAR_BUFFER_STATS *stats = stream_circular_buffer_stats_unsafe(s->scb);
    if(commit)
        commit->sender_recreates = stats->recreates;

    if (!s->thread.msg.session) {
        // the dispatcher is not there anymore - ignore these data

        if(commit)
            sender_buffer_destroy(commit);

        stream_sender_unlock(s);
        waitq_release(&s->waitq);
        return false;
    }

    if (unlikely(stream_circular_buffer_set_max_size_unsafe(
            s->scb, src_len * STREAM_CIRCULAR_BUFFER_ADAPT_TO_TIMES_MAX_SIZE, false))) {
        // adaptive sizing of the circular buffer
        nd_log(NDLS_DAEMON, NDLP_NOTICE,
               "STREAM SND '%s' [to %s]: Increased max buffer size to %zu (message size %zu).",
               rrdhost_hostname(s->host), s->remote_ip, stats->bytes_max_size, src_len + 1);
    }

    stream_sender_log_payload(s, wb, type, false);

    // if there are data already in the buffer, we don't need to send an opcode
    bool enable_sending = stats->bytes_outstanding == 0;

    if (s->thread.compressor.initialized) {
        // compressed traffic
        if(rrdhost_is_this_a_stream_thread(s->host))
            worker_is_busy(WORKER_STREAM_JOB_COMPRESS);

        while (src_len) {
            size_t size_to_compress = src_len;

            if (unlikely(size_to_compress > COMPRESSION_MAX_MSG_SIZE)) {
                if (stream_has_capability(s, STREAM_CAP_BINARY))
                    size_to_compress = COMPRESSION_MAX_MSG_SIZE;
                else {
                    if (size_to_compress > COMPRESSION_MAX_MSG_SIZE) {
                        // we need to find the last newline
                        // so that the decompressor will have a whole line to work with

                        const char *t = &src[COMPRESSION_MAX_MSG_SIZE];
                        while (t > src) {
                            t--;
                            if (unlikely(*t == '\n'))
                                break;
                        }

                        if (t <= src)
                            size_to_compress = COMPRESSION_MAX_MSG_SIZE;
                        else
                            size_to_compress = t - src + 1;
                    }
                }
            }

            const char *dst;
            size_t dst_len = stream_compress(&s->thread.compressor, src, size_to_compress, &dst);
            if (!dst_len) {
                nd_log(NDLS_DAEMON, NDLP_ERR,
                    "STREAM SND '%s' [to %s]: COMPRESSION failed. Resetting compressor and re-trying",
                    rrdhost_hostname(s->host), s->remote_ip);

                if (!stream_compression_initialize(s))
                    goto compression_failed_with_lock;

                dst_len = stream_compress(&s->thread.compressor, src, size_to_compress, &dst);
                if (!dst_len)
                    goto compression_failed_with_lock;
            }

            stream_compression_signature_t signature = stream_compress_encode_signature(dst_len);

#ifdef NETDATA_INTERNAL_CHECKS
            // check if reversing the signature provides the same length
            size_t decoded_dst_len = stream_decompress_decode_signature((const char *)&signature, sizeof(signature));
            if (decoded_dst_len != dst_len)
                fatal(
                    "STREAM SND '%s' [to %s]: invalid signature, original payload %zu bytes, "
                    "compressed payload length %zu bytes, but signature says payload is %zu bytes",
                    rrdhost_hostname(s->host), s->remote_ip,
                    size_to_compress, dst_len, decoded_dst_len);
#endif

            if (!stream_circular_buffer_add_unsafe(s->scb, (const char *)&signature, sizeof(signature),
                                                   sizeof(signature), type, false) ||
                !stream_circular_buffer_add_unsafe(s->scb, dst, dst_len,
                                                   size_to_compress, type, false))
                goto overflow_with_lock;

            src = src + size_to_compress;
            src_len -= size_to_compress;
        }
    }
    else {
        // uncompressed traffic

        if (!stream_circular_buffer_add_unsafe(s->scb, src, src_len,
                                               src_len, type, false))
            goto overflow_with_lock;
    }

    replication_sender_recalculate_buffer_used_ratio_unsafe(s);

    if (enable_sending)
        msg = s->thread.msg;

    stream_sender_unlock(s);
    waitq_release(&s->waitq);

    if (enable_sending) {
        msg.opcode = STREAM_OPCODE_SENDER_POLLOUT;
        msg.reason = 0;
        stream_sender_send_opcode(s, msg);
    }

    return true;

overflow_with_lock: {
        STREAM_CIRCULAR_BUFFER_STATS stats_snapshot = *stats;
        msg = s->thread.msg;
        stream_sender_unlock(s);
        waitq_release(&s->waitq);
        msg.opcode = STREAM_OPCODE_SENDER_BUFFER_OVERFLOW;
        msg.reason = STREAM_HANDSHAKE_DISCONNECT_BUFFER_OVERFLOW;
        stream_sender_send_opcode(s, msg);
        nd_log_limit_static_global_var(erl, 1, 0);
        nd_log_limit(&erl, NDLS_DAEMON, NDLP_ERR,
                     "STREAM SND '%s' [to %s]: buffer overflow (buffer size %zu, max size %zu, available %zu). "
                     "Restarting connection.",
                     rrdhost_hostname(s->host), s->remote_ip,
                     stats_snapshot.bytes_size, stats_snapshot.bytes_max_size, stats_snapshot.bytes_available);
        return false;
    }

compression_failed_with_lock: {
        stream_compression_deactivate(s);
        msg = s->thread.msg;
        stream_sender_unlock(s);
        waitq_release(&s->waitq);
        msg.opcode = STREAM_OPCODE_SENDER_RECONNECT_WITHOUT_COMPRESSION;
        msg.reason = STREAM_HANDSHAKE_SND_DISCONNECT_COMPRESSION_FAILED;
        stream_sender_send_opcode(s, msg);
        nd_log_limit_static_global_var(erl, 1, 0);
        nd_log_limit(&erl, NDLS_DAEMON, NDLP_ERR,
                     "STREAM SND '%s' [to %s]: COMPRESSION failed (twice). "
                     "Deactivating compression and restarting connection.",
                     rrdhost_hostname(s->host), s->remote_ip);
    }
    return false;
}

// Commit a buffer that is not one of the sender commit buffers.
// On a parent, the receiver thread keeps forwarded DATA staged in the host commit buffer
// (see sender_thread_commit_with_trace()). A clean commit from that thread must not overtake it:
// an obsolete CHART sent ahead of the chart's last BEGIN2/END2 is revived by that BEGIN2 upstream.
// So the staged DATA is sent first. A busy host buffer (an update still being built) is left alone.
void sender_commit_clean_buffer(struct sender_state *s, BUFFER *wb, STREAM_TRAFFIC_TYPE type) {
    if (unlikely(!buffer_strlen(wb)))
        return;

    struct sender_buffer *commit = &s->host->stream.snd.commit;
    pid_t receiver_tid = __atomic_load_n(&commit->receiver_tid, __ATOMIC_RELAXED);
    if (receiver_tid && receiver_tid == gettid_cached() && s == s->host->sender &&
        !commit->used && commit->reused && commit->wb && buffer_strlen(commit->wb)) {
        bool sent = sender_buffer_commit(s, commit->wb, commit, STREAM_TRAFFIC_TYPE_DATA);
        commit->reused = 0;
        if (!sent)
            return;
    }

    sender_buffer_commit(s, wb, NULL, type);
}

void sender_thread_commit_with_trace(struct sender_state *s, BUFFER *wb, STREAM_TRAFFIC_TYPE type, const char *func) {
    struct sender_buffer *commit;
    bool is_receiver;

    if(unlikely(wb == commit___thread.wb)) {
        commit = &commit___thread;
        is_receiver = false;
    }
    else {
        commit = &s->host->stream.snd.commit;
        is_receiver = __atomic_load_n(&commit->receiver_tid, __ATOMIC_RELAXED) == gettid_cached();
    }

    if (unlikely(wb != commit->wb))
        fatal("STREAM SND '%s' [to %s]: function '%s()' is trying to commit an unknown commit buffer.",
              rrdhost_hostname(s->host), s->remote_ip, func);

    if (unlikely(!commit->used))
        fatal("STREAM SND '%s' [to %s]: function '%s()' is committing a sender buffer twice.",
              rrdhost_hostname(s->host), s->remote_ip, func);

    if(unlikely(commit->discard)) {
        // it was started for an upstream session that has ended: drop it, with any DATA staged in it
        sender_buffer_destroy(commit);
        return;
    }

    if(!is_receiver ||
        type != STREAM_TRAFFIC_TYPE_DATA ||
        commit->reused >= 100 ||
        buffer_strlen(wb) >= COMPRESSION_MAX_MSG_SIZE * 2 / 3) {
        sender_buffer_commit(s, wb, commit, type);
        commit->reused = 0;
    }
    else
        commit->reused++;

    commit->used = false;
    commit->last_function = NULL;
}

// --------------------------------------------------------------------------------------------------------------------
// unittest: sender_commit_clean_buffer() must not overtake the DATA staged by the receiver thread

static bool sender_commit_unittest_queued(struct sender_state *s, const char *expected) {
    char *chunk = NULL;
    stream_sender_lock(s);
    size_t len = stream_circular_buffer_get_unsafe(s->scb, &chunk);
    bool ok = len == strlen(expected) && (!len || memcmp(chunk, expected, len) == 0);
    stream_sender_unlock(s);
    return ok;
}

static void sender_commit_unittest_reset(struct sender_state *s) {
    stream_sender_lock(s);
    stream_circular_buffer_flush_unsafe(s->scb, CBUFFER_INITIAL_MAX_SIZE);
    stream_sender_unlock(s);
}

static void sender_commit_unittest_stage(RRDHOST *host, const char *data) {
    BUFFER *wb = sender_host_buffer(host);
    buffer_strcat(wb, data);
    sender_commit(host->sender, wb, STREAM_TRAFFIC_TYPE_DATA);
}

static void sender_commit_unittest_clean(struct sender_state *s, const char *payload) {
    BUFFER *wb = buffer_create(0, NULL);
    buffer_strcat(wb, payload);
    sender_commit_clean_buffer(s, wb, STREAM_TRAFFIC_TYPE_METADATA);
    buffer_free(wb);
}

#define SENDER_COMMIT_UNITTEST_CHECK(cond, what) do { \
        if(!(cond)) { fprintf(stderr, "STREAM SENDER COMMIT TEST FAILED: %s\n", what); errors++; } \
    } while(0)

int stream_sender_commit_unittest(void) {
    int errors = 0;

    RRDHOST *host = callocz(1, sizeof(*host));
    struct sender_state *s = callocz(1, sizeof(*s));
    host->hostname = string_strdupz("stream-sender-commit-unittest");
    host->sender = s;
    s->host = host;
    spinlock_init(&s->spinlock);
    waitq_init(&s->waitq);
    s->scb = stream_circular_buffer_create();

    // a live session without a stream thread: thread.msg.meta stays NULL, so no opcode is dispatched,
    // and the compressor is not initialized, so the payloads are queued as they are
    s->thread.msg.session = 1;

    // this thread is the receiver of the host, so its DATA commits are staged in the host buffer
    struct sender_buffer *commit = &host->stream.snd.commit;
    __atomic_store_n(&commit->receiver_tid, gettid_cached(), __ATOMIC_RELAXED);

    // 1. a clean commit sends the staged DATA first
    sender_commit_unittest_stage(host, "BEGIN2 a\nEND2\n");
    SENDER_COMMIT_UNITTEST_CHECK(commit->reused == 1 && sender_commit_unittest_queued(s, ""),
                                 "DATA is not staged");
    sender_commit_unittest_clean(s, "CHART a obsolete\n");
    SENDER_COMMIT_UNITTEST_CHECK(sender_commit_unittest_queued(s, "BEGIN2 a\nEND2\nCHART a obsolete\n"),
                                 "the clean commit overtook the staged DATA");
    SENDER_COMMIT_UNITTEST_CHECK(commit->reused == 0, "the staged DATA is still marked as staged after sending it");

    // 2. a host buffer that is being built (used) is left alone
    sender_commit_unittest_reset(s);
    sender_commit_unittest_stage(host, "BEGIN2 b\nEND2\n");
    BUFFER *wb = sender_host_buffer(host);
    sender_commit_unittest_clean(s, "CHART b\n");
    SENDER_COMMIT_UNITTEST_CHECK(sender_commit_unittest_queued(s, "CHART b\n"),
                                 "the clean commit sent a host buffer that is being built");
    buffer_strcat(wb, "BEGIN2 c\nEND2\n");
    sender_commit(s, wb, STREAM_TRAFFIC_TYPE_DATA);
    sender_commit_unittest_clean(s, "CHART c\n");
    SENDER_COMMIT_UNITTEST_CHECK(sender_commit_unittest_queued(s, "CHART b\nBEGIN2 b\nEND2\nBEGIN2 c\nEND2\nCHART c\n"),
                                 "the staged DATA was lost or reordered after the host buffer was released");

    // 3. when the staged DATA does not fit, the clean payload is not queued either:
    //    1000 of 1024 bytes used leaves room for less than 24 more, enough for the clean payload but not the DATA
    sender_commit_unittest_reset(s);
    sender_commit_unittest_stage(host, "BEGIN2 d\nSET2 dimension_with_a_long_name = 1234567890\nEND2\n");
    char filler[1000];
    memset(filler, 'x', sizeof(filler));
    stream_sender_lock(s);
    stream_circular_buffer_set_max_size_unsafe(s->scb, 1024, true);
    // the buffer is nearly full: mark replication as stopped, so that the used-ratio check has nothing to do
    stream_sender_replication_buffer_full_set(s, true);
    bool filled = stream_circular_buffer_add_unsafe(s->scb, filler, sizeof(filler), sizeof(filler),
                                                    STREAM_TRAFFIC_TYPE_DATA, false);
    stream_sender_unlock(s);
    SENDER_COMMIT_UNITTEST_CHECK(filled, "cannot fill the sender buffer");
    sender_commit_unittest_clean(s, "C\n");
    stream_sender_lock(s);
    size_t queued = stream_circular_buffer_get_unsafe(s->scb, NULL);
    stream_sender_unlock(s);
    SENDER_COMMIT_UNITTEST_CHECK(queued == sizeof(filler),
                                 "the clean payload was queued although the staged DATA before it was not");
    SENDER_COMMIT_UNITTEST_CHECK(commit->reused == 0, "the dropped DATA is still marked as staged");

    // 4. the upstream session ends while the receiver has the host buffer checked out:
    //    the buffer stays valid until it is released, and then it is dropped, not sent
    //    (undo the replication flag of case 3 first, or a later commit decrements the global counter of full senders)
    stream_sender_replication_buffer_full_set(s, false);
    sender_commit_unittest_reset(s);
    sender_commit_unittest_stage(host, "BEGIN2 e\nEND2\n");
    wb = sender_host_buffer(host);
    buffer_strcat(wb, "BEGIN2 f\n");
    sender_host_buffer_session_ended(host);
    SENDER_COMMIT_UNITTEST_CHECK(commit->wb == wb && commit->used && commit->discard,
                                 "the session end released a checked out host buffer");
    buffer_strcat(wb, "SET2 x\nEND2\n");
    sender_commit(s, wb, STREAM_TRAFFIC_TYPE_DATA);
    SENDER_COMMIT_UNITTEST_CHECK(!commit->wb && !commit->used && !commit->discard && commit->reused == 0,
                                 "the host buffer of the ended session was not dropped on release");
    sender_commit_unittest_clean(s, "CHART f\n");
    SENDER_COMMIT_UNITTEST_CHECK(sender_commit_unittest_queued(s, "CHART f\n"),
                                 "DATA of the ended session was sent");

    // 5. a host buffer that is not checked out is freed when the session ends
    sender_commit_unittest_stage(host, "BEGIN2 g\nEND2\n");
    sender_host_buffer_session_ended(host);
    SENDER_COMMIT_UNITTEST_CHECK(!commit->wb && commit->reused == 0, "the idle host buffer was not freed");

    // 6. a receiver exiting with the host buffer checked out releases it
    wb = sender_host_buffer(host);
    buffer_strcat(wb, "BEGIN2 h\n");
    sender_host_buffer_abandon(host, wb);
    SENDER_COMMIT_UNITTEST_CHECK(!commit->wb && !commit->used, "the abandoned checkout was not released");
    wb = sender_host_buffer(host);
    sender_commit(s, wb, STREAM_TRAFFIC_TYPE_DATA);

    sender_host_buffer_free(host);
    stream_circular_buffer_destroy(s->scb);
    waitq_destroy(&s->waitq);
    string_freez(host->hostname);
    freez(s);
    freez(host);

    if(errors)
        fprintf(stderr, "STREAM SENDER COMMIT TESTS FAILED: %d error(s)\n", errors);
    else
        fprintf(stderr, "STREAM SENDER COMMIT TESTS PASSED\n");

    return errors;
}

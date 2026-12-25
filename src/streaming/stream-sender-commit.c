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

// adaptive sizing of the circular buffer: let it hold a few messages of the size about to be added
// (it only grows; reconnects reset it to the configured size). Called right before data enter the
// circular buffer, so that a frame carrying many queued commits is covered, not only each commit.
static void sender_scb_adapt_max_size_unsafe(struct sender_state *s, size_t len) {
    if (unlikely(stream_circular_buffer_set_max_size_unsafe(
            s->scb, len * STREAM_CIRCULAR_BUFFER_ADAPT_TO_TIMES_MAX_SIZE, false))) {
        nd_log(NDLS_DAEMON, NDLP_NOTICE,
               "STREAM SND '%s' [to %s]: Increased max buffer size to %zu (message size %zu).",
               s->host ? rrdhost_hostname(s->host) : "", s->remote_ip,
               stream_circular_buffer_stats_unsafe(s->scb)->bytes_max_size, len + 1);
    }
}

// compress src into the circular buffer as one or more framed messages
static SENDER_COMPRESS_RC sender_compress_to_scb_unsafe(struct sender_state *s, const char *src, size_t src_len, STREAM_TRAFFIC_TYPE type) {
    sender_scb_adapt_max_size_unsafe(s, src_len);

    while (src_len) {
        size_t size_to_compress = src_len;

        if (unlikely(size_to_compress > COMPRESSION_MAX_MSG_SIZE)) {
            if (stream_has_capability(s, STREAM_CAP_BINARY))
                size_to_compress = COMPRESSION_MAX_MSG_SIZE;
            else {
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

        const char *dst;
        size_t dst_len = stream_compress(&s->thread.compressor, src, size_to_compress, &dst);
        if (!dst_len) {
            nd_log(NDLS_DAEMON, NDLP_ERR,
                "STREAM SND '%s' [to %s]: COMPRESSION failed. Resetting compressor and re-trying",
                rrdhost_hostname(s->host), s->remote_ip);

            if (!stream_compression_initialize(s))
                return SENDER_COMPRESS_FAILED;

            dst_len = stream_compress(&s->thread.compressor, src, size_to_compress, &dst);
            if (!dst_len)
                return SENDER_COMPRESS_FAILED;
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
            return SENDER_COMPRESS_OVERFLOW;

        src = src + size_to_compress;
        src_len -= size_to_compress;
    }

    return SENDER_COMPRESS_OK;
}

// Compress all the text committed since the last call into as few frames as possible.
// Committers only queue text (see sender_buffer_commit()), so a frame carries many chart updates
// instead of one, which compresses better and costs one compression call instead of one per commit.
SENDER_COMPRESS_RC sender_pending_compress_unsafe(struct sender_state *s) {
    BUFFER *wb = s->thread.pending.wb;
    if (!wb || !buffer_strlen(wb))
        return SENDER_COMPRESS_OK;

    SENDER_COMPRESS_RC rc = sender_compress_to_scb_unsafe(s, buffer_tostring(wb), buffer_strlen(wb), s->thread.pending.type);
    buffer_flush(wb);
    return rc;
}

bool sender_pending_has_data_unsafe(struct sender_state *s) {
    return s->thread.pending.wb && buffer_strlen(s->thread.pending.wb);
}

void sender_pending_flush_unsafe(struct sender_state *s) {
    if (s->thread.pending.wb)
        buffer_flush(s->thread.pending.wb);
}

void sender_pending_free(struct sender_state *s) {
    buffer_free(s->thread.pending.wb);
    s->thread.pending.wb = NULL;
}

// the committer compresses only in the cases below; on a stream thread, account that time as compression
static void sender_committer_compresses(struct sender_state *s) {
    if (s->host && rrdhost_is_this_a_stream_thread(s->host))
        worker_is_busy(WORKER_STREAM_JOB_COMPRESS);
}

// Queue a committed message for compression. The queue is compressed here only when needed to keep it
// below one frame; otherwise the dispatcher compresses it before sending. Every compression of the queue
// therefore produces exactly one frame, and the queue never outgrows its initial allocation.
SENDER_COMPRESS_RC sender_pending_add_unsafe(struct sender_state *s, const char *src, size_t src_len, STREAM_TRAFFIC_TYPE type) {
    SENDER_COMPRESS_RC rc;

    if (sender_pending_has_data_unsafe(s) &&
        // the circular buffer accounts bytes per traffic type, so a frame carries one type only
        (s->thread.pending.type != type ||
         // this message goes to the circular buffer directly (below), so what was queued must go first
         src_len >= SENDER_PENDING_MAX_SIZE ||
         // the queue and this message would not fit in one frame
         buffer_strlen(s->thread.pending.wb) + src_len >= SENDER_PENDING_FRAME_MAX_SIZE)) {
        sender_committer_compresses(s);
        rc = sender_pending_compress_unsafe(s);
        if (rc != SENDER_COMPRESS_OK)
            return rc;
    }

    if (unlikely(src_len >= SENDER_PENDING_MAX_SIZE)) {
        // large messages (like function responses) go to the circular buffer directly,
        // after whatever was queued, which has been compressed above
        sender_committer_compresses(s);
        return sender_compress_to_scb_unsafe(s, src, src_len, type);
    }

    if (unlikely(!s->thread.pending.wb))
        s->thread.pending.wb = buffer_create(COMPRESSION_MAX_MSG_SIZE, &netdata_buffers_statistics.buffers_streaming);

    s->thread.pending.type = type;
    buffer_memcat(s->thread.pending.wb, src, src_len);

    if (buffer_strlen(s->thread.pending.wb) >= SENDER_PENDING_MAX_SIZE) {
        sender_committer_compresses(s);
        return sender_pending_compress_unsafe(s);
    }

    return SENDER_COMPRESS_OK;
}

// Report a failure of sender_pending_compress_unsafe() (or an overflow of uncompressed data) to the
// dispatcher and release the sender lock and waitq. The dispatcher restarts the connection.
void sender_compress_failed_and_unlock(struct sender_state *s, SENDER_COMPRESS_RC rc) {
    struct stream_opcode msg;

    if (rc == SENDER_COMPRESS_OVERFLOW) {
        STREAM_CIRCULAR_BUFFER_STATS stats_snapshot = *stream_circular_buffer_stats_unsafe(s->scb);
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
    }
    else {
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

    stream_sender_log_payload(s, wb, type, false);

    // if there are data already queued, we don't need to send an opcode
    bool enable_sending = stats->bytes_outstanding == 0 && !sender_pending_has_data_unsafe(s);

    SENDER_COMPRESS_RC rc = SENDER_COMPRESS_OK;
    if (s->thread.compressor.initialized) {
        // compressed traffic: queue the text; the dispatcher compresses everything queued
        // in one frame right before sending (stream_sender_send_data())
        rc = sender_pending_add_unsafe(s, src, src_len, type);
    }
    else {
        // uncompressed traffic
        sender_scb_adapt_max_size_unsafe(s, src_len);

        if (!stream_circular_buffer_add_unsafe(s->scb, src, src_len,
                                               src_len, type, false))
            rc = SENDER_COMPRESS_OVERFLOW;
    }

    if (unlikely(rc != SENDER_COMPRESS_OK)) {
        sender_compress_failed_and_unlock(s, rc);
        return false;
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

// ----------------------------------------------------------------------------
// unittest: queued commits compressed in batches must decompress to the exact committed text,
// in frames that fit the protocol limits and (for non-binary parents) end on a line boundary

void unittest_generate_message(BUFFER *wb, time_t now_s, size_t counter);

static int unittest_sender_pending_one(compression_algorithm_t algorithm, const char *name, STREAM_CAPABILITIES caps) {
    int errors = 0;

    struct sender_state *s = callocz(1, sizeof(*s));
    s->capabilities = caps;
    s->scb = stream_circular_buffer_create();
    s->thread.compressor.algorithm = algorithm;
    s->thread.compressor.level = stream_send.compression.levels[algorithm];
    stream_compressor_init(&s->thread.compressor);

    struct decompressor_state dctx = { .algorithm = algorithm, };
    stream_decompressor_init(&dctx);

    BUFFER *expected = buffer_create(0, NULL);
    BUFFER *got = buffer_create(0, NULL);
    BUFFER *msg = buffer_create(0, NULL);
    BUFFER *wire = buffer_create(0, NULL);
    time_t now_s = now_realtime_sec();
    size_t commits = 0, frames = 0, queue_alloc = 0;

    for(size_t i = 0; i < 2000; i++) {
        // a commit: one chart update, sometimes a large message spanning several frames,
        // and every few commits a different traffic type that must not share a frame with the data
        buffer_flush(msg);
        STREAM_TRAFFIC_TYPE type = STREAM_TRAFFIC_TYPE_DATA;
        if(i % 7 == 3) {
            type = STREAM_TRAFFIC_TYPE_REPLICATION;
            for(size_t l = 0; l < 1 + i % 5; l++)
                buffer_sprintf(msg, "RTEST %zu %zu\n", i, l);
        }
        else {
            // mostly small chart updates, some mid-sized ones that may not fit next to the queue,
            // some that bypass the queue but fit in a frame (they must still go after the queue),
            // and now and then a message larger than a frame
            if(i % 17 == 9 || i % 17 == 10) {
                // two queued messages that do not compress, which together would fill a frame:
                // batched into one, they would compress past what the receiver accepts
                size_t target = SENDER_PENDING_FRAME_MAX_SIZE / 2 + os_random32() % 64;
                while(buffer_strlen(msg) < target - 1) {
                    char c = (char)(1 + os_random32() % 255);
                    buffer_memcat(msg, &c, 1);
                }
                buffer_putc(msg, '\n');
            }
            else {
                size_t target = (i % 500 == 499) ? COMPRESSION_MAX_MSG_SIZE * 3 :
                                (i % 13 == 7)    ? SENDER_PENDING_MAX_SIZE + os_random32() % 4000 :
                                (i % 11 == 5)    ? 4000 + os_random32() % 6000 :
                                                   1 + os_random32() % 2000;
                while(buffer_strlen(msg) < target)
                    unittest_generate_message(msg, now_s, i);
            }
        }

        buffer_memcat(expected, buffer_tostring(msg), buffer_strlen(msg));
        commits++;

        // what sender_buffer_commit() does with compression enabled
        SENDER_COMPRESS_RC rc = sender_pending_add_unsafe(s, buffer_tostring(msg), buffer_strlen(msg), type);

        // what the dispatcher does whenever it wakes up: the queue must always fit in one frame
        if(rc == SENDER_COMPRESS_OK && os_random32() % 8 == 0 && sender_pending_has_data_unsafe(s)) {
            size_t adds = stream_circular_buffer_stats_unsafe(s->scb)->adds;
            rc = sender_pending_compress_unsafe(s);
            if(rc == SENDER_COMPRESS_OK && stream_circular_buffer_stats_unsafe(s->scb)->adds - adds != 2) {
                fprintf(stderr, "%s: compressing the queue produced %zu frames at commit %zu\n",
                        name, (stream_circular_buffer_stats_unsafe(s->scb)->adds - adds) / 2, i);
                errors++;
                goto cleanup;
            }
        }

        if(rc != SENDER_COMPRESS_OK) {
            fprintf(stderr, "%s: compression failed at commit %zu\n", name, i);
            errors++;
            goto cleanup;
        }

        if(s->thread.pending.wb && buffer_strlen(s->thread.pending.wb) >= SENDER_PENDING_MAX_SIZE) {
            fprintf(stderr, "%s: the queue holds %zu bytes after commit %zu\n", name, buffer_strlen(s->thread.pending.wb), i);
            errors++;
            goto cleanup;
        }

        // the queue never outgrows its initial allocation
        if(s->thread.pending.wb) {
            if(!queue_alloc)
                queue_alloc = s->thread.pending.wb->size;
            else if(s->thread.pending.wb->size != queue_alloc) {
                fprintf(stderr, "%s: the queue grew from %zu to %zu bytes at commit %zu\n",
                        name, queue_alloc, (size_t)s->thread.pending.wb->size, i);
                errors++;
                goto cleanup;
            }
        }

        // drain the circular buffer, like sending does
        char *chunk;
        size_t len;
        while((len = stream_circular_buffer_get_unsafe(s->scb, &chunk))) {
            buffer_memcat(wire, chunk, len);
            stream_circular_buffer_del_unsafe(s->scb, len, now_monotonic_usec());
        }
    }

    if(sender_pending_compress_unsafe(s) != SENDER_COMPRESS_OK) {
        fprintf(stderr, "%s: final compression failed\n", name);
        errors++;
        goto cleanup;
    }

    {
        char *chunk;
        size_t len;
        while((len = stream_circular_buffer_get_unsafe(s->scb, &chunk))) {
            buffer_memcat(wire, chunk, len);
            stream_circular_buffer_del_unsafe(s->scb, len, now_monotonic_usec());
        }
    }

    // decode the frames, like the receiver does
    const char *w = buffer_tostring(wire);
    size_t wlen = buffer_strlen(wire), pos = 0;
    while(pos < wlen) {
        if(wlen - pos < STREAM_COMPRESSION_SIGNATURE_SIZE) {
            fprintf(stderr, "%s: truncated signature at byte %zu\n", name, pos);
            errors++;
            goto cleanup;
        }

        size_t clen = stream_decompressor_start(&dctx, &w[pos], STREAM_COMPRESSION_SIGNATURE_SIZE);
        pos += STREAM_COMPRESSION_SIGNATURE_SIZE;
        if(!clen || clen > wlen - pos) {
            fprintf(stderr, "%s: invalid frame length %zu at byte %zu\n", name, clen, pos);
            errors++;
            goto cleanup;
        }

        // the receiver rejects a compressed frame larger than this and disconnects
        if(clen > COMPRESSION_MAX_MSG_SIZE) {
            fprintf(stderr, "%s: frame %zu is %zu bytes compressed, the receiver accepts up to %zu\n",
                    name, frames + 1, clen, (size_t)COMPRESSION_MAX_MSG_SIZE);
            errors++;
            goto cleanup;
        }

        size_t dlen = stream_decompress(&dctx, &w[pos], clen);
        pos += clen;
        frames++;

        if(!dlen || dlen > COMPRESSION_MAX_MSG_SIZE) {
            fprintf(stderr, "%s: frame %zu decompressed to %zu bytes\n", name, frames, dlen);
            errors++;
            goto cleanup;
        }

        char tmp[COMPRESSION_MAX_MSG_SIZE + 1];
        size_t n = stream_decompressor_get(&dctx, tmp, sizeof(tmp));
        if(n != dlen) {
            fprintf(stderr, "%s: frame %zu returned %zu of %zu bytes\n", name, frames, n, dlen);
            errors++;
            goto cleanup;
        }

        tmp[n] = '\0';
        if(strstr(tmp, "RTEST") && strstr(tmp, PLUGINSD_KEYWORD_SET_V2)) {
            fprintf(stderr, "%s: frame %zu mixes traffic types\n", name, frames);
            errors++;
            goto cleanup;
        }

        if(!(caps & STREAM_CAP_BINARY) && tmp[n - 1] != '\n') {
            fprintf(stderr, "%s: frame %zu does not end on a line boundary\n", name, frames);
            errors++;
            goto cleanup;
        }

        buffer_memcat(got, tmp, n);
    }

    if(buffer_strlen(got) != buffer_strlen(expected) ||
        memcmp(buffer_tostring(got), buffer_tostring(expected), buffer_strlen(expected)) != 0) {
        fprintf(stderr, "%s: decompressed %zu bytes do not match the %zu committed bytes\n",
                name, buffer_strlen(got), buffer_strlen(expected));
        errors++;
    }
    else if(frames >= commits) {
        fprintf(stderr, "%s: %zu frames for %zu commits - nothing was batched\n", name, frames, commits);
        errors++;
    }

cleanup:
    fprintf(stderr, "Sender batching with %s%s: %s (%zu commits, %zu frames, %zu raw bytes, %zu wire bytes)\n",
            name, (caps & STREAM_CAP_BINARY) ? " (binary)" : "", errors ? "FAILED" : "OK",
            commits, frames, buffer_strlen(expected), buffer_strlen(wire));

    buffer_free(expected);
    buffer_free(got);
    buffer_free(msg);
    buffer_free(wire);
    sender_pending_free(s);
    stream_compressor_destroy(&s->thread.compressor);
    stream_decompressor_destroy(&dctx);
    stream_circular_buffer_destroy(s->scb);
    freez(s);

    return errors;
}

// unittest: with a small configured buffer, a frame carrying many small queued commits, and a message
// larger than a frame, must fit: the circular buffer grows for what is added, not only for each commit

#define UNITTEST_SMALL_SCB_MAX_SIZE 3000

static int unittest_sender_small_buffer_one(compression_algorithm_t algorithm, const char *name, STREAM_CAPABILITIES caps) {
    int errors = 0;

    struct sender_state *s = callocz(1, sizeof(*s));
    s->capabilities = caps;
    s->scb = stream_circular_buffer_create();
    stream_circular_buffer_flush_unsafe(s->scb, UNITTEST_SMALL_SCB_MAX_SIZE);
    s->thread.compressor.algorithm = algorithm;
    s->thread.compressor.level = stream_send.compression.levels[algorithm];
    stream_compressor_init(&s->thread.compressor);

    BUFFER *msg = buffer_create(0, NULL);
    SENDER_COMPRESS_RC rc = SENDER_COMPRESS_OK;
    size_t commits = 0, frames = 0;

    // small commits of random hex (it compresses poorly), each far below the configured buffer size,
    // until their queue is compressed into a frame larger than that
    while(rc == SENDER_COMPRESS_OK && !frames && commits < 1000) {
        buffer_flush(msg);
        for(size_t l = 0; l < 4; l++)
            buffer_sprintf(msg, "SMALL %08x%08x%08x%08x%08x%08x%08x%08x\n",
                           os_random32(), os_random32(), os_random32(), os_random32(),
                           os_random32(), os_random32(), os_random32(), os_random32());
        commits++;

        rc = sender_pending_add_unsafe(s, buffer_tostring(msg), buffer_strlen(msg), STREAM_TRAFFIC_TYPE_DATA);
        frames = stream_circular_buffer_stats_unsafe(s->scb)->adds / 2;
    }

    if(rc == SENDER_COMPRESS_OK && !frames) {
        fprintf(stderr, "%s: %zu commits did not fill a frame\n", name, commits);
        errors++;
    }
    else if(rc != SENDER_COMPRESS_OK) {
        fprintf(stderr, "%s: a frame of %zu small commits did not fit a %d bytes buffer (rc %d)\n",
                name, commits, UNITTEST_SMALL_SCB_MAX_SIZE, (int)rc);
        errors++;
    }

    if(!errors) {
        // a message larger than a frame, after the circular buffer is reset to the configured size
        stream_circular_buffer_flush_unsafe(s->scb, UNITTEST_SMALL_SCB_MAX_SIZE);
        sender_pending_flush_unsafe(s);

        buffer_flush(msg);
        while(buffer_strlen(msg) < COMPRESSION_MAX_MSG_SIZE * 3)
            buffer_sprintf(msg, "LARGE %08x%08x%08x%08x\n", os_random32(), os_random32(), os_random32(), os_random32());

        rc = sender_pending_add_unsafe(s, buffer_tostring(msg), buffer_strlen(msg), STREAM_TRAFFIC_TYPE_DATA);
        if(rc != SENDER_COMPRESS_OK) {
            fprintf(stderr, "%s: a %zu bytes message did not fit a %d bytes buffer (rc %d)\n",
                    name, buffer_strlen(msg), UNITTEST_SMALL_SCB_MAX_SIZE, (int)rc);
            errors++;
        }
    }

    fprintf(stderr, "Sender small buffer with %s%s: %s (%zu small commits in the first frame)\n",
            name, (caps & STREAM_CAP_BINARY) ? " (binary)" : "", errors ? "FAILED" : "OK", commits);

    buffer_free(msg);
    sender_pending_free(s);
    stream_compressor_destroy(&s->thread.compressor);
    stream_circular_buffer_destroy(s->scb);
    freez(s);

    return errors;
}

int unittest_stream_sender_pending(void) {
    int errors = 0;

#ifdef ENABLE_ZSTD
    errors += unittest_sender_pending_one(COMPRESSION_ALGORITHM_ZSTD, "ZSTD", STREAM_CAP_ZSTD);
    errors += unittest_sender_pending_one(COMPRESSION_ALGORITHM_ZSTD, "ZSTD", STREAM_CAP_ZSTD | STREAM_CAP_BINARY);
    errors += unittest_sender_small_buffer_one(COMPRESSION_ALGORITHM_ZSTD, "ZSTD", STREAM_CAP_ZSTD);
#endif
#ifdef ENABLE_LZ4
    errors += unittest_sender_pending_one(COMPRESSION_ALGORITHM_LZ4, "LZ4", STREAM_CAP_LZ4);
    errors += unittest_sender_small_buffer_one(COMPRESSION_ALGORITHM_LZ4, "LZ4", STREAM_CAP_LZ4);
#endif
#ifdef ENABLE_BROTLI
    errors += unittest_sender_pending_one(COMPRESSION_ALGORITHM_BROTLI, "BROTLI", STREAM_CAP_BROTLI);
    errors += unittest_sender_small_buffer_one(COMPRESSION_ALGORITHM_BROTLI, "BROTLI", STREAM_CAP_BROTLI);
#endif
    errors += unittest_sender_pending_one(COMPRESSION_ALGORITHM_GZIP, "GZIP", STREAM_CAP_GZIP);
    errors += unittest_sender_small_buffer_one(COMPRESSION_ALGORITHM_GZIP, "GZIP", STREAM_CAP_GZIP);

    return errors;
}

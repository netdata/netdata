// SPDX-License-Identifier: GPL-3.0-or-later

#include "apps_plugin.h"

#if defined(ENABLE_PLUGIN_EBPF_DEV) && defined(OS_LINUX)
#include "collectors/collectors-ipc/ebpf-process-scopes.h"

uint64_t apps_process_scope_generation;
static struct ebpf_scope_peer scope_peer = EBPF_SCOPE_PEER_INITIALIZER;
static uint64_t reader_generation;
static bool reader_ready;
static int64_t monotonic_offset_sec, monotonic_offset_nsec;

// Linux reports a signed seconds component and a normalized nanoseconds component.
static bool read_monotonic_offset(void) {
    monotonic_offset_sec = 0;
    monotonic_offset_nsec = 0;

    struct stat active_ns, children_ns;
    FILE *fp = fopen("/proc/self/timens_offsets", "re");
    if(!fp)
        return errno == ENOENT && stat("/proc/self/ns/time", &active_ns) != 0 && errno == ENOENT;

    // The proc file reports the namespace for children, which can differ
    // from the one used by clock_gettime() after unshare(CLONE_NEWTIME).
    if(stat("/proc/self/ns/time", &active_ns) != 0 || stat("/proc/self/ns/time_for_children", &children_ns) != 0 ||
       active_ns.st_dev != children_ns.st_dev || active_ns.st_ino != children_ns.st_ino) {
        fclose(fp);
        return false;
    }

    bool found = false;
    char name[16];
    int64_t sec, nsec;
    while(fscanf(fp, "%15s %" SCNd64 " %" SCNd64, name, &sec, &nsec) == 3) {
        if(strcmp(name, "monotonic") != 0)
            continue;

        if(nsec >= 0 && nsec < (int64_t)NSEC_PER_SEC) {
            monotonic_offset_sec = sec;
            monotonic_offset_nsec = nsec;
            found = true;
        }
        break;
    }

    fclose(fp);
    return found;
}

uint64_t apps_process_scope_monotonic_ns(void) {
    struct timespec ts;
    int64_t sec;
    if(clock_gettime(CLOCK_MONOTONIC, &ts) != 0 ||
       __builtin_sub_overflow((int64_t)ts.tv_sec, monotonic_offset_sec, &sec))
        return 0;

    int64_t nsec = ts.tv_nsec - monotonic_offset_nsec;
    if(nsec < 0) {
        if(sec <= 0)
            return 0;
        sec--;
        nsec += (int64_t)NSEC_PER_SEC;
    }

    if(sec < 0 || (uint64_t)sec > (UINT64_MAX - (uint64_t)nsec) / NSEC_PER_SEC)
        return 0;

    return (uint64_t)sec * NSEC_PER_SEC + (uint64_t)nsec;
}

uint64_t apps_process_scope_begin(void) {
    if(!ebpf_scope_connect(&scope_peer, "apps"))
        return 0;

    if(reader_generation != scope_peer.generation) {
        reader_ready = false;
        struct stat pidns;
        if(!read_monotonic_offset() || stat("/proc/self/ns/pid", &pidns) != 0)
            goto failed;

        char hello[128];
        size_t len = snprintfz(hello, sizeof(hello) - 1,
                               "{\"type\":\"reader\",\"pidns\":%" PRIu64 ",\"tid\":%d}",
                               (uint64_t)pidns.st_ino, (int)gettid_cached());
        if(!ebpf_scope_send(&scope_peer, hello, len))
            goto failed;
        reader_generation = scope_peer.generation;
    }

    if(reader_ready)
        return reader_generation;

    // The witness must be armed before the scan. Normal apps collection
    // continues while the peer sets up its reader filter.
    char ack[2];
    ssize_t received;
    do {
        received = recv(scope_peer.fd, ack, sizeof(ack), MSG_DONTWAIT);
    } while(received < 0 && errno == EINTR);
    if(received == 1 && ack[0] == 'R') {
        reader_ready = true;
        return reader_generation;
    }
    if(received < 0 && (errno == EAGAIN || errno == EWOULDBLOCK))
        return 0;

failed:
    ebpf_scope_disconnect(&scope_peer);
    return 0;
}

static void append_json_string(BUFFER *wb, STRING *value) {
    buffer_putc(wb, '"');
    buffer_json_strcat(wb, string2str(value));
    buffer_putc(wb, '"');
}

static const char apps_packet_prefix[] = "{\"type\":\"apps\",\"rows\":[";
static const char apps_packet_suffix[] = "]}";

static bool send_rows(BUFFER *packet) {
    buffer_strcat(packet, apps_packet_suffix);
    return ebpf_scope_send(&scope_peer, buffer_tostring(packet), buffer_strlen(packet));
}

static void discard_scan(int error) {
    ebpf_scope_disconnect(&scope_peer);
    if(error == EPIPE || error == ECONNRESET || error == ENOTCONN)
        return;

    enum { log_interval_seconds = 60 };
    static ERROR_LIMIT loss_log = {
        .spinlock = SPINLOCK_INITIALIZER,
        .log_every = log_interval_seconds,
        .last_logged = -log_interval_seconds,
    };

    errno = error;
    nd_log_limit(&loss_log, NDLS_COLLECTORS, NDLP_WARNING, "%s",
                 error ? "Discarded eBPF application classification scan after batch publication failed" :
                         "Discarded eBPF application classification scan because its completion time was unavailable");
}

// No reconnect occurs after begin(). A failed send closes the connection so a
// new scan cannot accidentally complete the partial batch on this connection.
void apps_process_scope_publish(uint64_t generation, uint64_t completed) {
    if(!generation || scope_peer.generation != generation || scope_peer.fd < 0)
        return;
    if(!completed) {
        discard_scan(0);
        return;
    }

    BUFFER *packet = buffer_create(EBPF_SCOPE_PACKET_MAX, NULL);
    BUFFER *row = buffer_create(256, NULL);
    buffer_strcat(packet, apps_packet_prefix);
    bool have_rows = false;

    for(struct pid_stat *p = root_of_pids(); p; p = p->next) {
        if(!p->updated || !p->target || p->scope_generation != generation ||
           !p->scope_from || p->scope_to < p->scope_from || p->scope_to > completed)
            continue;

        buffer_flush(row);
        buffer_sprintf(row, "{\"pid\":%d,\"from\":%" PRIu64 ",\"to\":%" PRIu64 ",\"id\":",
                       p->pid, p->scope_from, p->scope_to);
        append_json_string(row, p->target->clean_name);
        buffer_strcat(row, ",\"name\":");
        append_json_string(row, p->target->name);
        buffer_putc(row, '}');

        size_t row_len = buffer_strlen(row);
        size_t framing = sizeof(apps_packet_prefix) + sizeof(apps_packet_suffix) - 2;
        if(row_len > EBPF_SCOPE_PACKET_MAX - framing) {
            errno = EMSGSIZE;
            goto failed;
        }

        if(buffer_strlen(packet) + (size_t)have_rows + row_len + sizeof(apps_packet_suffix) - 1 >
           EBPF_SCOPE_PACKET_MAX) {
            if(!send_rows(packet))
                goto failed;
            buffer_flush(packet);
            buffer_strcat(packet, apps_packet_prefix);
            have_rows = false;
        }

        if(have_rows)
            buffer_putc(packet, ',');
        buffer_fast_strcat(packet, buffer_tostring(row), row_len);
        have_rows = true;
    }

    if(have_rows && !send_rows(packet))
        goto failed;

    char end[64];
    size_t len = snprintfz(end, sizeof(end) - 1, "{\"type\":\"end\",\"time\":%" PRIu64 "}", completed);
    if(!ebpf_scope_send(&scope_peer, end, len))
        goto failed;

    buffer_free(row);
    buffer_free(packet);
    return;

failed:
    discard_scan(errno);
    buffer_free(row);
    buffer_free(packet);
}
#endif

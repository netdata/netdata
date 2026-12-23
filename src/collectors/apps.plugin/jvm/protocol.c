// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "protocol.h"

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <time.h>
#include <unistd.h>

// Private same-host ABI. All fields are native 64-bit words. Bump VERSION for any change,
// including the meaning or order of states. Never unpack a wire integer into an enum unchecked.
enum { VERSION = JVM_PROTOCOL_VERSION, REQUEST = 0x4a564d51, RESPONSE = 0x4a564d52 };

typedef struct {
    uint64_t kind, version;
    JVM_JOB job;
} HEADER;

typedef struct {
    uint64_t state, value;
} FIELD;

typedef struct {
    HEADER header;
    JVM_TIME observed;
    uint64_t status, major, policy;
    FIELD threads, classes, heap, young, full, concurrent, ticks;
} RESPONSE_FRAME;

_Static_assert(sizeof(HEADER) == 11 * sizeof(uint64_t), "private job layout");
_Static_assert(sizeof(RESPONSE_FRAME) == 30 * sizeof(uint64_t), "private result layout");

bool jvm_time_now(JVM_TIME *now) {
    struct timespec boot, wall;
    if (clock_gettime(CLOCK_BOOTTIME, &boot) || clock_gettime(CLOCK_REALTIME, &wall) ||
        boot.tv_sec < 0 || wall.tv_sec < 0)
        return false;

    now->boot_us = (uint64_t)boot.tv_sec * 1000000 + boot.tv_nsec / 1000;
    now->wall_us = (uint64_t)wall.tv_sec * 1000000 + wall.tv_nsec / 1000;
    return true;
}

bool jvm_owner_valid(JVM_OWNER owner) {
    return owner.pid && owner.pid <= INT32_MAX && owner.start_ticks && owner.uid && owner.uid < UINT32_MAX;
}

static bool job_valid(const JVM_JOB *job) {
    return job->producer && job->reader && job->scan && job->request && jvm_owner_valid(job->owner) &&
           job->started.boot_us && job->started.wall_us;
}

bool jvm_job_equal(const JVM_JOB *a, const JVM_JOB *b) {
    // All words are initialized and the layout assertions above exclude padding.
    return memcmp(a, b, sizeof(*a)) == 0;
}

static bool signal_valid(JVM_SIGNAL signal) {
    return (unsigned)signal.state <= JVM_SIGNAL_UNSUPPORTED &&
           (signal.state == JVM_SIGNAL_PRESENT ? signal.value <= INT64_MAX : !signal.value);
}

bool jvm_reply_valid(const JVM_REPLY *r) {
    const JVM_PERFDATA *d = &r->data;
    if (!job_valid(&r->job) || (unsigned)r->status > JVM_PERFDATA_DUPLICATE ||
        r->observed.boot_us < r->job.started.boot_us || r->observed.wall_us < r->job.started.wall_us ||
        (unsigned)d->policy > JVM_GC_G1)
        return false;

    JVM_SIGNAL fields[] = {d->live_threads, d->loaded_classes, d->heap_used_bytes, d->young_collections,
                           d->full_collections, d->g1_concurrent_phases, d->ticks};
    for (size_t i = 0; i < sizeof(fields) / sizeof(fields[0]); i++) {
        if (!signal_valid(fields[i]) || (r->status != JVM_PERFDATA_OK && fields[i].state != JVM_SIGNAL_MISSING))
            return false;
    }
    if (r->status != JVM_PERFDATA_OK)
        return !d->java_major && !d->policy;

    if (d->live_threads.state == JVM_SIGNAL_UNSUPPORTED || d->loaded_classes.state == JVM_SIGNAL_UNSUPPORTED ||
        d->ticks.state == JVM_SIGNAL_UNSUPPORTED ||
        (d->live_threads.state == JVM_SIGNAL_PRESENT &&
         (!d->live_threads.value || d->live_threads.value > INT32_MAX)))
        return false;

    unsigned major = d->java_major;
    if (major && major != 8 && major != 11 && major != 17 && major != 21 && major != 25)
        return false;

    if (!major || !d->policy) {
        JVM_SIGNAL_STATE reason = d->heap_used_bytes.state;
        return reason != JVM_SIGNAL_PRESENT && d->young_collections.state == reason &&
               d->full_collections.state == reason && d->g1_concurrent_phases.state == reason;
    }
    return (d->policy == JVM_GC_G1 && major >= 11) || d->g1_concurrent_phases.state == JVM_SIGNAL_UNSUPPORTED;
}

bool jvm_channel_open(int pair[2]) {
    return socketpair(AF_UNIX, SOCK_SEQPACKET | SOCK_NONBLOCK | SOCK_CLOEXEC, 0, pair) == 0;
}

static JVM_IO source_size(int fd, JVM_OWNER owner, size_t *size) {
    struct stat st;
    int flags = fcntl(fd, F_GETFL);
    if (flags < 0 || (flags & (O_ACCMODE | O_PATH)) != O_RDONLY)
        return JVM_IO_INVALID;
#if defined(NETDATA_JVM_READER) && defined(SYS_fstat) && defined(__LP64__)
    // The sandbox allows descriptor-only metadata checks. libc may use a path-based syscall.
    if (syscall(SYS_fstat, fd, &st))
        return JVM_IO_INVALID;
#else
    if (fstat(fd, &st))
        return JVM_IO_INVALID;
#endif
    if (!S_ISREG(st.st_mode) || st.st_uid != owner.uid)
        return JVM_IO_INVALID;
    if (st.st_nlink != 1 || st.st_size < JVM_PERFDATA_HEADER_BYTES || st.st_size > JVM_PERFDATA_MAX_BYTES)
        return JVM_IO_SOURCE_CHANGED;
    *size = (size_t)st.st_size;
    return JVM_IO_OK;
}

JVM_IO jvm_io_error(int error) {
    if (error == EAGAIN || error == EWOULDBLOCK || error == EINTR)
        return JVM_IO_AGAIN;
    if (error == EPIPE || error == ECONNRESET || error == ENOTCONN)
        return JVM_IO_LOST;
    return JVM_IO_ERROR;
}

typedef union {
    struct cmsghdr alignment;
    unsigned char bytes[CMSG_SPACE(sizeof(int))];
} CONTROL;

static JVM_IO send_frame(int socket, void *frame, size_t size, int fd) {
    struct iovec vec = {.iov_base = frame, .iov_len = size};
    struct msghdr msg = {.msg_iov = &vec, .msg_iovlen = 1};
    CONTROL control = {0};
    if (fd >= 0) {
        msg.msg_control = control.bytes;
        msg.msg_controllen = sizeof(control.bytes);
        struct cmsghdr *c = CMSG_FIRSTHDR(&msg);
        c->cmsg_level = SOL_SOCKET;
        c->cmsg_type = SCM_RIGHTS;
        c->cmsg_len = CMSG_LEN(sizeof(int));
        memcpy(CMSG_DATA(c), &fd, sizeof(fd));
    }
    ssize_t n = sendmsg(socket, &msg, MSG_DONTWAIT | MSG_NOSIGNAL);
    if (n < 0)
        return jvm_io_error(errno);
    return (size_t)n == size ? JVM_IO_OK : JVM_IO_ERROR;
}

static JVM_IO receive_frame(int socket, void *frame, size_t size, int *fd) {
    struct iovec vec = {.iov_base = frame, .iov_len = size};
    struct msghdr msg = {.msg_iov = &vec, .msg_iovlen = 1};
    CONTROL control;
    if (fd) {
        *fd = -1;
        msg.msg_control = control.bytes;
        // CMSG_SPACE may have room for a second fd in the padding. Accept exactly one.
        msg.msg_controllen = CMSG_LEN(sizeof(int));
    }

    // Linux discards excess rights (all rights on a reply) and sets MSG_CTRUNC.
    ssize_t n = recvmsg(socket, &msg, MSG_DONTWAIT | MSG_CMSG_CLOEXEC);
    if (n < 0)
        return jvm_io_error(errno);

    if (fd) {
        struct cmsghdr *c = CMSG_FIRSTHDR(&msg);
        if (c && c->cmsg_level == SOL_SOCKET && c->cmsg_type == SCM_RIGHTS && c->cmsg_len == CMSG_LEN(sizeof(int)))
            memcpy(fd, CMSG_DATA(c), sizeof(*fd));
    }
    if (!n)
        return JVM_IO_LOST;
    if ((size_t)n != size || (msg.msg_flags & (MSG_TRUNC | MSG_CTRUNC)) || (fd && *fd < 0))
        return JVM_IO_INVALID;
    return JVM_IO_OK;
}

static JVM_IO check_header(const HEADER *header, uint64_t kind) {
    if (header->version != VERSION)
        return JVM_IO_INCOMPATIBLE;
    return header->kind == kind && job_valid(&header->job) ? JVM_IO_OK : JVM_IO_INVALID;
}

JVM_IO jvm_send_job(int socket, const JVM_JOB *job, int fd) {
    size_t size;
    if (!job_valid(job) || source_size(fd, job->owner, &size) != JVM_IO_OK)
        return JVM_IO_INVALID;
    HEADER frame = {REQUEST, VERSION, *job};
    return send_frame(socket, &frame, sizeof(frame), fd);
}

JVM_IO jvm_receive_job(int socket, JVM_JOB *job, int *fd, size_t *size) {
    HEADER frame;
    JVM_IO result = receive_frame(socket, &frame, sizeof(frame), fd);
    if (result == JVM_IO_OK)
        result = check_header(&frame, REQUEST);
    if (result == JVM_IO_OK) {
        *job = frame.job;
        result = source_size(*fd, job->owner, size);
    }
    if (result != JVM_IO_OK && *fd >= 0) {
        close(*fd);
        *fd = -1;
    }
    return result;
}

static FIELD pack(JVM_SIGNAL signal) {
    return (FIELD){signal.state, signal.value};
}

JVM_IO jvm_send_reply(int socket, const JVM_REPLY *r) {
    if (!jvm_reply_valid(r))
        return JVM_IO_INVALID;
    const JVM_PERFDATA *d = &r->data;
    RESPONSE_FRAME frame = {
        .header = {RESPONSE, VERSION, r->job}, .observed = r->observed, .status = r->status,
        .major = d->java_major, .policy = d->policy,
        .threads = pack(d->live_threads), .classes = pack(d->loaded_classes), .heap = pack(d->heap_used_bytes),
        .young = pack(d->young_collections), .full = pack(d->full_collections),
        .concurrent = pack(d->g1_concurrent_phases), .ticks = pack(d->ticks),
    };
    return send_frame(socket, &frame, sizeof(frame), -1);
}

static bool unpack(FIELD field, JVM_SIGNAL *out) {
    if (field.state > JVM_SIGNAL_UNSUPPORTED)
        return false;
    *out = (JVM_SIGNAL){(JVM_SIGNAL_STATE)field.state, field.value};
    return true;
}

JVM_IO jvm_receive_reply(int socket, const JVM_JOB *expected, JVM_REPLY *reply) {
    RESPONSE_FRAME frame;
    JVM_IO result = receive_frame(socket, &frame, sizeof(frame), NULL);
    if (result != JVM_IO_OK)
        return result;
    result = check_header(&frame.header, RESPONSE);
    if (result != JVM_IO_OK)
        return result;
    if (!jvm_job_equal(&frame.header.job, expected) || frame.status > JVM_PERFDATA_DUPLICATE ||
        frame.major > UINT_MAX || frame.policy > JVM_GC_G1)
        return JVM_IO_INVALID;

    JVM_REPLY r = {.job = *expected, .observed = frame.observed, .status = (JVM_PERFDATA_STATUS)frame.status};
    JVM_PERFDATA *d = &r.data;
    d->java_major = (unsigned)frame.major;
    d->policy = (JVM_GC_POLICY)frame.policy;
    if (!unpack(frame.threads, &d->live_threads) || !unpack(frame.classes, &d->loaded_classes) ||
        !unpack(frame.heap, &d->heap_used_bytes) || !unpack(frame.young, &d->young_collections) ||
        !unpack(frame.full, &d->full_collections) || !unpack(frame.concurrent, &d->g1_concurrent_phases) ||
        !unpack(frame.ticks, &d->ticks) || !jvm_reply_valid(&r))
        return JVM_IO_INVALID;
    *reply = r;
    return JVM_IO_OK;
}

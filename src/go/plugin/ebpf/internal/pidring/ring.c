// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && amd64 && cgo && netdata_ebpf_libbpf

#include <bpf/libbpf.h>
#include <errno.h>
#include <poll.h>
#include <stddef.h>
#include <stdlib.h>

#include "ring.h"

// Both released probes submit this 48-byte record. Only fd uses the error byte.
struct nd_wire_event {
    uint64_t time;
    uint32_t tid;
    uint32_t tgid;
    uint8_t ignored[24];
    uint8_t action;
    uint8_t error;
    uint8_t padding[6];
};
_Static_assert(sizeof(struct nd_wire_event) == 48, "PID event payload size");
_Static_assert(offsetof(struct nd_wire_event, tgid) == 12, "PID TGID offset");
_Static_assert(offsetof(struct nd_wire_event, action) == 40, "PID action offset");

_Static_assert(offsetof(struct nd_wire_event, error) == 41, "PID error offset");

struct nd_pid_ring {
    struct ring_buffer *buffer;
    int fd;
    int count;
    uint8_t max_action;
    struct nd_pid_event batch[ND_PID_BATCH_SIZE];
};

static int nd_pid_event(void *context, void *data, size_t size)
{
    struct nd_pid_ring *ring = context;
    const struct nd_wire_event *event = data;
    if (size != sizeof(*event) || event->action > ring->max_action || ring->count == ND_PID_BATCH_SIZE)
        return -EPROTO;

    if (event->tgid) {
        ring->batch[ring->count++] = (struct nd_pid_event){
            .time = event->time,
            .tgid = event->tgid,
            .action = event->action,
            .error = event->error,
        };
    }
    return 0;
}

int nd_pid_ring_open(struct nd_pid_ring **out, int fd, uint8_t max_action)
{
    struct nd_pid_ring *ring = calloc(1, sizeof(*ring));
    if (!ring)
        return -ENOMEM;

    ring->fd = fd;
    ring->max_action = max_action;
    ring->buffer = ring_buffer__new(fd, nd_pid_event, ring, NULL);
    if (!ring->buffer) {
        int status = -errno;
        free(ring);
        return status;
    }
    *out = ring;
    return 0;
}

void nd_pid_ring_close(struct nd_pid_ring *ring)
{
    if (ring) {
        ring_buffer__free(ring->buffer);
        free(ring);
    }
}

int nd_pid_ring_read(struct nd_pid_ring *ring, const struct nd_pid_event **out)
{
    struct pollfd wait = {.fd = ring->fd, .events = POLLIN};
    // Return to Go at least every 100 ms while idle to observe cancellation.
    int ready = poll(&wait, 1, 100);
    if (ready < 0)
        return errno == EINTR ? 0 : -errno;
    if (!ready)
        return 0;
    if (wait.revents & (POLLERR | POLLHUP | POLLNVAL))
        return -EIO;

    ring->count = 0;
    int status = ring_buffer__consume_n(ring->buffer, ND_PID_BATCH_SIZE);
    if (status < 0)
        return status;

    // A reserved but uncommitted record can make the map readable. Briefly
    // yield before retrying instead of spinning on a blocked head.
    if (!status)
        poll(NULL, 0, 1);

    *out = ring->batch;
    return ring->count;
}

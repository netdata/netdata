// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_RING_MAPS_H
#define NETDATA_GO_EBPF_PID_RING_MAPS_H

#include <errno.h>
#include <stdbool.h>
#include <stdint.h>
#include <unistd.h>
#include <bpf/bpf.h>
#include <bpf/libbpf.h>

enum nd_pid_mode {
    ND_PID_HOST,
    ND_PID_RING,
    ND_PID_MAP,
};

static inline int nd_pid_select_mode(bool collect_pids)
{
    if (!collect_pids)
        return ND_PID_HOST;

    long page_size = sysconf(_SC_PAGESIZE);
    if (page_size <= 0)
        return -EINVAL;

    // A valid ring-map request returns EINVAL when the kernel lacks the map type.
    // Preserve permission and allocation errors.
    int fd = bpf_map_create(BPF_MAP_TYPE_RINGBUF, NULL, 0, 0, (uint32_t)page_size, NULL);
    if (fd < 0)
        return fd == -EINVAL ? ND_PID_MAP : fd;

    close(fd);
    return ND_PID_RING;
}

// Select the two programs before loading: the kernel must only verify programs
// whose maps and helpers are available in the requested collection mode.
static inline int nd_pid_ring_select_programs(struct bpf_object *obj,
                                             struct bpf_program *first, struct bpf_program *second)
{
    if (!first || !second)
        return -ENOENT;

    struct bpf_program *prog;
    bpf_object__for_each_program(prog, obj) {
        int status = bpf_program__set_autoload(prog, prog == first || prog == second);
        if (status)
            return status;
    }
    return 0;
}

static inline int nd_pid_ring_prepare_map(struct bpf_map *events, bool use_ring, const char **operation)
{
    *operation = use_ring ? "validate PID ring map" : "exclude unused PID ring map";
    if (!events)
        return -ENOENT;
    if (!use_ring)
        return bpf_map__set_autocreate(events, false);

    return bpf_map__type(events) == BPF_MAP_TYPE_RINGBUF ? 0 : -EINVAL;
}

#endif

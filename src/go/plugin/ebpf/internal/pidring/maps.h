// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_RING_MAPS_H
#define NETDATA_GO_EBPF_PID_RING_MAPS_H

#include <errno.h>
#include <stdbool.h>
#include <bpf/libbpf.h>

// Select the two programs before loading: the kernel must only verify programs
// whose maps and helpers are available in the requested collection mode.
static inline int nd_pid_ring_select_programs(struct bpf_object *obj,
                                             struct bpf_program *first, struct bpf_program *second)
{
    struct bpf_program *prog;
    bpf_object__for_each_program(prog, obj) {
        int status = bpf_program__set_autoload(prog, prog == first || prog == second);
        if (status)
            return status;
    }
    return 0;
}

static inline int nd_pid_ring_prepare_map(struct bpf_map *events, bool collect_pids, const char **operation)
{
    if (!collect_pids) {
        *operation = "exclude PID ring from host-only collection";
        return bpf_map__set_autocreate(events, false);
    }

    *operation = "validate PID ring map";
    return events && bpf_map__type(events) == BPF_MAP_TYPE_RINGBUF ? 0 : -EINVAL;
}

#endif

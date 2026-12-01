// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_RING_MAPS_H
#define NETDATA_GO_EBPF_PID_RING_MAPS_H

#include "../percpu_array.h"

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

static inline int nd_pid_ring_prepare_maps(struct bpf_map *events, struct bpf_map *ctrl,
                                          enum bpf_map_type ctrl_type, bool collect_pids, const char **operation)
{
    if (!collect_pids) {
        *operation = "exclude PID maps from host-only collection";
        int status = bpf_map__set_autocreate(events, false);
        return status ? status : bpf_map__set_autocreate(ctrl, false);
    }

    *operation = "validate PID ring map";
    if (!events || bpf_map__type(events) != BPF_MAP_TYPE_RINGBUF)
        return -EINVAL;

    *operation = "validate PID controller map";
    if (!ctrl || bpf_map__type(ctrl) != ctrl_type || bpf_map__key_size(ctrl) != sizeof(uint32_t) ||
        bpf_map__value_size(ctrl) != sizeof(uint64_t) || bpf_map__max_entries(ctrl) != 6)
        return -EINVAL;
    return 0;
}

// The fd controller is an array and dcstat's is per-CPU. The keys
// have the same meaning. Initialize every copy before attaching any probe.
static inline int nd_pid_ring_enable(struct bpf_map *ctrl, struct bpf_map *events,
                                    const struct nd_percpu_u64_array *scratch, int *events_fd, const char **operation)
{
    enum { APPS_ENABLED = 0, APPS_LEVEL = 1, APPS_LEVEL_ALL = 2 };
    int copies = bpf_map__type(ctrl) == BPF_MAP_TYPE_PERCPU_ARRAY ? scratch->cpu_count : 1;
    size_t size = (size_t)copies * sizeof(*scratch->cpu_values);

    *operation = "set PID controller apps level";
    uint32_t key = APPS_LEVEL;
    for (int cpu = 0; cpu < copies; cpu++)
        scratch->cpu_values[cpu] = APPS_LEVEL_ALL;
    int status = bpf_map__update_elem(ctrl, &key, sizeof(key), scratch->cpu_values, size, BPF_ANY);
    if (status)
        return status;

    *operation = "enable PID events";
    key = APPS_ENABLED;
    for (int cpu = 0; cpu < copies; cpu++)
        scratch->cpu_values[cpu] = 1;
    status = bpf_map__update_elem(ctrl, &key, sizeof(key), scratch->cpu_values, size, BPF_ANY);
    if (status)
        return status;

    *operation = "get PID ring map fd";
    *events_fd = bpf_map__fd(events);
    return *events_fd < 0 ? *events_fd : 0;
}

#endif

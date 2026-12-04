// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_MAP_MAPS_H
#define NETDATA_GO_EBPF_PID_MAP_MAPS_H

#include <errno.h>
#include <stdbool.h>
#include <stdint.h>
#include <bpf/libbpf.h>

#include "layout.h"

static inline int nd_pid_map_prepare(struct bpf_map *map, bool use_map, unsigned int counters)
{
    if (!map)
        return -ENOENT;
    if (!use_map)
        return bpf_map__set_autocreate(map, false);

    return counters > 0 && counters <= ND_PID_MAP_MAX_COUNTERS &&
        bpf_map__type(map) == BPF_MAP_TYPE_HASH &&
        bpf_map__key_size(map) == sizeof(uint32_t) &&
        bpf_map__value_size(map) == counters * sizeof(uint64_t) &&
        bpf_map__max_entries(map) == ND_PID_MAP_MAX_ROWS ? 0 : -EINVAL;
}

#endif

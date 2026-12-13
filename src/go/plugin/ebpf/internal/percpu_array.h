// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PERCPU_ARRAY_H
#define NETDATA_GO_EBPF_PERCPU_ARRAY_H

#include <errno.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>

#include <bpf/libbpf.h>

struct nd_percpu_u64_array {
    uint64_t *cpu_values;
    int cpu_count;
};

static inline bool nd_percpu_u64_array_matches(const struct bpf_map *map, uint32_t key_count)
{
    return map && bpf_map__type(map) == BPF_MAP_TYPE_PERCPU_ARRAY &&
           bpf_map__key_size(map) == sizeof(uint32_t) &&
           bpf_map__value_size(map) == sizeof(uint64_t) &&
           bpf_map__max_entries(map) == key_count;
}

static inline int nd_percpu_u64_array_init(struct nd_percpu_u64_array *scratch, const char **operation)
{
    *operation = "determine the number of possible CPUs";
    scratch->cpu_count = libbpf_num_possible_cpus();
    if (scratch->cpu_count <= 0)
        return scratch->cpu_count ? scratch->cpu_count : -EINVAL;

    *operation = "allocate per-CPU map values";
    scratch->cpu_values = calloc(scratch->cpu_count, sizeof(*scratch->cpu_values));
    return scratch->cpu_values ? 0 : -ENOMEM;
}

// Callers read into a local snapshot and publish it only on success.
static inline int nd_percpu_u64_array_read(const struct nd_percpu_u64_array *scratch, const struct bpf_map *map,
                                          uint64_t *counters, uint32_t key_count, uint32_t *failed_key)
{
    const size_t values_size = (size_t)scratch->cpu_count * sizeof(*scratch->cpu_values);
    for (uint32_t key = 0; key < key_count; key++) {
        int status = bpf_map__lookup_elem(map, &key, sizeof(key), scratch->cpu_values, values_size, 0);
        if (status) {
            *failed_key = key;
            return status;
        }

        uint64_t sum = 0;
        for (int cpu = 0; cpu < scratch->cpu_count; cpu++)
            sum += scratch->cpu_values[cpu];
        counters[key] = sum;
    }
    return 0;
}

#endif

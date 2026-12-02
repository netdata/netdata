// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && cgo && netdata_ebpf_libbpf

/*
 * Base CO-RE global loader adapted from the shipped Go eBPF cachestat
 * libbpfloader at 3eff8fb9b385d90a924d5541081be8c9dd7775a3.
 */

#include <errno.h>
#include <fcntl.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <unistd.h>

#include <bpf/libbpf.h>
#include "cachestat.skel.h"

#include "reader_libbpf.h"

static const char kernel_btf_path[] = "/sys/kernel/btf/vmlinux";

struct nd_cachestat_reader {
    struct cachestat_bpf *object;
    struct bpf_link *links[ND_CACHESTAT_COUNTERS];
    uint64_t *cpu_values;
    int cpu_count;
};

void nd_cachestat_close(struct nd_cachestat_reader *reader)
{
    if (!reader)
        return;

    for (int i = 0; i < ND_CACHESTAT_COUNTERS; i++)
        bpf_link__destroy(reader->links[i]);

    cachestat_bpf__destroy(reader->object);
    free(reader->cpu_values);
    free(reader);
}

int nd_cachestat_open(struct nd_cachestat_reader **out,
                      const struct nd_cachestat_probe probes[ND_CACHESTAT_COUNTERS],
                      struct nd_cachestat_open_error *failure)
{
    *failure = (struct nd_cachestat_open_error){
        .operation = "open /sys/kernel/btf/vmlinux",
        .probe_index = -1,
    };
    int btf_fd = open(kernel_btf_path, O_RDONLY | O_CLOEXEC);
    if (btf_fd < 0)
        return -errno;
    close(btf_fd);

    failure->operation = "allocate reader";
    struct nd_cachestat_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    // The pinned libbpf treats an empty token path as disabling token resolution.
    const struct bpf_object_open_opts options = {
        .sz = sizeof(options),
        .btf_custom_path = kernel_btf_path,
        .bpf_token_path = "",
    };
    failure->operation = "open embedded CO-RE object";
    reader->object = cachestat_bpf__open_opts(&options);
    int status;
    if (!reader->object) {
        status = -errno;
        goto fail;
    }

    struct bpf_object *object = reader->object->obj;
    struct bpf_program *program;
    failure->operation = "disable autoload of unselected programs";
    bpf_object__for_each_program(program, object) {
        status = bpf_program__set_autoload(program, false);
        if (status)
            goto fail;
    }

    failure->operation = "select embedded program";
    struct bpf_program *selected[ND_CACHESTAT_COUNTERS];
    for (int i = 0; i < ND_CACHESTAT_COUNTERS; i++) {
        failure->probe_index = i;
        selected[i] = bpf_object__find_program_by_name(object, probes[i].program);
        if (!selected[i] || bpf_program__type(selected[i]) != BPF_PROG_TYPE_KPROBE) {
            status = -EINVAL;
            goto fail;
        }
        status = bpf_program__set_autoload(selected[i], true);
        if (status)
            goto fail;
    }

    failure->probe_index = -1;
    failure->operation = "validate cstat_global map";
    struct bpf_map *global = reader->object->maps.cstat_global;
    if (bpf_map__type(global) != BPF_MAP_TYPE_PERCPU_ARRAY ||
        bpf_map__key_size(global) != sizeof(uint32_t) ||
        bpf_map__value_size(global) != sizeof(uint64_t) ||
        bpf_map__max_entries(global) != ND_CACHESTAT_COUNTERS) {
        status = -EINVAL;
        goto fail;
    }

    // The base programs reference the PID map even when the zero-initialized
    // controller keeps apps collection disabled. The verifier still needs a map.
    failure->operation = "size inactive cstat_pid map";
    status = bpf_map__set_max_entries(reader->object->maps.cstat_pid, 1);
    if (status)
        goto fail;

    failure->operation = "determine the number of possible CPUs";
    reader->cpu_count = libbpf_num_possible_cpus();
    if (reader->cpu_count <= 0) {
        status = reader->cpu_count ? reader->cpu_count : -EINVAL;
        goto fail;
    }

    failure->operation = "allocate per-CPU map values";
    reader->cpu_values = calloc(reader->cpu_count, sizeof(*reader->cpu_values));
    if (!reader->cpu_values) {
        status = -ENOMEM;
        goto fail;
    }

    failure->operation = "load embedded CO-RE object";
    status = cachestat_bpf__load(reader->object);
    if (status)
        goto fail;

    failure->operation = "attach kprobe";
    for (int i = 0; i < ND_CACHESTAT_COUNTERS; i++) {
        failure->probe_index = i;
        struct bpf_link *link = bpf_program__attach_kprobe(selected[i], false, probes[i].target);
        status = libbpf_get_error(link);
        if (status)
            goto fail;
        reader->links[i] = link;
    }

    *out = reader;
    return 0;

fail:
    nd_cachestat_close(reader);
    return status;
}

int nd_cachestat_read(struct nd_cachestat_reader *reader, struct nd_cachestat_snapshot *out, uint32_t *failed_key)
{
    struct nd_cachestat_snapshot snapshot = {0};
    for (uint32_t key = 0; key < ND_CACHESTAT_COUNTERS; key++) {
        int status = bpf_map__lookup_elem(reader->object->maps.cstat_global, &key, sizeof(key),
                                         reader->cpu_values, reader->cpu_count * sizeof(*reader->cpu_values), 0);
        if (status) {
            *failed_key = key;
            return status;
        }

        for (int cpu = 0; cpu < reader->cpu_count; cpu++)
            snapshot.counters[key] += reader->cpu_values[cpu];
    }
    *out = snapshot;
    return 0;
}

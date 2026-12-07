// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <stdbool.h>
#include <stdlib.h>

#include <bpf/bpf.h>
#include <bpf/libbpf.h>
#include "netdata_dcstat.elf.h"

#include "../bpf_object.h"
#include "../percpu_array.h"
#include "../pidmap/maps.h"
#include "../pidring/maps.h"
#include "reader_libbpf.h"

struct nd_dcstat_reader {
    struct bpf_object *object;
    struct bpf_map *global;
    struct bpf_link *fast_link;
    struct bpf_link *slow_link;
    struct nd_percpu_u64_array global_scratch;
    uint32_t global_keys;
};

void nd_dcstat_close(struct nd_dcstat_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->slow_link);
    bpf_link__destroy(reader->fast_link);
    bpf_object__close(reader->object);
    free(reader->global_scratch.cpu_values);
    free(reader);
}

int nd_dcstat_open(struct nd_dcstat_reader **out, const char *lookup_fast, bool collect_pids,
                   int *events_fd, int *counts_fd, const char **operation)
{
    *events_fd = -1;
    *counts_fd = -1;

    *operation = "allocate reader";
    struct nd_dcstat_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded dcstat object";
    struct bpf_object *object = nd_bpf_object_open(netdata_dcstat_elf, sizeof(netdata_dcstat_elf), "netdata_dcstat");
    reader->object = object;
    int status;
    if (!object) {
        status = -errno;
        goto fail;
    }

    reader->global = bpf_object__find_map_by_name(object, "dcstat_global");
    *operation = "validate dcstat_global map";
    if (!nd_percpu_u64_array_matches(reader->global, ND_DCSTAT_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    *operation = "probe support for dcstat PID ring buffers";
    int mode = nd_pid_select_mode(collect_pids);
    if (mode < 0) {
        status = mode;
        goto fail;
    }
    static const struct {
        const char *fast;
        const char *slow;
    } programs[] = {
        [ND_PID_HOST] = {"dc_host_fast", "dc_host_slow"},
        [ND_PID_RING] = {"netdata_lookup_fast", "netdata_d_lookup"},
        [ND_PID_MAP] = {"dc_map_fast", "dc_map_slow"},
    };
    *operation = "select dcstat programs";
    struct bpf_program *fast = bpf_object__find_program_by_name(object, programs[mode].fast);
    struct bpf_program *slow = bpf_object__find_program_by_name(object, programs[mode].slow);
    status = nd_pid_ring_select_programs(object, fast, slow);
    if (status)
        goto fail;

    struct bpf_map *events = bpf_object__find_map_by_name(object, "dc_events");
    status = nd_pid_ring_prepare_map(events, mode == ND_PID_RING, operation);
    if (status)
        goto fail;

    struct bpf_map *pid = bpf_object__find_map_by_name(object, "dc_pid_counts");
    *operation = mode == ND_PID_MAP ? "validate dc_pid_counts map" : "exclude unused dc_pid_counts map";
    status = nd_pid_map_prepare(pid, mode == ND_PID_MAP, ND_DCSTAT_PID_COUNTERS);
    if (status)
        goto fail;

    status = nd_percpu_u64_array_init(&reader->global_scratch, operation);
    if (status)
        goto fail;

    if (mode == ND_PID_RING)
        *operation = "load dcstat PID ring-buffer probes";
    else if (mode == ND_PID_MAP)
        *operation = "load dcstat PID map probes";
    else
        *operation = "load dcstat host counters";
    status = bpf_object__load(object);
    if (status)
        goto fail;

    if (mode == ND_PID_RING) {
        *operation = "get PID ring map fd";
        status = bpf_map__fd(events);
        if (status < 0)
            goto fail;
        *events_fd = status;
    } else if (mode == ND_PID_MAP) {
        *operation = "get dc_pid_counts map fd";
        status = bpf_map__fd(pid);
        if (status < 0)
            goto fail;
        *counts_fd = status;
    }

    *operation = "attach lookup_fast kprobe";
    struct bpf_link *link = bpf_program__attach_kprobe(fast, false, lookup_fast);
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->fast_link = link;

    *operation = "attach d_lookup kretprobe";
    link = bpf_program__attach_kprobe(slow, true, "d_lookup");
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->slow_link = link;

    // The ring loss key follows the host lookup counters.
    reader->global_keys = mode == ND_PID_RING ? ND_DCSTAT_COUNTERS : ND_DCSTAT_RING_DROPS;
    *out = reader;
    return 0;

fail:
    nd_dcstat_close(reader);
    return status;
}

int nd_dcstat_read(struct nd_dcstat_reader *reader, struct nd_dcstat_snapshot *out, uint32_t *failed_key)
{
    struct nd_dcstat_snapshot snapshot = {0};
    int status = nd_percpu_u64_array_read(&reader->global_scratch, reader->global,
                                          snapshot.counters, reader->global_keys, failed_key);
    if (status)
        return status;

    *out = snapshot;
    return 0;
}

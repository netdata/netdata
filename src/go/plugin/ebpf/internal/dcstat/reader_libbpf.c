// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <fcntl.h>
#include <stdbool.h>
#include <stdlib.h>
#include <unistd.h>

#include <bpf/libbpf.h>
#include "netdata_dcstat.skel.h"

#include "../pidring/maps.h"
#include "reader_libbpf.h"

static const char kernel_btf_path[] = "/sys/kernel/btf/vmlinux";

struct nd_dcstat_reader {
    struct netdata_dcstat *object;
    struct bpf_link *fast_link;
    struct bpf_link *slow_link;
    struct nd_percpu_u64_array global_scratch;
};

void nd_dcstat_close(struct nd_dcstat_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->slow_link);
    bpf_link__destroy(reader->fast_link);
    netdata_dcstat__destroy(reader->object);
    free(reader->global_scratch.cpu_values);
    free(reader);
}

int nd_dcstat_open(struct nd_dcstat_reader **out, const char *lookup_fast, bool collect_pids,
               int *events_fd, const char **operation)
{
    *operation = "open /sys/kernel/btf/vmlinux";
    int btf_fd = open(kernel_btf_path, O_RDONLY | O_CLOEXEC);
    if (btf_fd < 0)
        return -errno;
    close(btf_fd);

    *operation = "allocate reader";
    struct nd_dcstat_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    const struct bpf_object_open_opts options = {
        .sz = sizeof(options),
        .btf_custom_path = kernel_btf_path,
        .bpf_token_path = "",
    };
    *operation = "open embedded dcstat CO-RE object";
    reader->object = netdata_dcstat__open_opts(&options);
    int status;
    if (!reader->object) {
        status = -errno;
        goto fail;
    }

    struct netdata_dcstat *object = reader->object;
    struct bpf_map *global = object->maps.dcstat_global;
    *operation = "validate dcstat_global map";
    if (!nd_percpu_u64_array_matches(global, ND_DCSTAT_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    struct bpf_map *events = object->maps.dc_events;
    struct bpf_map *ctrl = object->maps.dcstat_ctrl;
    struct bpf_program *fast = collect_pids ? object->progs.netdata_lookup_fast : object->progs.dc_host_fast;
    struct bpf_program *slow = collect_pids ? object->progs.netdata_d_lookup : object->progs.dc_host_slow;
    struct bpf_program *prog;
    *operation = "select dcstat programs";
    bpf_object__for_each_program(prog, object->obj) {
        status = bpf_program__set_autoload(prog, prog == fast || prog == slow);
        if (status)
            goto fail;
    }

    if (collect_pids) {
        status = nd_pid_ring_prepare_maps(events, ctrl, BPF_MAP_TYPE_PERCPU_ARRAY, true, operation);
    } else {
        *operation = "exclude PID maps from host-only collection";
        status = bpf_map__set_autocreate(events, false);
        if (!status)
            status = bpf_map__set_autocreate(ctrl, false);
    }
    if (status)
        goto fail;

    status = nd_percpu_u64_array_init(&reader->global_scratch, operation);
    if (status)
        goto fail;

    *operation = collect_pids ? "load dcstat PID ring-buffer probes" : "load dcstat host counters";
    status = netdata_dcstat__load(object);
    if (status)
        goto fail;

    if (collect_pids) {
        status = nd_pid_ring_enable(ctrl, events, &reader->global_scratch, events_fd, operation);
        if (status)
            goto fail;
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

    *out = reader;
    return 0;

fail:
    nd_dcstat_close(reader);
    return status;
}

int nd_dcstat_read(struct nd_dcstat_reader *reader, struct nd_dcstat_snapshot *out, uint32_t *failed_key)
{
    struct nd_dcstat_snapshot snapshot;
    int status = nd_percpu_u64_array_read(&reader->global_scratch, reader->object->maps.dcstat_global,
                                        snapshot.counters, ND_DCSTAT_COUNTERS, failed_key);
    if (status)
        return status;

    *out = snapshot;
    return 0;
}

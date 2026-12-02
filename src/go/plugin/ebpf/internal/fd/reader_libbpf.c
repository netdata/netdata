// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <fcntl.h>
#include <stdlib.h>
#include <unistd.h>

#include "netdata_fd.skel.h"

#include "../pidring/maps.h"
#include "reader_libbpf.h"

static const char kernel_btf_path[] = "/sys/kernel/btf/vmlinux";

struct nd_fd_reader {
    struct netdata_fd *object;
    struct nd_percpu_u64_array global_scratch;
    struct bpf_link *open_link;
    struct bpf_link *close_link;
    struct bpf_link *compat_close;
};

void nd_fd_close(struct nd_fd_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->compat_close);
    bpf_link__destroy(reader->close_link);
    bpf_link__destroy(reader->open_link);
    netdata_fd__destroy(reader->object);
    free(reader->global_scratch.cpu_values);
    free(reader);
}

int nd_fd_open(struct nd_fd_reader **out, const char *open_target, const char *close_target,
               const char *compat_close, bool collect_pids,
               int *events_fd, const char **operation)
{
    *operation = "open /sys/kernel/btf/vmlinux";
    int btf_fd = open(kernel_btf_path, O_RDONLY | O_CLOEXEC);
    if (btf_fd < 0)
        return -errno;
    close(btf_fd);

    *operation = "allocate reader";
    struct nd_fd_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    const struct bpf_object_open_opts options = {
        .sz = sizeof(options),
        .btf_custom_path = kernel_btf_path,
        .bpf_token_path = "",
    };
    *operation = "open embedded fd CO-RE object";
    reader->object = netdata_fd__open_opts(&options);
    int status;
    if (!reader->object) {
        status = -errno;
        goto fail;
    }

    struct netdata_fd *object = reader->object;
    *operation = "validate tbl_fd_global map";
    if (!nd_percpu_u64_array_matches(object->maps.tbl_fd_global, ND_FD_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    struct bpf_map *events = object->maps.fd_events;
    struct bpf_map *ctrl = object->maps.fd_ctrl;
    struct bpf_program *open_program = collect_pids ? object->progs.netdata_sys_open_buffer : object->progs.fd_host_open;
    struct bpf_program *close_program = collect_pids ? object->progs.netdata_close_buffer : object->progs.fd_host_close;
    *operation = "select fd programs";
    status = nd_pid_ring_select_programs(object->obj, open_program, close_program);
    if (status)
        goto fail;

    status = nd_pid_ring_prepare_maps(events, ctrl, BPF_MAP_TYPE_ARRAY, collect_pids, operation);
    if (status)
        goto fail;

    status = nd_percpu_u64_array_init(&reader->global_scratch, operation);
    if (status)
        goto fail;

    *operation = collect_pids ? "load fd PID ring-buffer probes" : "load fd host counters";
    status = netdata_fd__load(object);
    if (status)
        goto fail;

    if (collect_pids) {
        status = nd_pid_ring_enable(ctrl, events, &reader->global_scratch, events_fd, operation);
        if (status)
            goto fail;
    }

    *operation = "attach open kretprobe";
    struct bpf_link *link = bpf_program__attach_kprobe(open_program, true, open_target);
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->open_link = link;

    *operation = "attach native close kretprobe";
    link = bpf_program__attach_kprobe(close_program, true, close_target);
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->close_link = link;

    if (compat_close) {
        *operation = "attach __ia32_sys_close kretprobe";
        link = bpf_program__attach_kprobe(close_program, true, compat_close);
        status = libbpf_get_error(link);
        if (status)
            goto fail;
        reader->compat_close = link;
    }

    *out = reader;
    return 0;

fail:
    nd_fd_close(reader);
    return status;
}

int nd_fd_read(struct nd_fd_reader *reader, struct nd_fd_snapshot *out, uint32_t *failed_key)
{
    struct nd_fd_snapshot snapshot;
    int status = nd_percpu_u64_array_read(&reader->global_scratch, reader->object->maps.tbl_fd_global,
                                        snapshot.counters, ND_FD_COUNTERS, failed_key);
    if (status)
        return status;

    *out = snapshot;
    return 0;
}

// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <stdlib.h>

#include "netdata_fd.elf.h"

#include "../bpf_object.h"
#include "../percpu_array.h"
#include "../pidmap/maps.h"
#include "../pidring/maps.h"
#include "reader_libbpf.h"

struct nd_fd_reader {
    struct bpf_object *object;
    struct bpf_map *global;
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
    bpf_object__close(reader->object);
    free(reader->global_scratch.cpu_values);
    free(reader);
}

int nd_fd_open(struct nd_fd_reader **out, const char *open_target, const char *close_target,
               const char *compat_close, bool collect_pids,
               int *events_fd, int *counts_fd, const char **operation)
{
    *events_fd = -1;
    *counts_fd = -1;

    *operation = "allocate reader";
    struct nd_fd_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded fd object";
    struct bpf_object *object = nd_bpf_object_open(netdata_fd_elf, sizeof(netdata_fd_elf), "netdata_fd", NULL);
    reader->object = object;
    int status;
    if (!object) {
        status = -errno;
        goto fail;
    }

    reader->global = bpf_object__find_map_by_name(object, "tbl_fd_global");
    *operation = "validate tbl_fd_global map";
    if (!nd_percpu_u64_array_matches(reader->global, ND_FD_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    *operation = "probe support for fd PID ring buffers";
    int mode = nd_pid_select_mode(collect_pids);
    if (mode < 0) {
        status = mode;
        goto fail;
    }
    static const struct {
        const char *open;
        const char *close;
    } programs[] = {
        [ND_PID_HOST] = {"fd_host_open", "fd_host_close"},
        [ND_PID_RING] = {"netdata_sys_open_buffer", "netdata_close_buffer"},
        [ND_PID_MAP] = {"fd_map_open", "fd_map_close"},
    };
    *operation = "select fd programs";
    struct bpf_program *open_program = bpf_object__find_program_by_name(object, programs[mode].open);
    struct bpf_program *close_program = bpf_object__find_program_by_name(object, programs[mode].close);
    status = nd_pid_ring_select_programs(object, open_program, close_program);
    if (status)
        goto fail;

    struct bpf_map *events = bpf_object__find_map_by_name(object, "fd_events");
    status = nd_pid_ring_prepare_map(events, mode == ND_PID_RING, operation);
    if (status)
        goto fail;

    struct bpf_map *pid = bpf_object__find_map_by_name(object, "fd_pid_counts");
    *operation = mode == ND_PID_MAP ? "validate fd_pid_counts map" : "exclude unused fd_pid_counts map";
    status = nd_pid_map_prepare(pid, mode == ND_PID_MAP, ND_FD_PID_COUNTERS);
    if (status)
        goto fail;

    status = nd_percpu_u64_array_init(&reader->global_scratch, operation);
    if (status)
        goto fail;

    if (mode == ND_PID_RING)
        *operation = "load fd PID ring-buffer probes";
    else if (mode == ND_PID_MAP)
        *operation = "load fd PID map probes";
    else
        *operation = "load fd host counters";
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
        *operation = "get fd_pid_counts map fd";
        status = bpf_map__fd(pid);
        if (status < 0)
            goto fail;
        *counts_fd = status;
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
    int status = nd_percpu_u64_array_read(&reader->global_scratch, reader->global,
                                        snapshot.counters, ND_FD_COUNTERS, failed_key);
    if (status)
        return status;

    *out = snapshot;
    return 0;
}

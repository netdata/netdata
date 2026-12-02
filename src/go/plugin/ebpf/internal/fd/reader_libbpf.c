// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && amd64 && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <fcntl.h>
#include <stdlib.h>
#include <unistd.h>

#include "fd_buffer.skel.h"

#include "../percpu_array.h"
#include "reader_libbpf.h"

static const char kernel_btf_path[] = "/sys/kernel/btf/vmlinux";

struct nd_fd_reader {
    struct fd_buffer_bpf *object;
    struct nd_percpu_u64_array global_scratch;
    struct bpf_link *compat_close;
};

void nd_fd_close(struct nd_fd_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->compat_close);
    fd_buffer_bpf__destroy(reader->object);
    free(reader->global_scratch.cpu_values);
    free(reader);
}

int nd_fd_open(struct nd_fd_reader **out, const char *open_target, bool compat_close, const char **operation)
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
    *operation = "open embedded ring-buffer CO-RE object";
    reader->object = fd_buffer_bpf__open_opts(&options);
    int status;
    if (!reader->object) {
        status = -errno;
        goto fail;
    }

    struct fd_buffer_bpf *object = reader->object;
    *operation = "validate tbl_fd_global map";
    if (!nd_percpu_u64_array_matches(object->maps.tbl_fd_global, ND_FD_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    struct bpf_map *events = object->maps.fd_events;
    *operation = "validate fd_events ring map";
    if (!events || bpf_map__type(events) != BPF_MAP_TYPE_RINGBUF) {
        status = -EINVAL;
        goto fail;
    }

    *operation = "size inactive fd_events ring buffer";
    long page_size = sysconf(_SC_PAGESIZE);
    if (page_size <= 0 || page_size > UINT32_MAX) {
        status = -EINVAL;
        goto fail;
    }

    // The verifier requires the ring even with events disabled by the
    // zero-initialized controller. The kernel requires at least one page.
    status = bpf_map__set_max_entries(events, (uint32_t)page_size);
    if (status)
        goto fail;

    status = nd_percpu_u64_array_init(&reader->global_scratch, operation);
    if (status)
        goto fail;

    *operation = "load embedded ring-buffer CO-RE object";
    status = fd_buffer_bpf__load(object);
    if (status)
        goto fail;

    *operation = "attach open kretprobe";
    struct bpf_link *link = bpf_program__attach_kprobe(object->progs.netdata_sys_open_buffer, true, open_target);
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    object->links.netdata_sys_open_buffer = link;

    struct bpf_program *close_program = object->progs.netdata_close_buffer;
    *operation = "attach __x64_sys_close kretprobe";
    link = bpf_program__attach_kprobe(close_program, true, "__x64_sys_close");
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    object->links.netdata_close_buffer = link;

    if (compat_close) {
        *operation = "attach __ia32_sys_close kretprobe";
        link = bpf_program__attach_kprobe(close_program, true, "__ia32_sys_close");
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

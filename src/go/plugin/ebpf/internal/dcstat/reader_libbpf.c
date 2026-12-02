// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && amd64 && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <fcntl.h>
#include <stdbool.h>
#include <stdlib.h>
#include <unistd.h>

#include <bpf/libbpf.h>
#include "dc_buffer.skel.h"

#include "../percpu_array.h"
#include "reader_libbpf.h"

static const char kernel_btf_path[] = "/sys/kernel/btf/vmlinux";

struct nd_dcstat_reader {
    struct dc_buffer_bpf *object;
    struct nd_percpu_u64_array global_scratch;
};

void nd_dcstat_close(struct nd_dcstat_reader *reader)
{
    if (!reader)
        return;

    dc_buffer_bpf__destroy(reader->object);
    free(reader->global_scratch.cpu_values);
    free(reader);
}

int nd_dcstat_open(struct nd_dcstat_reader **out, const char *lookup_fast, const char **operation)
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
    *operation = "open embedded ring-buffer CO-RE object";
    reader->object = dc_buffer_bpf__open_opts(&options);
    int status;
    if (!reader->object) {
        status = -errno;
        goto fail;
    }

    struct dc_buffer_bpf *object = reader->object;
    struct bpf_map *global = object->maps.dcstat_global;
    *operation = "validate dcstat_global map";
    if (!nd_percpu_u64_array_matches(global, ND_DCSTAT_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    struct bpf_map *events = object->maps.dc_events;
    *operation = "size inactive dc_events ring buffer";
    long page_size = sysconf(_SC_PAGESIZE);
    if (!events || bpf_map__type(events) != BPF_MAP_TYPE_RINGBUF || page_size <= 0 || page_size > UINT32_MAX) {
        status = -EINVAL;
        goto fail;
    }

    // The verifier requires the ring even when the zero-initialized controller
    // disables app events. The kernel requires at least one page of capacity.
    status = bpf_map__set_max_entries(events, (uint32_t)page_size);
    if (status)
        goto fail;

    status = nd_percpu_u64_array_init(&reader->global_scratch, operation);
    if (status)
        goto fail;

    *operation = "load embedded ring-buffer CO-RE object";
    status = dc_buffer_bpf__load(object);
    if (status)
        goto fail;

    *operation = "attach lookup_fast kprobe";
    struct bpf_link *link = bpf_program__attach_kprobe(object->progs.netdata_lookup_fast_buffer, false, lookup_fast);
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    object->links.netdata_lookup_fast_buffer = link;

    *operation = "attach d_lookup kretprobe";
    link = bpf_program__attach_kprobe(object->progs.netdata_d_lookup_buffer, true, "d_lookup");
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    object->links.netdata_d_lookup_buffer = link;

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

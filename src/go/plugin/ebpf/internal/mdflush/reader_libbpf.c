// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <stdlib.h>

#include <bpf/bpf.h>

#include "../bpf_object.h"
#include "netdata_mdflush.elf.h"
#include "reader_libbpf.h"

struct nd_mdflush_reader {
    struct bpf_object *object;
    struct bpf_link *link;
    int counts_fd;
};

void nd_mdflush_close(struct nd_mdflush_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->link);
    bpf_object__close(reader->object);
    free(reader);
}

int nd_mdflush_open(struct nd_mdflush_reader **out, const char *target, bool legacy, const char **operation)
{
    *operation = "allocate reader";
    struct nd_mdflush_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded mdflush object";
    struct bpf_object *object = nd_bpf_object_open(netdata_mdflush_elf, sizeof(netdata_mdflush_elf), "netdata_mdflush");
    int status = libbpf_get_error(object);
    if (status)
        goto fail;
    reader->object = object;

    *operation = "select MD driver entry probe";
    struct bpf_program *submit = bpf_object__find_program_by_name(object, "mdflush_submit");
    struct bpf_program *make_request = bpf_object__find_program_by_name(object, "mdflush_make_request");
    if (!submit || !make_request) {
        status = -ENOENT;
        goto fail;
    }
    status = bpf_program__set_autoload(legacy ? submit : make_request, false);
    if (status)
        goto fail;

    *operation = "validate mdflush_counts map";
    struct bpf_map *counts = bpf_object__find_map_by_name(object, "mdflush_counts");
    if (!counts || bpf_map__type(counts) != BPF_MAP_TYPE_HASH ||
        bpf_map__map_flags(counts) != BPF_F_NO_PREALLOC ||
        bpf_map__key_size(counts) != sizeof(struct nd_mdflush_device) ||
        bpf_map__value_size(counts) != sizeof(uint64_t)) {
        status = -EINVAL;
        goto fail;
    }

    *operation = "load MD driver probe using kernel BTF";
    status = bpf_object__load(object);
    if (status)
        goto fail;

    *operation = "get mdflush_counts map fd";
    status = bpf_map__fd(counts);
    if (status < 0)
        goto fail;
    reader->counts_fd = status;

    *operation = "attach MD driver entry kprobe";
    struct bpf_link *link = bpf_program__attach_kprobe(legacy ? make_request : submit, false, target);
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->link = link;

    *out = reader;
    return 0;

fail:
    nd_mdflush_close(reader);
    return status;
}

int nd_mdflush_count(struct nd_mdflush_reader *reader, const struct nd_mdflush_device *device, uint64_t *count)
{
    int status = bpf_map_lookup_elem(reader->counts_fd, device, count);
    if (status != -ENOENT)
        return status;

    const uint64_t zero = 0;
    status = bpf_map_update_elem(reader->counts_fd, device, &zero, BPF_NOEXIST);
    if (status && status != -EEXIST)
        return status;

    return bpf_map_lookup_elem(reader->counts_fd, device, count);
}

int nd_mdflush_forget(struct nd_mdflush_reader *reader, const struct nd_mdflush_device *device)
{
    int status = bpf_map_delete_elem(reader->counts_fd, device);
    return status == -ENOENT ? 0 : status;
}

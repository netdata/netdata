// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <stdlib.h>
#include <unistd.h>

#include <bpf/bpf.h>

#include "../bpf_object.h"
#include "netdata_filesystem.elf.h"
#include "reader_libbpf.h"

struct nd_filesystem_reader {
    int histogram_fd;
    int cpus;
    struct nd_filesystem_snapshot *scratch;
};

struct nd_filesystem_link {
    struct bpf_object *object;
    struct bpf_link *enter;
    struct bpf_link *leave;
};

void nd_filesystem_close(struct nd_filesystem_reader *reader)
{
    if (!reader)
        return;

    if (reader->histogram_fd >= 0)
        close(reader->histogram_fd);
    free(reader->scratch);
    free(reader);
}

int nd_filesystem_open(struct nd_filesystem_reader **out, const char **operation)
{
    *operation = "allocate reader";
    struct nd_filesystem_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "create filesystem histogram map";
    int status = bpf_map_create(BPF_MAP_TYPE_PERCPU_ARRAY, "fs_histograms", sizeof(unsigned int),
                                sizeof(struct nd_filesystem_snapshot), ND_FILESYSTEM_SLOTS, NULL);
    reader->histogram_fd = status;
    if (status < 0)
        goto fail;

    *operation = "probe BPF task storage support";
    status = libbpf_probe_bpf_map_type(BPF_MAP_TYPE_TASK_STORAGE, NULL);
    if (status <= 0) {
        if (!status)
            status = -EOPNOTSUPP;
        goto fail;
    }

    *operation = "probe BPF tracing program type support and permissions";
    status = libbpf_probe_bpf_prog_type(BPF_PROG_TYPE_TRACING, NULL);
    if (status <= 0) {
        if (!status)
            status = -EOPNOTSUPP;
        goto fail;
    }

    *operation = "get the possible CPU count";
    status = libbpf_num_possible_cpus();
    if (status <= 0) {
        if (!status)
            status = -EINVAL;
        goto fail;
    }
    reader->cpus = status;

    *operation = "allocate per-CPU histogram buffer";
    reader->scratch = calloc(reader->cpus, sizeof(*reader->scratch));
    if (!reader->scratch) {
        status = -ENOMEM;
        goto fail;
    }

    *out = reader;
    return 0;

fail:
    nd_filesystem_close(reader);
    return status;
}

void nd_filesystem_detach(struct nd_filesystem_link *link)
{
    if (!link)
        return;

    // Stop publishing first so an exit-only window cannot consume an
    // abandoned start. Closing the object releases the module references.
    bpf_link__destroy(link->leave);
    bpf_link__destroy(link->enter);
    bpf_object__close(link->object);
    free(link);
}

static bool target_unavailable(int status)
{
    // The trampoline can return the kernel's ENOTSUPP, which differs from libc's EOPNOTSUPP.
    enum { ND_LINUX_ENOTSUPP = 524 };
    return status == -ENOENT || status == -ESRCH || status == -ENXIO ||
           status == -EOPNOTSUPP || status == -ND_LINUX_ENOTSUPP;
}

int nd_filesystem_attach(struct nd_filesystem_reader *reader, const char *target, unsigned int slot,
                         struct nd_filesystem_link **out, bool *unavailable, const char **operation)
{
    *unavailable = false;
    *operation = "allocate target attachment";
    struct nd_filesystem_link *link = calloc(1, sizeof(*link));
    if (!link)
        return -ENOMEM;

    *operation = "open embedded filesystem object";
    link->object = nd_bpf_object_open(netdata_filesystem_elf, sizeof(netdata_filesystem_elf), "netdata_filesystem");
    int status = libbpf_get_error(link->object);
    if (status)
        goto fail;

    *operation = "find entry and exit programs";
    struct bpf_program *enter = bpf_object__find_program_by_name(link->object, "fs_enter");
    struct bpf_program *leave = bpf_object__find_program_by_name(link->object, "fs_leave");
    if (!enter || !leave) {
        status = -ENOENT;
        goto fail;
    }

    *operation = "resolve tracing target in kernel or driver BTF";
    status = bpf_program__set_attach_target(enter, 0, target);
    if (!status)
        status = bpf_program__set_attach_target(leave, 0, target);
    if (status) {
        *unavailable = target_unavailable(status);
        goto fail;
    }

    *operation = "reuse the job histogram map";
    struct bpf_map *histograms = bpf_object__find_map_by_name(link->object, "fs_histograms");
    if (!histograms) {
        status = -ENOENT;
        goto fail;
    }
    status = bpf_map__reuse_fd(histograms, reader->histogram_fd);
    if (status)
        goto fail;

    *operation = "set the target histogram slot";
    struct bpf_map *config = bpf_object__find_map_by_name(link->object, ".rodata");
    if (!config) {
        status = -ENOENT;
        goto fail;
    }
    status = bpf_map__set_initial_value(config, &slot, sizeof(slot));
    if (status)
        goto fail;

    *operation = "load fentry/fexit and task storage";
    status = bpf_object__load(link->object);
    if (status) {
        *unavailable = target_unavailable(status);
        goto fail;
    }

    // Install the exit first. A return with no start can be discarded safely.
    *operation = "attach fexit";
    struct bpf_link *attached = bpf_program__attach_trace(leave);
    status = libbpf_get_error(attached);
    if (status) {
        *unavailable = target_unavailable(status) || status == -EINVAL;
        goto fail;
    }
    link->leave = attached;

    *operation = "attach fentry";
    attached = bpf_program__attach_trace(enter);
    status = libbpf_get_error(attached);
    if (status) {
        *unavailable = target_unavailable(status) || status == -EINVAL;
        goto fail;
    }
    link->enter = attached;

    *out = link;
    return 0;

fail:
    nd_filesystem_detach(link);
    return status;
}

int nd_filesystem_read(struct nd_filesystem_reader *reader, unsigned int slot,
                       struct nd_filesystem_snapshot *snapshot)
{
    int status = bpf_map_lookup_elem(reader->histogram_fd, &slot, reader->scratch);
    if (status)
        return status;

    *snapshot = (struct nd_filesystem_snapshot){0};
    for (int cpu = 0; cpu < reader->cpus; cpu++) {
        const struct nd_filesystem_snapshot *value = &reader->scratch[cpu];
        snapshot->sum_nanoseconds += value->sum_nanoseconds;
        for (int bucket = 0; bucket < ND_LATENCY_BUCKET_COUNT; bucket++)
            snapshot->buckets[bucket] += value->buckets[bucket];
    }
    return 0;
}

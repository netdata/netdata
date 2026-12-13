// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <stdlib.h>

#include "netdata_syscalls.elf.h"
#include "../bpf_object.h"
#include "../percpu_array.h"
#include "reader_libbpf.h"

struct nd_syscall_reader {
    struct bpf_object *object;
    struct bpf_map *counts;
    struct nd_percpu_u64_array scratch;
    struct bpf_link *links[ND_SYSCALL_COUNTERS];
};

static const char *const programs[ND_SYSCALL_COUNTERS] = {
    [ND_MOUNT] = "enter_mount",
    [ND_UMOUNT] = "enter_umount",
    [ND_MOUNT_ERRORS] = "exit_mount",
    [ND_UMOUNT_ERRORS] = "exit_umount",
    [ND_SYNC] = "enter_sync",
    [ND_SYNCFS] = "enter_syncfs",
    [ND_MSYNC] = "enter_msync",
    [ND_FSYNC] = "enter_fsync",
    [ND_FDATASYNC] = "enter_fdatasync",
    [ND_SYNC_FILE_RANGE] = "enter_sync_file_range",
};

void nd_syscall_close(struct nd_syscall_reader *reader)
{
    if (!reader)
        return;

    for (size_t i = 0; i < ND_SYSCALL_COUNTERS; i++)
        bpf_link__destroy(reader->links[i]);
    bpf_object__close(reader->object);
    free(reader->scratch.cpu_values);
    free(reader);
}

int nd_syscall_open(struct nd_syscall_reader **out, uint32_t wanted, uint32_t *attached, const char **operation)
{
    *operation = "allocate syscall reader";
    struct nd_syscall_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    int status;
    *operation = "open embedded syscall probes";
    reader->object = nd_bpf_object_open(netdata_syscalls_elf, sizeof(netdata_syscalls_elf), "netdata_syscalls");
    if (!reader->object) {
        status = -errno;
        goto fail;
    }

    struct bpf_program *progs[ND_SYSCALL_COUNTERS];
    for (size_t i = 0; i < ND_SYSCALL_COUNTERS; i++) {
        *operation = programs[i];
        progs[i] = bpf_object__find_program_by_name(reader->object, programs[i]);
        if (!progs[i]) {
            status = -EINVAL;
            goto fail;
        }
        status = bpf_program__set_autoload(progs[i], wanted & (1U << i));
        if (status)
            goto fail;
    }

    *operation = "validate syscall_counts map";
    reader->counts = bpf_object__find_map_by_name(reader->object, "syscall_counts");
    if (!nd_percpu_u64_array_matches(reader->counts, ND_SYSCALL_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }
    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    *operation = (wanted & (1U << ND_MOUNT_ERRORS))
        ? "load mount probes (requires fexit on native mount and umount)"
        : "load sync probes";
    status = bpf_object__load(reader->object);
    if (status)
        goto fail;

    *attached = 0;
    for (size_t i = 0; i < ND_SYSCALL_COUNTERS; i++) {
        uint32_t bit = 1U << i;
        if (!(wanted & bit))
            continue;

        *operation = programs[i];
        struct bpf_link *link = bpf_program__attach(progs[i]);
        status = (int)libbpf_get_error(link);
        if (status) {
            if (i == ND_MOUNT_ERRORS)
                *operation = "attach mount error probe (requires fexit on native mount)";
            if (i == ND_UMOUNT_ERRORS)
                *operation = "attach unmount error probe (requires fexit on native umount)";
            // Sync can report the remaining calls when a syscall is absent.
            if (i >= ND_SYNC && status == -ENOENT)
                continue;
            goto fail;
        }
        reader->links[i] = link;
        *attached |= bit;
    }
    if (!*attached) {
        *operation = "no supported synchronization syscall found";
        status = -ENOENT;
        goto fail;
    }
    *out = reader;
    return 0;

fail:
    nd_syscall_close(reader);
    return status;
}

int nd_syscall_read(struct nd_syscall_reader *reader, uint64_t counts[ND_SYSCALL_COUNTERS], uint32_t *failed_key)
{
    return nd_percpu_u64_array_read(&reader->scratch, reader->counts, counts, ND_SYSCALL_COUNTERS, failed_key);
}

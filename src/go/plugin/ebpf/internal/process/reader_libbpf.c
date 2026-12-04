// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include "../bpf_object.h"
#include "../percpu_array.h"
#include "netdata_process.elf.h"
#include "reader_libbpf.h"

static const struct {
    const char *name;
    bool error_probe;
    const char *target;
    const char *alias;
} programs[] = {
    { .name = "process_start" },
    { .name = "process_exit" },
    { .name = "process_release" },
    { .name = "process_clone_failed", .error_probe = true },
    { .name = "process_clone3_failed", .error_probe = true },
#if defined(__x86_64__)
    // The exported zero-argument syscall names can be aliases of the BTF function.
    { "process_fork_failed", true, "__do_sys_fork", "__x64_sys_fork" },
    { "process_vfork_failed", true, "__do_sys_vfork", "__x64_sys_vfork" },
#endif
};

enum { PROCESS_PROGRAMS = sizeof(programs) / sizeof(programs[0]) };

struct nd_process_reader {
    struct bpf_object *object;
    struct bpf_map *counts;
    struct nd_percpu_u64_array scratch;
    struct bpf_link *links[PROCESS_PROGRAMS];
};

void nd_process_close(struct nd_process_reader *reader)
{
    if (!reader)
        return;

    for (size_t i = 0; i < PROCESS_PROGRAMS; i++)
        bpf_link__destroy(reader->links[i]);
    bpf_object__close(reader->object);
    free(reader->scratch.cpu_values);
    free(reader);
}

int nd_process_open(struct nd_process_reader **out, bool report_errors, const char **operation)
{
    *operation = "allocate process reader";
    struct nd_process_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded process probes";
    reader->object = nd_bpf_object_open(netdata_process_elf, sizeof(netdata_process_elf), "netdata_process");
    int status = (int)libbpf_get_error(reader->object);
    if (status)
        goto fail;

    struct bpf_program *probes[PROCESS_PROGRAMS];
    for (size_t i = 0; i < PROCESS_PROGRAMS; i++) {
        *operation = programs[i].name;
        struct bpf_program *probe = bpf_object__find_program_by_name(reader->object, programs[i].name);
        if (!probe) {
            status = -ENOENT;
            goto fail;
        }
        probes[i] = probe;
        if (programs[i].error_probe && !report_errors) {
            status = bpf_program__set_autoload(probe, false);
            if (status)
                goto fail;
        } else if (programs[i].target) {
            status = bpf_program__set_attach_target(probe, 0, programs[i].target);
            if (status == -ESRCH)
                status = bpf_program__set_attach_target(probe, 0, programs[i].alias);
            if (status)
                goto fail;
        }
    }

    *operation = "validate process_counts map";
    reader->counts = bpf_object__find_map_by_name(reader->object, "process_counts");
    if (!nd_percpu_u64_array_matches(reader->counts, ND_PROCESS_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }
    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    *operation = report_errors ? "load scheduler and native fork-family return probes" : "load scheduler probes";
    status = bpf_object__load(reader->object);
    if (status)
        goto fail;

    for (size_t i = 0; i < PROCESS_PROGRAMS; i++) {
        if (!bpf_program__autoload(probes[i]))
            continue;

        *operation = programs[i].name;
        struct bpf_link *link = bpf_program__attach_trace(probes[i]);
        status = (int)libbpf_get_error(link);
        if (status)
            goto fail;
        reader->links[i] = link;
    }

    *out = reader;
    return 0;

fail:
    nd_process_close(reader);
    return status;
}

int nd_process_read(struct nd_process_reader *reader, uint64_t counts[ND_PROCESS_COUNTERS], uint32_t *failed_key)
{
    return nd_percpu_u64_array_read(&reader->scratch, reader->counts, counts, ND_PROCESS_COUNTERS, failed_key);
}

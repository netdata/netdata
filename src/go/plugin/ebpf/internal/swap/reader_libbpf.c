// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include "../bpf_object.h"
#include "netdata_swap.elf.h"
#include "reader_libbpf.h"
#include "targets.h"

struct nd_swap_reader {
    struct bpf_object *object;
    struct bpf_map *counts;
    struct bpf_map *scoped_counts;
    struct bpf_map *filter;
    struct nd_percpu_u64_array scratch;
    struct bpf_link *links[ND_SWAP_COUNTERS];
    struct bpf_link *witness_link;
    struct nd_scope_reader scope;
};

static const char *const programs[ND_SWAP_COUNTERS][ND_SWAP_PROBES] = {
    [ND_SWAP_READ] = {"swap_read", "swap_read_page", "swap_read_folio_first", "swap_read_folio_second"},
    [ND_SWAP_WRITE] = {"swap_write", "swap_write_page", "swap_write_folio_first", "swap_write_folio_second"},
};

static int resolve_targets(struct nd_swap_target targets[ND_SWAP_COUNTERS], const char **operation,
                           const char **cgroup_unavailable)
{
    *operation = "parse running-kernel BTF";
    struct btf *btf = btf__parse(ND_KERNEL_BTF_PATH, NULL);
    int status = (int)libbpf_get_error(btf);
    if (status)
        return status;

    *operation = "resolve outer swap read (swap_read_folio or swap_readpage)";
    status = nd_swap_target_resolve(btf, "swap_read_folio", "swap_readpage", false, &targets[ND_SWAP_READ]);
    if (!status) {
        *operation = "resolve outer swap write (swap_writeout or swap_writepage)";
        status = nd_swap_target_resolve(btf, "swap_writeout", "swap_writepage", true, &targets[ND_SWAP_WRITE]);
    }

    if (!status && cgroup_unavailable)
        *cgroup_unavailable = nd_swap_cgroup_unavailable(btf, targets[ND_SWAP_READ].probe, targets[ND_SWAP_WRITE].probe);

    btf__free(btf);
    return status;
}

void nd_swap_close(struct nd_swap_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->witness_link);
    for (size_t i = ND_SWAP_COUNTERS; i > 0; i--)
        bpf_link__destroy(reader->links[i - 1]);
    nd_scope_reader_close(&reader->scope);
    bpf_object__close(reader->object);
    free(reader->scratch.cpu_values);
    free(reader);
}

int nd_swap_open(struct nd_swap_reader **out, bool scoped, bool witness, const char **operation,
                 const char **cgroup_unavailable)
{
    struct nd_swap_target targets[ND_SWAP_COUNTERS];
    int status = resolve_targets(targets, operation, scoped ? cgroup_unavailable : NULL);
    if (status)
        return status;

    *operation = "allocate swap reader";
    struct nd_swap_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded swap probes";
    reader->object = nd_bpf_object_open(netdata_swap_elf, sizeof(netdata_swap_elf), "netdata_swap");
    status = (int)libbpf_get_error(reader->object);
    if (status)
        goto fail;

    *operation = "select swap programs";
    struct bpf_program *program;
    bpf_object__for_each_program(program, reader->object) {
        status = bpf_program__set_autoload(program, false);
        if (status)
            goto fail;
    }

    struct bpf_program *selected[ND_SWAP_COUNTERS];
    for (size_t i = 0; i < ND_SWAP_COUNTERS; i++) {
        const char *name = programs[i][scoped ? targets[i].probe : ND_SWAP_PROBE_HOST];
        *operation = name;
        selected[i] = bpf_object__find_program_by_name(reader->object, name);
        if (!selected[i]) {
            status = -ENOENT;
            goto fail;
        }
        status = bpf_program__set_autoload(selected[i], true);
        if (status)
            goto fail;

        *operation = targets[i].name;
        status = bpf_program__set_attach_target(selected[i], 0, targets[i].name);
        if (status)
            goto fail;
    }

    *operation = "swap_proc_witness";
    struct bpf_program *witness_probe = bpf_object__find_program_by_name(reader->object, *operation);
    if (!witness_probe) {
        status = -ENOENT;
        goto fail;
    }
    status = bpf_program__set_autoload(witness_probe, witness);
    if (status)
        goto fail;

    *operation = "validate swap_counts map";
    reader->counts = bpf_object__find_map_by_name(reader->object, "swap_counts");
    if (!nd_percpu_u64_array_matches(reader->counts, ND_SWAP_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }
    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    *operation = "configure scoped swap maps";
    struct bpf_map *events = bpf_object__find_map_by_name(reader->object, "swap_events");
    reader->scoped_counts = bpf_object__find_map_by_name(reader->object, "swap_scoped_counts");
    reader->filter = bpf_object__find_map_by_name(reader->object, "swap_reader_filter");
    if (!events || !reader->filter || !nd_percpu_u64_array_matches(reader->scoped_counts, ND_PROCESS_SCOPE_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    struct bpf_map *map;
    bpf_object__for_each_map(map, reader->object) {
        bool create = map == reader->counts || (scoped && (map != reader->filter || witness));
        status = bpf_map__set_autocreate(map, create);
        if (status)
            goto fail;
    }

    *operation = "load outer swap read and write probes";
    status = bpf_object__load(reader->object);
    if (status)
        goto fail;

    if (scoped) {
        status = nd_scope_reader_open(&reader->scope, events, ND_PROCESS_EVENT_SWAP_WRITE, operation);
        if (status)
            goto fail;
    }

    for (size_t i = 0; i < ND_SWAP_COUNTERS; i++) {
        *operation = targets[i].name;
        struct bpf_link *link = bpf_program__attach_trace(selected[i]);
        status = (int)libbpf_get_error(link);
        if (status)
            goto fail;
        reader->links[i] = link;
    }

    if (witness) {
        *operation = "attach proc_tgid_stat witness";
        struct bpf_link *link = bpf_program__attach_trace(witness_probe);
        status = (int)libbpf_get_error(link);
        if (status)
            goto fail;
        reader->witness_link = link;
    }

    *out = reader;
    return 0;

fail:
    nd_swap_close(reader);
    return status;
}

int nd_swap_read(struct nd_swap_reader *reader, uint64_t counts[ND_SWAP_COUNTERS], uint32_t *failed_key)
{
    return nd_percpu_u64_array_read(&reader->scratch, reader->counts, counts, ND_SWAP_COUNTERS, failed_key);
}

int nd_swap_drain(struct nd_swap_reader *reader, struct nd_scope_batch *batch)
{
    return nd_scope_reader_drain(&reader->scope, &reader->scratch, reader->scoped_counts, batch);
}

int nd_swap_set_witness_reader(struct nd_swap_reader *reader, uint32_t pidns, uint32_t tid)
{
    return nd_scope_set_witness_reader(reader->witness_link, reader->filter, pidns, tid);
}

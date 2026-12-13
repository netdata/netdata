// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include "../bpf_object.h"
#include "netdata_shm.elf.h"
#include "reader_libbpf.h"

struct nd_shm_reader {
    struct bpf_object *object;
    struct bpf_map *counts;
    struct bpf_map *scoped_counts;
    struct bpf_map *filter;
    struct nd_percpu_u64_array scratch;
    struct bpf_link *links[ND_SHM_COUNTERS];
    struct bpf_link *witness_link;
    struct nd_scope_reader scope;
};

#define SHM_PROGRAM(name) {"shm_" #name, "shm_scoped_" #name, "attach native " #name " entry probe"}

static const struct {
    const char *host;
    const char *scoped;
    const char *attach;
} programs[ND_SHM_COUNTERS] = {
    [ND_SHM_GET] = SHM_PROGRAM(shmget),
    [ND_SHM_AT] = SHM_PROGRAM(shmat),
    [ND_SHM_DT] = SHM_PROGRAM(shmdt),
    [ND_SHM_CTL] = SHM_PROGRAM(shmctl),
};

void nd_shm_close(struct nd_shm_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->witness_link);
    for (size_t i = ND_SHM_COUNTERS; i > 0; i--)
        bpf_link__destroy(reader->links[i - 1]);
    nd_scope_reader_close(&reader->scope);
    bpf_object__close(reader->object);
    free(reader->scratch.cpu_values);
    free(reader);
}

int nd_shm_open(struct nd_shm_reader **out, bool scoped, bool witness, const char **operation)
{
    *operation = "allocate shm reader";
    struct nd_shm_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded shm probes";
    reader->object = nd_bpf_object_open(netdata_shm_elf, sizeof(netdata_shm_elf), "netdata_shm");
    int status = (int)libbpf_get_error(reader->object);
    if (status)
        goto fail;

    struct bpf_program *selected[ND_SHM_COUNTERS];
    for (size_t i = 0; i < ND_SHM_COUNTERS; i++) {
        *operation = scoped ? programs[i].host : programs[i].scoped;
        struct bpf_program *other = bpf_object__find_program_by_name(reader->object, *operation);
        if (!other) {
            status = -ENOENT;
            goto fail;
        }
        status = bpf_program__set_autoload(other, false);
        if (status)
            goto fail;

        *operation = scoped ? programs[i].scoped : programs[i].host;
        selected[i] = bpf_object__find_program_by_name(reader->object, *operation);
        if (!selected[i]) {
            status = -ENOENT;
            goto fail;
        }
    }

    *operation = "shm_proc_witness";
    struct bpf_program *witness_probe = bpf_object__find_program_by_name(reader->object, *operation);
    if (!witness_probe) {
        status = -ENOENT;
        goto fail;
    }
    status = bpf_program__set_autoload(witness_probe, witness);
    if (status)
        goto fail;

    *operation = "validate shm_counts map";
    reader->counts = bpf_object__find_map_by_name(reader->object, "shm_counts");
    if (!nd_percpu_u64_array_matches(reader->counts, ND_SHM_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }
    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    *operation = "configure scoped shm maps";
    struct bpf_map *events = bpf_object__find_map_by_name(reader->object, "shm_events");
    reader->scoped_counts = bpf_object__find_map_by_name(reader->object, "shm_scoped_counts");
    reader->filter = bpf_object__find_map_by_name(reader->object, "shm_reader_filter");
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

    *operation = witness ? "load native shm entry and proc witness probes" : "load native shm entry probes";
    status = bpf_object__load(reader->object);
    if (status)
        goto fail;

    if (scoped) {
        status = nd_scope_reader_open(&reader->scope, events, ND_PROCESS_EVENT_SHM_CTL, operation);
        if (status)
            goto fail;
    }

    for (size_t i = 0; i < ND_SHM_COUNTERS; i++) {
        *operation = programs[i].attach;
        struct bpf_link *link = bpf_program__attach(selected[i]);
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
    nd_shm_close(reader);
    return status;
}

int nd_shm_read(struct nd_shm_reader *reader, uint64_t counts[ND_SHM_COUNTERS], uint32_t *failed_key)
{
    return nd_percpu_u64_array_read(&reader->scratch, reader->counts, counts, ND_SHM_COUNTERS, failed_key);
}

int nd_shm_read_scope_loss(struct nd_shm_reader *reader, struct nd_scope_loss *loss)
{
    return nd_scope_read_loss(&reader->scratch, reader->scoped_counts, loss);
}

int nd_shm_drain(struct nd_shm_reader *reader, struct nd_scope_batch *batch)
{
    return nd_scope_reader_drain(&reader->scope, &reader->scratch, reader->scoped_counts, batch);
}

int nd_shm_set_witness_reader(struct nd_shm_reader *reader, uint32_t pidns, uint32_t tid)
{
    return nd_scope_set_witness_reader(reader->witness_link, reader->filter, pidns, tid);
}

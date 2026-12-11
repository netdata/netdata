// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <stdlib.h>
#include <string.h>

#include <bpf/bpf.h>
#include <bpf/btf.h>

#include "../bpf_object.h"
#include "netdata_disk.elf.h"
#include "reader_libbpf.h"

struct nd_disk_reader {
    struct bpf_object *object;
    struct bpf_link *issue;
    struct bpf_link *complete;
    struct bpf_link *end_stacked;
    struct nd_disk_snapshot *cpu_values;
    int cpu_count;
    int histograms_fd;
    unsigned long long generation;
};

static int validate_tracepoint(const struct btf *btf, const char *name, bool complete)
{
    int id = btf__find_by_name_kind(btf, name, BTF_KIND_TYPEDEF);
    if (id < 0)
        return id;
    const struct btf_type *ptr = btf__type_by_id(btf, btf__resolve_type(btf, id));
    if (!ptr || !btf_is_ptr(ptr))
        return -EINVAL;
    const struct btf_type *proto = btf__type_by_id(btf, ptr->type);
    if (!proto || !btf_is_func_proto(proto) || btf_vlen(proto) != (complete ? 4 : 2))
        return -EINVAL;

    // The callback's first parameter is private data and is omitted from raw BPF arguments.
    const struct btf_param *params = btf_params(proto);
    ptr = btf__type_by_id(btf, btf__resolve_type(btf, params[1].type));
    if (!ptr || !btf_is_ptr(ptr))
        return -EINVAL;
    const struct btf_type *request = btf__type_by_id(btf, btf__resolve_type(btf, ptr->type));
    if (!request || !btf_is_struct(request))
        return -EINVAL;
    const char *request_name = btf__name_by_offset(btf, request->name_off);
    if (!request_name || strcmp(request_name, "request"))
        return -EINVAL;
    if (complete) {
        const struct btf_type *bytes = btf__type_by_id(btf, btf__resolve_type(btf, params[3].type));
        if (!bytes || !btf_is_int(bytes) || bytes->size != sizeof(unsigned int) ||
            (btf_int_encoding(bytes) & BTF_INT_SIGNED))
            return -EINVAL;
    }
    return 0;
}

static bool has_diskseq(const struct btf *btf)
{
    int id = btf__find_by_name_kind(btf, "gendisk", BTF_KIND_STRUCT);
    if (id < 0)
        return false;
    const struct btf_type *disk = btf__type_by_id(btf, id);
    const struct btf_member *fields = btf_members(disk);
    for (unsigned int i = 0; i < btf_vlen(disk); i++) {
        const char *name = btf__name_by_offset(btf, fields[i].name_off);
        if (name && !strcmp(name, "diskseq"))
            return btf__resolve_size(btf, fields[i].type) == sizeof(unsigned long long);
    }
    return false;
}

static int find_block_enum_value(const struct btf *btf, const char *member, unsigned int *value)
{
    // These kernel enums may be anonymous, so find the enumerators directly.
    for (unsigned int id = 1; id < btf__type_cnt(btf); id++) {
        const struct btf_type *type = btf__type_by_id(btf, id);
        if (!btf_is_enum(type))
            continue;
        const struct btf_enum *values = btf_enum(type);
        for (unsigned int i = 0; i < btf_vlen(type); i++) {
            const char *name = btf__name_by_offset(btf, values[i].name_off);
            if (!name || strcmp(name, member))
                continue;
            if (values[i].val < 0)
                return -EINVAL;
            *value = values[i].val;
            return 0;
        }
    }

    return -ENOENT;
}

static int validate_kernel(struct nd_disk_probe_config *config, const char **operation)
{
    *operation = "read running-kernel BTF";
    struct btf *btf = btf__load_vmlinux_btf();
    int status = libbpf_get_error(btf);
    if (status)
        return status;

    *operation = "find required gendisk.diskseq in kernel BTF";
    status = -EOPNOTSUPP;
    if (!has_diskseq(btf))
        goto done;

    *operation = "validate block_rq_issue arguments in kernel BTF";
    status = validate_tracepoint(btf, "btf_trace_block_rq_issue", false);
    if (status)
        goto done;
    *operation = "validate block_rq_complete arguments in kernel BTF";
    status = validate_tracepoint(btf, "btf_trace_block_rq_complete", true);
    if (status)
        goto done;
    *operation = "find required __RQF_FLUSH_SEQ in kernel BTF";
    unsigned int flush_bit;
    status = find_block_enum_value(btf, "__RQF_FLUSH_SEQ", &flush_bit);
    if (status == -ENOENT)
        status = -EOPNOTSUPP;
    if (status)
        goto done;
    if (flush_bit >= 32) {
        status = -EINVAL;
        goto done;
    }
    config->flush_sequence_mask = 1U << flush_bit;

    *operation = "find required BLK_MQ_F_STACKING in kernel BTF";
    status = find_block_enum_value(btf, "BLK_MQ_F_STACKING", &config->stacking_mask);
    if (status == -ENOENT)
        status = -EOPNOTSUPP;
    if (!status && (!config->stacking_mask || (config->stacking_mask & (config->stacking_mask - 1))))
        status = -EINVAL;

done:
    btf__free(btf);
    return status;
}

void nd_disk_close(struct nd_disk_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->issue);
    bpf_link__destroy(reader->complete);
    bpf_link__destroy(reader->end_stacked);
    bpf_object__close(reader->object);
    free(reader->cpu_values);
    free(reader);
}

int nd_disk_open(struct nd_disk_reader **out, const char **operation)
{
    struct nd_disk_probe_config config;
    int status = validate_kernel(&config, operation);
    if (status)
        return status;

    *operation = "allocate disk reader";
    struct nd_disk_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded disk latency object";
    struct bpf_object *object = nd_bpf_object_open(netdata_disk_elf, sizeof(netdata_disk_elf), "netdata_disk");
    status = libbpf_get_error(object);
    if (status)
        goto fail;
    reader->object = object;

    *operation = "validate disk_histograms map";
    struct bpf_map *histograms = bpf_object__find_map_by_name(object, "disk_histograms");
    if (!histograms || bpf_map__type(histograms) != BPF_MAP_TYPE_PERCPU_HASH ||
        bpf_map__map_flags(histograms) != BPF_F_NO_PREALLOC ||
        bpf_map__key_size(histograms) != sizeof(unsigned long long) ||
        bpf_map__value_size(histograms) != sizeof(struct nd_disk_snapshot)) {
        status = -EINVAL;
        goto fail;
    }

    *operation = "configure block request flags";
    struct bpf_map *rodata = bpf_object__find_map_by_name(object, ".rodata");
    if (!rodata) {
        status = -ENOENT;
        goto fail;
    }
    status = bpf_map__set_initial_value(rodata, &config, sizeof(config));
    if (status)
        goto fail;

    *operation = "find embedded block request probes";
    struct bpf_program *issue = bpf_object__find_program_by_name(object, "disk_issue");
    struct bpf_program *complete = bpf_object__find_program_by_name(object, "disk_complete");
    struct bpf_program *end_stacked = bpf_object__find_program_by_name(object, "disk_end_stacked_request");
    if (!issue || !complete || !end_stacked) {
        status = -ENOENT;
        goto fail;
    }

    *operation = "allocate per-CPU histogram buffer";
    reader->cpu_count = libbpf_num_possible_cpus();
    if (reader->cpu_count <= 0) {
        status = reader->cpu_count ? reader->cpu_count : -EINVAL;
        goto fail;
    }
    reader->cpu_values = calloc(reader->cpu_count, sizeof(*reader->cpu_values));
    if (!reader->cpu_values) {
        status = -ENOMEM;
        goto fail;
    }

    *operation = "load block request probes using kernel BTF";
    status = bpf_object__load(object);
    if (status)
        goto fail;

    *operation = "get disk_histograms map fd";
    status = bpf_map__fd(histograms);
    if (status < 0)
        goto fail;
    reader->histograms_fd = status;

    *operation = "attach block_rq_complete";
    struct bpf_link *link = bpf_program__attach_raw_tracepoint(complete, "block_rq_complete");
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->complete = link;

    *operation = "attach blk_mq_end_request for stacked requests";
    link = bpf_program__attach_kprobe(end_stacked, false, "blk_mq_end_request");
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->end_stacked = link;

    *operation = "attach block_rq_issue";
    link = bpf_program__attach_raw_tracepoint(issue, "block_rq_issue");
    status = libbpf_get_error(link);
    if (status)
        goto fail;
    reader->issue = link;

    *out = reader;
    return 0;

fail:
    nd_disk_close(reader);
    return status;
}

int nd_disk_read(struct nd_disk_reader *reader, unsigned long long sequence, struct nd_disk_snapshot *snapshot)
{
    memset(snapshot, 0, sizeof(*snapshot));
    int status = bpf_map_lookup_elem(reader->histograms_fd, &sequence, reader->cpu_values);
    if (status == -ENOENT) {
        memset(reader->cpu_values, 0, reader->cpu_count * sizeof(*reader->cpu_values));
        unsigned long long generation = ++reader->generation;
        for (int cpu = 0; cpu < reader->cpu_count; cpu++)
            reader->cpu_values[cpu].generation = generation;
        // Only this reader can add/remove histogram keys. The successful
        // insertion itself is the zero baseline even if I/O follows immediately.
        return bpf_map_update_elem(reader->histograms_fd, &sequence, reader->cpu_values, BPF_NOEXIST);
    }
    if (status)
        return status;

    for (int cpu = 0; cpu < reader->cpu_count; cpu++) {
        const struct nd_disk_snapshot *value = &reader->cpu_values[cpu];
        snapshot->sum_nanoseconds += value->sum_nanoseconds;
        snapshot->dropped += value->dropped;
        for (size_t bucket = 0; bucket < ND_LATENCY_BUCKET_COUNT; bucket++)
            snapshot->buckets[bucket] += value->buckets[bucket];
    }
    return 0;
}

int nd_disk_forget(struct nd_disk_reader *reader, unsigned long long sequence)
{
    int status = bpf_map_delete_elem(reader->histograms_fd, &sequence);
    return status == -ENOENT ? 0 : status;
}

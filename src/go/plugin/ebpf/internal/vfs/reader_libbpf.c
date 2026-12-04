// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <bpf/btf.h>

#include "../bpf_object.h"
#include "netdata_vfs.elf.h"
#include "reader_libbpf.h"
#include "targets.h"

struct nd_vfs_programs {
    unsigned int slot;
    const char *host;
    const char *scoped;
};

struct nd_vfs_target {
    const char *name;
    unsigned int return_bits;
    struct nd_vfs_programs programs[2];
    bool optional;
};

#define VFS_PROGRAMS(name, slot) {slot, #name "_" #slot, #name "_" #slot "_scoped"}
#define VFS_FIXED_TARGET(name, operation, kind, bits, slot) \
    {#name, bits, {VFS_PROGRAMS(name, slot)}, false},
#define VFS_VARIABLE_TARGET(name, operation, kind, bits, first, second) \
    {#name, bits, {VFS_PROGRAMS(name, first), VFS_PROGRAMS(name, second)}, false},

#define VFS_OPTIONAL_TARGET(name, operation, kind, bits, slot) \
    {#name, bits, {VFS_PROGRAMS(name, slot)}, true},

static const struct nd_vfs_target targets[] = {
    ND_VFS_TARGETS(VFS_FIXED_TARGET, VFS_VARIABLE_TARGET, VFS_OPTIONAL_TARGET)
};

enum { ND_VFS_TARGET_COUNT = sizeof(targets) / sizeof(targets[0]) };

struct nd_vfs_reader {
    struct bpf_object *object;
    struct bpf_map *counts;
    struct bpf_map *scoped_counts;
    struct bpf_map *filter;
    struct nd_vfs_counts *cpu_values;
    int cpu_count;
    struct nd_percpu_u64_array scope_scratch;
    struct bpf_link *links[ND_VFS_TARGET_COUNT];
    struct bpf_link *witness_link;
    struct nd_scope_reader scope;
};

static const struct btf_type *resolved_type(const struct btf *btf, unsigned int id)
{
    int resolved = btf__resolve_type(btf, id);
    return resolved > 0 ? btf__type_by_id(btf, resolved) : NULL;
}

static int target_return_slot(const struct btf *btf, const struct nd_vfs_target *target)
{
    int id = btf__find_by_name_kind(btf, target->name, BTF_KIND_FUNC);
    if (id < 0)
        return id;

    const struct btf_type *function = btf__type_by_id(btf, id);
    const struct btf_type *proto = btf__type_by_id(btf, function->type);
    if (!proto || !btf_is_func_proto(proto))
        return -EOPNOTSUPP;

    const struct btf_type *result = resolved_type(btf, proto->type);
    if (!result || !btf_is_int(result) || btf_int_encoding(result) != BTF_INT_SIGNED ||
        result->size != target->return_bits / 8 || btf_int_bits(result) != target->return_bits ||
        btf_int_offset(result) != 0)
        return -EOPNOTSUPP;

    // At fexit the return follows the argument slots, not the parameter
    // count. Accept only pointers and integer scalars occupying one slot each.
    unsigned int count = btf_vlen(proto);
    const struct btf_param *parameter = btf_params(proto);
    for (unsigned int i = 0; i < count; i++) {
        const struct btf_type *arg = resolved_type(btf, parameter[i].type);
        if (!arg)
            return -EOPNOTSUPP;
        if (btf_is_ptr(arg))
            continue;
        if (!(btf_is_int(arg) || btf_is_any_enum(arg)) || !arg->size || arg->size > sizeof(uint64_t))
            return -EOPNOTSUPP;
    }
    return (int)count;
}

static int resolve_targets(const char *names[ND_VFS_TARGET_COUNT], bool scoped, const char **operation,
                           const char **target_name)
{
    *operation = "parse running-kernel BTF";
    struct btf *btf = btf__parse(ND_KERNEL_BTF_PATH, NULL);
    int status = (int)libbpf_get_error(btf);
    if (status)
        return status;

    *operation = "resolve a supported fexit return layout in running-kernel BTF";
    for (size_t i = 0; i < ND_VFS_TARGET_COUNT; i++) {
        const struct nd_vfs_target *target = &targets[i];
        *target_name = target->name;
        int slot = target_return_slot(btf, target);
        if (slot == -ENOENT && target->optional)
            continue;
        if (slot < 0) {
            status = slot;
            break;
        }

        const struct nd_vfs_programs *programs = &target->programs[0];
        if (programs->slot != (unsigned int)slot)
            programs = &target->programs[1];
        if (!programs->host || programs->slot != (unsigned int)slot) {
            status = -EOPNOTSUPP;
            break;
        }
        names[i] = scoped ? programs->scoped : programs->host;
    }
    if (!status)
        *target_name = NULL;
    btf__free(btf);
    return status;
}

void nd_vfs_close(struct nd_vfs_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->witness_link);
    for (size_t i = ND_VFS_TARGET_COUNT; i > 0; i--)
        bpf_link__destroy(reader->links[i - 1]);
    nd_scope_reader_close(&reader->scope);
    bpf_object__close(reader->object);
    free(reader->scope_scratch.cpu_values);
    free(reader->cpu_values);
    free(reader);
}

int nd_vfs_open(struct nd_vfs_reader **out, bool scoped, bool witness, const char **operation,
                const char **target_name)
{
    const char *program_names[ND_VFS_TARGET_COUNT] = {0};
    int status = resolve_targets(program_names, scoped, operation, target_name);
    if (status)
        return status;

    *operation = "allocate VFS reader";
    struct nd_vfs_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded VFS probes";
    reader->object = nd_bpf_object_open(netdata_vfs_elf, sizeof(netdata_vfs_elf), "netdata_vfs");
    status = (int)libbpf_get_error(reader->object);
    if (status)
        goto fail;

    *operation = "configure VFS program loading";
    struct bpf_program *program;
    bpf_object__for_each_program(program, reader->object) {
        status = bpf_program__set_autoload(program, false);
        if (status)
            goto fail;
    }

    struct bpf_program *selected[ND_VFS_TARGET_COUNT] = {0};
    for (size_t i = 0; i < ND_VFS_TARGET_COUNT; i++) {
        if (!program_names[i])
            continue;
        *target_name = targets[i].name;
        *operation = "select VFS fexit program";
        selected[i] = bpf_object__find_program_by_name(reader->object, program_names[i]);
        if (!selected[i]) {
            status = -ENOENT;
            goto fail;
        }
        status = bpf_program__set_autoload(selected[i], true);
        if (status)
            goto fail;

        *operation = "set VFS fexit attachment target";
        status = bpf_program__set_attach_target(selected[i], 0, *target_name);
        if (status)
            goto fail;
    }
    *target_name = NULL;

    struct bpf_program *witness_probe = NULL;
    if (witness) {
        *operation = "select proc_tgid_stat witness program";
        witness_probe = bpf_object__find_program_by_name(reader->object, "vfs_proc_witness");
        if (!witness_probe) {
            status = -ENOENT;
            goto fail;
        }
        status = bpf_program__set_autoload(witness_probe, true);
        if (status)
            goto fail;
    }

    *operation = "validate vfs_counts map";
    reader->counts = bpf_object__find_map_by_name(reader->object, "vfs_counts");
    if (!reader->counts || bpf_map__type(reader->counts) != BPF_MAP_TYPE_PERCPU_ARRAY ||
        bpf_map__key_size(reader->counts) != sizeof(uint32_t) ||
        bpf_map__value_size(reader->counts) != sizeof(struct nd_vfs_counts) ||
        bpf_map__max_entries(reader->counts) != ND_VFS_OPERATIONS) {
        status = -EINVAL;
        goto fail;
    }

    *operation = "determine the number of possible CPUs";
    reader->cpu_count = libbpf_num_possible_cpus();
    if (reader->cpu_count <= 0) {
        status = reader->cpu_count ? reader->cpu_count : -EINVAL;
        goto fail;
    }

    *operation = "allocate per-CPU VFS counters";
    reader->cpu_values = calloc(reader->cpu_count, sizeof(*reader->cpu_values));
    if (!reader->cpu_values) {
        status = -ENOMEM;
        goto fail;
    }

    struct bpf_map *events = NULL;
    if (scoped) {
        *operation = "validate scoped VFS maps";
        events = bpf_object__find_map_by_name(reader->object, "vfs_events");
        reader->scoped_counts = bpf_object__find_map_by_name(reader->object, "vfs_scoped_counts");
        reader->filter = bpf_object__find_map_by_name(reader->object, "vfs_reader_filter");
        if (!events || !reader->filter || !nd_percpu_u64_array_matches(reader->scoped_counts, ND_PROCESS_SCOPE_COUNTERS)) {
            status = -EINVAL;
            goto fail;
        }
        status = nd_percpu_u64_array_init(&reader->scope_scratch, operation);
        if (status)
            goto fail;
    }

    *operation = "configure VFS map creation";
    struct bpf_map *map;
    bpf_object__for_each_map(map, reader->object) {
        bool create = map == reader->counts || map == events || map == reader->scoped_counts ||
                      (witness && map == reader->filter);
        status = bpf_map__set_autocreate(map, create);
        if (status)
            goto fail;
    }

    *operation = witness ? "load VFS fexit and proc_tgid_stat witness programs" : "load VFS fexit programs";
    status = bpf_object__load(reader->object);
    if (status)
        goto fail;

    if (scoped) {
        status = nd_scope_reader_open(&reader->scope, events, ND_PROCESS_EVENT_VFS_FSYNC, operation);
        if (status)
            goto fail;
    }

    *operation = "attach VFS fexit program";
    for (size_t i = 0; i < ND_VFS_TARGET_COUNT; i++) {
        if (!selected[i])
            continue;
        *target_name = targets[i].name;
        struct bpf_link *link = bpf_program__attach_trace(selected[i]);
        status = (int)libbpf_get_error(link);
        if (status)
            goto fail;
        reader->links[i] = link;
    }
    *target_name = NULL;

    if (witness_probe) {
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
    nd_vfs_close(reader);
    return status;
}

int nd_vfs_read(struct nd_vfs_reader *reader, struct nd_vfs_counts counts[ND_VFS_OPERATIONS],
                uint32_t *failed_key)
{
    size_t values_size = (size_t)reader->cpu_count * sizeof(*reader->cpu_values);
    for (uint32_t key = 0; key < ND_VFS_OPERATIONS; key++) {
        int status = bpf_map__lookup_elem(reader->counts, &key, sizeof(key), reader->cpu_values, values_size, 0);
        if (status) {
            *failed_key = key;
            return status;
        }

        struct nd_vfs_counts total = {0};
        for (int cpu = 0; cpu < reader->cpu_count; cpu++) {
            total.calls += reader->cpu_values[cpu].calls;
            total.errors += reader->cpu_values[cpu].errors;
            total.bytes += reader->cpu_values[cpu].bytes;
        }
        counts[key] = total;
    }
    return 0;
}

int nd_vfs_drain(struct nd_vfs_reader *reader, struct nd_scope_batch *batch)
{
    return nd_scope_reader_drain(&reader->scope, &reader->scope_scratch, reader->scoped_counts, batch);
}

int nd_vfs_set_witness_reader(struct nd_vfs_reader *reader, uint32_t pidns, uint32_t tid)
{
    return nd_scope_set_witness_reader(reader->witness_link, reader->filter, pidns, tid);
}

// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#define _GNU_SOURCE
#include <stddef.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <sys/sysmacros.h>
#include <unistd.h>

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
    [ND_VFS_TARGET_##name] = {#name, bits, {VFS_PROGRAMS(name, slot)}, false},
#define VFS_VARIABLE_TARGET(name, operation, kind, bits, first, second) \
    [ND_VFS_TARGET_##name] = {#name, bits, {VFS_PROGRAMS(name, first), VFS_PROGRAMS(name, second)}, false},

#define VFS_OPTIONAL_TARGET(name, operation, kind, bits, slot) \
    [ND_VFS_TARGET_##name] = {#name, bits, {VFS_PROGRAMS(name, slot)}, true},
#define VFS_TARGET_INDEX(name, ...) ND_VFS_TARGET_##name,

enum {
    ND_VFS_TARGETS(VFS_TARGET_INDEX, VFS_TARGET_INDEX, VFS_TARGET_INDEX)
    ND_VFS_TARGET_COUNT,
};

static const struct nd_vfs_target targets[ND_VFS_TARGET_COUNT] = {
    ND_VFS_TARGETS(VFS_FIXED_TARGET, VFS_VARIABLE_TARGET, VFS_OPTIONAL_TARGET)
};

struct nd_vfs_reader {
    struct bpf_object *object;
    struct bpf_map *counts;
    struct bpf_map *scoped_counts;
    struct bpf_map *apps;
    struct bpf_map *cgroups;
    struct bpf_map *filter;
    struct nd_vfs_counts *cpu_values;
    int cpu_count;
    struct nd_percpu_u64_array scope_scratch;
    struct bpf_link *links[ND_VFS_TARGET_COUNT];
    struct bpf_link *witness_link;
    struct ring_buffer *events;
    struct nd_vfs_witness *witnesses;
    size_t witness_count;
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

static int resolve_targets(const char *names[ND_VFS_TARGET_COUNT], bool scoped, bool fsync,
                           const char **operation, const char **target_name)
{
    *operation = "parse running-kernel BTF";
    struct btf *btf = btf__parse(ND_KERNEL_BTF_PATH, NULL);
    int status = (int)libbpf_get_error(btf);
    if (status)
        return status;

    *operation = "resolve a supported fexit return layout in running-kernel BTF";
    for (size_t i = 0; i < ND_VFS_TARGET_COUNT; i++) {
        if (i == ND_VFS_TARGET_vfs_fsync_range && !fsync)
            continue;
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

static int disable_autoload(struct bpf_object *object)
{
    struct bpf_program *program;
    bpf_object__for_each_program(program, object) {
        int status = bpf_program__set_autoload(program, false);
        if (status)
            return status;
    }
    return 0;
}

static int read_sync_hits(int syscall_status, const struct bpf_map *check, uint32_t *previous)
{
    if (syscall_status)
        return -errno;

    uint32_t key = 0;
    struct nd_vfs_sync_check state;
    int status = bpf_map__lookup_elem(check, &key, sizeof(key), &state, sizeof(state), 0);
    if (status)
        return status;

    bool matched = state.hits == *previous + 1;
    *previous = state.hits;
    return matched;
}

static int check_sync_calls(int fd, void *address, size_t length, const struct bpf_map *check,
                            const char **operation)
{
    // Sample after each call so one path cannot mask the absence of another.
    const char *missing = NULL;
    uint32_t previous = 0;
    *operation = "exercise fsync on a private memfd";
    int status = read_sync_hits(fsync(fd), check, &previous);
    if (status < 0)
        return status;
    if (!status)
        missing = "fsync on the private memfd did not reach vfs_fsync_range exactly once";

    *operation = "exercise fdatasync on a private memfd";
    status = read_sync_hits(fdatasync(fd), check, &previous);
    if (status < 0)
        return status;
    if (!status && !missing)
        missing = "fdatasync on the private memfd did not reach vfs_fsync_range exactly once";

    *operation = "exercise partial msync on a private memfd";
    status = read_sync_hits(msync(address, length, MS_SYNC), check, &previous);
    if (status < 0)
        return status;
    if (!status && !missing)
        missing = "partial msync on the private memfd did not reach vfs_fsync_range exactly once";

    *operation = missing;
    return missing ? -ENODATA : 0;
}

int nd_vfs_check_sync(const char **operation)
{
    const struct nd_vfs_target *target = &targets[ND_VFS_TARGET_vfs_fsync_range];
    *operation = "parse running-kernel BTF for vfs_fsync_range";
    struct btf *btf = btf__parse(ND_KERNEL_BTF_PATH, NULL);
    int status = (int)libbpf_get_error(btf);
    if (status)
        return status;

    *operation = "resolve a supported vfs_fsync_range fexit layout";
    int slot = target_return_slot(btf, target);
    btf__free(btf);
    if (slot < 0)
        return slot;
    if ((unsigned int)slot != target->programs[0].slot)
        return -EOPNOTSUPP;

    *operation = "open embedded VFS sync check probe";
    struct bpf_object *object = nd_bpf_object_open(netdata_vfs_elf, sizeof(netdata_vfs_elf), "netdata_vfs_check");
    status = (int)libbpf_get_error(object);
    if (status)
        return status;

    int fd = -1;
    void *address = MAP_FAILED;
    size_t length = 0;
    struct bpf_link *link = NULL;

    *operation = "select the temporary VFS sync check program and map";
    status = disable_autoload(object);
    if (status)
        goto done;
    struct bpf_program *probe = bpf_object__find_program_by_name(object, "vfs_check_sync");
    struct bpf_map *check = bpf_object__find_map_by_name(object, "vfs_sync_check");
    if (!probe || !check) {
        status = -ENOENT;
        goto done;
    }
    status = bpf_program__set_autoload(probe, true);
    if (status)
        goto done;
    struct bpf_map *map;
    bpf_object__for_each_map(map, object) {
        status = bpf_map__set_autocreate(map, map == check);
        if (status)
            goto done;
    }

    *operation = "load the temporary vfs_fsync_range fexit program";
    status = bpf_program__set_attach_target(probe, 0, target->name);
    if (!status)
        status = bpf_object__load(object);
    if (status)
        goto done;

    *operation = "create a private memfd for the VFS sync check";
    fd = memfd_create("netdata-vfs-sync-check", MFD_CLOEXEC);
    if (fd < 0) {
        status = -errno;
        goto done;
    }

    *operation = "prepare a partial mapping of the private memfd";
    long page_size = sysconf(_SC_PAGESIZE);
    if (page_size <= 0) {
        status = -EINVAL;
        goto done;
    }
    length = (size_t)page_size;
    if (ftruncate(fd, 2 * (off_t)page_size)) {
        status = -errno;
        goto done;
    }
    address = mmap(NULL, length, PROT_READ, MAP_SHARED, fd, page_size);
    if (address == MAP_FAILED) {
        status = -errno;
        goto done;
    }
    *operation = "identify the private memfd to the VFS sync check probe";
    struct stat identity;
    if (fstat(fd, &identity)) {
        status = -errno;
        goto done;
    }
    const uint32_t key = 0;
    const struct nd_vfs_sync_check state = {
        .inode = identity.st_ino,
        // The kernel stores dev_t with 20 minor bits, unlike userspace st_dev.
        .device = (major(identity.st_dev) << 20) | minor(identity.st_dev),
    };
    status = bpf_map__update_elem(check, &key, sizeof(key), &state, sizeof(state), 0);
    if (status)
        goto done;

    *operation = "attach the temporary vfs_fsync_range fexit program";
    struct bpf_link *attached = bpf_program__attach_trace(probe);
    status = (int)libbpf_get_error(attached);
    if (status)
        goto done;
    link = attached;
    status = check_sync_calls(fd, address, length, check, operation);

done:
    bpf_link__destroy(link);
    if (address != MAP_FAILED)
        munmap(address, length);
    if (fd >= 0)
        close(fd);
    bpf_object__close(object);
    return status;
}

void nd_vfs_close(struct nd_vfs_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->witness_link);
    for (size_t i = ND_VFS_TARGET_COUNT; i > 0; i--)
        bpf_link__destroy(reader->links[i - 1]);
    ring_buffer__free(reader->events);
    free(reader->witnesses);
    bpf_object__close(reader->object);
    free(reader->scope_scratch.cpu_values);
    free(reader->cpu_values);
    free(reader);
}

static int receive_witness(void *context, void *data, size_t size)
{
    struct nd_vfs_reader *reader = context;
    const struct nd_vfs_witness *record = data;
    if (size != sizeof(*record) || record->event.kind != ND_PROCESS_EVENT_PROC_WITNESS ||
        record->counts_valid > 1 || reader->witness_count == ND_PROCESS_BATCH_SIZE)
        return -EPROTO;
    reader->witnesses[reader->witness_count++] = *record;
    return 0;
}

static int open_witnesses(struct nd_vfs_reader *reader, const struct bpf_map *events, const char **operation)
{
    *operation = "allocate VFS witness batch";
    reader->witnesses = calloc(ND_PROCESS_BATCH_SIZE, sizeof(*reader->witnesses));
    if (!reader->witnesses)
        return -ENOMEM;

    *operation = "open VFS witness ring buffer";
    reader->events = ring_buffer__new(bpf_map__fd(events), receive_witness, reader, NULL);
    return reader->events ? 0 : -errno;
}

static bool scope_map_matches(const struct bpf_map *map, size_t key_size, unsigned int max_entries)
{
    return map && bpf_map__type(map) == BPF_MAP_TYPE_HASH && bpf_map__key_size(map) == key_size &&
           bpf_map__value_size(map) == sizeof(struct nd_vfs_totals) && bpf_map__max_entries(map) == max_entries;
}

int nd_vfs_open(struct nd_vfs_reader **out, bool scoped, bool witness, bool fsync,
                const char **operation, const char **target_name, int *fsync_attach_error,
                enum nd_vfs_open_failure *failure)
{
    *failure = ND_VFS_OPEN_SHARED;
    const char *program_names[ND_VFS_TARGET_COUNT] = {0};
    int status = resolve_targets(program_names, scoped, fsync, operation, target_name);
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
    status = disable_autoload(reader->object);
    if (status)
        goto fail;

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
            *failure = ND_VFS_OPEN_WITNESS;
            goto fail;
        }
        status = bpf_program__set_autoload(witness_probe, true);
        if (status) {
            *failure = ND_VFS_OPEN_WITNESS;
            goto fail;
        }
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
        reader->scoped_counts = bpf_object__find_map_by_name(reader->object, "vfs_scope_loss");
        reader->apps = bpf_object__find_map_by_name(reader->object, "vfs_app_counts");
        reader->cgroups = bpf_object__find_map_by_name(reader->object, "vfs_cg_counts");
        if (!nd_percpu_u64_array_matches(reader->scoped_counts, ND_VFS_SCOPE_COUNTERS) ||
            !scope_map_matches(reader->apps, sizeof(struct nd_vfs_image), ND_VFS_MAX_APPS) ||
            !scope_map_matches(reader->cgroups, sizeof(uint64_t), ND_VFS_MAX_CGROUPS)) {
            status = -EINVAL;
            goto fail;
        }
        status = nd_percpu_u64_array_init(&reader->scope_scratch, operation);
        if (status)
            goto fail;
    }
    if (witness) {
        *operation = "validate VFS witness maps";
        events = bpf_object__find_map_by_name(reader->object, "vfs_events");
        reader->filter = bpf_object__find_map_by_name(reader->object, "vfs_reader_filter");
        if (!events || bpf_map__type(events) != BPF_MAP_TYPE_RINGBUF || !reader->filter ||
            bpf_map__type(reader->filter) != BPF_MAP_TYPE_ARRAY || bpf_map__max_entries(reader->filter) != 1 ||
            bpf_map__key_size(reader->filter) != sizeof(uint32_t) ||
            bpf_map__value_size(reader->filter) != sizeof(uint64_t)) {
            status = -EINVAL;
            *failure = ND_VFS_OPEN_WITNESS;
            goto fail;
        }
    }

    *operation = "configure VFS map creation";
    struct bpf_map *map;
    bpf_object__for_each_map(map, reader->object) {
        bool create = map == reader->counts || map == reader->cgroups || map == reader->apps ||
                      map == reader->scoped_counts || map == events || map == reader->filter;
        status = bpf_map__set_autocreate(map, create);
        if (status)
            goto fail;
    }

    // Keep map creation and other object preparation outside optional program retries.
    *operation = "prepare VFS BPF object";
    status = bpf_object__prepare(reader->object);
    if (status)
        goto fail;

    *operation = witness ? "load VFS fexit and proc_tgid_stat witness programs" : "load VFS fexit programs";
    status = bpf_object__load(reader->object);
    if (status) {
        *failure = ND_VFS_OPEN_PROGRAM_LOAD;
        goto fail;
    }

    if (witness) {
        status = open_witnesses(reader, events, operation);
        if (status) {
            *failure = ND_VFS_OPEN_WITNESS;
            goto fail;
        }
    }

    *operation = "attach VFS fexit program";
    for (size_t i = 0; i < ND_VFS_TARGET_COUNT; i++) {
        if (!selected[i])
            continue;
        *target_name = targets[i].name;
        struct bpf_link *link = bpf_program__attach_trace(selected[i]);
        status = (int)libbpf_get_error(link);
        if (status) {
            if (i != ND_VFS_TARGET_vfs_fsync_range)
                goto fail;
            *fsync_attach_error = status;
            continue;
        }
        reader->links[i] = link;
    }
    *target_name = NULL;

    if (witness_probe) {
        *operation = "attach proc_tgid_stat witness";
        struct bpf_link *link = bpf_program__attach_trace(witness_probe);
        status = (int)libbpf_get_error(link);
        if (status) {
            *failure = ND_VFS_OPEN_WITNESS;
            goto fail;
        }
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

int nd_vfs_read_failures(struct nd_vfs_reader *reader, uint64_t totals[ND_VFS_SCOPE_COUNTERS])
{
    if (!reader->scoped_counts)
        return -ENOTSUP;
    uint32_t failed_key;
    return nd_percpu_u64_array_read(&reader->scope_scratch, reader->scoped_counts, totals,
                                     ND_VFS_SCOPE_COUNTERS, &failed_key);
}

int nd_vfs_drain(struct nd_vfs_reader *reader, struct nd_vfs_witness_batch *batch)
{
    if (!reader->events)
        return 0;

    reader->witness_count = 0;
    int status = ring_buffer__consume_n(reader->events, ND_PROCESS_BATCH_SIZE);
    if (status < 0)
        return status;

    uint32_t key = ND_VFS_WITNESS_LOSS;
    const struct nd_percpu_u64_array *scratch = &reader->scope_scratch;
    status = bpf_map__lookup_elem(reader->scoped_counts, &key, sizeof(key), scratch->cpu_values,
                                  (size_t)scratch->cpu_count * sizeof(*scratch->cpu_values), 0);
    if (status)
        return status;
    for (int cpu = 0; cpu < scratch->cpu_count; cpu++)
        batch->loss += scratch->cpu_values[cpu];

    const struct ring *ring = ring_buffer__ring(reader->events, 0);
    batch->consumed = ring__consumer_pos(ring);
    // Include all reservations before an observed loss in the drain fence.
    batch->produced = ring__producer_pos(ring);
    batch->records = reader->witnesses;
    return (int)reader->witness_count;
}

static int read_scope_sample(const struct bpf_map *map, const void *key, size_t key_size,
                             struct nd_vfs_sample *sample)
{
    *sample = (struct nd_vfs_sample){0};
    // System calls bracket the copy. A single kernel copy does not promise
    // to read the two writer counters in the required order.
    struct nd_vfs_totals fence, middle;
    int status = bpf_map__lookup_elem(map, key, key_size, &fence, sizeof(fence), 0);
    if (status || fence.completed != fence.started)
        return status;
    uint64_t completed = fence.completed;
    status = bpf_map__lookup_elem(map, key, key_size, &middle, sizeof(middle), 0);
    if (status)
        return status;
    status = bpf_map__lookup_elem(map, key, key_size, &fence, sizeof(fence), 0);
    if (status || completed != fence.started)
        return status;

    memcpy(sample->operations, middle.operations, sizeof(sample->operations));
    sample->last_ns = middle.last_ns;
    sample->valid = true;
    return 0;
}

static int read_scope_batch(const struct bpf_map *map, const void *previous, size_t key_size,
                            void *output, size_t stride, size_t sample_offset)
{
    if (!map)
        return -ENOTSUP;

    const void *key = previous;
    for (int i = 0; i < ND_VFS_READ_BATCH; i++) {
        char *row = (char *)output + i * stride;
        int status = bpf_map__get_next_key(map, key, row, key_size);
        if (status)
            return status == -ENOENT ? i : status;
        key = row;
        status = read_scope_sample(map, key, key_size, (struct nd_vfs_sample *)(row + sample_offset));
        if (status)
            return status;
    }
    return ND_VFS_READ_BATCH;
}

int nd_vfs_read_apps(struct nd_vfs_reader *reader, const struct nd_vfs_image *previous,
                      struct nd_vfs_app_sample samples[ND_VFS_READ_BATCH])
{
    return read_scope_batch(reader->apps, previous, sizeof(*previous), samples, sizeof(*samples),
                             offsetof(struct nd_vfs_app_sample, sample));
}

int nd_vfs_read_cgroups(struct nd_vfs_reader *reader, const uint64_t *previous,
                         struct nd_vfs_cgroup_sample samples[ND_VFS_READ_BATCH])
{
    return read_scope_batch(reader->cgroups, previous, sizeof(*previous), samples, sizeof(*samples),
                             offsetof(struct nd_vfs_cgroup_sample, sample));
}

int nd_vfs_set_witness_reader(struct nd_vfs_reader *reader, uint32_t pidns, uint32_t tid)
{
    return nd_scope_set_witness_reader(reader->witness_link, reader->filter, pidns, tid);
}

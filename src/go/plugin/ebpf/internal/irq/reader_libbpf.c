// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <stdlib.h>

#include "netdata_irq.elf.h"
#include "../bpf_object.h"
#include "reader_libbpf.h"

struct nd_irq_pair {
    const char *entry;
    const char *exit;
    const char *dimension;
};

struct nd_irq_links {
    struct bpf_link *entry;
    struct bpf_link *exit;
};

struct nd_irq_reader {
    struct bpf_object *object;
    struct bpf_map *vectors;
    struct bpf_map *devices;
    struct nd_irq_timing *cpu_values;
    int cpu_count;
    uint32_t attached;
    struct nd_irq_links core;
    struct nd_irq_links optional[ND_HARDIRQ_VECTOR_COUNT];
};

static const struct nd_irq_pair soft_pair = {
    .entry = "softirq_entry",
    .exit = "softirq_exit",
};
static const struct nd_irq_pair hard_pair = {
    .entry = "irq_handler_entry",
    .exit = "irq_handler_exit",
};

#define ND_SOFTIRQ_NAME(name) [ND_SOFTIRQ_##name] = #name,
static const char *const soft_names[ND_SOFTIRQ_COUNT] = {
    ND_SOFTIRQ_VECTORS(ND_SOFTIRQ_NAME)
};
#undef ND_SOFTIRQ_NAME

#define ND_HARDIRQ_PAIR(tracepoint, name) \
    [ND_HARDIRQ_##name] = {.entry = #tracepoint "_entry", .exit = #tracepoint "_exit", .dimension = #name},
static const struct nd_irq_pair hard_vectors[ND_HARDIRQ_VECTOR_COUNT] = {
    ND_HARDIRQ_VECTORS(ND_HARDIRQ_PAIR)
};
#undef ND_HARDIRQ_PAIR

const char *nd_irq_vector_name(bool hard, uint32_t key)
{
    return hard ? hard_vectors[key].dimension : soft_names[key];
}

static bool map_matches(const struct bpf_map *map, enum bpf_map_type type, uint32_t entries)
{
    return map && bpf_map__type(map) == type && bpf_map__max_entries(map) == entries &&
           bpf_map__key_size(map) == sizeof(uint32_t) && bpf_map__value_size(map) == sizeof(struct nd_irq_timing);
}

static int enable_probe(struct bpf_object *object, const char *name, const char **operation)
{
    *operation = name;
    struct bpf_program *program = bpf_object__find_program_by_name(object, name);
    return program ? bpf_program__set_autoload(program, true) : -EINVAL;
}

static int enable_pair(struct bpf_object *object, const struct nd_irq_pair *pair, const char **operation)
{
    int status = enable_probe(object, pair->entry, operation);
    return status ? status : enable_probe(object, pair->exit, operation);
}

static int attach_probe(struct bpf_object *object, const char *name, struct bpf_link **out, const char **operation)
{
    *operation = name;
    struct bpf_program *program = bpf_object__find_program_by_name(object, name);
    struct bpf_link *link = bpf_program__attach_raw_tracepoint(program, name);
    int status = (int)libbpf_get_error(link);
    if (!status)
        *out = link;
    return status;
}

static int attach_pair(struct bpf_object *object, const struct nd_irq_pair *pair,
                       struct nd_irq_links *links, const char **operation)
{
    // Install the exit first. Without a recorded entry it cannot advance a timer.
    int status = attach_probe(object, pair->exit, &links->exit, operation);
    if (status)
        return status;

    status = attach_probe(object, pair->entry, &links->entry, operation);
    if (status) {
        bpf_link__destroy(links->exit);
        links->exit = NULL;
    }
    return status;
}

void nd_irq_close(struct nd_irq_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->core.entry);
    bpf_link__destroy(reader->core.exit);
    for (size_t key = 0; key < ND_HARDIRQ_VECTOR_COUNT; key++) {
        bpf_link__destroy(reader->optional[key].entry);
        bpf_link__destroy(reader->optional[key].exit);
    }
    bpf_object__close(reader->object);
    free(reader->cpu_values);
    free(reader);
}

int nd_irq_open(struct nd_irq_reader **out, bool hard, uint32_t *attached, const char **operation)
{
    *operation = "allocate IRQ reader";
    struct nd_irq_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    int status;
    *operation = "open embedded IRQ probes";
    reader->object = nd_bpf_object_open(netdata_irq_elf, sizeof(netdata_irq_elf), "netdata_irq");
    if (!reader->object) {
        status = -errno;
        goto fail;
    }

    *operation = "validate irq_vectors map";
    reader->vectors = bpf_object__find_map_by_name(reader->object, "irq_vectors");
    if (!map_matches(reader->vectors, BPF_MAP_TYPE_PERCPU_ARRAY, ND_IRQ_VECTOR_SLOTS)) {
        status = -EINVAL;
        goto fail;
    }

    *operation = "configure irq_devices map";
    struct bpf_map *devices = bpf_object__find_map_by_name(reader->object, "irq_devices");
    if (!map_matches(devices, BPF_MAP_TYPE_PERCPU_HASH, ND_IRQ_MAX_DEVICES)) {
        status = -EINVAL;
        goto fail;
    }
    status = bpf_map__set_autocreate(devices, hard);
    if (status)
        goto fail;
    if (hard)
        reader->devices = devices;

    *operation = "determine the number of possible CPUs";
    reader->cpu_count = libbpf_num_possible_cpus();
    if (reader->cpu_count <= 0) {
        status = reader->cpu_count ? reader->cpu_count : -EINVAL;
        goto fail;
    }

    *operation = "allocate per-CPU IRQ timing values";
    reader->cpu_values = calloc(reader->cpu_count, sizeof(*reader->cpu_values));
    if (!reader->cpu_values) {
        status = -ENOMEM;
        goto fail;
    }

    *operation = "disable unrelated IRQ probes";
    struct bpf_program *program;
    bpf_object__for_each_program(program, reader->object) {
        status = bpf_program__set_autoload(program, false);
        if (status)
            goto fail;
    }

    const struct nd_irq_pair *core = hard ? &hard_pair : &soft_pair;
    status = enable_pair(reader->object, core, operation);
    if (status)
        goto fail;

#if defined(__x86_64__)
    const size_t optional_count = hard ? ND_HARDIRQ_VECTOR_COUNT : 0;
#else
    const size_t optional_count = 0;
#endif
    for (size_t key = 0; key < optional_count; key++) {
        status = enable_pair(reader->object, &hard_vectors[key], operation);
        if (status)
            goto fail;
    }

    *operation = "load IRQ probes";
    status = bpf_object__load(reader->object);
    if (status)
        goto fail;

    status = attach_pair(reader->object, core, &reader->core, operation);
    if (status)
        goto fail;

    reader->attached = hard ? 0 : (1U << ND_SOFTIRQ_COUNT) - 1;
    for (size_t key = 0; key < optional_count; key++) {
        status = attach_pair(reader->object, &hard_vectors[key], &reader->optional[key], operation);
        if (status == -ENOENT)
            continue;
        if (status)
            goto fail;
        reader->attached |= 1U << key;
    }

    *attached = reader->attached;
    *out = reader;
    return 0;

fail:
    nd_irq_close(reader);
    return status;
}

static int read_total(struct nd_irq_reader *reader, const struct bpf_map *map, uint32_t key, uint64_t *total)
{
    size_t size = (size_t)reader->cpu_count * sizeof(*reader->cpu_values);
    int status = bpf_map__lookup_elem(map, &key, sizeof(key), reader->cpu_values, size, 0);
    if (status)
        return status;

    uint64_t sum = 0;
    for (int cpu = 0; cpu < reader->cpu_count; cpu++)
        sum += reader->cpu_values[cpu].total;
    *total = sum;
    return 0;
}

int nd_irq_read(struct nd_irq_reader *reader, uint64_t vectors[ND_IRQ_VECTOR_SLOTS],
                struct nd_irq_device_sample *devices, uint32_t *device_count,
                const char **operation, uint32_t *failed_key)
{
    *device_count = 0;
    *operation = "read irq_vectors";
    uint32_t wanted = reader->attached;
    if (reader->devices)
        wanted |= 1U << ND_HARDIRQ_DEVICE_DROPS;

    for (uint32_t key = 0; key < ND_IRQ_VECTOR_SLOTS; key++) {
        if (!(wanted & (1U << key)))
            continue;

        *failed_key = key;
        int status = read_total(reader, reader->vectors, key, &vectors[key]);
        if (status)
            return status;
    }

    if (!reader->devices)
        return 0;

    const uint32_t *previous = NULL;
    uint32_t key = 0;
    // Kernel probes only add keys. Userspace pruning is serialized with this read.
    while (*device_count < ND_IRQ_MAX_DEVICES) {
        *operation = "iterate irq_devices";
        *failed_key = key;
        uint32_t next;
        int status = bpf_map__get_next_key(reader->devices, previous, &next, sizeof(next));
        if (status == -ENOENT)
            break;
        if (status)
            return status;

        key = next;
        previous = &key;
        *operation = "read irq_devices";
        *failed_key = key;
        struct nd_irq_device_sample *sample = &devices[*device_count];
        status = read_total(reader, reader->devices, key, &sample->nanoseconds);
        if (status)
            return status;
        sample->irq = key;
        ++*device_count;
    }
    return 0;
}

int nd_irq_prune_device(struct nd_irq_reader *reader, uint32_t irq)
{
    int status = bpf_map__delete_elem(reader->devices, &irq, sizeof(irq), 0);
    return status == -ENOENT ? 0 : status;
}

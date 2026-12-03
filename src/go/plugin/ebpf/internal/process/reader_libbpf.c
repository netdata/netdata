// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include "../bpf_object.h"
#include "../percpu_array.h"
#include "netdata_process.elf.h"
#include "reader_libbpf.h"

#define SCHED_PROGRAM(name) {"process_" #name, "process_scoped_" #name, false, NULL, NULL}
#define ERROR_PROGRAM(name, target, alias) {"process_" #name, "process_scoped_" #name, true, target, alias}

static const struct {
    const char *name;
    const char *scoped_name;
    bool error_probe;
    const char *target;
    const char *alias;
} programs[] = {
    // Install both terminal probes before counting starts, and make sure
    // every exit that records a pair has a release probe to consume it.
    SCHED_PROGRAM(release),
    SCHED_PROGRAM(exit),
    SCHED_PROGRAM(start),
    ERROR_PROGRAM(clone_failed, NULL, NULL),
    ERROR_PROGRAM(clone3_failed, NULL, NULL),
#if defined(__x86_64__)
    // The exported zero-argument syscall names can be aliases of the BTF function.
    ERROR_PROGRAM(fork_failed, "__do_sys_fork", "__x64_sys_fork"),
    ERROR_PROGRAM(vfork_failed, "__do_sys_vfork", "__x64_sys_vfork"),
#endif
};

enum { PROCESS_PROGRAMS = sizeof(programs) / sizeof(programs[0]) };

struct nd_process_reader {
    struct bpf_object *object;
    struct bpf_map *counts;
    struct bpf_map *scoped_counts;
    struct bpf_map *filter;
    struct nd_percpu_u64_array scratch;
    struct bpf_link *links[PROCESS_PROGRAMS];
    struct bpf_link *witness_link;
    struct ring_buffer *events;
    size_t event_count;
    struct nd_process_event *batch;
};

static int process_event(void *context, void *data, size_t size)
{
    struct nd_process_reader *reader = context;
    const struct nd_process_event *event = data;
    if (size != sizeof(*event) || event->kind > ND_PROCESS_EVENT_PROC_WITNESS ||
        reader->event_count == ND_PROCESS_BATCH_SIZE)
        return -EPROTO;

    reader->batch[reader->event_count++] = *event;
    return 0;
}

void nd_process_close(struct nd_process_reader *reader)
{
    if (!reader)
        return;

    bpf_link__destroy(reader->witness_link);
    for (size_t i = PROCESS_PROGRAMS; i > 0; i--)
        bpf_link__destroy(reader->links[i - 1]);
    ring_buffer__free(reader->events);
    bpf_object__close(reader->object);
    free(reader->scratch.cpu_values);
    free(reader->batch);
    free(reader);
}

int nd_process_open(struct nd_process_reader **out, bool report_errors, bool scoped, bool witness,
                    const char **operation)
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
        const char *selected = scoped ? programs[i].scoped_name : programs[i].name;
        const char *unselected = scoped ? programs[i].name : programs[i].scoped_name;
        *operation = selected;
        struct bpf_program *probe = bpf_object__find_program_by_name(reader->object, selected);
        struct bpf_program *other = bpf_object__find_program_by_name(reader->object, unselected);
        if (!probe || !other) {
            status = -ENOENT;
            goto fail;
        }
        status = bpf_program__set_autoload(other, false);
        if (status)
            goto fail;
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

    *operation = "process_proc_witness";
    struct bpf_program *witness_probe = bpf_object__find_program_by_name(reader->object, *operation);
    if (!witness_probe) {
        status = -ENOENT;
        goto fail;
    }
    status = bpf_program__set_autoload(witness_probe, witness);
    if (status)
        goto fail;

    *operation = "validate process_counts map";
    reader->counts = bpf_object__find_map_by_name(reader->object, "process_counts");
    if (!nd_percpu_u64_array_matches(reader->counts, ND_PROCESS_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }
    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    struct bpf_map *events = bpf_object__find_map_by_name(reader->object, "process_events");
    reader->scoped_counts = bpf_object__find_map_by_name(reader->object, "process_scoped_counts");
    reader->filter = bpf_object__find_map_by_name(reader->object, "process_reader_filter");
    *operation = "configure scoped process maps";
    if (!events || !reader->filter || !nd_percpu_u64_array_matches(reader->scoped_counts, ND_PROCESS_SCOPED_COUNTERS)) {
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

    *operation = report_errors ? "load scheduler and native fork-family return probes" : "load scheduler probes";
    status = bpf_object__load(reader->object);
    if (status)
        goto fail;

    if (scoped) {
        *operation = "allocate process event batch";
        reader->batch = calloc(ND_PROCESS_BATCH_SIZE, sizeof(*reader->batch));
        if (!reader->batch) {
            status = -ENOMEM;
            goto fail;
        }
        *operation = "open process_events ring buffer";
        reader->events = ring_buffer__new(bpf_map__fd(events), process_event, reader, NULL);
        if (!reader->events) {
            status = -errno;
            goto fail;
        }
    }

    for (size_t i = 0; i < PROCESS_PROGRAMS; i++) {
        if (!bpf_program__autoload(probes[i]))
            continue;

        *operation = scoped ? programs[i].scoped_name : programs[i].name;
        struct bpf_link *link = bpf_program__attach_trace(probes[i]);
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
    nd_process_close(reader);
    return status;
}

int nd_process_read(struct nd_process_reader *reader, uint64_t counts[ND_PROCESS_COUNTERS], uint32_t *failed_key)
{
    return nd_percpu_u64_array_read(&reader->scratch, reader->counts, counts, ND_PROCESS_COUNTERS, failed_key);
}

int nd_process_drain(struct nd_process_reader *reader, const struct nd_process_event **events,
                     uint64_t *loss, uint64_t *release_loss, uint64_t *witness_loss,
                     uint64_t *produced, uint64_t *consumed, bool *more)
{
    if (!reader->events)
        return -ENOTSUP;

    const struct ring *ring = ring_buffer__ring(reader->events, 0);
    reader->event_count = 0;
    int status = ring_buffer__consume_n(reader->events, ND_PROCESS_BATCH_SIZE);
    if (status < 0)
        return status;

    uint64_t totals[ND_PROCESS_EXIT_SEQUENCE];
    uint32_t failed_key;
    status = nd_percpu_u64_array_read(&reader->scratch, reader->scoped_counts, totals,
                                     ND_PROCESS_EXIT_SEQUENCE, &failed_key);
    if (status)
        return status;
    *release_loss = totals[ND_PROCESS_RELEASE_LOSS];
    *loss = totals[ND_PROCESS_SCOPE_LOSS] + *release_loss;
    *witness_loss = totals[ND_PROCESS_WITNESS_LOSS];
    *consumed = ring__consumer_pos(ring);
    // A seen loss can follow an exit record whose release was dropped.
    // Include all such earlier reservations in this drain's fence.
    *produced = ring__producer_pos(ring);
    *more = *consumed != *produced;
    *events = reader->batch;
    return (int)reader->event_count;
}

int nd_process_set_witness_reader(struct nd_process_reader *reader, uint32_t pidns, uint32_t tid)
{
    if (!reader->witness_link)
        return tid ? -ENOTSUP : 0;
    uint32_t key = 0;
    uint64_t value = ((uint64_t)pidns << 32) | tid;
    return bpf_map__update_elem(reader->filter, &key, sizeof(key), &value, sizeof(value), 0);
}

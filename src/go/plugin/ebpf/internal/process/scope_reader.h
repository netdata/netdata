// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PROCESS_SCOPE_READER_H
#define NETDATA_GO_EBPF_PROCESS_SCOPE_READER_H

#include "../percpu_array.h"
#include "counters.h"

enum { ND_PROCESS_BATCH_SIZE = 256 };

struct nd_scope_loss {
    uint64_t activity;
    uint64_t app_identity;
    uint64_t release;
};

struct nd_scope_batch {
    const struct nd_process_event *events;
    struct nd_scope_loss loss;
    uint64_t produced;
    uint64_t consumed;
    bool more;
};

struct nd_scope_reader {
    struct ring_buffer *events;
    struct nd_process_event *batch;
    size_t event_count;
    enum nd_process_event_kind last_kind;
};

static inline int nd_scope_event(void *context, void *data, size_t size)
{
    struct nd_scope_reader *scope = context;
    const struct nd_process_event *event = data;
    if (size != sizeof(*event) || event->kind > scope->last_kind ||
        scope->event_count == ND_PROCESS_BATCH_SIZE)
        return -EPROTO;

    scope->batch[scope->event_count++] = *event;
    return 0;
}

static inline int nd_scope_reader_open(struct nd_scope_reader *scope, struct bpf_map *events,
                                       enum nd_process_event_kind last_kind, const char **operation)
{
    *operation = "allocate scope event batch";
    scope->batch = calloc(ND_PROCESS_BATCH_SIZE, sizeof(*scope->batch));
    if (!scope->batch)
        return -ENOMEM;

    *operation = "open scope event ring buffer";
    scope->last_kind = last_kind;
    scope->events = ring_buffer__new(bpf_map__fd(events), nd_scope_event, scope, NULL);
    return scope->events ? 0 : -errno;
}

static inline void nd_scope_reader_close(struct nd_scope_reader *scope)
{
    ring_buffer__free(scope->events);
    free(scope->batch);
}

static inline int nd_scope_read_loss(const struct nd_percpu_u64_array *scratch, const struct bpf_map *counts,
                                     struct nd_scope_loss *loss)
{
    if (bpf_map__fd(counts) < 0)
        return -ENOTSUP;

    uint64_t totals[ND_PROCESS_SCOPE_COUNTERS];
    uint32_t failed_key;
    int status = nd_percpu_u64_array_read(scratch, counts, totals, ND_PROCESS_SCOPE_COUNTERS, &failed_key);
    if (status)
        return status;

    loss->release = totals[ND_PROCESS_RELEASE_LOSS];
    loss->activity = totals[ND_PROCESS_SCOPE_LOSS] + loss->release;
    loss->app_identity = totals[ND_PROCESS_WITNESS_LOSS];
    return 0;
}

static inline int nd_scope_reader_drain(struct nd_scope_reader *scope, const struct nd_percpu_u64_array *scratch,
                                        const struct bpf_map *counts, struct nd_scope_batch *batch)
{
    if (!scope->events)
        return -ENOTSUP;

    const struct ring *ring = ring_buffer__ring(scope->events, 0);
    scope->event_count = 0;
    int status = ring_buffer__consume_n(scope->events, ND_PROCESS_BATCH_SIZE);
    if (status < 0)
        return status;

    status = nd_scope_read_loss(scratch, counts, &batch->loss);
    if (status)
        return status;

    batch->consumed = ring__consumer_pos(ring);
    // Include all reservations before an observed loss in the drain fence.
    batch->produced = ring__producer_pos(ring);
    batch->more = batch->consumed != batch->produced;
    batch->events = scope->batch;
    return (int)scope->event_count;
}

static inline int nd_scope_set_witness_reader(const struct bpf_link *link, const struct bpf_map *filter,
                                              uint32_t pidns, uint32_t tid)
{
    if (!link)
        return tid ? -ENOTSUP : 0;
    uint32_t key = 0;
    uint64_t value = ((uint64_t)pidns << 32) | tid;
    return bpf_map__update_elem(filter, &key, sizeof(key), &value, sizeof(value), 0);
}

#endif

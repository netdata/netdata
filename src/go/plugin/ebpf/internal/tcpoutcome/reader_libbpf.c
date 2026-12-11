// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <stdio.h>
#include <time.h>
#include <bpf/bpf.h>
#include "netdata_tcpoutcome.elf.h"
#include "../bpf_object.h"
#include "../percpu_array.h"
#include "reader_libbpf.h"

// Install the terminal observations before accepting either family of starts.
static const char *const programs[] = {
    "tcp_transition", "tcp_result4", "tcp_result6", "tcp_socket_error",
    "tcp_local_close", "tcp_cancel", "tcp_start4", "tcp_start6",
};

struct nd_tcp_reader {
    struct bpf_object *object;
    struct bpf_map *totals;
    struct bpf_map *inflight;
    uint64_t started;
    struct bpf_map *loss;
    struct bpf_map *banks[ND_TCP_BANKS];
    struct nd_tcp_row *rows;
    struct nd_tcp_loss *loss_values;
    struct nd_percpu_u64_array scratch;
    struct bpf_link *links[sizeof(programs) / sizeof(programs[0])];
    size_t attached;
};

void nd_tcp_close(struct nd_tcp_reader *reader)
{
    if (!reader)
        return;

    while (reader->attached)
        bpf_link__destroy(reader->links[--reader->attached]);
    bpf_object__close(reader->object);
    free(reader->loss_values);
    free(reader->rows);
    free(reader->scratch.cpu_values);
    free(reader);
}

int nd_tcp_open(struct nd_tcp_reader **out, const char **operation)
{
    *operation = "allocate TCP outcome reader";
    struct nd_tcp_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded TCP outcome probes";
    struct bpf_object *object = nd_bpf_object_open(netdata_tcpoutcome_elf, sizeof(netdata_tcpoutcome_elf), "tcpoutcome");
    int status = libbpf_get_error(object);
    if (status)
        goto fail;
    reader->object = object;

    *operation = "validate tcp_totals";
    reader->totals = bpf_object__find_map_by_name(object, "tcp_totals");
    if (!nd_percpu_u64_array_matches(reader->totals, ND_TCP_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    *operation = "prepare TCP failure maps";
    reader->inflight = bpf_object__find_map_by_name(object, "tcp_inflight");
    reader->loss = bpf_object__find_map_by_name(object, "tcp_loss");
    if (!reader->inflight || !reader->loss || bpf_map__value_size(reader->loss) != sizeof(struct nd_tcp_loss)) {
        status = -EINVAL;
        goto fail;
    }

    for (unsigned i = 0; i < ND_TCP_BANKS; i++) {
        char name[32];
        snprintf(name, sizeof(name), "tcp_failures%u", i);
        struct bpf_map *bank = bpf_object__find_map_by_name(object, name);
        if (!bank || bpf_map__key_size(bank) != sizeof(struct nd_tcp_key) ||
            bpf_map__value_size(bank) != sizeof(struct nd_tcp_detail) ||
            bpf_map__max_entries(bank) != ND_TCP_DETAIL_LIMIT) {
            status = -EINVAL;
            goto fail;
        }
        reader->banks[i] = bank;
    }

    reader->rows = calloc(2 * ND_TCP_DETAIL_LIMIT, sizeof(*reader->rows));
    reader->loss_values = calloc(reader->scratch.cpu_count, sizeof(*reader->loss_values));
    if (!reader->rows || !reader->loss_values) {
        status = -ENOMEM;
        goto fail;
    }

    *operation = "load required IPv4 and IPv6 TCP outcome probes using kernel BTF";
    status = bpf_object__load(object);
    if (status)
        goto fail;

    for (size_t i = 0; i < sizeof(programs) / sizeof(programs[0]); i++) {
        *operation = programs[i];
        struct bpf_program *program = bpf_object__find_program_by_name(object, programs[i]);
        if (!program) {
            status = -ENOENT;
            goto fail;
        }
        struct bpf_link *link = bpf_program__attach(program);
        status = libbpf_get_error(link);
        if (status)
            goto fail;
        reader->links[reader->attached++] = link;
    }
    *operation = "activate TCP outcome observation";
    struct timespec now;
    if (clock_gettime(CLOCK_BOOTTIME, &now)) {
        status = -errno;
        goto fail;
    }
    const uint32_t zero = 0;
    reader->started = now.tv_sec * 1000000000ULL + now.tv_nsec;
    // Activate with one word. A separate initialization of the pending count
    // could overwrite a connect that arrived as admission was enabled.
    const uint64_t active = ND_TCP_ACTIVE;
    status = bpf_map__update_elem(reader->inflight, &zero, sizeof(zero), &active, sizeof(active), BPF_ANY);
    if (status)
        goto fail;
    *out = reader;
    return 0;

fail:
    nd_tcp_close(reader);
    return status;
}

int nd_tcp_read(struct nd_tcp_reader *reader, uint64_t counters[ND_TCP_COUNTERS], uint32_t *failed_key)
{
    return nd_percpu_u64_array_read(&reader->scratch, reader->totals, counters, ND_TCP_COUNTERS, failed_key);
}

// Copy in batches. The epoch in each key is authoritative, even after polls
// were missed for longer than the entire window. Never delete by bank alone.
static int read_bank(struct nd_tcp_reader *r, struct bpf_map *map, uint64_t oldest, struct nd_tcp_sample *out)
{
    struct nd_tcp_key keys[128];
    struct nd_tcp_detail details[128];
    uint32_t bucket = 0;
    void *previous = NULL;
    for (;;) {
        uint32_t n = sizeof(keys) / sizeof(keys[0]);
        int rc = bpf_map_lookup_batch(bpf_map__fd(map), previous, &bucket, keys, details, &n, NULL);
        if (rc && rc != -ENOENT)
            return rc;

        for (uint32_t i = 0; i < n; i++) {
            if (keys[i].epoch < oldest) {
                int status = bpf_map__delete_elem(map, &keys[i], sizeof(keys[i]), 0);
                if (status && status != -ENOENT)
                    return status;
                continue;
            }
            if (keys[i].epoch > out->epoch || out->count == ND_TCP_DETAIL_LIMIT * 2)
                return -EAGAIN; // The clock crossed a boundary mid-read.
            r->rows[out->count++] = (struct nd_tcp_row){.key = keys[i], .detail = details[i]};
        }
        if (rc == -ENOENT)
            return 0;
        previous = &bucket;
    }
}

static uint64_t recent_loss(uint64_t tagged, uint64_t oldest, uint64_t current)
{
    uint64_t period = tagged >> ND_TCP_LOSS_BITS;
    return period >= oldest && period <= current ? tagged & ND_TCP_LOSS_MASK : 0;
}

int nd_tcp_recent(struct nd_tcp_reader *r, uint64_t epoch, struct nd_tcp_sample *out)
{
    *out = (struct nd_tcp_sample){.epoch = epoch, .rows = r->rows};
    uint64_t oldest = epoch > 0 ? epoch - 1 : 0;
    uint32_t zero = 0;
    uint64_t inflight;
    int rc = bpf_map__lookup_elem(r->inflight, &zero, sizeof(zero), &inflight, sizeof(inflight), 0);
    if (rc)
        return rc;
    if (inflight < ND_TCP_ACTIVE)
        return -EAGAIN;
    out->started = r->started;
    out->pending = inflight - ND_TCP_ACTIVE;

    for (uint32_t i = 0; i < ND_TCP_BANKS; i++) {
        rc = read_bank(r, r->banks[i], oldest, out);
        if (rc)
            return rc;

        rc = bpf_map__lookup_elem(r->loss, &i, sizeof(i), r->loss_values,
                                  r->scratch.cpu_count * sizeof(*r->loss_values), 0);
        if (rc)
            return rc;
        for (int cpu = 0; cpu < r->scratch.cpu_count; cpu++) {
            const struct nd_tcp_loss *loss = &r->loss_values[cpu];
            out->unknown += recent_loss(loss->unknown, oldest, epoch);
            out->omitted += recent_loss(loss->omitted, oldest, epoch);
        }
    }
    return 0;
}

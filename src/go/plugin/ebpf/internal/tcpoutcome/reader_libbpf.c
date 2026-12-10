// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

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

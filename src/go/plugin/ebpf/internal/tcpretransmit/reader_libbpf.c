// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <bpf/bpf.h>
#include "netdata_tcpretransmit.elf.h"
#include "../bpf_object.h"
#include "../percpu_array.h"
#include "../tcp_banks.h"
#include "reader_libbpf.h"

static const char *const programs[] = {
    "rt_state", "rt_disconnect", "rt_destroy", "rt_retransmit", "rt_send_done", "rt_loss_probe", "rt_start4", "rt_start6",
};

struct nd_rt_reader {
    struct bpf_object *object;
    struct bpf_link *links[sizeof(programs) / sizeof(programs[0])];
    size_t attached;
    struct bpf_map *totals;
    struct nd_percpu_u64_array scratch;
    struct nd_tcp_banks banks;
    struct nd_rt_batch batch;
};

void nd_rt_close(struct nd_rt_reader *r)
{
    if (!r)
        return;
    while (r->attached)
        bpf_link__destroy(r->links[--r->attached]);
    bpf_object__close(r->object);
    free(r->scratch.cpu_values);
    free(r);
}

int nd_rt_open(struct nd_rt_reader **out, const char **operation)
{
    *operation = "allocate TCP retransmission reader";
    struct nd_rt_reader *r = calloc(1, sizeof(*r));
    if (!r)
        return -ENOMEM;

    *operation = "open embedded TCP retransmission probes";
    struct bpf_object *object = nd_bpf_object_open(netdata_tcpretransmit_elf, sizeof(netdata_tcpretransmit_elf),
                                                  "tcpretransmit");
    int rc = libbpf_get_error(object);
    if (rc)
        goto fail;
    r->object = object;
    *operation = "validate retransmission counters";
    r->totals = bpf_object__find_map_by_name(object, "rt_totals");
    if (!nd_percpu_u64_array_matches(r->totals, ND_RT_COUNTERS)) {
        rc = -EINVAL;
        goto fail;
    }
    rc = nd_percpu_u64_array_init(&r->scratch, operation);
    if (rc)
        goto fail;

    *operation = "load required IPv4 and IPv6 TCP retransmission probes using kernel BTF";
    rc = bpf_object__load(object);
    if (rc)
        goto fail;

    *operation = "prepare retransmission aggregation maps";
    static const struct nd_rt_key zero_key = {};
    static const struct nd_rt_detail zero_value = {};
    rc = nd_tcp_banks_init(&r->banks, object, "rt_active", "rt_even", "rt_odd", ND_RT_SLOTS,
                           r->batch.keys, r->batch.values, &zero_key, sizeof(zero_key), &zero_value, sizeof(zero_value));
    if (rc)
        goto fail;

    for (size_t i = 0; i < sizeof(programs) / sizeof(programs[0]); i++) {
        *operation = programs[i];
        struct bpf_program *prog = bpf_object__find_program_by_name(object, programs[i]);
        if (!prog) {
            rc = -ENOENT;
            goto fail;
        }
        struct bpf_link *link = bpf_program__attach(prog);
        rc = libbpf_get_error(link);
        if (rc)
            goto fail;
        r->links[r->attached++] = link;
    }

    *out = r;
    return 0;

fail:
    nd_rt_close(r);
    return rc;
}

// An empty outer map gates admission until all hooks are attached.
int nd_rt_activate(struct nd_rt_reader *r)
{
    return nd_tcp_activate(&r->banks);
}

int nd_rt_read(struct nd_rt_reader *r, uint64_t counters[ND_RT_COUNTERS], uint32_t *failed)
{
    return nd_percpu_u64_array_read(&r->scratch, r->totals, counters, ND_RT_COUNTERS, failed);
}

int nd_rt_rotate(struct nd_rt_reader *r, int *uncertain)
{
    return nd_tcp_rotate(&r->banks, uncertain);
}

int nd_rt_drain(struct nd_rt_reader *r, const struct nd_rt_batch **out)
{
    int rc = nd_tcp_drain(&r->banks, &r->batch.count);
    if (!rc)
        *out = &r->batch;
    return rc;
}

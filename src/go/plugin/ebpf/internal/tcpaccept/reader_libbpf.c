// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <bpf/bpf.h>
#include <bpf/btf.h>
#include <linux/btf.h>
#include <string.h>
#include "netdata_tcpaccept.elf.h"
#include "../bpf_object.h"
#include "../percpu_array.h"
#include "../tcp_banks.h"
#include "reader_libbpf.h"

// Attach exits first so a partial startup cannot strand a stack frame.
static const char *const programs[] = {
    "aq_exit_0", "aq_exit_4", "aq_exit_6", "aq_enter_0", "aq_enter_4", "aq_enter_6",
};

struct nd_accept_reader {
    struct bpf_object *object;
    struct bpf_link *links[sizeof(programs) / sizeof(programs[0])];
    size_t attached;
    struct bpf_map *totals;
    struct nd_percpu_u64_array scratch;
    struct nd_tcp_banks banks;
    struct nd_accept_batch batch;
};

void nd_accept_close(struct nd_accept_reader *r)
{
    if (!r)
        return;
    while (r->attached)
        bpf_link__destroy(r->links[--r->attached]);
    bpf_object__close(r->object);
    free(r->scratch.cpu_values);
    free(r);
}

// The MIB index changes between kernel series. Its enum is anonymous on
// some builds, so look up the enumerator, then check the target array.
static int overflow_index(const struct btf *btf, uint32_t *index)
{
    for (uint32_t i = 1; i < btf__type_cnt(btf); i++) {
        const struct btf_type *type = btf__type_by_id(btf, i);
        if (!btf_is_enum(type))
            continue;
        const struct btf_enum *entries = btf_enum(type);
        for (unsigned j = 0; j < btf_vlen(type); j++) {
            const char *name = btf__name_by_offset(btf, entries[j].name_off);
            if (name && strcmp(name, "LINUX_MIB_LISTENOVERFLOWS") == 0) {
                if (entries[j].val <= 0)
                    return -EINVAL;
                *index = entries[j].val;
                return 0;
            }
        }
    }
    return -ENOENT;
}

static int validate_mib(const struct btf *btf, uint32_t index)
{
    int id = btf__find_by_name_kind(btf, "linux_mib", BTF_KIND_STRUCT);
    if (id < 0)
        return id;
    const struct btf_type *mib = btf__type_by_id(btf, id);
    const struct btf_member *members = btf_members(mib);
    for (unsigned i = 0; i < btf_vlen(mib); i++) {
        const char *name = btf__name_by_offset(btf, members[i].name_off);
        if (!name || strcmp(name, "mibs"))
            continue;
        const struct btf_type *type = btf__type_by_id(btf, members[i].type);
        if (!type || !btf_is_array(type))
            return -EINVAL;
        const struct btf_array *array = btf_array(type);
        return index < array->nelems && btf__resolve_size(btf, array->type) == 8 ? 0 : -EINVAL;
    }
    return -ENOENT;
}

static int configure_counter(struct bpf_object *object)
{
    struct btf *btf = btf__parse(ND_KERNEL_BTF_PATH, NULL);
    int rc = libbpf_get_error(btf);
    if (rc)
        return rc;
    uint32_t index;
    rc = overflow_index(btf, &index);
    if (!rc)
        rc = validate_mib(btf, index);
    btf__free(btf);
    if (rc)
        return rc;
    struct bpf_map *data = bpf_object__find_map_by_name(object, ".rodata");
    return data ? bpf_map__set_initial_value(data, &index, sizeof(index)) : -ENOENT;
}

int nd_accept_open(struct nd_accept_reader **out, const char **operation)
{
    *operation = "allocate TCP accept overflow reader";
    struct nd_accept_reader *r = calloc(1, sizeof(*r));
    if (!r)
        return -ENOMEM;

    *operation = "open embedded TCP accept overflow probes";
    struct bpf_object *object = nd_bpf_object_open(netdata_tcpaccept_elf, sizeof(netdata_tcpaccept_elf),
                                                  "tcpaccept");
    int rc = libbpf_get_error(object);
    if (rc)
        goto fail;
    r->object = object;
    *operation = "validate accept overflow counters";
    r->totals = bpf_object__find_map_by_name(object, "aq_totals");
    if (!nd_percpu_u64_array_matches(r->totals, ND_ACCEPT_COUNTERS)) {
        rc = -EINVAL;
        goto fail;
    }
    rc = nd_percpu_u64_array_init(&r->scratch, operation);
    if (rc)
        goto fail;

    *operation = "resolve Linux ListenOverflows counter in kernel BTF";
    rc = configure_counter(object);
    if (rc)
        goto fail;

    *operation = "load required IPv4 and IPv6 TCP accept overflow probes using kernel BTF";
    rc = bpf_object__load(object);
    if (rc)
        goto fail;

    *operation = "prepare accept overflow aggregation maps";
    static const struct nd_accept_key zero_key = {};
    static const struct nd_accept_detail zero_value = {};
    rc = nd_tcp_banks_init(&r->banks, object, "aq_active", "aq_even", "aq_odd", ND_ACCEPT_SLOTS,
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
    nd_accept_close(r);
    return rc;
}

// An empty outer map gates admission until all hooks are attached.
int nd_accept_activate(struct nd_accept_reader *r)
{
    return nd_tcp_activate(&r->banks);
}

int nd_accept_read(struct nd_accept_reader *r, uint64_t counters[ND_ACCEPT_COUNTERS], uint32_t *failed)
{
    int rc = nd_percpu_u64_array_read(&r->scratch, r->totals, counters, ND_ACCEPT_COUNTERS, failed);
    if (rc)
        return rc;
    // The kernel can suppress recursive trampoline invocations before our
    // code runs. Include those misses even when BPF runtime stats are off.
    *failed = ND_ACCEPT_ERRORS;
    struct bpf_program *prog;
    bpf_object__for_each_program(prog, r->object) {
        struct bpf_prog_info info = {};
        uint32_t len = sizeof(info);
        rc = bpf_prog_get_info_by_fd(bpf_program__fd(prog), &info, &len);
        if (rc)
            return rc;
        counters[ND_ACCEPT_ERRORS] += info.recursion_misses;
    }
    return 0;
}

int nd_accept_rotate(struct nd_accept_reader *r, int *uncertain)
{
    return nd_tcp_rotate(&r->banks, uncertain);
}

int nd_accept_drain(struct nd_accept_reader *r, const struct nd_accept_batch **out)
{
    int rc = nd_tcp_drain(&r->banks, &r->batch.count);
    if (!rc)
        *out = &r->batch;
    return rc;
}

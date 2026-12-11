// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <bpf/bpf.h>
#include "netdata_tcpretransmit.elf.h"
#include "../bpf_object.h"
#include "../percpu_array.h"
#include "reader_libbpf.h"

static const char *const programs[] = {
    "rt_state", "rt_disconnect", "rt_destroy", "rt_retransmit", "rt_send_error", "rt_loss_probe", "rt_start4", "rt_start6",
};

struct nd_rt_reader {
    struct bpf_object *object;
    struct bpf_link *links[sizeof(programs) / sizeof(programs[0])];
    size_t attached;
    struct bpf_map *totals;
    struct nd_percpu_u64_array scratch;
    int active_fd;
    int bank[2];
    uint32_t id[2];
    unsigned active;
    bool dirty;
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

static int reserve_overflow(int fd)
{
    const struct nd_rt_key key = {};
    const struct nd_rt_detail value = {};
    return bpf_map_update_elem(fd, &key, &value, BPF_NOEXIST);
}

static int prepare_bank(struct nd_rt_reader *r, unsigned i, const char *name)
{
    struct bpf_map *map = bpf_object__find_map_by_name(r->object, name);
    if (!map || bpf_map__key_size(map) != sizeof(struct nd_rt_key) ||
        bpf_map__value_size(map) != sizeof(struct nd_rt_detail) ||
        bpf_map__max_entries(map) != ND_RT_SLOTS)
        return -EINVAL;

    r->bank[i] = bpf_map__fd(map);
    struct bpf_map_info info = {};
    uint32_t len = sizeof(info);
    int rc = bpf_map_get_info_by_fd(r->bank[i], &info, &len);
    if (rc)
        return rc;
    r->id[i] = info.id;
    return reserve_overflow(r->bank[i]);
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
    r->active_fd = bpf_object__find_map_fd_by_name(object, "rt_active");
    if (r->active_fd < 0) {
        rc = r->active_fd;
        goto fail;
    }
    rc = prepare_bank(r, 0, "rt_even");
    if (rc)
        goto fail;
    rc = prepare_bank(r, 1, "rt_odd");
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
    uint32_t zero = 0;
    return bpf_map_update_elem(r->active_fd, &zero, &r->bank[0], BPF_ANY);
}

int nd_rt_read(struct nd_rt_reader *r, uint64_t counters[ND_RT_COUNTERS], uint32_t *failed)
{
    return nd_percpu_u64_array_read(&r->scratch, r->totals, counters, ND_RT_COUNTERS, failed);
}

// The sealed hash never grows. One batch fits every key, including the
// reserved slot. A short successful batch would leave a partial snapshot.
static int read_and_clear(struct nd_rt_reader *r, int fd)
{
    struct nd_rt_batch *batch = &r->batch;
    uint32_t cursor;
    batch->count = ND_RT_SLOTS;
    int rc = bpf_map_lookup_batch(fd, NULL, &cursor, batch->keys, batch->values, &batch->count, NULL);
    if (rc && rc != -ENOENT)
        return rc;
    if (!rc && batch->count != ND_RT_SLOTS)
        return -EIO;

    if (batch->count) {
        uint32_t n = batch->count;
        rc = bpf_map_delete_batch(fd, batch->keys, &n, NULL);
        if (rc || n != batch->count)
            return rc ? rc : -EIO;
    }
    struct nd_rt_key leftover;
    rc = bpf_map_get_next_key(fd, NULL, &leftover);
    if (rc != -ENOENT)
        return rc ? rc : -EIO;
    return reserve_overflow(fd);
}

int nd_rt_rotate(struct nd_rt_reader *r, int *uncertain)
{
    unsigned next = 1 - r->active;
    if (r->dirty) {
        // A previous scan or clear failed. Discard its remnants before
        // switching writers, even if the previous batch was partly deleted.
        int rc = read_and_clear(r, r->bank[next]);
        if (rc)
            return rc;
        r->dirty = false;
    }

    // Updating an array-of-maps waits for pre-existing non-sleepable BPF
    // programs. Every writer uses a single lookup for both slot and overflow.
    uint32_t zero = 0;
    int rc = bpf_map_update_elem(r->active_fd, &zero, &r->bank[next], BPF_ANY);
    if (rc) {
        uint32_t id;
        if (bpf_map_lookup_elem(r->active_fd, &zero, &id) || id != r->id[r->active])
            *uncertain = 1;
        return rc;
    }
    r->active = next;
    r->dirty = true;
    return 0;
}

int nd_rt_drain(struct nd_rt_reader *r, const struct nd_rt_batch **out)
{
    int rc = read_and_clear(r, r->bank[1 - r->active]);
    if (rc)
        return rc;
    r->dirty = false;
    *out = &r->batch;
    return 0;
}

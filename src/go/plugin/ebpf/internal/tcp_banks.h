// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPF_TCP_BANKS_H
#define NETDATA_EBPF_TCP_BANKS_H

#include <bpf/bpf.h>
#include <bpf/libbpf.h>
#include <errno.h>
#include <stdbool.h>
#include <stdint.h>

// Each socket observer owns two fixed-size hashes. A zero key is reserved
// before each activation so even a full hash can report unattributed events.
struct nd_tcp_banks {
    int outer, fd[2];
    uint32_t id[2], slots;
    unsigned active;
    bool dirty;
    void *keys, *values;
    const void *zero_key, *zero_value;
};

static inline int nd_tcp_reserve(struct nd_tcp_banks *b, int fd)
{
    return bpf_map_update_elem(fd, b->zero_key, b->zero_value, BPF_NOEXIST);
}

static inline int nd_tcp_banks_init(struct nd_tcp_banks *b, struct bpf_object *obj, const char *outer,
                                    const char *even, const char *odd, uint32_t slots,
                                    void *keys, void *values, const void *zero_key, size_t key_size,
                                    const void *zero_value, size_t value_size)
{
    b->slots = slots;
    b->keys = keys;
    b->values = values;
    b->zero_key = zero_key;
    b->zero_value = zero_value;
    b->outer = bpf_object__find_map_fd_by_name(obj, outer);
    if (b->outer < 0)
        return b->outer;

    for (unsigned i = 0; i < 2; i++) {
        struct bpf_map *map = bpf_object__find_map_by_name(obj, i ? odd : even);
        if (!map || bpf_map__key_size(map) != key_size || bpf_map__value_size(map) != value_size ||
            bpf_map__max_entries(map) != slots)
            return -EINVAL;
        b->fd[i] = bpf_map__fd(map);
        struct bpf_map_info info = {};
        uint32_t len = sizeof(info);
        int rc = bpf_map_get_info_by_fd(b->fd[i], &info, &len);
        if (rc)
            return rc;
        b->id[i] = info.id;
        rc = nd_tcp_reserve(b, b->fd[i]);
        if (rc)
            return rc;
    }
    return 0;
}

static inline int nd_tcp_activate(struct nd_tcp_banks *b)
{
    uint32_t zero = 0;
    return bpf_map_update_elem(b->outer, &zero, &b->fd[0], BPF_ANY);
}

// Only read a sealed bank. The buffer fits every slot in one batch.
static inline int nd_tcp_read_and_clear(struct nd_tcp_banks *b, int fd, uint32_t *count)
{
    uint32_t cursor;
    *count = b->slots;
    int rc = bpf_map_lookup_batch(fd, NULL, &cursor, b->keys, b->values, count, NULL);
    if (rc && rc != -ENOENT)
        return rc;
    if (!rc && *count != b->slots)
        return -EIO;
    if (*count) {
        uint32_t n = *count;
        rc = bpf_map_delete_batch(fd, b->keys, &n, NULL);
        if (rc || n != *count)
            return rc ? rc : -EIO;
    }
    // A successful get means a partial clear. No batch data will be used.
    rc = bpf_map_get_next_key(fd, NULL, b->keys);
    if (rc != -ENOENT)
        return rc ? rc : -EIO;
    return nd_tcp_reserve(b, fd);
}

static inline int nd_tcp_rotate(struct nd_tcp_banks *b, int *uncertain)
{
    unsigned next = 1 - b->active;
    if (b->dirty) {
        // Discard a previous incomplete scan before this bank gets writers.
        uint32_t discarded;
        int rc = nd_tcp_read_and_clear(b, b->fd[next], &discarded);
        if (rc)
            return rc;
        b->dirty = false;
    }

    // Array-of-maps updates wait for pre-existing non-sleepable BPF programs.
    // Each writer looks up the bank once, including the unattributed path.
    uint32_t zero = 0;
    int rc = bpf_map_update_elem(b->outer, &zero, &b->fd[next], BPF_ANY);
    if (rc) {
        uint32_t id;
        if (bpf_map_lookup_elem(b->outer, &zero, &id) || id != b->id[b->active])
            *uncertain = 1;
        return rc;
    }
    b->active = next;
    b->dirty = true;
    return 0;
}

static inline int nd_tcp_drain(struct nd_tcp_banks *b, uint32_t *count)
{
    int rc = nd_tcp_read_and_clear(b, b->fd[1 - b->active], count);
    if (!rc)
        b->dirty = false;
    return rc;
}

#endif

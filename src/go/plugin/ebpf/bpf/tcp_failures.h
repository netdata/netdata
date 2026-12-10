// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_TCP_FAILURES_H
#define NETDATA_GO_EBPF_TCP_FAILURES_H

#include <bpf/bpf_endian.h>
#include "../internal/tcpoutcome/details.h"

struct kernfs_node {
    __u64 id;
    const char *name;
} __attribute__((preserve_access_index));
struct cgroup {
    struct kernfs_node *kn;
} __attribute__((preserve_access_index));
struct css_set {
    struct cgroup *dfl_cgrp;
} __attribute__((preserve_access_index));
struct task_struct {
    struct css_set *cgroups;
} __attribute__((preserve_access_index));

struct failure_bank {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_TCP_DETAIL_LIMIT);
    __type(key, struct nd_tcp_key);
    __type(value, struct nd_tcp_detail);
};

struct failure_bank tcp_failures0 SEC(".maps");
struct failure_bank tcp_failures1 SEC(".maps");
struct failure_bank tcp_failures2 SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_TCP_BANKS);
    __type(key, __u32);
    __type(value, struct nd_tcp_loss);
} tcp_loss SEC(".maps");

struct {
    __uint(type, 2); // BPF_MAP_TYPE_ARRAY
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, __u64);
} tcp_inflight SEC(".maps");

static __always_inline __u64 *inflight_gauge(void)
{
    __u32 index = 0;
    return bpf_map_lookup_elem(&tcp_inflight, &index);
}

static __always_inline void note_loss(__u64 epoch, enum nd_tcp_counter kind)
{
    count_event(&tcp_totals, kind);
    __u32 index = epoch % ND_TCP_BANKS;
    struct nd_tcp_loss *loss = bpf_map_lookup_elem(&tcp_loss, &index);
    if (!loss)
        return;
    __u64 *slot = kind == ND_TCP_UNKNOWN ? &loss->unknown : &loss->omitted;
    __u64 previous = *slot;
    // A state change in a softirq can interrupt another hook on this CPU.
    // A competing first writer to this bank can only be in the same period.
    if ((previous >> ND_TCP_LOSS_BITS) != epoch &&
        __sync_val_compare_and_swap(slot, previous, (epoch << ND_TCP_LOSS_BITS) | 1) == previous)
        return;
    __sync_fetch_and_add(slot, 1);
}

// An initiating task can move or exit before transport completion. Copy a
// verified leaf name at entry. A truncated name is not a reliable identity.
static __always_inline void origin_name(struct attempt *origin)
{
    const struct task_struct *task = bpf_get_current_task_btf();
    const struct kernfs_node *kn = task->cgroups->dfl_cgrp->kn;
    if (!kn || kn->id != origin->dest.cgroup)
        return;
    long n = bpf_probe_read_kernel_str(origin->workload, sizeof(origin->workload), kn->name);
    if (n <= 0 || n == sizeof(origin->workload))
        origin->workload[0] = 0;
}

static __always_inline void identify(struct attempt *origin, const struct sock *sk, const unsigned char *sa, int len)
{
    struct nd_tcp_key *key = &origin->dest;
    __u16 family, port;
    if (len < (origin->family == AF_INET ? 16 : 24) ||
        bpf_probe_read_kernel(&family, sizeof(family), sa) || family != origin->family ||
        bpf_probe_read_kernel(&port, sizeof(port), sa + 2))
        return;
    if (family == AF_INET) {
        if (bpf_probe_read_kernel(key->address, 4, sa + 4))
            return;
    }
    else if (bpf_probe_read_kernel(key->address, 16, sa + 8))
        return;

    key->netns = sk->__sk_common.skc_net.net->ns.inum;
    key->cgroup = bpf_get_current_cgroup_id();
    if (!key->netns || !key->cgroup)
        return;
    key->family = family;
    key->port = bpf_ntohs(port);
    origin_name(origin);
}

// Race only on a new time extreme. If contention prevents recording the
// completion, charge an omission rather than publishing a misleading range.
static __always_inline int extend_times(struct nd_tcp_detail *value, __u64 when)
{
#pragma unroll
    for (int i = 0; i < 4; i++) {
        __u64 first = value->first, last = value->last;
        if (when < first) {
            if (__sync_val_compare_and_swap(&value->first, first, when) == first)
                return 1;
        }
        else if (when > last) {
            if (__sync_val_compare_and_swap(&value->last, last, when) == last)
                return 1;
        }
        else
            return 1;
    }
    return 0;
}

static __always_inline int aggregate(void *bank, struct nd_tcp_key *key, const char *name, __u64 when)
{
    struct nd_tcp_detail *value = bpf_map_lookup_elem(bank, key);
    if (!value) {
        struct nd_tcp_detail initial = {.count = 1, .first = when, .last = when};
        __builtin_memcpy(initial.workload, name, sizeof(initial.workload));
        if (!bpf_map_update_elem(bank, key, &initial, BPF_NOEXIST))
            return 1;
        // A parallel completion may have won first admission.
        value = bpf_map_lookup_elem(bank, key);
        if (!value)
            return 0;
    }
    if (!extend_times(value, when))
        return 0;
    __sync_fetch_and_add(&value->count, 1);
    return 1;
}

static __always_inline void record_failure(struct nd_tcp_key *key, const char *name, enum nd_tcp_counter result)
{
    __u64 when = bpf_ktime_get_boot_ns();
    key->epoch = when / ND_TCP_PERIOD_NS;
    key->outcome = result;
    if (key->family) {
        __u32 index = key->epoch % ND_TCP_BANKS;
        void *bank = index == 0 ? (void *)&tcp_failures0 :
                     index == 1 ? (void *)&tcp_failures1 : (void *)&tcp_failures2;
        if (aggregate(bank, key, name, when))
            return;
    }
    note_loss(key->epoch, ND_TCP_OMITTED);
}

#endif

// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"
#include <bpf/bpf_core_read.h>
#include "../internal/tcpaccept/layout.h"
#include "../internal/tcpaccept/pair.h"

enum {
    AF_INET = 2, AF_INET6 = 10,
    BPF_MAP_TYPE_ARRAY_OF_MAPS = 12,
};

#define CORE __attribute__((preserve_access_index))
struct softnet_data {} CORE;
extern struct softnet_data softnet_data __ksym;
struct linux_mib { unsigned long mibs[1]; } CORE;
struct netns_mib { struct linux_mib *net_statistics; } CORE;
struct net {
    __u64 net_cookie;
    struct netns_mib mib;
} CORE;
struct kernfs_node {
    __u64 id;
    const char *name;
} CORE;
struct cgroup { struct kernfs_node *kn; } CORE;
struct sock_cgroup_data { struct cgroup *cgroup; } CORE;
struct sock_common {
    struct { struct net *net; } skc_net;
    __u16 skc_family, skc_num;
    __u32 skc_rcv_saddr;
    struct { unsigned char bytes[16]; } skc_v6_rcv_saddr;
    int skc_bound_dev_if;
} CORE;
struct sock {
    struct sock_common __sk_common;
    struct sock_cgroup_data sk_cgrp_data;
} CORE;

const volatile __u32 overflow_index;

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, 1);
    __type(key, __u32);
    __type(value, struct nd_accept_stack);
} aq_stack SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_ACCEPT_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} aq_totals SEC(".maps");

struct accept_bank {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_ACCEPT_SLOTS);
    __type(key, struct nd_accept_key);
    __type(value, struct nd_accept_detail);
};

struct accept_bank aq_even SEC(".maps"), aq_odd SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY_OF_MAPS);
    __uint(max_entries, 1);
    __type(key, __u32);
    __array(values, struct accept_bank);
} aq_active SEC(".maps");

// Use the listener's socket cgroup. The task processing a packet may have
// nothing to do with the workload that owns the socket.
static __always_inline void workload(struct sock *sk, struct nd_accept_detail *detail)
{
    if (!bpf_core_field_exists(sk->sk_cgrp_data.cgroup))
        return;
    struct kernfs_node *kn = BPF_CORE_READ(sk, sk_cgrp_data.cgroup, kn);
    if (!kn)
        return;
    detail->cgroup = BPF_CORE_READ(kn, id);
    if (detail->cgroup) {
        long n = bpf_probe_read_kernel_str(detail->workload, sizeof(detail->workload), BPF_CORE_READ(kn, name));
        if (n <= 0 || n == sizeof(detail->workload))
            detail->workload[0] = 0;
    }
}

static __always_inline int describe(struct sock *sk, struct nd_accept_detail *d)
{
    d->family = sk->__sk_common.skc_family;
    d->port = sk->__sk_common.skc_num;
    d->scope = sk->__sk_common.skc_bound_dev_if;
    if (!d->port)
        return -1;
    if (d->family == AF_INET) {
        __u32 addr = sk->__sk_common.skc_rcv_saddr;
        __builtin_memcpy(d->address, &addr, sizeof(addr));
    } else if (d->family == AF_INET6) {
        if (bpf_core_read(d->address, sizeof(d->address), &sk->__sk_common.skc_v6_rcv_saddr))
            return -1;
        if (d->address[0] == 0xfe && (d->address[1] & 0xc0) == 0x80 && !d->scope)
            return -1;
    } else {
        return -1;
    }
    workload(sk, d);
    return 0;
}

static __always_inline int group(void *bank, struct sock *sk, struct net *net)
{
    struct nd_accept_key key = { .netns = net->net_cookie, .listener = bpf_get_socket_cookie(sk) };
    if (!key.netns || !key.listener)
        return 0;

    struct nd_accept_detail *value = bpf_map_lookup_elem(bank, &key);
    if (!value) {
        struct nd_accept_detail first = { .count = 1 };
        if (describe(sk, &first))
            return 0;
        if (!bpf_map_update_elem(bank, &key, &first, BPF_NOEXIST))
            return 1;
        // A concurrent first writer may have won the final slot for this key.
        value = bpf_map_lookup_elem(bank, &key);
        if (!value)
            return 0;
    }
    __sync_fetch_and_add(&value->count, 1);
    return 1;
}

// Linux stores the namespace MIB behind a dynamically allocated per-CPU
// pointer. A typed per-CPU kernel symbol supplies just the CPU displacement.
static __always_inline int sample(struct net *net, __u64 *value)
{
    struct linux_mib *mib = BPF_CORE_READ(net, mib.net_statistics);
    const void *local = bpf_this_cpu_ptr(&softnet_data);
    if (!mib || !local)
        return -1;
    __u64 displacement = (__u64)local - (__u64)&softnet_data;
    barrier_var(displacement);
    __u64 offset = bpf_core_field_offset(struct linux_mib, mibs) + overflow_index * sizeof(unsigned long);
    return bpf_probe_read_kernel(value, sizeof(*value), (const void *)((__u64)mib + displacement + offset));
}

static __always_inline int observe(struct sock *sk, __u32 path, int returning)
{
    __u32 zero = 0;
    struct nd_accept_stack *s = bpf_map_lookup_elem(&aq_stack, &zero);
    if (!s)
        return 0;

    struct net *net = sk->__sk_common.skc_net.net;
    __u64 counter = 0;
    int valid = sample(net, &counter) == 0;
    int event = nd_accept_pair(s, (__u64)sk, (__u64)net, path, returning, counter, valid);
    if (!event)
        return 0;
    void *bank = bpf_map_lookup_elem(&aq_active, &zero);
    if (!bank)
        return 0;
    if (event < 0) {
        count_event(&aq_totals, ND_ACCEPT_ERRORS);
        return 0;
    }
    if (group(bank, sk, net)) {
        count_event(&aq_totals, ND_ACCEPT_GROUPED);
    } else {
        const struct nd_accept_key missing = {};
        struct nd_accept_detail *slot = bpf_map_lookup_elem(bank, &missing);
        if (slot)
            __sync_fetch_and_add(&slot->count, 1);
        else
            count_event(&aq_totals, ND_ACCEPT_ERRORS);
        count_event(&aq_totals, ND_ACCEPT_UNATTRIBUTED);
    }
    return 0;
}

// These ordinary TCP receive paths exclude the separate SYN-cookie helper.
#define ACCEPT_HOOKS(fn, arg, id) \
    SEC("fentry/" #fn) int aq_enter_##id(__u64 *ctx) { return observe((void *)ctx[arg], id, 0); } \
    SEC("fexit/" #fn) int aq_exit_##id(__u64 *ctx) { return observe((void *)ctx[arg], id, 1); }

ACCEPT_HOOKS(tcp_conn_request, 2, 0)
ACCEPT_HOOKS(tcp_v4_syn_recv_sock, 0, 4)
ACCEPT_HOOKS(tcp_v6_syn_recv_sock, 0, 6)

char LICENSE[] SEC("license") = "GPL";

// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_endian.h>
#include "tcp_origin.h"
#include "../internal/tcpretransmit/layout.h"

enum {
    AF_INET = 2, AF_INET6 = 10,
    TCP_ESTABLISHED = 1, TCP_CLOSE = 7,
    BPF_MAP_TYPE_ARRAY_OF_MAPS = 12,
};

struct net {
    __u64 net_cookie;
} __attribute__((preserve_access_index));
struct sock_common {
    struct { struct net *net; } skc_net;
    struct { __s64 counter; } skc_cookie;
    __u16 skc_family, skc_dport;
    unsigned char skc_state;
    __u32 skc_daddr;
    struct { unsigned char bytes[16]; } skc_v6_daddr;
    int skc_bound_dev_if;
} __attribute__((preserve_access_index));
struct sock {
    struct sock_common __sk_common;
} __attribute__((preserve_access_index));
struct tcp_sock {
    unsigned char repair : 1;
    _Bool is_mptcp;
    __u32 total_retrans;
} __attribute__((preserve_access_index));

struct origin {
    struct nd_rt_key dest;
    char workload[64];
    __u32 last;
    unsigned char established;
};

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 32768);
    __type(key, __u64);
    __type(value, struct origin);
} rt_sockets SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_RT_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} rt_totals SEC(".maps");

struct rt_bank {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_RT_SLOTS);
    __type(key, struct nd_rt_key);
    __type(value, struct nd_rt_detail);
};

struct rt_bank rt_even SEC(".maps"), rt_odd SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_ARRAY_OF_MAPS);
    __uint(max_entries, 1);
    __type(key, __u32);
    __array(values, struct rt_bank);
} rt_active SEC(".maps");

static __always_inline void *active_bank(void)
{
    __u32 index = 0;
    return bpf_map_lookup_elem(&rt_active, &index);
}

static __always_inline void identify(struct origin *origin, struct sock *sk, __u16 family)
{
    struct nd_rt_key *dest = &origin->dest;
    dest->cgroup = bpf_get_current_cgroup_id();
    dest->netns = sk->__sk_common.skc_net.net->net_cookie;
    dest->port = bpf_ntohs(sk->__sk_common.skc_dport);
    if (!dest->cgroup || !dest->netns || !dest->port)
        return;

    if (family == AF_INET) {
        __u32 addr = sk->__sk_common.skc_daddr;
        __builtin_memcpy(dest->address, &addr, sizeof(addr));
    }
    else {
        if (bpf_core_read(dest->address, sizeof(dest->address), &sk->__sk_common.skc_v6_daddr))
            return;
        if (dest->address[0] == 0xfe && (dest->address[1] & 0xc0) == 0x80) {
            dest->scope = sk->__sk_common.skc_bound_dev_if;
            if (!dest->scope)
                return;
        }
    }
    dest->family = family;
    tcp_origin_name(dest->cgroup, &origin->workload);
}

// Transport connect runs under the socket lock. Its successful return
// supplies the effective peer before processing the handshake backlog.
static __always_inline int start(__u64 *ctx, __u16 family)
{
    struct sock *sk = (void *)ctx[0];
    struct tcp_sock *tp = (void *)sk;
    // Mapped IPv6 also enters tcp_v4_connect on the same IPv6 socket.
    if ((int)ctx[3] || sk->__sk_common.skc_family != family || !active_bank())
        return 0;
    if (BPF_CORE_READ_BITFIELD_PROBED(tp, repair) ||
        (bpf_core_field_exists(tp->is_mptcp) && BPF_CORE_READ(tp, is_mptcp)))
        return 0;

    // Generate a cookie once. No address of a freed sock can match a new
    // connection. AF_UNSPEC reconnects retain their cookie but replace origin.
    __u64 cookie = bpf_get_socket_cookie(sk);
    struct origin origin = {};
    identify(&origin, sk, family);
    if (!cookie || bpf_map_update_elem(&rt_sockets, &cookie, &origin, BPF_ANY)) {
        if (cookie)
            bpf_map_delete_elem(&rt_sockets, &cookie);
        count_event(&rt_totals, ND_RT_UNTRACKED);
    }
    return 0;
}

SEC("fexit/tcp_v4_connect")
int rt_start4(__u64 *ctx)
{
    return start(ctx, AF_INET);
}

SEC("fexit/tcp_v6_connect")
int rt_start6(__u64 *ctx)
{
    return start(ctx, AF_INET6);
}

static __always_inline void lose(__u64 cookie)
{
    if (!bpf_map_delete_elem(&rt_sockets, &cookie))
        count_event(&rt_totals, ND_RT_UNTRACKED);
}

// A half-close can precede the first retry. Leaving ESTABLISHED proves
// the handshake completed even if its callback was skipped. Entering
// FIN_WAIT1 alone proves nothing because SYN_RECV can lead there too.
static __always_inline void leave_state(__u64 cookie, __u32 old, __u32 next)
{
    if (old == TCP_ESTABLISHED) {
        struct origin *origin = bpf_map_lookup_elem(&rt_sockets, &cookie);
        if (!origin)
            return;
        if (!origin->established) {
            lose(cookie);
            return;
        }
    }
    if (next == TCP_CLOSE)
        bpf_map_delete_elem(&rt_sockets, &cookie);
}

SEC("raw_tp/inet_sock_set_state")
int rt_state(__u64 *ctx)
{
    __u32 old = ctx[1], next = ctx[2];
    if (next != TCP_ESTABLISHED && next != TCP_CLOSE && old != TCP_ESTABLISHED)
        return 0;
    struct sock *sk = (void *)ctx[0];
    __u64 cookie = BPF_CORE_READ(sk, __sk_common.skc_cookie.counter);
    if (!cookie)
        return 0;
    if (next != TCP_ESTABLISHED) {
        leave_state(cookie, old, next);
        return 0;
    }
    struct origin *origin = bpf_map_lookup_elem(&rt_sockets, &cookie);
    if (!origin || origin->established)
        return 0;
    // SYN retries have already advanced total_retrans. Start only here.
    __u32 total;
    if (BPF_CORE_READ_INTO(&total, (struct tcp_sock *)sk, total_retrans))
        lose(cookie);
    else {
        origin->last = total;
        origin->established = 1;
    }
    return 0;
}

static __always_inline int forget(__u64 *ctx)
{
    struct sock *sk = (void *)ctx[0];
    __u64 cookie = sk->__sk_common.skc_cookie.counter;
    // tcp_disconnect runs before the state tracepoint on AF_UNSPEC.
    if (cookie)
        leave_state(cookie, sk->__sk_common.skc_state, TCP_CLOSE);
    return 0;
}

SEC("fentry/tcp_disconnect")
int rt_disconnect(__u64 *ctx)
{
    return forget(ctx);
}

SEC("fentry/tcp_v4_destroy_sock")
int rt_destroy(__u64 *ctx)
{
    return forget(ctx);
}

static __always_inline int group(void *bank, struct origin *origin, __u64 delta)
{
    if (!origin->dest.family)
        return 0;
    struct nd_rt_detail *value = bpf_map_lookup_elem(bank, &origin->dest);
    if (!value) {
        struct nd_rt_detail first = {.count = delta};
        __builtin_memcpy(first.workload, origin->workload, sizeof(first.workload));
        if (!bpf_map_update_elem(bank, &origin->dest, &first, BPF_NOEXIST))
            return 1;
        // A concurrent first writer can win the last slot for this key.
        value = bpf_map_lookup_elem(bank, &origin->dest);
        if (!value)
            return 0;
    }
    __sync_fetch_and_add(&value->count, delta);
    return 1;
}

static __always_inline int observe(struct sock *sk)
{
    __u64 cookie = BPF_CORE_READ(sk, __sk_common.skc_cookie.counter);
    if (!cookie)
        return 0;
    struct origin *origin = bpf_map_lookup_elem(&rt_sockets, &cookie);
    if (!origin)
        return 0;
    if (!origin->established) {
        // A nested state tracepoint can miss the handshake boundary. Never
        // infer the SYN baseline from a later data retry. SYN_RECV alone
        // can also lead to teardown without reaching ESTABLISHED.
        if (BPF_CORE_READ(sk, __sk_common.skc_state) == TCP_ESTABLISHED)
            lose(cookie);
        return 0;
    }

    __u32 total;
    if (BPF_CORE_READ_INTO(&total, (struct tcp_sock *)sk, total_retrans)) {
        lose(cookie);
        return 0;
    }
    // TCP serializes retransmission and disconnect on this socket. Unsigned
    // subtraction handles wrap. Never replay overflow into a later interval.
    __u32 delta = total - origin->last;
    if (!delta)
        return 0;
    origin->last = total;
    void *bank = active_bank();
    __u32 kind = ND_RT_GROUPED;
    if (!bank || !group(bank, origin, delta)) {
        kind = ND_RT_UNATTRIBUTED;
        if (bank) {
            struct nd_rt_key reserved = {};
            struct nd_rt_detail *overflow = bpf_map_lookup_elem(bank, &reserved);
            if (overflow)
                __sync_fetch_and_add(&overflow->count, delta);
        }
    }
    __u64 *counter = bpf_map_lookup_elem(&rt_totals, &kind);
    if (counter)
        __sync_fetch_and_add(counter, delta);
    return 0;
}

// The compiler can split __tcp_retransmit_skb and bypass a trampoline on
// its public symbol. The tracepoint runs at the actual accounting site.
SEC("raw_tp/tcp_retransmit_skb")
int rt_retransmit(__u64 *ctx)
{
    return observe((void *)ctx[0]);
}

// A nested tracepoint can be skipped. Older kernels can also increment
// total_retrans without firing the tracepoint on a local send error.
// Check both return paths. A delta seen at the tracepoint is now zero.
SEC("fexit/tcp_retransmit_skb")
int rt_send_done(__u64 *ctx)
{
    return observe((void *)ctx[0]);
}

// Tail Loss Probe calls the inner helper directly.
SEC("fexit/tcp_send_loss_probe")
int rt_loss_probe(__u64 *ctx)
{
    return observe((void *)ctx[0]);
}

char LICENSE[] SEC("license") = "GPL";

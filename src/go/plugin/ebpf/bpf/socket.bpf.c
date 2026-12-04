// SPDX-License-Identifier: GPL-3.0-or-later
// Host counters adapted from netdata/kernel-collector v1.8.0.3 kernel/socket_buffer_kern.c.

#include "probe.h"
#include <bpf/bpf_core_read.h>
#include "../internal/socket/counters.h"

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_SOCKET_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} tbl_socket_host SEC(".maps");

struct sock {
    __u16 sk_protocol;
} __attribute__((preserve_access_index));

struct socket {
    short type;
    struct sock *sk;
} __attribute__((preserve_access_index));

struct udp_sock {
    int pending;
} __attribute__((preserve_access_index));

enum {
    SOCK_DGRAM = 2,
    IPPROTO_TCP = 6,
    IPPROTO_UDP = 17,
    IPPROTO_UDPLITE = 136,
};

static __always_inline __u64 socket_protocol(const struct sock *sk)
{
    if (!sk)
        return 0;

    // CO-RE resolves the bitfield used on older kernels and the current u16.
    // Use the original probe helper for BTF kernels predating probe_read_kernel.
    __u64 protocol = 0;
    const char *field = (const char *)sk + bpf_core_field_offset(sk->sk_protocol);
    if (bpf_probe_read(&protocol, bpf_core_field_size(sk->sk_protocol), field))
        return 0;

    protocol <<= __builtin_preserve_field_info(sk->sk_protocol, BPF_FIELD_LSHIFT_U64);
    protocol >>= __builtin_preserve_field_info(sk->sk_protocol, BPF_FIELD_RSHIFT_U64);
    return protocol;
}

SEC("kretprobe")
int inet_csk_accept(struct pt_regs *ctx)
{
    __u64 protocol = socket_protocol((const struct sock *)probe_return_value(ctx));
    if (protocol == IPPROTO_TCP)
        count_event(&tbl_socket_host, ND_SOCKET_TCP_ACCEPTED);
    else if (protocol == IPPROTO_UDP)
        count_event(&tbl_socket_host, ND_SOCKET_UDP_ACCEPTED);

    return 0;
}

SEC("kprobe")
int tcp_cleanup_rbuf(struct pt_regs *ctx)
{
#if defined(__TARGET_ARCH_x86)
    __s32 copied = (__s32)ctx->si;
#else
    __s32 copied = (__s32)((const struct user_pt_regs *)ctx)->regs[1];
#endif
    count_event(&tbl_socket_host, ND_SOCKET_TCP_RECEIVED);
    if (copied < 0)
        count_event(&tbl_socket_host, ND_SOCKET_TCP_ERRORS);
    return 0;
}

SEC("kprobe")
int tcp_sendmsg(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_SENT);
    return 0;
}

SEC("kprobe")
int tcp_close(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_CLOSE);
    return 0;
}

SEC("kprobe")
int tcp_retransmit_skb(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_RETRANSMITS);
    return 0;
}

SEC("kprobe")
int tcp_v4_connect(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_CONNECT_IPV4);
    return 0;
}

SEC("kprobe")
int tcp_v6_connect(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_CONNECT_IPV6);
    return 0;
}

SEC("kprobe")
int udp_recvmsg(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_UDP_RECEIVED);
    return 0;
}

SEC("kprobe")
int udpv6_recvmsg(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_UDP_RECEIVED);
    return 0;
}

// The INET dispatch runs once even when udpv6_sendmsg calls udp_sendmsg for
// an IPv4-mapped destination or an IPv4 cork. Filter before counting, since
// other protocols also use INET dispatch and a raw socket may specify UDP.
static __always_inline int count_udp_send(const struct pt_regs *ctx)
{
    const struct socket *socket = (const struct socket *)probe_first_argument(ctx);
    short type;
    if (bpf_probe_read(&type, sizeof(type), __builtin_preserve_access_index(&socket->type)) || type != SOCK_DGRAM)
        return 0;

    const struct sock *sk;
    if (bpf_probe_read(&sk, sizeof(sk), __builtin_preserve_access_index(&socket->sk)))
        return 0;

    __u64 protocol = socket_protocol(sk);
    if (protocol == IPPROTO_UDP || protocol == IPPROTO_UDPLITE)
        count_event(&tbl_socket_host, ND_SOCKET_UDP_SENT);
    return 0;
}

SEC("kprobe")
int inet_sendmsg(struct pt_regs *ctx)
{
    return count_udp_send(ctx);
}

SEC("kprobe")
int inet6_sendmsg(struct pt_regs *ctx)
{
    return count_udp_send(ctx);
}

SEC("kprobe")
int udp_sendpage(struct pt_regs *ctx)
{
    const struct udp_sock *udp = (const struct udp_sock *)probe_first_argument(ctx);
    if (!bpf_core_field_exists(udp->pending))
        return 0;

    // Older kernels start a new cork with a direct udp_sendmsg call when
    // pending is zero. Any subsequent sendmsg through INET is counted there.
    int pending;
    if (bpf_probe_read(&pending, sizeof(pending), __builtin_preserve_access_index(&udp->pending)) == 0 && !pending)
        count_event(&tbl_socket_host, ND_SOCKET_UDP_SENT);
    return 0;
}

char LICENSE[] SEC("license") = "GPL";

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

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, ND_PID_MAP_MAX_ROWS);
    __type(key, __u32);
    __type(value, __u64[ND_SOCKET_PID_COUNTERS]);
} socket_pid_counts SEC(".maps");

struct transfer_key {
    __u32 tid;
    __u32 operation;
};

struct transfer_state {
    __u64 socket;
    __u64 bytes;
};

struct {
    __uint(type, BPF_MAP_TYPE_LRU_HASH);
    __uint(max_entries, ND_PID_MAP_MAX_ROWS);
    __type(key, struct transfer_key);
    __type(value, struct transfer_state);
} socket_inflight SEC(".maps");

typedef struct {
    int owned;
} socket_lock_t;

struct proto {
    void *sendpage;
} __attribute__((preserve_access_index));

struct sock_common {
    struct proto *skc_prot;
} __attribute__((preserve_access_index));

struct sock {
    __u16 sk_protocol;
    socket_lock_t sk_lock;
    struct sock_common __sk_common;
} __attribute__((preserve_access_index));

struct proto_ops {
    void *splice_read;
} __attribute__((preserve_access_index));

struct socket {
    short type;
    struct sock *sk;
    const struct proto_ops *ops;
} __attribute__((preserve_access_index));

struct file {
    void *private_data;
} __attribute__((preserve_access_index));

struct udp_sock {
    int pending;
} __attribute__((preserve_access_index));

struct task_struct {
    unsigned int flags;
} __attribute__((preserve_access_index));

enum {
    SOCK_STREAM = 1,
    SOCK_DGRAM = 2,
    IPPROTO_TCP = 6,
    IPPROTO_UDP = 17,
    IPPROTO_UDPLITE = 136,
    MSG_ERRQUEUE = 0x2000,
    SOL_TCP = 6,
    TCP_ZEROCOPY_RECEIVE = 35,
    PF_KTHREAD = 0x00200000,
    // On Linux versions before io_uring workers gained this bit it stood
    // for PF_VCPU, which also does not execute user socket operations.
    PF_IO_WORKER_OR_VCPU = 0x00000010,
};

enum {
    INET_SEND,
    INET_SENDPAGE,
    INET_RECV,
    SOCKET_SPLICE_READ,
    SOCKET_GETSOCKOPT,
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

static __always_inline const struct socket *probe_socket(const struct pt_regs *ctx)
{
    return (const struct socket *)probe_first_argument(ctx);
}

static __always_inline short socket_type(const struct socket *socket)
{
    short type;
    return bpf_probe_read(&type, sizeof(type), __builtin_preserve_access_index(&socket->type)) == 0 ? type : 0;
}

static __always_inline const struct sock *socket_sock(const struct socket *socket)
{
    const struct sock *sk;
    if (bpf_probe_read(&sk, sizeof(sk), __builtin_preserve_access_index(&socket->sk)))
        return 0;

    return sk;
}

static __always_inline _Bool socket_tcp(const struct sock *sk)
{
    return socket_protocol(sk) == IPPROTO_TCP;
}

static __always_inline _Bool socket_user_task(void)
{
    const struct task_struct *task = (const struct task_struct *)bpf_get_current_task();
    unsigned int flags;
    return bpf_probe_read(&flags, sizeof(flags), __builtin_preserve_access_index(&task->flags)) == 0 &&
           !(flags & (PF_KTHREAD | PF_IO_WORKER_OR_VCPU));
}

static __always_inline void count_pid_socket(__u32 key, __u64 increment)
{
    if (!socket_user_task())
        return;

    __u64 empty[ND_SOCKET_PID_COUNTERS];
    __u64 *counts = pid_counters(&socket_pid_counts, empty, sizeof(empty));
    if (counts)
        __sync_fetch_and_add(&counts[key], increment);
}

static __always_inline void begin_tcp_transfer(__u32 operation, _Bool eligible, __u64 socket)
{
    struct transfer_key key = {
        .tid = (__u32)bpf_get_current_pid_tgid(),
        .operation = operation,
    };
    if (!eligible || !socket_user_task()) {
        bpf_map_delete_elem(&socket_inflight, &key);
        return;
    }

    struct transfer_state active = {.socket = socket};
    bpf_map_update_elem(&socket_inflight, &key, &active, BPF_ANY);
}

static __always_inline void finish_tcp_transfer(__u32 operation, __u32 counter, __s64 bytes)
{
    struct transfer_key key = {
        .tid = (__u32)bpf_get_current_pid_tgid(),
        .operation = operation,
    };

    // Delete even on EOF/error. A new entry replaces or clears any state
    // left by a missed return, and the LRU bounds state for vanished threads.
    if (!bpf_map_delete_elem(&socket_inflight, &key) && bytes > 0)
        count_pid_socket(counter, bytes);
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

static __always_inline __s32 count_tcp_cleanup(const struct pt_regs *ctx)
{
    __s32 copied = (__s32)probe_second_argument(ctx);
    count_event(&tbl_socket_host, ND_SOCKET_TCP_RECEIVED);
    if (copied < 0)
        count_event(&tbl_socket_host, ND_SOCKET_TCP_ERRORS);
    return copied;
}

SEC("kprobe")
int tcp_cleanup_rbuf(struct pt_regs *ctx)
{
    count_tcp_cleanup(ctx);
    return 0;
}

static __always_inline struct transfer_key getsockopt_key(void)
{
    return (struct transfer_key){
        .tid = (__u32)bpf_get_current_pid_tgid(),
        .operation = SOCKET_GETSOCKOPT,
    };
}

static __always_inline _Bool is_zerocopy_option(__u64 level, __u64 optname)
{
    return (__s32)level == SOL_TCP && (__s32)optname == TCP_ZEROCOPY_RECEIVE;
}

static __always_inline _Bool is_zerocopy_probe(const struct pt_regs *ctx)
{
    return is_zerocopy_option(probe_second_argument(ctx), probe_third_argument(ctx));
}

SEC("kprobe")
int socket_pid_getsockopt(struct pt_regs *ctx)
{
    begin_tcp_transfer(SOCKET_GETSOCKOPT, is_zerocopy_probe(ctx), 0);
    return 0;
}

#if defined(__TARGET_ARCH_arm64)
SEC("kprobe")
int socket_pid_arm64_sys_getsockopt(struct pt_regs *ctx)
{
    // The syscall wrapper receives the saved kernel register frame as x0.
    const struct user_pt_regs *regs = (const struct user_pt_regs *)probe_first_argument(ctx);
    __u64 args[2];
    _Bool read = bpf_probe_read(args, sizeof(args), __builtin_preserve_access_index(&regs->regs[1])) == 0;
    begin_tcp_transfer(SOCKET_GETSOCKOPT, read && is_zerocopy_option(args[0], args[1]), 0);
    return 0;
}
#endif

SEC("kprobe")
int socket_pid_compat_tcp_getsockopt(struct pt_regs *ctx)
{
    begin_tcp_transfer(SOCKET_GETSOCKOPT, is_zerocopy_probe(ctx), probe_first_argument(ctx));
    return 0;
}

SEC("kprobe")
int socket_pid_tcp_getsockopt(struct pt_regs *ctx)
{
    if (!is_zerocopy_probe(ctx))
        return 0;

    struct transfer_key key = getsockopt_key();
    struct transfer_state *state = bpf_map_lookup_elem(&socket_inflight, &key);
    if (state) {
        state->socket = probe_first_argument(ctx);
        state->bytes = 0;
    }
    return 0;
}

SEC("kretprobe")
int socket_pid_tcp_getsockopt_ret(struct pt_regs *ctx)
{
    struct transfer_key key = getsockopt_key();
    struct transfer_state *state = bpf_map_lookup_elem(&socket_inflight, &key);
    if (state && state->socket) {
        if ((__s32)probe_return_value(ctx))
            state->bytes = 0;
        state->socket = 0;
    }
    return 0;
}

static __always_inline void finish_zerocopy_receive(const struct pt_regs *ctx, _Bool legacy_compat)
{
    struct transfer_key key = getsockopt_key();
    struct transfer_state *state = bpf_map_lookup_elem(&socket_inflight, &key);
    if (!state)
        return;

    _Bool has_socket = state->socket != 0;
    __u64 bytes = has_socket == legacy_compat ? state->bytes : 0;
    if (!bpf_map_delete_elem(&socket_inflight, &key) && !(__s32)probe_return_value(ctx) && bytes)
        count_pid_socket(ND_SOCKET_PID_BYTES_RECEIVED, bytes);
}

SEC("kretprobe")
int socket_pid_getsockopt_ret(struct pt_regs *ctx)
{
    // Both the TCP result and the final syscall result must succeed. Older
    // kernels can still reject the result in the outer cgroup sockopt hook.
    finish_zerocopy_receive(ctx, 0);
    return 0;
}

SEC("kretprobe")
int socket_pid_compat_tcp_getsockopt_ret(struct pt_regs *ctx)
{
    // The old compat syscall returns the TCP result verbatim, without a
    // cgroup sockopt hook or any copyout after the TCP handler.
    finish_zerocopy_receive(ctx, 1);
    return 0;
}

SEC("kprobe")
int socket_pid_tcp_cleanup_rbuf(struct pt_regs *ctx)
{
    __s32 copied = count_tcp_cleanup(ctx);

    // Receive callbacks in bottom halves run under bh_lock_sock, with owned
    // clear. When the process lock is held, strparser and TLS callbacks defer
    // to kernel workers. Only account for cleanup under the process lock.
    const struct sock *sk = (const struct sock *)probe_first_argument(ctx);
    int owned;
    if (bpf_probe_read(&owned, sizeof(owned), __builtin_preserve_access_index(&sk->sk_lock.owned)) || !owned)
        return 0;

    count_pid_socket(ND_SOCKET_PID_TCP_RECEIVED, 1);

    if (copied > 0) {
        // The zero-copy commit supplies the combined mapped and copied
        // length here, including when its helper is inlined. The copy
        // fallback also reports cumulative bytes, so keep the maximum.
        struct transfer_key key = getsockopt_key();
        struct transfer_state *state = bpf_map_lookup_elem(&socket_inflight, &key);
        if (state && state->socket == (__u64)sk && state->bytes < (__u64)copied)
            state->bytes = copied;
    }
    return 0;
}

SEC("kprobe")
int tcp_sendmsg(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_SENT);
    return 0;
}

SEC("kprobe")
int socket_pid_tcp_sendmsg(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_SENT);
    count_pid_socket(ND_SOCKET_PID_TCP_SENT, 1);
    return 0;
}

SEC("kprobe")
int socket_pid_inet_recvmsg(struct pt_regs *ctx)
{
    const struct socket *socket = probe_socket(ctx);
    __s32 flags = (__s32)probe_fourth_argument(ctx);

    // TCP ERRQUEUE reads can return bytes from a quoted or timestamped packet,
    // outside the receive stream. INET uses the same flags ABI on kernels
    // where tcp_recvmsg takes separate nonblock and flags arguments.
    _Bool payload = !(flags & MSG_ERRQUEUE) && socket_type(socket) == SOCK_STREAM && socket_tcp(socket_sock(socket));
    begin_tcp_transfer(INET_RECV, payload, 0);
    return 0;
}

SEC("kretprobe")
int socket_pid_inet_recvmsg_ret(struct pt_regs *ctx)
{
    finish_tcp_transfer(INET_RECV, ND_SOCKET_PID_BYTES_RECEIVED, (__s32)probe_return_value(ctx));
    return 0;
}

static __always_inline _Bool is_tcp_splice_read(const struct file *file)
{
    const struct socket *socket;
    if (bpf_probe_read(&socket, sizeof(socket), __builtin_preserve_access_index(&file->private_data)) || !socket)
        return 0;

    if (socket_type(socket) != SOCK_STREAM || !socket_tcp(socket_sock(socket)))
        return 0;

    const struct proto_ops *ops;
    if (bpf_probe_read(&ops, sizeof(ops), __builtin_preserve_access_index(&socket->ops)) || !ops)
        return 0;

    // The fallback copies through read_iter and the INET receive probes.
    // Both the native TCP and TLS socket ops provide a direct splice method.
    void *splice_read;
    return bpf_probe_read(&splice_read, sizeof(splice_read), __builtin_preserve_access_index(&ops->splice_read)) == 0 &&
           splice_read;
}

SEC("kprobe")
int socket_pid_splice_read(struct pt_regs *ctx)
{
    const struct file *file = (const struct file *)probe_first_argument(ctx);
    begin_tcp_transfer(SOCKET_SPLICE_READ, is_tcp_splice_read(file), 0);
    return 0;
}

SEC("kretprobe")
int socket_pid_splice_read_ret(struct pt_regs *ctx)
{
    finish_tcp_transfer(SOCKET_SPLICE_READ, ND_SOCKET_PID_BYTES_RECEIVED, (__s64)probe_return_value(ctx));
    return 0;
}

SEC("kprobe")
int tcp_close(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_CLOSE);
    return 0;
}

SEC("kprobe")
int socket_pid_tcp_close(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_CLOSE);
    count_pid_socket(ND_SOCKET_PID_TCP_CLOSE, 1);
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
int socket_pid_tcp_v4_connect(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_CONNECT_IPV4);
    count_pid_socket(ND_SOCKET_PID_TCP_CONNECT_IPV4, 1);
    return 0;
}

SEC("kprobe")
int tcp_v6_connect(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_CONNECT_IPV6);
    return 0;
}

SEC("kprobe")
int socket_pid_tcp_v6_connect(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_TCP_CONNECT_IPV6);
    count_pid_socket(ND_SOCKET_PID_TCP_CONNECT_IPV6, 1);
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

SEC("kprobe")
int socket_pid_udp_recvmsg(struct pt_regs *ctx)
{
    count_event(&tbl_socket_host, ND_SOCKET_UDP_RECEIVED);
    count_pid_socket(ND_SOCKET_PID_UDP_RECEIVED, 1);
    return 0;
}

// The INET dispatch runs once even when udpv6_sendmsg calls udp_sendmsg for
// an IPv4-mapped destination or an IPv4 cork. Filter before counting, since
// other protocols also use INET dispatch and a raw socket may specify UDP.
static __always_inline _Bool is_udp_protocol(__u64 protocol)
{
    return protocol == IPPROTO_UDP || protocol == IPPROTO_UDPLITE;
}

static __always_inline _Bool is_udp_send(const struct pt_regs *ctx)
{
    const struct socket *socket = probe_socket(ctx);
    return socket_type(socket) == SOCK_DGRAM && is_udp_protocol(socket_protocol(socket_sock(socket)));
}

SEC("kprobe")
int inet_sendmsg(struct pt_regs *ctx)
{
    if (is_udp_send(ctx))
        count_event(&tbl_socket_host, ND_SOCKET_UDP_SENT);
    return 0;
}

SEC("kprobe")
int inet6_sendmsg(struct pt_regs *ctx)
{
    if (is_udp_send(ctx))
        count_event(&tbl_socket_host, ND_SOCKET_UDP_SENT);
    return 0;
}

SEC("kprobe")
int socket_pid_inet_sendmsg(struct pt_regs *ctx)
{
    const struct socket *socket = probe_socket(ctx);
    short type = socket_type(socket);
    __u64 protocol = 0;
    if (type == SOCK_DGRAM || type == SOCK_STREAM)
        protocol = socket_protocol(socket_sock(socket));

    if (type == SOCK_DGRAM && is_udp_protocol(protocol)) {
        count_event(&tbl_socket_host, ND_SOCKET_UDP_SENT);
        count_pid_socket(ND_SOCKET_PID_UDP_SENT, 1);
    }

    // The INET result covers ordinary sends, modern splice, and TCP protocol
    // overrides such as TLS and sockmap. tcp_sendmsg still counts calls.
    begin_tcp_transfer(INET_SEND, type == SOCK_STREAM && protocol == IPPROTO_TCP, 0);
    return 0;
}

SEC("kretprobe")
int socket_pid_inet_sendmsg_ret(struct pt_regs *ctx)
{
    finish_tcp_transfer(INET_SEND, ND_SOCKET_PID_BYTES_SENT, (__s32)probe_return_value(ctx));
    return 0;
}

static __always_inline _Bool has_sendpage(const struct sock *sk)
{
    if (!bpf_core_field_exists(struct proto, sendpage))
        return 0;

    // sk_prot is a kernel C macro for this nested field.
    const struct proto *proto;
    if (bpf_probe_read(&proto, sizeof(proto), __builtin_preserve_access_index(&sk->__sk_common.skc_prot)) || !proto)
        return 0;

    void *sendpage;
    return bpf_probe_read(&sendpage, sizeof(sendpage), __builtin_preserve_access_index(&proto->sendpage)) == 0 &&
           sendpage;
}

SEC("kprobe")
int socket_pid_inet_sendpage(struct pt_regs *ctx)
{
    const struct socket *socket = probe_socket(ctx);
    const struct sock *sk = socket_type(socket) == SOCK_STREAM ? socket_sock(socket) : 0;
    // Without a sendpage method, sock_no_sendpage calls INET sendmsg, which
    // already accounts for the bytes. Modern kernels removed the method.
    begin_tcp_transfer(INET_SENDPAGE, socket_tcp(sk) && has_sendpage(sk), 0);
    return 0;
}

SEC("kretprobe")
int socket_pid_inet_sendpage_ret(struct pt_regs *ctx)
{
    finish_tcp_transfer(INET_SENDPAGE, ND_SOCKET_PID_BYTES_SENT, (__s64)probe_return_value(ctx));
    return 0;
}

static __always_inline _Bool udp_sendpage_starts_send(const struct pt_regs *ctx)
{
    const struct udp_sock *udp = (const struct udp_sock *)probe_first_argument(ctx);
    if (!bpf_core_field_exists(udp->pending))
        return 0;

    // Older kernels start a new cork with a direct udp_sendmsg call when
    // pending is zero. Any subsequent sendmsg through INET is counted there.
    int pending;
    return bpf_probe_read(&pending, sizeof(pending), __builtin_preserve_access_index(&udp->pending)) == 0 && !pending;
}

SEC("kprobe")
int udp_sendpage(struct pt_regs *ctx)
{
    if (udp_sendpage_starts_send(ctx))
        count_event(&tbl_socket_host, ND_SOCKET_UDP_SENT);
    return 0;
}

SEC("kprobe")
int socket_pid_udp_sendpage(struct pt_regs *ctx)
{
    if (udp_sendpage_starts_send(ctx)) {
        count_event(&tbl_socket_host, ND_SOCKET_UDP_SENT);
        count_pid_socket(ND_SOCKET_PID_UDP_SENT, 1);
    }
    return 0;
}

char LICENSE[] SEC("license") = "GPL";

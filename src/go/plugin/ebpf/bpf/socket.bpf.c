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

enum {
    BPF_MAP_TYPE_TASK_STORAGE = 29,
    BPF_F_NO_PREALLOC = 1,
    BPF_LOCAL_STORAGE_GET_F_CREATE = 1,
};

struct zerocopy_receive {
    __u64 socket;
    __u64 bytes;
};

struct {
    __uint(type, BPF_MAP_TYPE_TASK_STORAGE);
    __uint(map_flags, BPF_F_NO_PREALLOC);
    __type(key, int);
    __type(value, struct zerocopy_receive);
} socket_zerocopy SEC(".maps");

typedef struct {
    int owned;
} socket_lock_t;

struct sock_common {
    __u16 skc_family;
} __attribute__((preserve_access_index));

struct sock {
    struct sock_common __sk_common;
    __u16 sk_protocol;
    __u16 sk_type;
    socket_lock_t sk_lock;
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
    AF_INET = 2,
    AF_INET6 = 10,
    SOCK_STREAM = 1,
    SOCK_DGRAM = 2,
    IPPROTO_TCP = 6,
    IPPROTO_UDP = 17,
    IPPROTO_UDPLITE = 136,
    MSG_ERRQUEUE = 0x2000,
    SOL_TCP = 6,
    TCP_ZEROCOPY_RECEIVE = 35,
    PF_KTHREAD = 0x00200000,
    PF_IO_WORKER = 0x00000010,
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
           !(flags & (PF_KTHREAD | PF_IO_WORKER));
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

static __always_inline _Bool tcp_stream(const struct sock *sk)
{
    __u16 family, type;
    return sk &&
           bpf_probe_read(&family, sizeof(family), __builtin_preserve_access_index(&sk->__sk_common.skc_family)) == 0 &&
           (family == AF_INET || family == AF_INET6) &&
           bpf_probe_read(&type, sizeof(type), __builtin_preserve_access_index(&sk->sk_type)) == 0 &&
           type == SOCK_STREAM && socket_tcp(sk);
}

static __always_inline void count_tcp_bytes(const struct sock *sk, __u32 counter, __s32 bytes)
{
    if (bytes > 0 && tcp_stream(sk))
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

static __always_inline _Bool is_zerocopy_option(__u64 level, __u64 optname)
{
    return (__s32)level == SOL_TCP && (__s32)optname == TCP_ZEROCOPY_RECEIVE;
}

static __always_inline void begin_zerocopy_receive(__u64 level, __u64 optname)
{
    if (is_zerocopy_option(level, optname) && socket_user_task()) {
        struct task_struct *task = bpf_get_current_task_btf();
        struct zerocopy_receive *state =
            bpf_task_storage_get(&socket_zerocopy, task, 0, BPF_LOCAL_STORAGE_GET_F_CREATE);
        if (state) {
            state->socket = 0;
            state->bytes = 0;
        }
    }
}

static __always_inline void finish_zerocopy_receive(__u64 *ctx, __u64 level, __u64 optname)
{
    if (!is_zerocopy_option(level, optname))
        return;

    struct task_struct *task = bpf_get_current_task_btf();
    struct zerocopy_receive *state = bpf_task_storage_get(&socket_zerocopy, task, 0, 0);
    if (!state)
        return;

    // The TCP handler can consume data before a failed copyout or cgroup
    // hook. Count only after both the TCP and final socket results succeed.
    __u64 bytes = state->socket ? 0 : state->bytes;
    __u64 result = 0;
    if (!bpf_task_storage_delete(&socket_zerocopy, task) &&
        !bpf_get_func_ret(ctx, &result) && !(__s32)result && bytes)
        count_pid_socket(ND_SOCKET_PID_BYTES_RECEIVED, bytes);
}

SEC("fentry/__sys_getsockopt")
int socket_pid_getsockopt_enter(__u64 *ctx)
{
    begin_zerocopy_receive(ctx[1], ctx[2]);
    return 0;
}

SEC("fexit/__sys_getsockopt")
int socket_pid_getsockopt_exit(__u64 *ctx)
{
    finish_zerocopy_receive(ctx, ctx[1], ctx[2]);
    return 0;
}

SEC("fentry/tcp_getsockopt")
int socket_pid_tcp_getsockopt_enter(__u64 *ctx)
{
    if (!is_zerocopy_option(ctx[1], ctx[2]))
        return 0;

    struct zerocopy_receive *state = bpf_task_storage_get(&socket_zerocopy, bpf_get_current_task_btf(), 0, 0);
    if (state) {
        state->socket = ctx[0];
        state->bytes = 0;
    }
    return 0;
}

SEC("fexit/tcp_getsockopt")
int socket_pid_tcp_getsockopt_exit(__u64 *ctx)
{
    if (!is_zerocopy_option(ctx[1], ctx[2]))
        return 0;

    struct zerocopy_receive *state = bpf_task_storage_get(&socket_zerocopy, bpf_get_current_task_btf(), 0, 0);
    if (state && state->socket == ctx[0]) {
        __u64 result = 0;
        if (bpf_get_func_ret(ctx, &result) || (__s32)result)
            state->bytes = 0;
        state->socket = 0;
    }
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
    if (copied <= 0)
        return 0;

    // Mapped and copied zerocopy receive paths report cumulative bytes.
    struct zerocopy_receive *state = bpf_task_storage_get(&socket_zerocopy, bpf_get_current_task_btf(), 0, 0);
    if (state && state->socket == (__u64)sk && state->bytes < (__u64)copied)
        state->bytes = copied;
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

SEC("raw_tp/sock_recv_length")
int socket_pid_recv_length(__u64 *ctx)
{
    // MSG_ERRQUEUE returns packet or timestamp data outside the TCP stream.
    // The raw result includes positive MSG_PEEK results.
    if (!((__s32)ctx[2] & MSG_ERRQUEUE))
        count_tcp_bytes((const struct sock *)ctx[0], ND_SOCKET_PID_BYTES_RECEIVED, (__s32)ctx[1]);
    return 0;
}

static __always_inline _Bool is_tcp_splice_read(const struct file *file)
{
    const struct socket *socket;
    if (bpf_probe_read(&socket, sizeof(socket), __builtin_preserve_access_index(&file->private_data)) ||
        !socket || !tcp_stream(socket_sock(socket)))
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

SEC("fexit/sock_splice_read")
int socket_pid_splice_read(__u64 *ctx)
{
    __u64 result = 0;
    if (!bpf_get_func_ret(ctx, &result) && (__s64)result > 0 &&
        is_tcp_splice_read((const struct file *)ctx[0]))
        count_pid_socket(ND_SOCKET_PID_BYTES_RECEIVED, result);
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
    if (is_udp_send(ctx)) {
        count_event(&tbl_socket_host, ND_SOCKET_UDP_SENT);
        count_pid_socket(ND_SOCKET_PID_UDP_SENT, 1);
    }
    return 0;
}

SEC("raw_tp/sock_send_length")
int socket_pid_send_length(__u64 *ctx)
{
    // Kernels with socket sendpage emit this same completion event.
    count_tcp_bytes((const struct sock *)ctx[0], ND_SOCKET_PID_BYTES_SENT, (__s32)ctx[1]);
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

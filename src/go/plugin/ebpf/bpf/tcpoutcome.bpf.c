// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"
#include <bpf/bpf_core_read.h>
#include "../internal/tcpoutcome/counters.h"
#include "../internal/tcpoutcome/details.h"

// Linux UAPI values on the two supported targets.
enum {
    AF_INET = 2, AF_INET6 = 10, SOL_SOCKET = 1, SO_ERROR = 4,
    TCP_ESTABLISHED = 1, TCP_SYN_SENT = 2, TCP_SYN_RECV = 3, TCP_FIN_WAIT1 = 4, TCP_CLOSE = 7,
    EADDRINUSE = 98, EADDRNOTAVAIL = 99, ENETUNREACH = 101, ENOBUFS = 105,
    ETIMEDOUT = 110, ECONNREFUSED = 111, EHOSTUNREACH = 113, EINPROGRESS = 115,
    ENOMEM = 12,
};

struct ns_common {
    unsigned int inum;
} __attribute__((preserve_access_index));
struct net {
    struct ns_common ns;
} __attribute__((preserve_access_index));
typedef struct { struct net *net; } possible_net_t;
struct sock_common {
    possible_net_t skc_net;
    __u16 skc_family;
    unsigned char skc_state;
} __attribute__((preserve_access_index));

struct sock {
    struct sock_common __sk_common;
    int sk_err;
    int sk_err_soft;
} __attribute__((preserve_access_index));

struct tcp_sock {
    unsigned char repair : 1;
    __u32 segs_out;
} __attribute__((preserve_access_index));

enum { CONNECT_ENTERED, CONNECT_RETURNED, CONNECT_CLOSED };
enum { NO_INDICATION, AMBIGUOUS_ERROR, OBSERVED_UNREACHABLE };

struct attempt {
    // Linux errno values fit in 12 bits. Keep the pending value compact.
    __u16 initial_soft_error;
    __u16 initial_hard_error;
    unsigned char family;
    unsigned char connect_state;
    unsigned char closing;
    unsigned char indication;
    struct nd_tcp_key dest;
    char workload[ND_TCP_NAME_SIZE];
};

struct {
    __uint(type, BPF_MAP_TYPE_HASH);
    __uint(max_entries, 4096);
    __type(key, __u64);
    __type(value, struct attempt);
} tcp_pending SEC(".maps");

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, ND_TCP_COUNTERS);
    __type(key, __u32);
    __type(value, __u64);
} tcp_totals SEC(".maps");

#include "tcp_failures.h"

static __always_inline int unreachable(int error)
{
    return error == ENETUNREACH || error == EHOSTUNREACH;
}

static __always_inline enum nd_tcp_counter classify(int error)
{
    if (error == ECONNREFUSED)
        return ND_TCP_REFUSED;
    if (error == ETIMEDOUT)
        return ND_TCP_TIMED_OUT;
    if (unreachable(error))
        return ND_TCP_UNREACHABLE;
    if (error == EADDRNOTAVAIL || error == EADDRINUSE || error == ENOBUFS || error == ENOMEM)
        return ND_TCP_LOCAL_ERROR;
    return ND_TCP_OTHER_ERROR;
}

// State changes and transport returns can describe the same attempt.
// Consume its entry before charging a terminal result.
static __always_inline void finish(__u64 key, const struct attempt *attempt, enum nd_tcp_counter result)
{
    // The map value's lifetime ends at delete. Copy only for failed attempts.
    struct nd_tcp_key dest;
    char name[ND_TCP_NAME_SIZE];
    if (result != ND_TCP_ESTABLISHED && result != ND_TCP_UNKNOWN) {
        dest = attempt->dest;
        __builtin_memcpy(name, attempt->workload, sizeof(name));
    }
    if (bpf_map_delete_elem(&tcp_pending, &key))
        return;
    struct nd_tcp_run *run = current_run();
    if (run)
        __sync_fetch_and_sub(&run->pending, 1);
    if (result == ND_TCP_UNKNOWN) {
        note_loss(bpf_ktime_get_boot_ns() / ND_TCP_PERIOD_NS, result);
        return;
    }
    count_event(&tcp_totals, result);
    if (result != ND_TCP_ESTABLISHED)
        record_failure(&dest, name, result);
}

static __always_inline int start(__u64 *ctx, __u16 family)
{
    __u64 key = ctx[0];
    struct sock *sk = (void *)key;
    // An IPv4-mapped IPv6 connect calls tcp_v4_connect on the same IPv6 socket.
    if (family == AF_INET && sk->__sk_common.skc_family != AF_INET)
        return 0;

    // TCP_REPAIR restores a socket directly to ESTABLISHED without a handshake.
    if (BPF_CORE_READ_BITFIELD_PROBED((struct tcp_sock *)sk, repair))
        return 0;

    // Both families and all completion hooks must be attached before we
    // accept starts or claim any observation window.
    struct nd_tcp_run *run = current_run();
    if (!run || !run->started)
        return 0;

    // tcp_disconnect can leave an unread error on a reused socket.
    struct attempt attempt = {
        .family = family,
        .initial_soft_error = sk->sk_err_soft,
        .initial_hard_error = sk->sk_err,
    };
    identify(&attempt, sk, (void *)ctx[1], (int)ctx[2]);
    count_event(&tcp_totals, ND_TCP_STARTED);
    if (bpf_map_update_elem(&tcp_pending, &key, &attempt, BPF_NOEXIST))
        note_loss(bpf_ktime_get_boot_ns() / ND_TCP_PERIOD_NS, ND_TCP_UNKNOWN);
    else
        __sync_fetch_and_add(&run->pending, 1);
    return 0;
}

static __always_inline int returned(__u64 *ctx, __u16 family)
{
    __u64 key = ctx[0];
    struct attempt *attempt = bpf_map_lookup_elem(&tcp_pending, &key);
    if (!attempt || attempt->family != family)
        return 0;

    // Both transport helpers take (sk, address, length). The return is the fourth slot.
    int result = (int)ctx[3];
    if (result < 0 && result != -EINPROGRESS)
        finish(key, attempt, classify(-result));
    else if (attempt->connect_state == CONNECT_CLOSED)
        finish(key, attempt, ND_TCP_UNKNOWN);
    else
        attempt->connect_state = CONNECT_RETURNED;
    return 0;
}

SEC("fexit/tcp_v4_connect")
int tcp_result4(__u64 *ctx)
{
    return returned(ctx, AF_INET);
}

SEC("fexit/tcp_v6_connect")
int tcp_result6(__u64 *ctx)
{
    return returned(ctx, AF_INET6);
}

static __always_inline int inherited_hard_error(__u64 key, const struct attempt *attempt, int error)
{
    if (error != attempt->initial_hard_error)
        return 0;

    // A local close cannot establish ownership. Even a deferred socket
    // can send a challenge ACK during a simultaneous open.
    if (attempt->closing)
        return 1;

    // Disconnect resets segs_out. A deferred first write clears sk_err
    // before sending the new SYN, which can receive the same error again.
    __u32 sent;
    return BPF_CORE_READ_INTO(&sent, (struct tcp_sock *)key, segs_out) || !sent;
}

// SO_ERROR consumes sk_err or, if clear, sk_err_soft. Preserve a kernel
// unreachable indication before consumption. A later handshake still wins.
SEC("fentry/sk_getsockopt")
int tcp_socket_error(__u64 *ctx)
{
    if ((int)ctx[1] != SOL_SOCKET || (int)ctx[2] != SO_ERROR)
        return 0;

    __u64 key = ctx[0];
    struct attempt *attempt = bpf_map_lookup_elem(&tcp_pending, &key);
    if (!attempt)
        return 0;

    struct sock *sk = (void *)ctx[0];
    int hard = sk->sk_err;
    int error = hard ? hard : sk->sk_err_soft;
    // SO_ERROR can race the first write. Only the serialized state transition
    // can safely use the segment count to disambiguate an identical hard error.
    if ((error && error == attempt->initial_soft_error) || (hard && hard == attempt->initial_hard_error)) {
        if (attempt->indication == NO_INDICATION)
            attempt->indication = AMBIGUOUS_ERROR;
    }
    else if (unreachable(error))
        attempt->indication = OBSERVED_UNREACHABLE;
    return 0;
}

static __always_inline int closing(__u64 key)
{
    struct sock *sk = (void *)key;
    unsigned char state = sk->__sk_common.skc_state;
    if (state != TCP_SYN_SENT && state != TCP_SYN_RECV)
        return 0;

    struct attempt *attempt = bpf_map_lookup_elem(&tcp_pending, &key);
    if (attempt)
        attempt->closing = 1;
    return 0;
}

SEC("fentry/tcp_close")
int tcp_local_close(__u64 *ctx)
{
    return closing(ctx[0]);
}

// connect(AF_UNSPEC) can cancel a pending connect without closing the fd.
SEC("fentry/tcp_disconnect")
int tcp_cancel(__u64 *ctx)
{
    return closing(ctx[0]);
}

SEC("raw_tp/inet_sock_set_state")
int tcp_transition(__u64 *ctx)
{
    __u32 old = ctx[1], next = ctx[2];
    // A simultaneous active open can close from SYN_RECV through FIN_WAIT1.
    if (next != TCP_ESTABLISHED && !(old == TCP_SYN_RECV && next == TCP_FIN_WAIT1) &&
        !(next == TCP_CLOSE && (old == TCP_SYN_SENT || old == TCP_SYN_RECV)))
        return 0;

    __u64 key = ctx[0];
    struct attempt *attempt = bpf_map_lookup_elem(&tcp_pending, &key);
    if (!attempt)
        return 0;
    if (next == TCP_ESTABLISHED) {
        finish(key, attempt, ND_TCP_ESTABLISHED);
        return 0;
    }

    // Local allocation can fail before TCP clears a previous attempt's
    // sk_err. The transport return owns errors during connect.
    if (attempt->connect_state != CONNECT_RETURNED) {
        attempt->connect_state = CONNECT_CLOSED;
        return 0;
    }

    int error = 0;
    if (BPF_CORE_READ_INTO(&error, (struct sock *)key, sk_err))
        finish(key, attempt, ND_TCP_UNKNOWN);
    else if (error) {
        // TCP can also promote an unread soft error on timeout.
        int inherited = error == attempt->initial_soft_error || inherited_hard_error(key, attempt, error);
        finish(key, attempt, inherited ? ND_TCP_UNKNOWN : classify(error));
    }
    else if ((!attempt->closing && next != TCP_FIN_WAIT1) || attempt->indication == AMBIGUOUS_ERROR)
        finish(key, attempt, ND_TCP_UNKNOWN);
    else
        finish(key, attempt, attempt->indication == OBSERVED_UNREACHABLE ? ND_TCP_UNREACHABLE : ND_TCP_CLOSED_PENDING);
    return 0;
}

SEC("fentry/tcp_v4_connect")
int tcp_start4(__u64 *ctx)
{
    return start(ctx, AF_INET);
}

SEC("fentry/tcp_v6_connect")
int tcp_start6(__u64 *ctx)
{
    return start(ctx, AF_INET6);
}

char LICENSE[] SEC("license") = "GPL";

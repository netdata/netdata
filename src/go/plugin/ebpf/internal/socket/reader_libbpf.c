// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <unistd.h>

#include "netdata_socket.elf.h"

#include "../bpf_object.h"
#include "../percpu_array.h"
#include "../pidmap/maps.h"
#include "reader_libbpf.h"

enum socket_target {
    REQUIRED_TARGET,
    IPV6_TARGET,
    OPTIONAL_TARGET,
    GETSOCKOPT_TARGET,
    GETSOCKOPT_WRAPPER_ENTRY,
};

#if defined(__aarch64__)
#define GETSOCKOPT_WRAPPER "__arm64_sys_getsockopt"
#endif

static const struct {
    const char *symbol;
    const char *host_program;
    const char *pid_program;
    bool retprobe;
    enum socket_target target;
} socket_probes[] = {
    {"inet_csk_accept", "inet_csk_accept", "inet_csk_accept", true, REQUIRED_TARGET},
    {"tcp_cleanup_rbuf", "tcp_cleanup_rbuf", "socket_pid_tcp_cleanup_rbuf", false, REQUIRED_TARGET},
    {"tcp_sendmsg", "tcp_sendmsg", "socket_pid_tcp_sendmsg", false, REQUIRED_TARGET},
    {"tcp_close", "tcp_close", "socket_pid_tcp_close", false, REQUIRED_TARGET},
    {"tcp_retransmit_skb", "tcp_retransmit_skb", "tcp_retransmit_skb", false, REQUIRED_TARGET},
    {"tcp_v4_connect", "tcp_v4_connect", "socket_pid_tcp_v4_connect", false, REQUIRED_TARGET},
    {"tcp_v6_connect", "tcp_v6_connect", "socket_pid_tcp_v6_connect", false, IPV6_TARGET},
    {"udp_recvmsg", "udp_recvmsg", "socket_pid_udp_recvmsg", false, REQUIRED_TARGET},
    {"udp_sendpage", "udp_sendpage", "socket_pid_udp_sendpage", false, OPTIONAL_TARGET},
    {"udpv6_recvmsg", "udpv6_recvmsg", "socket_pid_udp_recvmsg", false, IPV6_TARGET},
    // Install each transfer return probe before its matching entry.
    {"inet_sendmsg", NULL, "socket_pid_inet_sendmsg_ret", true, REQUIRED_TARGET},
    {"inet_sendmsg", "inet_sendmsg", "socket_pid_inet_sendmsg", false, REQUIRED_TARGET},
    {"inet6_sendmsg", NULL, "socket_pid_inet_sendmsg_ret", true, IPV6_TARGET},
    {"inet6_sendmsg", "inet6_sendmsg", "socket_pid_inet_sendmsg", false, IPV6_TARGET},
    {"inet_sendpage", NULL, "socket_pid_inet_sendpage_ret", true, OPTIONAL_TARGET},
    {"inet_sendpage", NULL, "socket_pid_inet_sendpage", false, OPTIONAL_TARGET},
    {"inet_recvmsg", NULL, "socket_pid_inet_recvmsg_ret", true, REQUIRED_TARGET},
    {"inet_recvmsg", NULL, "socket_pid_inet_recvmsg", false, REQUIRED_TARGET},
    {"inet6_recvmsg", NULL, "socket_pid_inet_recvmsg_ret", true, IPV6_TARGET},
    {"inet6_recvmsg", NULL, "socket_pid_inet_recvmsg", false, IPV6_TARGET},
    {"sock_splice_read", NULL, "socket_pid_splice_read_ret", true, REQUIRED_TARGET},
    {"sock_splice_read", NULL, "socket_pid_splice_read", false, REQUIRED_TARGET},
    {"__sys_getsockopt", NULL, "socket_pid_getsockopt_ret", true, GETSOCKOPT_TARGET},
    {"__sys_getsockopt", NULL, "socket_pid_getsockopt", false, GETSOCKOPT_TARGET},
#if defined(GETSOCKOPT_WRAPPER)
    {GETSOCKOPT_WRAPPER, NULL, "socket_pid_arm64_sys_getsockopt", false, GETSOCKOPT_WRAPPER_ENTRY},
#endif
    {"tcp_getsockopt", NULL, "socket_pid_tcp_getsockopt_ret", true, REQUIRED_TARGET},
    {"tcp_getsockopt", NULL, "socket_pid_tcp_getsockopt", false, REQUIRED_TARGET},
    {"compat_tcp_getsockopt", NULL, "socket_pid_compat_tcp_getsockopt_ret", true, OPTIONAL_TARGET},
    {"compat_tcp_getsockopt", NULL, "socket_pid_compat_tcp_getsockopt", false, OPTIONAL_TARGET},
};

#define SOCKET_PROBE_COUNT (sizeof(socket_probes) / sizeof(*socket_probes))

struct nd_socket_reader {
    struct bpf_object *object;
    struct bpf_map *global;
    struct nd_percpu_u64_array scratch;
    struct bpf_program *programs[SOCKET_PROBE_COUNT];
    struct bpf_link *links[SOCKET_PROBE_COUNT];
    bool missing_ipv6;
};

void nd_socket_close(struct nd_socket_reader *reader)
{
    if (!reader)
        return;

    for (size_t i = 0; i < SOCKET_PROBE_COUNT; i++)
        bpf_link__destroy(reader->links[i]);
    bpf_object__close(reader->object);
    free(reader->scratch.cpu_values);
    free(reader);
}

static int socket_select_programs(struct nd_socket_reader *reader, bool collect_pids,
                                  const char **operation, const char **target)
{
    struct bpf_program *program;
    *operation = "disable embedded probe";
    bpf_object__for_each_program(program, reader->object) {
        int status = bpf_program__set_autoload(program, false);
        if (status)
            return status;
    }

    *operation = "select embedded probe";
    for (size_t i = 0; i < SOCKET_PROBE_COUNT; i++) {
        const char *name = collect_pids ? socket_probes[i].pid_program : socket_probes[i].host_program;
        if (!name)
            continue;

        program = bpf_object__find_program_by_name(reader->object, name);
        if (!program) {
            *target = name;
            return -ENOENT;
        }
        int status = bpf_program__set_autoload(program, true);
        if (status) {
            *target = name;
            return status;
        }
        reader->programs[i] = program;
    }
    return 0;
}

static int socket_attach(struct nd_socket_reader *reader, bool ipv6_only, const char **operation, const char **target)
{
    bool missing_ipv6 = false;
    bool getsockopt_via_wrapper = false;
    int first_error = 0;
    for (size_t i = 0; i < SOCKET_PROBE_COUNT; i++) {
        const enum socket_target scope = socket_probes[i].target;
        struct bpf_program *program = reader->programs[i];
        if (!program || reader->links[i] || (ipv6_only && scope != IPV6_TARGET))
            continue;

        const char *name = socket_probes[i].symbol;
        const bool retprobe = socket_probes[i].retprobe;
        if ((scope == GETSOCKOPT_TARGET && !retprobe && getsockopt_via_wrapper) ||
            (scope == GETSOCKOPT_WRAPPER_ENTRY && !getsockopt_via_wrapper))
            continue;

        struct bpf_link *link = bpf_program__attach_kprobe(program, retprobe, name);
        int status = libbpf_get_error(link);
#if defined(GETSOCKOPT_WRAPPER)
        // Older arm64 kernels can inline the common helper into the syscall
        // wrapper. Resolve the return target before attaching either entry.
        if (scope == GETSOCKOPT_TARGET && retprobe && status == -ENOENT) {
            name = GETSOCKOPT_WRAPPER;
            link = bpf_program__attach_kprobe(program, true, name);
            status = libbpf_get_error(link);
            getsockopt_via_wrapper = status == 0;
        }
#endif
        if (!status) {
            reader->links[i] = link;
            continue;
        }

        if (scope == IPV6_TARGET)
            missing_ipv6 = true;
        if (status == -ENOENT && (scope == IPV6_TARGET || scope == OPTIONAL_TARGET))
            continue;
        if (!first_error) {
            first_error = status;
            *operation = retprobe ? "attach kretprobe" : "attach kprobe";
            *target = name;
        }
        if (!ipv6_only)
            return first_error;
    }

    reader->missing_ipv6 = missing_ipv6;
    return first_error;
}

int nd_socket_open(struct nd_socket_reader **out, bool collect_pids, int *counts_fd,
                   const char **operation, const char **target)
{
    *out = NULL;
    *counts_fd = -1;
    *target = NULL;
    *operation = "allocate reader";
    struct nd_socket_reader *reader = calloc(1, sizeof(*reader));
    if (!reader)
        return -ENOMEM;

    *operation = "open embedded socket object";
    struct bpf_object *object = nd_bpf_object_open(netdata_socket_elf, sizeof(netdata_socket_elf), "netdata_socket");
    reader->object = object;
    int status;
    if (!object) {
        status = -errno;
        goto fail;
    }

    *operation = "validate tbl_socket_host map";
    reader->global = bpf_object__find_map_by_name(object, "tbl_socket_host");
    if (!nd_percpu_u64_array_matches(reader->global, ND_SOCKET_COUNTERS)) {
        status = -EINVAL;
        goto fail;
    }

    struct bpf_map *pid = bpf_object__find_map_by_name(object, "socket_pid_counts");
    *operation = collect_pids ? "validate socket_pid_counts map" : "exclude unused socket_pid_counts map";
    status = nd_pid_map_prepare(pid, collect_pids, ND_SOCKET_PID_COUNTERS);
    if (status)
        goto fail;

    struct bpf_map *inflight = bpf_object__find_map_by_name(object, "socket_inflight");
    *operation = collect_pids ? "validate socket_inflight map" : "exclude unused socket_inflight map";
    if (!inflight) {
        status = -ENOENT;
        goto fail;
    }
    if (collect_pids) {
        if (bpf_map__type(inflight) != BPF_MAP_TYPE_LRU_HASH ||
            bpf_map__key_size(inflight) != sizeof(uint64_t) ||
            bpf_map__value_size(inflight) != 2 * sizeof(uint64_t) ||
            bpf_map__max_entries(inflight) != ND_PID_MAP_MAX_ROWS) {
            status = -EINVAL;
            goto fail;
        }
    } else {
        status = bpf_map__set_autocreate(inflight, false);
        if (status)
            goto fail;
    }

    status = socket_select_programs(reader, collect_pids, operation, target);
    if (status)
        goto fail;

    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    *operation = collect_pids ? "load host and PID socket probes" :
                                "load socket host probes (requires kernel BTF for struct sock.sk_protocol)";
    status = bpf_object__load(object);
    if (status)
        goto fail;

    status = socket_attach(reader, false, operation, target);
    if (status)
        goto fail;

    if (collect_pids) {
        *operation = "get socket_pid_counts map fd";
        status = bpf_map__fd(pid);
        if (status < 0)
            goto fail;
        *counts_fd = status;
    }

    *out = reader;
    return 0;

fail:
    nd_socket_close(reader);
    return status;
}

// A module appearing after startup supplies new targets. Check passively so
// enabling the job never requests IPv6 module loading. When module sysfs is
// unavailable, let libbpf check the targets directly.
static bool ipv6_may_be_loaded(void)
{
    if (access("/sys/module/ipv6", F_OK) == 0 || errno != ENOENT)
        return true;
    return access("/sys/module", F_OK) != 0;
}

int nd_socket_refresh_targets(struct nd_socket_reader *reader, const char **target)
{
    if (!reader->missing_ipv6 || !ipv6_may_be_loaded())
        return 0;

    const char *operation;
    return socket_attach(reader, true, &operation, target);
}

int nd_socket_read(struct nd_socket_reader *reader, struct nd_socket_snapshot *out, uint32_t *failed_key)
{
    struct nd_socket_snapshot snapshot;
    int status = nd_percpu_u64_array_read(&reader->scratch, reader->global,
                                         snapshot.counters, ND_SOCKET_COUNTERS, failed_key);
    if (status)
        return status;

    *out = snapshot;
    return 0;
}

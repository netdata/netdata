// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <bpf/btf.h>
#include <string.h>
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
};

enum socket_attachment {
    SOCKET_KPROBE,
    SOCKET_KRETPROBE,
    SOCKET_RAW_TRACEPOINT,
    SOCKET_FENTRY,
    SOCKET_FEXIT,
};

static const struct {
    const char *symbol;
    const char *host_program;
    const char *pid_program;
    enum socket_attachment attachment;
    enum socket_target target;
} socket_probes[] = {
    {"sock_recv_length", NULL, "socket_pid_recv_length", SOCKET_RAW_TRACEPOINT, REQUIRED_TARGET},
    {"sock_send_length", NULL, "socket_pid_send_length", SOCKET_RAW_TRACEPOINT, REQUIRED_TARGET},
    {"sock_splice_read", NULL, "socket_pid_splice_read", SOCKET_FEXIT, REQUIRED_TARGET},
    {"tcp_getsockopt", NULL, "socket_pid_tcp_getsockopt_exit", SOCKET_FEXIT, REQUIRED_TARGET},
    {"tcp_getsockopt", NULL, "socket_pid_tcp_getsockopt_enter", SOCKET_FENTRY, REQUIRED_TARGET},
    {"__sys_getsockopt", NULL, "socket_pid_getsockopt_exit", SOCKET_FEXIT, REQUIRED_TARGET},
    {"tcp_cleanup_rbuf", "tcp_cleanup_rbuf", "socket_pid_tcp_cleanup_rbuf", SOCKET_KPROBE, REQUIRED_TARGET},
    // Activate zero-copy entry after all its observations are installed.
    {"__sys_getsockopt", NULL, "socket_pid_getsockopt_enter", SOCKET_FENTRY, REQUIRED_TARGET},
    {"inet_csk_accept", "inet_csk_accept", "inet_csk_accept", SOCKET_KRETPROBE, REQUIRED_TARGET},
    {"tcp_sendmsg", "tcp_sendmsg", "socket_pid_tcp_sendmsg", SOCKET_KPROBE, REQUIRED_TARGET},
    {"tcp_close", "tcp_close", "socket_pid_tcp_close", SOCKET_KPROBE, REQUIRED_TARGET},
    {"tcp_retransmit_skb", "tcp_retransmit_skb", "tcp_retransmit_skb", SOCKET_KPROBE, REQUIRED_TARGET},
    {"tcp_v4_connect", "tcp_v4_connect", "socket_pid_tcp_v4_connect", SOCKET_KPROBE, REQUIRED_TARGET},
    {"tcp_v6_connect", "tcp_v6_connect", "socket_pid_tcp_v6_connect", SOCKET_KPROBE, IPV6_TARGET},
    {"udp_recvmsg", "udp_recvmsg", "socket_pid_udp_recvmsg", SOCKET_KPROBE, REQUIRED_TARGET},
    {"udp_sendpage", "udp_sendpage", "socket_pid_udp_sendpage", SOCKET_KPROBE, OPTIONAL_TARGET},
    {"udpv6_recvmsg", "udpv6_recvmsg", "socket_pid_udp_recvmsg", SOCKET_KPROBE, IPV6_TARGET},
    {"inet_sendmsg", "inet_sendmsg", "socket_pid_inet_sendmsg", SOCKET_KPROBE, REQUIRED_TARGET},
    {"inet6_sendmsg", "inet6_sendmsg", "socket_pid_inet_sendmsg", SOCKET_KPROBE, IPV6_TARGET},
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

static int socket_length_tracepoint(const struct btf *btf, const char *name)
{
    // The kernel emits this typedef alongside the raw tracepoint map.
    int id = btf__find_by_name_kind(btf, name, BTF_KIND_TYPEDEF);
    if (id < 0)
        return id;

    const struct btf_type *ptr = btf__type_by_id(btf, btf__resolve_type(btf, id));
    if (!ptr || !btf_is_ptr(ptr))
        return -EINVAL;

    const struct btf_type *proto = btf__type_by_id(btf, ptr->type);
    if (!proto || !btf_is_func_proto(proto) || btf_vlen(proto) != 4)
        return -EINVAL;

    // BTF includes the callback's leading private-data pointer, which is not
    // passed to the raw BPF program. Expect (struct sock *, int, int) after it.
    const struct btf_param *params = btf_params(proto);
    ptr = btf__type_by_id(btf, btf__resolve_type(btf, params[1].type));
    if (!ptr || !btf_is_ptr(ptr))
        return -EINVAL;

    const struct btf_type *sock = btf__type_by_id(btf, btf__resolve_type(btf, ptr->type));
    if (!sock || !btf_is_struct(sock))
        return -EINVAL;
    const char *sock_name = btf__name_by_offset(btf, sock->name_off);
    if (!sock_name || strcmp(sock_name, "sock"))
        return -EINVAL;

    for (unsigned int i = 2; i < 4; i++) {
        const struct btf_type *arg = btf__type_by_id(btf, btf__resolve_type(btf, params[i].type));
        if (!arg || !btf_is_int(arg) || arg->size != sizeof(int) || !(btf_int_encoding(arg) & BTF_INT_SIGNED))
            return -EINVAL;
    }
    return 0;
}

static int socket_pid_tracepoints(const char **operation, const char **target)
{
    *operation = "resolve required socket PID completion hooks in kernel BTF";
    struct btf *btf = btf__load_vmlinux_btf();
    int status = libbpf_get_error(btf);
    if (status)
        return status;

    *operation = "resolve required socket PID completion tracepoint";
    *target = "sock_recv_length";
    status = socket_length_tracepoint(btf, "btf_trace_sock_recv_length");
    if (status)
        goto done;

    *target = "sock_send_length";
    status = socket_length_tracepoint(btf, "btf_trace_sock_send_length");
    if (status)
        goto done;

    // KCM can call kernel_sendpage on its TCP transport without emitting a
    // TCP completion event. Modern kernels send that payload through sock_sendmsg.
    *target = NULL;
    int sendpage_id = btf__find_by_name_kind(btf, "kernel_sendpage", BTF_KIND_FUNC);
    if (sendpage_id >= 0) {
        *operation = "legacy kernel_sendpage bypasses TCP completion tracking (use collect_pids: false)";
        status = -EOPNOTSUPP;
    } else if (sendpage_id != -ENOENT) {
        *operation = "check socket PID completion support in kernel BTF";
        *target = "kernel_sendpage";
        status = sendpage_id;
    }

done:
    btf__free(btf);
    return status;
}

static int socket_zerocopy_map(struct bpf_object *object, bool enabled, const char **operation, const char **target)
{
    *operation = enabled ? "validate socket PID zero-copy state map" : "exclude unused socket zero-copy state map";
    *target = "socket_zerocopy";
    struct bpf_map *map = bpf_object__find_map_by_name(object, *target);
    if (!map)
        return -ENOENT;

    if (!enabled)
        return bpf_map__set_autocreate(map, false);

    if (bpf_map__type(map) != BPF_MAP_TYPE_TASK_STORAGE || bpf_map__key_size(map) != sizeof(int) ||
        bpf_map__value_size(map) != 2 * sizeof(uint64_t) || bpf_map__max_entries(map) ||
        bpf_map__map_flags(map) != BPF_F_NO_PREALLOC)
        return -EINVAL;
    return 0;
}

static int socket_select_programs(struct nd_socket_reader *reader, bool collect_pids,
                                  const char **operation, const char **target)
{
    struct bpf_program *program;
    *operation = "disable embedded probe";
    *target = NULL;
    bpf_object__for_each_program(program, reader->object) {
        int status = bpf_program__set_autoload(program, false);
        if (status)
            return status;
    }

    for (size_t i = 0; i < SOCKET_PROBE_COUNT; i++) {
        const char *name = collect_pids ? socket_probes[i].pid_program : socket_probes[i].host_program;
        if (!name)
            continue;

        *operation = "select embedded probe";
        *target = name;
        program = bpf_object__find_program_by_name(reader->object, name);
        if (!program)
            return -ENOENT;

        int status = bpf_program__set_autoload(program, true);
        if (status)
            return status;

        const enum socket_attachment attachment = socket_probes[i].attachment;
        if (attachment == SOCKET_FENTRY || attachment == SOCKET_FEXIT) {
            *operation = attachment == SOCKET_FENTRY ? "resolve required socket PID fentry target" :
                                                       "resolve required socket PID fexit target";
            *target = socket_probes[i].symbol;
            status = bpf_program__set_attach_target(program, 0, *target);
            if (status)
                return status;
        }
        reader->programs[i] = program;
    }

    *target = NULL;
    return 0;
}

static struct bpf_link *socket_attach_program(struct bpf_program *program, enum socket_attachment attachment,
                                              const char *name, const char **operation)
{
    switch (attachment) {
        case SOCKET_KPROBE:
            *operation = "attach kprobe";
            return bpf_program__attach_kprobe(program, false, name);
        case SOCKET_KRETPROBE:
            *operation = "attach kretprobe";
            return bpf_program__attach_kprobe(program, true, name);
        case SOCKET_RAW_TRACEPOINT:
            *operation = "attach required socket PID completion tracepoint";
            return bpf_program__attach_raw_tracepoint(program, name);
        case SOCKET_FENTRY:
            *operation = "attach required socket PID fentry";
            return bpf_program__attach_trace(program);
        case SOCKET_FEXIT:
            *operation = "attach required socket PID fexit";
            return bpf_program__attach_trace(program);
    }

    *operation = "attach socket probe";
    errno = EINVAL;
    return NULL;
}

static int socket_attach(struct nd_socket_reader *reader, bool ipv6_only, const char **operation, const char **target)
{
    bool missing_ipv6 = false;
    int first_error = 0;
    for (size_t i = 0; i < SOCKET_PROBE_COUNT; i++) {
        const enum socket_target scope = socket_probes[i].target;
        struct bpf_program *program = reader->programs[i];
        if (!program || reader->links[i] || (ipv6_only && scope != IPV6_TARGET))
            continue;

        const char *name = socket_probes[i].symbol;
        const char *attempt;
        struct bpf_link *link = socket_attach_program(program, socket_probes[i].attachment, name, &attempt);
        int status = libbpf_get_error(link);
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
            *operation = attempt;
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

    if (collect_pids) {
        status = socket_pid_tracepoints(operation, target);
        if (status)
            goto fail;
    }

    status = socket_zerocopy_map(object, collect_pids, operation, target);
    if (status)
        goto fail;

    status = socket_select_programs(reader, collect_pids, operation, target);
    if (status)
        goto fail;

    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    *operation = collect_pids ? "load required socket PID completion hooks (socket length tracepoints and BTF fentry/fexit)" :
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

// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include "netdata_socket.elf.h"

#include "../bpf_object.h"
#include "../percpu_array.h"
#include "reader_libbpf.h"

// Probe programs in the embedded object use the kernel symbol as their name.
static const struct {
    const char *name;
    bool retprobe;
    bool optional;
} socket_probes[] = {
    {"inet_csk_accept", true, false},
    {"tcp_cleanup_rbuf", false, false},
    {"tcp_sendmsg", false, false},
    {"tcp_close", false, false},
    {"tcp_retransmit_skb", false, false},
    {"tcp_v4_connect", false, false},
    {"tcp_v6_connect", false, true},
    {"udp_recvmsg", false, false},
    {"udpv6_recvmsg", false, true},
    {"inet_sendmsg", false, false},
    {"inet6_sendmsg", false, true},
};

#define SOCKET_PROBE_COUNT (sizeof(socket_probes) / sizeof(*socket_probes))

struct nd_socket_reader {
    struct bpf_object *object;
    struct bpf_map *global;
    struct nd_percpu_u64_array scratch;
    struct bpf_link *links[SOCKET_PROBE_COUNT];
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

int nd_socket_open(struct nd_socket_reader **out, const char **operation, const char **target)
{
    *out = NULL;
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

    status = nd_percpu_u64_array_init(&reader->scratch, operation);
    if (status)
        goto fail;

    *operation = "load socket host probes (requires kernel BTF for struct sock.sk_protocol)";
    status = bpf_object__load(object);
    if (status)
        goto fail;

    for (size_t i = 0; i < SOCKET_PROBE_COUNT; i++) {
        const char *name = socket_probes[i].name;
        *target = name;
        *operation = "find embedded probe";
        struct bpf_program *program = bpf_object__find_program_by_name(object, name);
        if (!program) {
            status = -ENOENT;
            goto fail;
        }

        const bool retprobe = socket_probes[i].retprobe;
        *operation = retprobe ? "attach kretprobe" : "attach kprobe";
        struct bpf_link *link = bpf_program__attach_kprobe(program, retprobe, name);
        status = libbpf_get_error(link);
        // Kernels without IPv6 lack IPv6-only symbols. Surface other errors.
        if (status == -ENOENT && socket_probes[i].optional)
            continue;
        if (status)
            goto fail;
        reader->links[i] = link;
    }

    *out = reader;
    return 0;

fail:
    nd_socket_close(reader);
    return status;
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

// SPDX-License-Identifier: GPL-3.0-or-later

#include "../cgroup-internals.h"
#include "../cgroup_ebpfgo_shared_memory.h"

static pid_t sender = 42;
static struct cgroup group = {.enabled = true, .ebpf_pids = &sender, .ebpf_pids_count = 1};
struct cgroup *cgroup_root = &group;
int cgroup_update_every = 1;

static struct ebpf_pid_stat row = {
    .pid = 42,
    .socket = {
        .bytes_sent = 1048576, .bytes_received = 8192,
        .call_tcp_sent = 11, .call_tcp_received = 23,
        .call_udp_sent = 31, .call_udp_received = 47,
        .call_tcp_v4_connection = 60, .call_tcp_v6_connection = 37, .socket_update_every_s = 6,
    }
};
static usec_t snapshot_age;

const struct ebpf_pid_stat *cgroup_ebpfgo_shared_memory_lookup(pid_t pid)
{
    return pid == (pid_t)row.pid ? &row : NULL;
}

usec_t cgroup_ebpfgo_shared_memory_age_usec(void)
{
    return snapshot_age;
}

static int check_socket_interval(usec_t age, bool active)
{
    snapshot_age = age;
    cgroup_ebpfgo_socket_update_locked();
    const struct {
        const char *name;
        uint64_t observed;
        uint64_t published;
    } counters[] = {
        { "bytes sent", group.net.bytes_sent, row.socket.bytes_sent },
        { "bytes received", group.net.bytes_received, row.socket.bytes_received },
        { "IPv4 connects", group.net.call_tcp_v4_connection, row.socket.call_tcp_v4_connection },
        { "IPv6 connects", group.net.call_tcp_v6_connection, row.socket.call_tcp_v6_connection },
        { "TCP send", group.net.call_tcp_sent, row.socket.call_tcp_sent },
        { "TCP receive", group.net.call_tcp_received, row.socket.call_tcp_received },
        { "UDP send", group.net.call_udp_sent, row.socket.call_udp_sent },
        { "UDP receive", group.net.call_udp_received, row.socket.call_udp_received },
    };

    int failures = 0;
    for (size_t i = 0; i < sizeof(counters) / sizeof(counters[0]); ++i) {
        uint64_t expected = active ? counters[i].published : 0;
        if (counters[i].observed != expected) {
            fprintf(stderr, "socket snapshot age %" PRIu64 " usec: %s %" PRIu64 ", expected %" PRIu64 "\n",
                    age, counters[i].name, counters[i].observed, expected);
            ++failures;
        }
    }
    return failures;
}

int main(void)
{
    int failures = 0;
    for (unsigned int poll = 0; poll < 12; ++poll)
        failures += check_socket_interval(poll * USEC_PER_SEC, poll < 6);

    // A fresh publication may carry exactly the same traffic as its predecessor.
    failures += check_socket_interval(0, true);
    failures += check_socket_interval(6 * USEC_PER_SEC - 1, true);
    failures += check_socket_interval(6 * USEC_PER_SEC, false);

    // Joining after expiry cannot restart the publication's interval.
    group.ebpf_pids_count = 0;
    failures += check_socket_interval(7 * USEC_PER_SEC, false);
    group.ebpf_pids_count = 1;
    failures += check_socket_interval(8 * USEC_PER_SEC, false);

    // A missing producer interval uses the existing chart cadence fallback.
    row.socket.socket_update_every_s = 0;
    cgroup_update_every = 2;
    failures += check_socket_interval(2 * USEC_PER_SEC - 1, true);
    failures += check_socket_interval(2 * USEC_PER_SEC, false);
    return failures ? 1 : 0;
}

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
    uint64_t sent = active ? row.socket.bytes_sent : 0;
    uint64_t received = active ? row.socket.bytes_received : 0;
    uint64_t connects_v4 = active ? row.socket.call_tcp_v4_connection : 0;
    uint64_t connects_v6 = active ? row.socket.call_tcp_v6_connection : 0;
    if (group.net.call_tcp_v4_connection != connects_v4 || group.net.call_tcp_v6_connection != connects_v6) {
        fprintf(stderr, "socket snapshot age %" PRIu64 " usec: IPv4 connects %" PRIu64 ", IPv6 connects %" PRIu64
                        ", expected %" PRIu64 "/%" PRIu64 "\n",
                age, group.net.call_tcp_v4_connection, group.net.call_tcp_v6_connection, connects_v4, connects_v6);
        return 1;
    }

    if (group.net.bytes_sent == sent && group.net.bytes_received == received)
        return 0;

    fprintf(stderr, "socket snapshot age %" PRIu64 " usec: sent %" PRIu64 ", received %" PRIu64
                    ", expected %" PRIu64 "/%" PRIu64 "\n",
            age, group.net.bytes_sent, group.net.bytes_received, sent, received);
    return 1;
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

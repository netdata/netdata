// SPDX-License-Identifier: GPL-3.0-or-later

#include "../cgroup-internals.h"
#include "../cgroup_ebpfgo_shared_memory.h"

#include <fcntl.h>
#include <sys/mman.h>

static pid_t sender = 42;
static struct cgroup group = {.enabled = true, .ebpf_pids = &sender, .ebpf_pids_count = 1};
struct cgroup *cgroup_root = &group;
int cgroup_update_every = 1;

static char fixture_name[64];
static int fixture_fd;
static usec_t clock_ut;

static struct {
    struct ebpfgo_shm_header header;
    struct ebpf_pid_stat row;
} fixture = {
    .header = {
        .flags = EBPFGO_SHM_FLAG_SOCKET,
        .update_every_s = 6,
        .last_publish_ut = USEC_PER_SEC,
        .live_count = 1,
    },
    .row = {
        .pid = 42,
        .socket = {
            .bytes_sent = 1048576,
            .bytes_received = 8192,
            .retransmit = 3,
            .call_close = 2,
            .call_tcp_v4_connection = 60,
            .call_tcp_v6_connection = 37,
            .call_tcp_sent = 11,
            .call_tcp_received = 23,
            .call_udp_sent = 31,
            .call_udp_received = 47,
            .socket_update_every_s = 6,
        }
    }
};

bool __real_netdata_ebpfgo_shared_pid_memory_refresh(
    netdata_ebpfgo_shared_pid_memory_t *ctx, const char *shm_name, const char *sem_name);

bool __wrap_netdata_ebpfgo_shared_pid_memory_refresh(
    netdata_ebpfgo_shared_pid_memory_t *ctx, const char *shm_name __maybe_unused, const char *sem_name __maybe_unused)
{
    return __real_netdata_ebpfgo_shared_pid_memory_refresh(ctx, fixture_name, fixture_name);
}

usec_t __wrap_now_monotonic_high_precision_usec(void)
{
    return clock_ut;
}

static int check_socket_interval(usec_t age, usec_t delay, bool active)
{
    if (pwrite(fixture_fd, &fixture, sizeof(fixture), 0) != sizeof(fixture)) {
        perror("write socket PID snapshot");
        return 1;
    }

    clock_ut = fixture.header.last_publish_ut + age;
    if (!cgroup_ebpfgo_shared_memory_refresh()) {
        fprintf(stderr, "socket snapshot refresh failed at age %" PRIu64 " usec\n", age);
        return 1;
    }

    clock_ut += delay;
    cgroup_ebpfgo_socket_update_locked();

    const struct ebpf_socket_publish_apps *s = &fixture.row.socket;
    const struct {
        const char *name;
        uint64_t observed;
        uint64_t published;
    } counters[] = {
        { "bytes sent", group.net.bytes_sent, s->bytes_sent },
        { "bytes received", group.net.bytes_received, s->bytes_received },
        { "retransmit", group.net.retransmit, s->retransmit },
        { "TCP close", group.net.call_close, s->call_close },
        { "TCP send", group.net.call_tcp_sent, s->call_tcp_sent },
        { "TCP receive", group.net.call_tcp_received, s->call_tcp_received },
        { "UDP send", group.net.call_udp_sent, s->call_udp_sent },
        { "UDP receive", group.net.call_udp_received, s->call_udp_received },
        { "IPv6 connects", group.net.call_tcp_v6_connection, s->call_tcp_v6_connection },
        { "IPv4 connects", group.net.call_tcp_v4_connection, s->call_tcp_v4_connection },
    };

    int failures = 0;
    for (size_t i = 0; i < sizeof(counters) / sizeof(counters[0]); ++i) {
        uint64_t expected = active ? counters[i].published : 0;
        if (counters[i].observed != expected) {
            fprintf(stderr, "socket snapshot age %" PRIu64 " usec, aggregation delay %" PRIu64
                            " usec: %s %" PRIu64 ", expected %" PRIu64 "\n",
                    age, delay, counters[i].name, counters[i].observed, expected);
            ++failures;
        }
    }
    return failures;
}

int main(void)
{
    snprintf(fixture_name, sizeof(fixture_name), "/netdata-socket-test-%ld", (long)getpid());
    fixture_fd = shm_open(fixture_name, O_RDWR | O_CREAT | O_EXCL, 0600);
    if (fixture_fd == -1) {
        perror("create test shared memory");
        return 1;
    }

    sem_t *sem = sem_open(fixture_name, O_CREAT | O_EXCL, 0600, 1);
    if (sem == SEM_FAILED) {
        perror("create test semaphore");
        close(fixture_fd);
        shm_unlink(fixture_name);
        return 1;
    }

    int failures = 0;
    for (unsigned int poll = 0; poll < 12; ++poll)
        failures += check_socket_interval(poll * USEC_PER_SEC, 0, poll < 6);

    // A fresh publication may carry exactly the same traffic as its predecessor.
    fixture.header.last_publish_ut += 12 * USEC_PER_SEC;
    failures += check_socket_interval(0, 0, true);
    // Cgroup work between refresh and aggregation can cross the expiry boundary.
    failures += check_socket_interval(6 * USEC_PER_SEC - 1, 1, true);

    // A semaphore timeout reuses the rows, but their age advances on the new poll.
    if (sem_trywait(sem) == 0) {
        failures += check_socket_interval(6 * USEC_PER_SEC, 0, false);
        sem_post(sem);
    }
    else {
        perror("lock test semaphore");
        ++failures;
    }
    failures += check_socket_interval(6 * USEC_PER_SEC, 0, false);

    // Joining after expiry cannot restart the publication's interval.
    group.ebpf_pids_count = 0;
    failures += check_socket_interval(7 * USEC_PER_SEC, 0, false);
    group.ebpf_pids_count = 1;
    failures += check_socket_interval(8 * USEC_PER_SEC, 0, false);

    // A missing producer interval uses the existing chart cadence fallback.
    fixture.header.last_publish_ut += 9 * USEC_PER_SEC;
    fixture.row.socket.socket_update_every_s = 0;
    cgroup_update_every = 2;
    failures += check_socket_interval(2 * USEC_PER_SEC - 1, 0, true);
    failures += check_socket_interval(2 * USEC_PER_SEC, 0, false);

    cgroup_ebpfgo_shared_memory_close();
    sem_close(sem);
    sem_unlink(fixture_name);
    close(fixture_fd);
    shm_unlink(fixture_name);
    return failures ? 1 : 0;
}

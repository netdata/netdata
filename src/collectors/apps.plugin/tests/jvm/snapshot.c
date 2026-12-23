// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "../../jvm/snapshot.h"
#include "perfdata_fixture.h"

#include <dirent.h>
#include <fcntl.h>
#include <poll.h>
#include <pthread.h>
#include <stdatomic.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/wait.h>
#include <unistd.h>

#define CHECK(test) do { if (!(test)) { fprintf(stderr, "%s:%d: %s\n", __FILE__, __LINE__, #test); abort(); } } while (0)

static const JVM_OWNER a = {41, 101, 1000}, b = {42, 102, 1000}, replacement = {41, 103, 1000};
enum { PRODUCER = 7, INTERVAL = 1000000, TTL = 1500000 };

static JVM_TIME at(uint64_t us) {
    return (JVM_TIME){us, us + 10000000000ULL};
}

static JVM_CACHE *start(size_t limit) {
    JVM_CACHE *cache = jvm_cache_create(PRODUCER, limit, INTERVAL);
    CHECK(cache && jvm_cache_reader(cache, 1, JVM_READER_ONLINE));
    return cache;
}

static JVM_SCAN inventory(uint64_t revision, uint64_t us, size_t count) {
    return (JVM_SCAN){PRODUCER, revision, us, JVM_SCAN_COMPLETE, count, 0, 0};
}

static JVM_REPLY begin(JVM_CACHE *cache, JVM_OWNER owner, uint64_t us, uint64_t ticks) {
    JVM_REPLY r = {.observed = at(us + 1), .data = {
        .java_major = 21, .policy = JVM_GC_G1,
        .live_threads = {JVM_SIGNAL_PRESENT, 7}, .loaded_classes = {JVM_SIGNAL_PRESENT, 4000},
        .heap_used_bytes = {JVM_SIGNAL_PRESENT, owner.start_ticks},
        .young_collections = {JVM_SIGNAL_PRESENT, 0}, .full_collections = {JVM_SIGNAL_MISSING, 0},
        .g1_concurrent_phases = {JVM_SIGNAL_INVALID, 0}, .ticks = {JVM_SIGNAL_PRESENT, ticks},
    }};
    CHECK(jvm_cache_begin(cache, owner, at(us), &r.job));
    return r;
}

static void test_role_continuity(void) {
    JVM_CACHE *c = start(1);
    JVM_ROLE role = {.scope = JVM_DOCKER, .key = "container", .primary = true};
    CHECK(jvm_cache_scan(c, inventory(1, 1, 1), &a, &role));
    JVM_REPLY first = begin(c, a, 2, 100);
    memcpy(role.container, "display-name", sizeof("display-name"));
    CHECK(jvm_cache_scan(c, inventory(2, 3, 1), &a, &role));
    CHECK(jvm_cache_finish(c, &first, at(4)) && jvm_cache_current(c, &first, 4));

    JVM_REPLY pending = begin(c, a, 5, 101);
    role.primary = false;
    CHECK(jvm_cache_scan(c, inventory(3, 6, 1), &a, &role));
    role.primary = true;
    CHECK(jvm_cache_scan(c, inventory(4, 7, 1), &a, &role));
    CHECK(!jvm_cache_current(c, &first, 8) && !jvm_cache_finish(c, &pending, at(8)));
    JVM_REPLY fresh = begin(c, a, 9, 102);
    CHECK(jvm_cache_finish(c, &fresh, at(11)) && jvm_cache_current(c, &fresh, 11));
    jvm_cache_destroy(c);
}

static void test_inventory(void) {
    CHECK(!jvm_cache_create(0, 1, INTERVAL) && !jvm_cache_create(PRODUCER, 0, INTERVAL));
    CHECK(!jvm_cache_create(PRODUCER, JVM_CACHE_MAX + 1, INTERVAL));
    JVM_CACHE *c = start(2);
    JVM_VIEW v;
    jvm_cache_view(c, 1, &v);
    CHECK(v.scan.state == JVM_SCAN_NONE && !v.count);
    CHECK(jvm_cache_scan(c, inventory(1, 1, 2), (JVM_OWNER[]){a, b}, NULL));
    JVM_REPLY first = begin(c, a, 2, 520), other = begin(c, b, 2, 99);
    JVM_JOB unused;
    CHECK(!jvm_cache_begin(c, a, at(3), &unused));
    CHECK(!jvm_cache_scan(c, inventory(1, 3, 0), NULL, NULL));
    CHECK(!jvm_cache_scan(c, inventory(2, 3, 2), (JVM_OWNER[]){a, replacement}, NULL));
    CHECK(!jvm_cache_scan(c, inventory(2, 3, JVM_CACHE_MAX + 1), &a, NULL));
    CHECK(!jvm_cache_scan(c, inventory(2, 3, 1), &(JVM_OWNER){1, 1, 0}, NULL));
    JVM_SCAN scan = inventory(2, 3, 2);
    scan.producer--;
    CHECK(!jvm_cache_scan(c, scan, (JVM_OWNER[]){a, b}, NULL));
    scan.producer++;
    scan.state = (JVM_SCAN_STATE)100;
    CHECK(!jvm_cache_scan(c, scan, (JVM_OWNER[]){a, b}, NULL));
    scan.state = JVM_SCAN_PARTIAL;
    CHECK(jvm_cache_scan(c, scan, (JVM_OWNER[]){replacement, b}, NULL));
    CHECK(!jvm_cache_finish(c, &first, at(4)) && jvm_cache_finish(c, &other, at(4)));
    CHECK(!jvm_cache_begin(c, a, at(5), &unused) && !jvm_cache_begin(c, replacement, at(5), &unused));
    jvm_cache_view(c, 5, &v);
    CHECK(v.count == 2 && v.conflicts == 1 && !v.capacity_loss && !v.rows[0].confirmed);
    CHECK(v.rows[0].owner.start_ticks == a.start_ticks && !v.rows[0].sequence && v.rows[1].eligible);
    CHECK(v.rows[1].sample.job.scan == 1 && v.scan.revision == 2);

    scan = inventory(3, 6, 1);
    scan.omitted = 4;
    CHECK(jvm_cache_scan(c, scan, &a, NULL));
    jvm_cache_view(c, 6, &v);
    CHECK(!v.membership_complete && v.scan.state == JVM_SCAN_PARTIAL && v.scan.omitted == 4 && v.count == 2);
    CHECK(!v.rows[1].eligible && v.rows[1].sequence && v.rows[0].confirmed);
    CHECK(v.rows[1].attempt == JVM_ACCEPTED && v.rows[0].attempt == JVM_CANCELLED);
    first = begin(c, a, 7, 520);
    CHECK(jvm_cache_finish(c, &first, at(9)));
    scan = inventory(4, 10, 0);
    scan.state = JVM_SCAN_FAILED;
    CHECK(jvm_cache_scan(c, scan, NULL, NULL));
    jvm_cache_view(c, 10, &v);
    CHECK(v.count == 2 && !v.rows[0].eligible && !v.rows[1].eligible && v.scan.state == JVM_SCAN_FAILED);
    CHECK(!jvm_cache_current(c, &first, 10));
    CHECK(jvm_cache_scan(c, inventory(5, 11, 1), &replacement, NULL));
    jvm_cache_view(c, 11, &v);
    CHECK(v.count == 1 && !v.rows[0].sequence && v.rows[0].attempt == JVM_WAITING);
    JVM_REPLY newer = begin(c, replacement, 12, 1);
    CHECK(!jvm_cache_finish(c, &first, at(14)) && jvm_cache_finish(c, &newer, at(14)));
    CHECK(!jvm_cache_finish(c, &newer, at(15)));
    CHECK(jvm_cache_current(c, &newer, 15) && !jvm_cache_current(c, &first, 15));
    JVM_OWNER third = {43, 107, 1000};
    CHECK(jvm_cache_scan(c, inventory(6, 16, 3), (JVM_OWNER[]){b, replacement, third}, NULL));
    jvm_cache_view(c, 16, &v);
    CHECK(v.count == 2 && v.capacity_loss == 1 && !v.conflicts && !v.scan.omitted);
    CHECK(jvm_cache_current(c, &newer, 16));
    CHECK(jvm_cache_scan(c, inventory(7, 17, 1), &third, NULL));
    CHECK(jvm_cache_begin(c, third, at(18), &unused));
    CHECK(jvm_cache_scan(c, inventory(8, 19, 0), NULL, NULL));
    jvm_cache_view(c, 19, &v);
    CHECK(!v.count && v.scan.state == JVM_SCAN_COMPLETE && v.membership_complete && !v.capacity_loss);
    CHECK(!jvm_cache_fail(c, &unused, JVM_CANCELLED));
    jvm_cache_destroy(c);
}

static void test_attempts(void) {
    JVM_CACHE *c = start(2);
    JVM_VIEW v;
    CHECK(jvm_cache_scan(c, inventory(1, 1, 2), (JVM_OWNER[]){a, b}, NULL));
    JVM_REPLY one = begin(c, a, 10, 1), two = begin(c, b, 300000, 2);
    CHECK(jvm_cache_finish(c, &two, at(300005)));
    CHECK(jvm_cache_finish(c, &one, at(400000)));
    jvm_cache_view(c, 400001, &v);
    CHECK(v.rows[0].sequence == 2 && v.rows[1].sequence == 1 && v.rows[0].eligible && v.rows[1].eligible);
    CHECK(v.rows[0].age_us == 399991 && v.rows[1].age_us == 100001);
    CHECK(v.rows[0].sample.observed.wall_us == at(11).wall_us && v.rows[0].received.boot_us == 400000);
    CHECK(jvm_cache_scan(c, inventory(2, INTERVAL, 2), (JVM_OWNER[]){a, b}, NULL));
    CHECK(jvm_cache_current(c, &one, TTL + 10) && !jvm_cache_current(c, &one, TTL + 11));
    jvm_cache_view(c, TTL + 11, &v);
    CHECK(v.rows[0].sample_expired && !v.rows[0].eligible && v.rows[1].eligible);
    jvm_cache_view(c, 4 * INTERVAL, &v);
    CHECK(v.scan_expired && !v.membership_complete && !v.rows[1].eligible && v.rows[1].sample_expired);

    uint64_t t = 5 * INTERVAL;
    CHECK(jvm_cache_scan(c, inventory(3, t, 1), &a, NULL));
    JVM_REPLY delayed = begin(c, a, t, 2);
    CHECK(jvm_cache_scan(c, inventory(4, t + INTERVAL, 1), &a, NULL));
    t += TTL + 1;
    CHECK(!jvm_cache_finish(c, &delayed, at(t)));
    jvm_cache_view(c, t, &v);
    CHECK(v.rows[0].attempt == JVM_EXPIRED && v.rows[0].sequence == 2);
    JVM_REPLY lost = begin(c, a, t, 3);
    t += TTL + 1;
    CHECK(jvm_cache_scan(c, inventory(5, t, 1), &a, NULL));
    jvm_cache_view(c, t, &v);
    CHECK(v.rows[0].attempt == JVM_EXPIRED && !v.rows[0].pending);
    JVM_REPLY retry = begin(c, a, t, 4);
    CHECK(!jvm_cache_finish(c, &lost, at(t + 2)));
    CHECK(!jvm_cache_fail(c, &lost.job, JVM_CANCELLED));
    CHECK(!jvm_cache_fail(c, &retry.job, JVM_ACCEPTED));
    CHECK(jvm_cache_fail(c, &retry.job, JVM_DENIED));
    CHECK(!jvm_cache_finish(c, &retry, at(t + 3)));
    jvm_cache_view(c, t + 3, &v);
    CHECK(!v.rows[0].eligible && v.rows[0].attempt == JVM_DENIED && v.rows[0].sequence == 2);

    JVM_REPLY r = begin(c, a, t + 4, 5);
    r.data = (JVM_PERFDATA){0};
    r.status = JVM_PERFDATA_CHANGED;
    CHECK(!jvm_cache_finish(c, &r, at(t + 6)));
    jvm_cache_view(c, t + 6, &v);
    CHECK(v.rows[0].attempt == JVM_DECODE_FAILED && v.rows[0].failure == JVM_PERFDATA_CHANGED);
    r = begin(c, a, t + 7, 5);
    CHECK(!jvm_cache_reader(c, 2, JVM_READER_LOST));
    CHECK(jvm_cache_reader(c, 1, JVM_READER_LOST));
    jvm_cache_view(c, t + 7, &v);
    CHECK(!v.rows[0].pending && v.rows[0].attempt == JVM_CANCELLED && v.rows[0].failure == JVM_PERFDATA_OK);
    CHECK(!jvm_cache_reader(c, 1, JVM_READER_ONLINE));
    CHECK(jvm_cache_reader(c, 2, JVM_READER_ONLINE));
    JVM_REPLY next = begin(c, a, t + 8, 6);
    CHECK(!jvm_cache_finish(c, &r, at(t + 10)));
    JVM_REPLY old = next;
    old.job.producer--;
    CHECK(!jvm_cache_finish(c, &old, at(t + 10)));
    old = next;
    old.job.owner.uid++;
    CHECK(!jvm_cache_finish(c, &old, at(t + 10)));
    CHECK(jvm_cache_finish(c, &next, at(t + 10)));
    CHECK(jvm_cache_reader(c, 2, JVM_READER_INCOMPATIBLE));
    jvm_cache_view(c, t + 11, &v);
    CHECK(v.reader_state == JVM_READER_INCOMPATIBLE && !v.rows[0].eligible);
    CHECK(v.rows[0].attempt == JVM_ACCEPTED && v.rows[0].sample_invalidated);
    CHECK(jvm_cache_reader(c, 3, JVM_READER_ONLINE));
    CHECK(!jvm_cache_current(c, &next, t + 12));
    next = begin(c, a, t + 13, 7);
    jvm_cache_shutdown(c);
    CHECK(!jvm_cache_reader(c, 4, JVM_READER_ONLINE) && !jvm_cache_finish(c, &next, at(t + 15)));
    CHECK(!jvm_cache_scan(c, inventory(6, t + 15, 0), NULL, NULL));
    jvm_cache_view(c, t + 15, &v);
    CHECK(v.reader_state == JVM_READER_STOPPED && !v.rows[0].pending && !v.rows[0].eligible);
    jvm_cache_destroy(c);
}


static void test_admission(void) {
    JVM_CACHE *c = start(1);
    JVM_VIEW v;
    CHECK(jvm_cache_scan(c, inventory(1, 1, 2), (JVM_OWNER[]){a, b}, NULL));
    JVM_REPLY old = begin(c, a, 2, 1);
    JVM_SCAN partial = inventory(2, 3, 1);
    partial.state = JVM_SCAN_PARTIAL;
    CHECK(jvm_cache_scan(c, partial, &b, NULL));
    jvm_cache_view(c, 4, &v);
    CHECK(v.count == 1 && v.capacity_loss == 1 && !v.rows[0].confirmed && v.rows[0].owner.pid == a.pid);
    CHECK(!jvm_cache_finish(c, &old, at(4)));

    // A complete discovery pass selected b this time. Neither pass establishes a departure.
    CHECK(jvm_cache_scan(c, inventory(3, 5, 2), (JVM_OWNER[]){b, a}, NULL));
    jvm_cache_view(c, 6, &v);
    CHECK(!v.membership_complete && v.count == 1 && v.capacity_loss == 1 && v.rows[0].owner.pid == b.pid);
    JVM_REPLY current = begin(c, b, 7, 2);
    CHECK(jvm_cache_finish(c, &current, at(9)));
    CHECK(!jvm_cache_current(c, &old, 9));
    JVM_SCAN selection = inventory(4, 10, 1);
    selection.deferred = 5;
    CHECK(jvm_cache_scan(c, selection, &a, NULL));
    jvm_cache_view(c, 11, &v);
    CHECK(!v.membership_complete && v.capacity_loss == 5 && v.rows[0].owner.pid == a.pid);
    CHECK(!v.rows[0].sequence && !jvm_cache_current(c, &current, 11));
    selection.revision++;
    selection.omitted = 1;
    CHECK(jvm_cache_scan(c, selection, &b, NULL));
    jvm_cache_view(c, 12, &v);
    CHECK(v.scan.state == JVM_SCAN_PARTIAL && v.scan.omitted == 1 && v.capacity_loss == 6);
    CHECK(v.count == 1 && v.rows[0].owner.pid == a.pid && !v.rows[0].confirmed);
    selection.revision++;
    selection.deferred = SIZE_MAX - 1;
    CHECK(!jvm_cache_scan(c, selection, &a, NULL));
    jvm_cache_destroy(c);
}

static void test_reconfirmation(void) {
    JVM_CACHE *c = start(1);
    JVM_VIEW v;
    CHECK(jvm_cache_scan(c, inventory(1, 1, 1), &a, NULL));
    JVM_REPLY r = begin(c, a, 2, 1);
    CHECK(jvm_cache_finish(c, &r, at(4)));
    JVM_SCAN partial = inventory(2, 5, 0);
    partial.state = JVM_SCAN_PARTIAL;
    CHECK(jvm_cache_scan(c, partial, NULL, NULL));
    CHECK(jvm_cache_scan(c, inventory(3, 6, 1), &a, NULL));
    jvm_cache_view(c, 6, &v);
    CHECK(v.rows[0].confirmed && v.rows[0].attempt == JVM_ACCEPTED && !v.rows[0].eligible);
    CHECK(v.rows[0].sample_invalidated && !jvm_cache_current(c, &r, 6));
    r = begin(c, a, 7, 2);
    CHECK(jvm_cache_finish(c, &r, at(9)));
    jvm_cache_view(c, 9, &v);
    CHECK(!v.rows[0].sample_invalidated && jvm_cache_current(c, &r, 9));
    jvm_cache_destroy(c);
}

static void test_retry_timeout(void) {
    JVM_CACHE *c = start(1);
    JVM_VIEW v;
    CHECK(jvm_cache_scan(c, inventory(1, 1, 1), &a, NULL));
    JVM_REPLY r = begin(c, a, 2, 1);
    r.data = (JVM_PERFDATA){0};
    r.status = JVM_PERFDATA_INCOMPLETE;
    CHECK(!jvm_cache_finish(c, &r, at(4)));
    r = begin(c, a, 5, 2);
    CHECK(jvm_cache_scan(c, inventory(2, INTERVAL, 1), &a, NULL));
    jvm_cache_view(c, TTL + 6, &v);
    CHECK(v.rows[0].attempt == JVM_EXPIRED && v.rows[0].failure == JVM_PERFDATA_OK);
    CHECK(!v.rows[0].pending && !jvm_cache_finish(c, &r, at(TTL + 6)));
    jvm_cache_destroy(c);
}

static void test_progress(void) {
    JVM_CACHE *c = start(1);
    JVM_VIEW v;
    const uint64_t ticks[] = {0, 0, 0, 12, 8, 12, 0, 0, 0};
    const JVM_PROGRESS expected[] = {
        JVM_PROGRESS_UNKNOWN, JVM_PROGRESS_REPEATED, JVM_PROGRESS_STALLED, JVM_PROGRESS_ADVANCED,
        JVM_PROGRESS_ADVANCED, JVM_PROGRESS_STALLED, JVM_PROGRESS_UNKNOWN, JVM_PROGRESS_UNKNOWN, JVM_PROGRESS_UNKNOWN,
    };
    for (size_t i = 0; i < sizeof(ticks) / sizeof(ticks[0]); i++) {
        uint64_t t = i * INTERVAL + 1;
        CHECK(jvm_cache_scan(c, inventory(i + 1, t, 1), &a, NULL));
        JVM_REPLY r = begin(c, a, t, ticks[i]);
        if (i >= 6) {
            r.data.java_major = 25;
            r.data.ticks = (JVM_SIGNAL){0};
        }
        CHECK(jvm_cache_finish(c, &r, at(t + 2)) == (i != 4));
        jvm_cache_view(c, t + 2, &v);
        CHECK(v.rows[0].progress == expected[i]);
        CHECK(v.rows[0].eligible == (i != 4 && expected[i] != JVM_PROGRESS_STALLED));
        if (i == 4)
            CHECK(v.rows[0].attempt == JVM_BAD_RESULT);
    }
    jvm_cache_destroy(c);
}

static void test_rejections(void) {
    JVM_CACHE *c = start(1);
    JVM_VIEW v;
    CHECK(jvm_cache_scan(c, inventory(1, 1, 1), &a, NULL));
    for (int i = 0; i < 15; i++) {
        uint64_t t = 10 + 50000 * i;
        JVM_REPLY r = begin(c, a, t, 10);
        JVM_TIME now = at(t + 45000);
        switch (i) {
            case 0: r.observed = at(t - 1); break;
            case 1: r.observed = at(t + 45001); break;
            case 2: r.observed.wall_us += 40000; break;
            case 3: now.wall_us -= 50000; break;
            case 4: r.data.ticks.state = (JVM_SIGNAL_STATE)17; break;
            case 5: r.data.loaded_classes.value = UINT64_MAX; break;
            case 6: r.data.live_threads.value = 0; break;
            case 7: r.data.java_major = 9; break;
            case 8: r.data.policy = JVM_GC_SERIAL; break;
            case 9: r.data.java_major = 0; break;
            case 10: r.data.policy = JVM_GC_UNKNOWN; break;
            case 11: r.data.full_collections.value = 1; break;
            case 12: r.status = JVM_PERFDATA_MALFORMED; break;
            case 13: r.status = (JVM_PERFDATA_STATUS)99; break;
            case 14: r.data.live_threads.value = INT32_MAX + 1U; break;
            default: abort();
        }
        CHECK(!jvm_cache_finish(c, &r, now));
        jvm_cache_view(c, now.boot_us, &v);
        CHECK(!v.rows[0].eligible && !v.rows[0].sequence && v.rows[0].attempt == JVM_BAD_RESULT);
    }
    JVM_REPLY r = begin(c, a, INTERVAL, 1);
    CHECK(jvm_cache_finish(c, &r, at(INTERVAL + 2)));
    JVM_TIME stepped = at(INTERVAL + 3);
    stepped.wall_us -= INTERVAL;
    CHECK(jvm_cache_begin(c, a, stepped, &r.job));
    r.observed = stepped;
    CHECK(!jvm_cache_finish(c, &r, stepped));
    jvm_cache_destroy(c);
}

static size_t descriptor_count(void) {
    DIR *dir = opendir("/proc/self/fd");
    CHECK(dir);
    size_t count = 0;
    while (readdir(dir))
        count++;
    CHECK(closedir(dir) == 0);
    return count;
}

static void inject(int socket, void *bytes, size_t length, int fd, size_t count) {
    union {
        struct cmsghdr align;
        char data[CMSG_SPACE(8 * sizeof(int))];
    } control = {0};
    struct iovec vec = {.iov_base = bytes, .iov_len = length};
    struct msghdr msg = {.msg_iov = &vec, .msg_iovlen = 1};
    if (count) {
        CHECK(count <= 8);
        msg.msg_control = control.data;
        msg.msg_controllen = CMSG_SPACE(count * sizeof(int));
        struct cmsghdr *c = CMSG_FIRSTHDR(&msg);
        c->cmsg_level = SOL_SOCKET;
        c->cmsg_type = SCM_RIGHTS;
        c->cmsg_len = CMSG_LEN(count * sizeof(int));
        for (size_t i = 0; i < count; i++)
            memcpy(CMSG_DATA(c) + i * sizeof(fd), &fd, sizeof(fd));
    }
    CHECK(sendmsg(socket, &msg, MSG_NOSIGNAL) == (ssize_t)length);
}

static void test_packets(int fd, int writable, JVM_OWNER owner) {
    int pair[2], received;
    CHECK(jvm_channel_open(pair));
    size_t before = descriptor_count();
    JVM_CACHE *c = start(1);
    CHECK(jvm_cache_scan(c, inventory(1, 1, 1), &owner, NULL));
    JVM_REPLY r = begin(c, owner, 1, 2), reply;
    JVM_JOB job;
    size_t size;
    CHECK(jvm_receive_job(pair[1], &job, &received, &size) == JVM_IO_AGAIN && received == -1);
    CHECK(jvm_send_job(pair[0], &r.job, writable) == JVM_IO_INVALID);
    CHECK(jvm_send_job(pair[0], &r.job, pair[0]) == JVM_IO_INVALID);
    job = r.job;
    job.owner.uid++;
    CHECK(jvm_send_job(pair[0], &job, fd) == JVM_IO_INVALID);
    uint64_t frame[32] = {0};
    CHECK(jvm_send_job(pair[0], &r.job, fd) == JVM_IO_OK);
    ssize_t request = recv(pair[1], frame, sizeof(frame), 0);
    CHECK(request == 11 * 8);
    for (size_t rights = 0; rights <= 8; rights++) {
        if (rights == 1)
            continue;
        inject(pair[0], frame, request, fd, rights);
        CHECK(jvm_receive_job(pair[1], &job, &received, &size) == JVM_IO_INVALID && received == -1);
        CHECK(descriptor_count() == before);
    }
    inject(pair[0], frame, request, writable, 1);
    CHECK(jvm_receive_job(pair[1], &job, &received, &size) == JVM_IO_INVALID && received == -1);
    inject(pair[0], frame, request - 1, fd, 1);
    CHECK(jvm_receive_job(pair[1], &job, &received, &size) == JVM_IO_INVALID && received == -1);
    frame[1]++;
    inject(pair[0], frame, request, fd, 1);
    CHECK(jvm_receive_job(pair[1], &job, &received, &size) == JVM_IO_INCOMPATIBLE && received == -1);
    inject(pair[0], frame, 0, fd, 1);
    CHECK(jvm_receive_job(pair[1], &job, &received, &size) == JVM_IO_LOST && received == -1);
    CHECK(descriptor_count() == before);

    CHECK(jvm_send_reply(pair[1], &r) == JVM_IO_OK);
    ssize_t length = recv(pair[0], frame, sizeof(frame), 0);
    CHECK(length == 30 * 8);
    for (size_t i = 1; i <= 8; i++) {
        inject(pair[1], frame, length, fd, i);
        CHECK(jvm_receive_reply(pair[0], &r.job, &reply) == JVM_IO_INVALID);
        CHECK(descriptor_count() == before);
    }
    for (size_t len = 1; len <= (size_t)length + 1; len++) {
        if (len == (size_t)length)
            continue;
        inject(pair[1], frame, len, -1, 0);
        CHECK(jvm_receive_reply(pair[0], &r.job, &reply) == JVM_IO_INVALID);
    }
    // Corrupt every header word, status, version selector, policy and signal state before narrowing.
    for (size_t i = 0; i < 30; i++) {
        if (i == 11 || i == 12 || (i > 15 && i % 2))
            continue;
        frame[i] ^= UINT64_C(1) << 40;
        inject(pair[1], frame, length, -1, 0);
        CHECK(jvm_receive_reply(pair[0], &r.job, &reply) == (i == 1 ? JVM_IO_INCOMPATIBLE : JVM_IO_INVALID));
        frame[i] ^= UINT64_C(1) << 40;
    }
    inject(pair[1], frame, length, -1, 0);
    CHECK(jvm_receive_reply(pair[0], &r.job, &reply) == JVM_IO_OK);
    CHECK(jvm_cache_finish(c, &reply, at(3)));
    CHECK(reply.data.heap_used_bytes.value == owner.start_ticks && reply.data.full_collections.state == JVM_SIGNAL_MISSING);
    CHECK(reply.data.young_collections.state == JVM_SIGNAL_PRESENT && !reply.data.young_collections.value);
    CHECK(reply.data.g1_concurrent_phases.state == JVM_SIGNAL_INVALID);

    size_t sent = 0;
    JVM_IO result;
    while ((result = jvm_send_reply(pair[1], &r)) == JVM_IO_OK)
        CHECK(++sent < 100000);
    CHECK(sent && result == JVM_IO_AGAIN);
    CHECK(close(pair[0]) == 0 && jvm_send_reply(pair[1], &r) == JVM_IO_LOST);
    CHECK(close(pair[1]) == 0);
    jvm_cache_destroy(c);
}

static void wait_input(int socket) {
    struct pollfd p = {.fd = socket, .events = POLLIN};
    CHECK(poll(&p, 1, 5000) == 1 && (p.revents & POLLIN));
}

static void decode_one(int socket) {
    int fd;
    JVM_REPLY reply = {0};
    wait_input(socket);
    size_t size;
    CHECK(jvm_receive_job(socket, &reply.job, &fd, &size) == JVM_IO_OK && size == FIXTURE_BYTES);
    CHECK((fcntl(fd, F_GETFD) & FD_CLOEXEC) && (fcntl(fd, F_GETFL) & O_ACCMODE) == O_RDONLY);
    uint8_t bytes[JVM_PERFDATA_MAX_BYTES];
    JVM_PERFDATA_HEADER check;
    CHECK(jvm_time_now(&reply.observed));
    ssize_t n = pread(fd, bytes, sizeof(bytes), 0);
    CHECK(n > 0 && pread(fd, &check, sizeof(check), 0) == sizeof(check));
    CHECK(close(fd) == 0);
    reply.status = jvm_perfdata_decode(bytes, (size_t)n, &check, &reply.data);
    CHECK(jvm_send_reply(socket, &reply) == JVM_IO_OK);
}

static void test_channel(void) {
    size_t before = descriptor_count();
    int pair[2];
    CHECK(jvm_channel_open(pair));
    pid_t pid = fork();
    CHECK(pid >= 0);
    if (!pid) {
        close(pair[0]);
        decode_one(pair[1]);
        close(pair[1]);
        _exit(0);
    }

    CHECK(close(pair[1]) == 0);
    // Create the image after fork so only the checked descriptor crosses.
    char name[] = "/tmp/netdata-jvm-test-XXXXXX";
    int writable = mkstemp(name);
    CHECK(writable >= 0);
    JVM_OWNER owner = a;
    owner.uid = geteuid() ? geteuid() : 65534;
    if (!geteuid())
        CHECK(fchown(writable, owner.uid, (gid_t)-1) == 0);
    CHECK(write_perfdata_fixture(writable));
    int fd = open(name, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
    CHECK(fd >= 0);
    JVM_CACHE *c = start(1);
    JVM_TIME now;
    CHECK(jvm_time_now(&now) && jvm_cache_scan(c, inventory(1, now.boot_us, 1), &owner, NULL));
    JVM_JOB job;
    CHECK(jvm_cache_begin(c, owner, now, &job));
    CHECK(jvm_send_job(pair[0], &job, fd) == JVM_IO_OK);
    JVM_REPLY reply;
    wait_input(pair[0]);
    CHECK(jvm_receive_reply(pair[0], &job, &reply) == JVM_IO_OK);
    CHECK(jvm_time_now(&now) && jvm_cache_finish(c, &reply, now));
    JVM_VIEW v;
    jvm_cache_view(c, now.boot_us, &v);
    CHECK(v.count == 1 && v.rows[0].eligible && v.rows[0].sample.data.live_threads.value == FIXTURE_LIVE_THREADS);
    CHECK(v.rows[0].sample.data.heap_used_bytes.state == JVM_SIGNAL_MISSING);
    CHECK(v.rows[0].progress == JVM_PROGRESS_UNKNOWN);
    int status;
    CHECK(waitpid(pid, &status, 0) == pid && WIFEXITED(status) && !WEXITSTATUS(status));
    CHECK(jvm_receive_reply(pair[0], &job, &reply) == JVM_IO_LOST);
    CHECK(close(pair[0]) == 0);
    jvm_cache_destroy(c);

    test_packets(fd, writable, owner);
    CHECK(jvm_channel_open(pair));
    int pathfd = open(name, O_PATH);
    CHECK(pathfd >= 0 && jvm_send_job(pair[0], &job, pathfd) == JVM_IO_INVALID);
    CHECK(close(pathfd) == 0);
    CHECK(ftruncate(writable, JVM_PERFDATA_MAX_BYTES + 1) == 0);
    CHECK(jvm_send_job(pair[0], &job, fd) == JVM_IO_INVALID);
    CHECK(ftruncate(writable, FIXTURE_BYTES) == 0);
    CHECK(jvm_send_job(pair[0], &job, fd) == JVM_IO_OK);
    CHECK(unlink(name) == 0);
    int received;
    size_t size;
    JVM_JOB changed;
    CHECK(jvm_receive_job(pair[1], &changed, &received, &size) == JVM_IO_SOURCE_CHANGED);
    CHECK(received == -1 && jvm_job_equal(&changed, &job));
    CHECK(jvm_send_job(pair[0], &job, fd) == JVM_IO_INVALID);
    CHECK(close(pair[0]) == 0 && close(pair[1]) == 0 && close(fd) == 0 && close(writable) == 0);
    CHECK(descriptor_count() == before);
}

typedef struct {
    JVM_CACHE *cache;
    pthread_barrier_t barrier;
    atomic_bool done;
} SHARED;

static void synchronize(pthread_barrier_t *barrier) {
    int rc = pthread_barrier_wait(barrier);
    CHECK(!rc || rc == PTHREAD_BARRIER_SERIAL_THREAD);
}

static void *read_views(void *arg) {
    SHARED *shared = arg;
    JVM_VIEW v;
    uint64_t previous = 0;
    bool first = true;
    synchronize(&shared->barrier);
    do {
        jvm_cache_view(shared->cache, INTERVAL, &v);
        CHECK(v.count <= 12 && v.scan.revision >= previous);
        previous = v.scan.revision;
        for (size_t i = 0; i < v.count; i++) {
            JVM_ROW *r = &v.rows[i];
            if (r->eligible) {
                CHECK(r->sequence && r->sample.job.reader == v.reader && !r->sample_expired);
                CHECK(r->sample.job.owner.pid == r->owner.pid);
                CHECK(r->sample.data.heap_used_bytes.value == r->owner.start_ticks);
                CHECK(r->sample.job.scan == r->owner.start_ticks);
            }
        }
        if (first) {
            CHECK(previous == 1 && v.count == 12 && v.rows[0].eligible);
            synchronize(&shared->barrier);
            first = false;
        }
    } while (!atomic_load(&shared->done));
    jvm_cache_view(shared->cache, INTERVAL, &v);
    CHECK(v.reader_state == JVM_READER_STOPPED);
    return NULL;
}

static void test_concurrent(void) {
    SHARED shared = {.cache = start(12), .done = false};
    pthread_t readers[3];
    CHECK(!pthread_barrier_init(&shared.barrier, NULL, 4));
    for (size_t i = 0; i < 3; i++)
        CHECK(!pthread_create(&readers[i], NULL, read_views, &shared));
    for (uint64_t revision = 1; revision <= 2000; revision++) {
        JVM_OWNER owners[12];
        for (size_t i = 0; i < 12; i++)
            owners[i] = (JVM_OWNER){i + 1, revision, 1000};
        uint64_t now = 4 * revision;
        CHECK(jvm_cache_scan(shared.cache, inventory(revision, now, 12), owners, NULL));
        for (size_t i = 0; i < 12; i++) {
            JVM_REPLY r = begin(shared.cache, owners[i], now, revision);
            if (i == 0 && revision % 2 == 0)
                CHECK(jvm_cache_fail(shared.cache, &r.job, JVM_CANCELLED));
            else
                CHECK(jvm_cache_finish(shared.cache, &r, at(now + 2)));
        }
        if (revision == 1) {
            synchronize(&shared.barrier);
            synchronize(&shared.barrier);
        }
    }
    jvm_cache_shutdown(shared.cache);
    atomic_store(&shared.done, true);
    for (size_t i = 0; i < 3; i++)
        CHECK(!pthread_join(readers[i], NULL));
    CHECK(!pthread_barrier_destroy(&shared.barrier));
    jvm_cache_destroy(shared.cache);
}

int main(void) {
    test_channel();
    test_inventory();
    test_role_continuity();
    test_attempts();
    test_admission();
    test_reconfirmation();
    test_retry_timeout();
    test_progress();
    test_rejections();
    test_concurrent();
    printf("JVM transport and snapshot tests passed (view %zu bytes)\n", sizeof(JVM_VIEW));
    return 0;
}

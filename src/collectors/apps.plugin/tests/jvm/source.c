// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "../../jvm/broker.h"
#include "../../jvm/source.h"
#include "../../jvm/supervisor.h"
#include "perfdata_fixture.h"

#include <fcntl.h>
#include <limits.h>
#include <poll.h>
#include <signal.h>
#include <stdatomic.h>
#include <sys/wait.h>
#include <sys/socket.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/prctl.h>
#include <sys/stat.h>
#include <unistd.h>

#define CHECK(test) do { if (!(test)) { fprintf(stderr, "%s:%d: %s\n", __FILE__, __LINE__, #test); abort(); } } while (0)

static uint64_t birth(void) {
    FILE *f = fopen("/proc/self/stat", "r");
    char line[4096];
    CHECK(f && fgets(line, sizeof(line), f) && !fclose(f));
    char *start = strrchr(line, ')');
    CHECK(start);
    char *save;
    char *field = strtok_r(start + 1, " ", &save);
    for (unsigned i = 3; i < 22; i++)
        field = strtok_r(NULL, " ", &save);
    CHECK(field);
    return strtoull(field, NULL, 10);
}

enum { SIZE = 65536 };

static int create_image(char *path, size_t length) {
    int fd = open(path, O_CREAT | O_EXCL | O_RDWR | O_CLOEXEC, 0600);
    CHECK(fd >= 0 && !ftruncate(fd, length));
    CHECK(write_perfdata_fixture(fd));
    return fd;
}

static void check_failures(const JVM_DISCOVERY *out, JVM_READER_FAILURES expected) {
    CHECK(out->failures.timeouts == expected.timeouts);
    CHECK(out->failures.exits == expected.exits);
    CHECK(out->failures.invalid_replies == expected.invalid_replies);
    CHECK(out->failures.startup == expected.startup);
    CHECK(out->failures.transport == expected.transport);
}

// Include worker startup (1 s), the job deadline (350 ms) and CI scheduling slack.
enum { POLL_MS = 5, WAIT_POLLS = 2500 / POLL_MS };

static _Atomic(JVM_SUPERVISOR *) rescan;
static _Atomic bool delay_missing;

ssize_t __real_recv(int fd, void *buf, size_t size, int flags);
ssize_t __wrap_recv(int fd, void *buf, size_t size, int flags) {
    ssize_t n = __real_recv(fd, buf, size, flags);
    // Submit a new scan between receipt of a real completion and its cache update.
    if (n == sizeof(JVM_COMPLETION) && size == sizeof(JVM_COMPLETION)) {
        JVM_COMPLETION *result = buf;
        if (result->result == JVM_NO_FILE && atomic_exchange(&delay_missing, false))
            poll(NULL, 0, 400); // Resume after the 350 ms job deadline.
        JVM_SUPERVISOR *s = atomic_exchange(&rescan, NULL);
        if (s) {
            CHECK(result->result == JVM_ACCEPTED);
            JVM_TIME now;
            CHECK(jvm_time_now(&now));
            JVM_INVENTORY in = {
                .scan = {.revision = 2, .boot_us = now.boot_us, .state = JVM_SCAN_COMPLETE, .count = 1},
                .owners = {result->reply.job.owner},
            };
            CHECK(jvm_supervisor_submit(s, &in));
        }
    }
    return n;
}

static void test_late_failure(void) {
    JVM_SUPERVISOR *s = jvm_supervisor_start(1000000);
    JVM_TIME now;
    CHECK(s && jvm_time_now(&now));
    JVM_INVENTORY in = {
        .scan = {.revision = 1, .boot_us = now.boot_us, .state = JVM_SCAN_COMPLETE, .count = 1},
        .owners = {{INT32_MAX, 123, 123}},
    };
    delay_missing = true;
    CHECK(jvm_supervisor_submit(s, &in));
    JVM_DISCOVERY out;
    JVM_ROW *r = &out.view.rows[0];
    for (unsigned i = 0; i < WAIT_POLLS; i++) {
        CHECK(jvm_supervisor_view(s, &out));
        if (r->last_request && !r->pending)
            break;
        poll(NULL, 0, POLL_MS);
    }
    CHECK(!delay_missing && r->attempt == JVM_EXPIRED);
    check_failures(&out, (JVM_READER_FAILURES){.timeouts = 1});
    jvm_supervisor_stop(s);
}

static void test_overlapping_scan(JVM_OWNER owner) {
    JVM_SUPERVISOR *s = jvm_supervisor_start(1000000);
    JVM_TIME now;
    CHECK(s && jvm_time_now(&now));
    JVM_INVENTORY in = {
        .scan = {.revision = 1, .boot_us = now.boot_us, .state = JVM_SCAN_COMPLETE, .count = 1},
        .owners = {owner},
    };
    rescan = s;
    CHECK(jvm_supervisor_submit(s, &in));
    JVM_DISCOVERY out;
    JVM_ROW *r = &out.view.rows[0];
    for (unsigned i = 0; i < WAIT_POLLS; i++) {
        CHECK(jvm_supervisor_view(s, &out));
        if (r->last_request == 2 && !r->pending)
            break;
        poll(NULL, 0, POLL_MS);
    }
    CHECK(!rescan && r->eligible && r->sample.job.scan == 2 && r->sequence == 2);
    check_failures(&out, (JVM_READER_FAILURES){0});
    jvm_supervisor_stop(s);
}

static void test_supervision(JVM_OWNER owner) {
    JVM_DISCOVERY out;
    JVM_CACHE *cache = jvm_cache_create(1, 1, 1000000);
    CHECK(cache && jvm_cache_reader(cache, 1, JVM_READER_INCOMPATIBLE));
    jvm_cache_view(cache, 1, &out.view);
    CHECK(out.view.reader_state == JVM_READER_INCOMPATIBLE);
    CHECK(!jvm_cache_reader(cache, 1, JVM_READER_ONLINE));
    CHECK(jvm_cache_reader(cache, 2, JVM_READER_ONLINE));
    CHECK(!jvm_cache_reader(cache, 3, JVM_READER_LOST));
    jvm_cache_destroy(cache);
    CHECK(!jvm_supervisor_view(NULL, &out));
    JVM_SUPERVISOR *s = jvm_supervisor_start(1000000);
    CHECK(s);
    JVM_TIME now;
    CHECK(jvm_time_now(&now));
    JVM_INVENTORY in = {
        .scan = {.revision = 1, .boot_us = now.boot_us, .state = JVM_SCAN_COMPLETE, .count = 1},
        .owners = {owner}, .roles = {{.parent_pid = 123}},
    };
    CHECK(jvm_supervisor_submit(s, &in));
    CHECK(!jvm_supervisor_submit(s, &in));
    for (unsigned i = 0; i < WAIT_POLLS; i++) {
        CHECK(jvm_supervisor_view(s, &out));
        if (out.view.rows[0].eligible)
            break;
        poll(NULL, 0, POLL_MS);
    }
    check_failures(&out, (JVM_READER_FAILURES){0});
    JVM_ROW *r = &out.view.rows[0];
    CHECK(out.view.count == 1 && r->eligible && r->sample.data.live_threads.value == FIXTURE_LIVE_THREADS);
    CHECK(out.roles[0].parent_pid == 123 && jvm_supervisor_current(s, &r->sample));
    in.scan.state = JVM_SCAN_PARTIAL;
    in.scan.revision++;
    in.scan.count = 0;
    CHECK(jvm_supervisor_submit(s, &in));
    CHECK(!jvm_supervisor_current(s, &r->sample));
    CHECK(jvm_supervisor_view(s, &out) && out.view.count == 1 && !out.roles[0].parent_pid);

    uint64_t generation = out.view.reader;
    in.scan.state = JVM_SCAN_COMPLETE;
    in.scan.revision++;
    in.idle = true;
    CHECK(jvm_supervisor_submit(s, &in));
    for (unsigned i = 0; i < WAIT_POLLS; i++) {
        CHECK(jvm_supervisor_view(s, &out));
        if (out.view.reader_state == JVM_READER_OFFLINE)
            break;
        poll(NULL, 0, POLL_MS);
    }
    CHECK(out.idle && !out.view.count && out.view.reader_state == JVM_READER_OFFLINE);
    check_failures(&out, (JVM_READER_FAILURES){0});

    in.idle = false;
    in.scan.revision++;
    in.scan.count = 1;
    CHECK(jvm_time_now(&now));
    in.scan.boot_us = now.boot_us;
    CHECK(jvm_supervisor_submit(s, &in));
    for (unsigned i = 0; i < WAIT_POLLS; i++) {
        CHECK(jvm_supervisor_view(s, &out));
        if (out.view.count && r->eligible)
            break;
        poll(NULL, 0, POLL_MS);
    }
    CHECK(!out.idle && out.view.count == 1 && r->eligible && out.view.reader > generation);
    CHECK(jvm_supervisor_current(s, &r->sample));
    check_failures(&out, (JVM_READER_FAILURES){0});
    jvm_supervisor_stop(s);
}

// Shared across the forked brokers. Only the first matching operation fails.
typedef struct {
    JVM_ATTEMPT fault;
    _Atomic pid_t stopped;
    _Atomic unsigned attempts;
    _Atomic unsigned reaped;
    bool watch_queue;
    _Atomic bool queued;
} REAP_CONTROL;

static REAP_CONTROL *control;
static _Atomic bool hold;

pid_t __real_waitpid(pid_t pid, int *status, int options);
pid_t __wrap_waitpid(pid_t pid, int *status, int options) {
    if (control && pid == control->stopped) {
        if (hold)
            return 0;
        // Deliver the broker's error between the supervisor's poll and reap.
        if (control->fault == JVM_BAD_RESULT) {
            control->stopped = 0;
            options &= ~WNOHANG;
        }
    }
    pid_t result = __real_waitpid(pid, status, options);
    if (control && result > 0)
        control->reaped++;
    return result;
}

// A failed cache ticket is visible before the broker and reader release their reservation.
static void wait_for_pair_exit(void) {
    for (unsigned i = 0; i < WAIT_POLLS && control->reaped < 2; i++)
        poll(NULL, 0, POLL_MS);
    CHECK(control->reaped == 2);
}

static char path[128], alt[128];

JVM_IO __real_jvm_send_job(int socket, const JVM_JOB *job, int fd);
JVM_IO __wrap_jvm_send_job(int socket, const JVM_JOB *job, int fd) {
    if (control && control->watch_queue) {
        JVM_IO result = __real_jvm_send_job(socket, job, fd);
        control->queued = result == JVM_IO_OK;
        return result;
    }
    if (control && control->fault != JVM_BAD_RESULT && atomic_fetch_add(&control->attempts, 1) == 0) {
        if (control->fault == JVM_WORKER_EXIT)
            _exit(17);
        if (control->fault == JVM_CHANNEL_ERROR)
            return __real_jvm_send_job(-1, job, fd);
        if (control->fault == JVM_AMBIGUOUS) {
            // Change the pin's link count after acquisition, before descriptor validation.
            if (link(path, alt))
                _exit(18);
            JVM_IO result = __real_jvm_send_job(socket, job, fd);
            if (unlink(alt))
                _exit(19);
            return result;
        }
        control->stopped = getpid();
        raise(SIGSTOP);
    }
    return __real_jvm_send_job(socket, job, fd);
}

ssize_t __real_recvmsg(int fd, struct msghdr *msg, int flags);
ssize_t __wrap_recvmsg(int fd, struct msghdr *msg, int flags) {
    ssize_t n = __real_recvmsg(fd, msg, flags);
    // Truncate the actual reply at the broker, before protocol validation.
    if (n > 1 && control && control->fault == JVM_BAD_RESULT && atomic_fetch_add(&control->attempts, 1) == 0) {
        control->stopped = getpid();
        for (unsigned i = 0; i < 250 && control->stopped; i++)
            poll(NULL, 0, 1);
        return n - 1;
    }
    return n;
}

static void test_failure(JVM_OWNER owner, JVM_ATTEMPT fault, JVM_READER_FAILURES expected) {
    control = mmap(NULL, sizeof(*control), PROT_READ | PROT_WRITE, MAP_SHARED | MAP_ANONYMOUS, -1, 0);
    CHECK(control != MAP_FAILED);
    control->fault = fault;
    JVM_SUPERVISOR *s = jvm_supervisor_start(1000000);
    CHECK(s);
    JVM_INVENTORY in = {.scan = {.state = JVM_SCAN_COMPLETE, .count = 1}, .owners = {owner}};
    for (unsigned scan = 1; scan <= 2; scan++) {
        JVM_TIME now;
        CHECK(jvm_time_now(&now));
        in.scan.revision = scan;
        in.scan.boot_us = now.boot_us;
        CHECK(jvm_supervisor_submit(s, &in));
        JVM_DISCOVERY out;
        const JVM_ROW *row = &out.view.rows[0];
        for (unsigned i = 0; i < WAIT_POLLS; i++) {
            CHECK(jvm_supervisor_view(s, &out));
            if (row->last_request == scan && !row->pending)
                break;
            poll(NULL, 0, POLL_MS);
        }
        CHECK(row->last_request == scan && !row->pending);
        CHECK(row->attempt == (scan == 1 ? fault : JVM_ACCEPTED));
        CHECK(row->eligible == (scan == 2));
        check_failures(&out, expected);
        if (scan == 1 && jvm_pair_failed(fault))
            wait_for_pair_exit();
    }
    jvm_supervisor_stop(s);
    CHECK(!munmap(control, sizeof(*control)));
    control = NULL;
}

// Delay only the reap notification. Keep the reservation even after the cache ticket expires.
static void test_delayed_reap(JVM_OWNER owner) {
    control = mmap(NULL, sizeof(*control), PROT_READ | PROT_WRITE, MAP_SHARED | MAP_ANONYMOUS, -1, 0);
    CHECK(control != MAP_FAILED);
    control->fault = JVM_EXPIRED;
    hold = true;
    JVM_SUPERVISOR *s = jvm_supervisor_start(1000000);
    JVM_DISCOVERY out;
    CHECK(s);
    // The second owner is deliberately absent. Its completed lookup proves the other worker ran.
    JVM_INVENTORY in = {
        .scan = {.state = JVM_SCAN_COMPLETE, .count = 2},
        .owners = {owner, {INT32_MAX, 123, 123}},
    };
    uint64_t previous_request = 0;
    for (unsigned scan = 1; scan <= 3; scan++) {
        JVM_TIME now;
        CHECK(jvm_time_now(&now));
        in.scan.revision = scan;
        in.scan.boot_us = now.boot_us;
        in.scan.count = scan == 2 ? 1 : 2;
        if (scan == 2)
            in.owners[0] = in.owners[1];
        else
            in.owners[0] = owner;
        CHECK(jvm_supervisor_submit(s, &in));
        // The second worker may still be starting when the first job times out.
        const JVM_ROW *absent = &out.view.rows[scan == 1 ? 1 : 0];
        for (unsigned i = 0; i < WAIT_POLLS; i++) {
            CHECK(jvm_supervisor_view(s, &out));
            if ((scan != 1 || out.view.rows[0].attempt == JVM_EXPIRED) &&
                absent->last_request > previous_request && !absent->pending)
                break;
            poll(NULL, 0, POLL_MS);
        }
        if (scan == 1)
            CHECK(out.view.rows[0].attempt == JVM_EXPIRED);
        CHECK(absent->owner.pid == INT32_MAX && absent->attempt == JVM_NO_FILE &&
              absent->last_request > previous_request && !absent->pending);
        previous_request = absent->last_request;
    }
    poll(NULL, 0, 50);
    CHECK(control->attempts == 1);
    check_failures(&out, (JVM_READER_FAILURES){.timeouts = 1});
    hold = false;
    wait_for_pair_exit();
    in.scan.revision++;
    JVM_TIME now;
    CHECK(jvm_time_now(&now));
    in.scan.boot_us = now.boot_us;
    CHECK(jvm_supervisor_submit(s, &in));
    for (unsigned i = 0; i < WAIT_POLLS && control->attempts < 2; i++)
        poll(NULL, 0, POLL_MS);
    CHECK(control->attempts == 2);
    jvm_supervisor_stop(s);
    CHECK(!munmap(control, sizeof(*control)));
    control = NULL;
}

static void receive_packet(int fd, void *data, size_t size) {
    struct pollfd input = {.fd = fd, .events = POLLIN};
    CHECK(poll(&input, 1, 2500) == 1 && recv(fd, data, size, MSG_TRUNC) == (ssize_t)size);
}

// Pause the real decoder in its idle wait. Queue a descriptor before invalidating its source.
static void test_reader_resume(JVM_OWNER owner, int file) {
    char executable[PATH_MAX];
    ssize_t length = readlink("/proc/self/exe", executable, sizeof(executable) - 1);
    CHECK(length > 0 && (size_t)length < sizeof(executable) - 1);
    executable[length] = 0;
    char *name = strrchr(executable, '/');
    CHECK(name && strlen(name) >= strlen("/apps-jvm-reader"));
    memcpy(name, "/apps-jvm-reader", sizeof("/apps-jvm-reader"));

    control = mmap(NULL, sizeof(*control), PROT_READ | PROT_WRITE, MAP_SHARED | MAP_ANONYMOUS, -1, 0);
    CHECK(control != MAP_FAILED);
    control->watch_queue = true;
    JVM_PAIR pair = {.control = -1};
    CHECK(jvm_pair_start(&pair, executable));
    uint64_t hello;
    receive_packet(pair.control, &hello, sizeof(hello));
    CHECK(hello == JVM_READER_HELLO);

    JVM_JOB job = {.owner = owner, .producer = 1, .reader = 1, .scan = 1};
    for (unsigned i = 1; i <= 3; i++) {
        if (i < 3) {
            poll(NULL, 0, 20);
            CHECK(!kill(pair.decoder, SIGSTOP));
            int status;
            CHECK(waitpid(pair.decoder, &status, WUNTRACED) == pair.decoder && WIFSTOPPED(status));
        }
        control->queued = false;
        job.request = i;
        CHECK(jvm_time_now(&job.started));
        CHECK(send(pair.control, &job, sizeof(job), MSG_NOSIGNAL) == sizeof(job));
        if (i < 3) {
            for (unsigned n = 0; n < WAIT_POLLS && !control->queued; n++)
                poll(NULL, 0, POLL_MS);
            CHECK(control->queued);
            if (i == 2)
                CHECK(!ftruncate(file, 0));
            CHECK(!kill(pair.decoder, SIGCONT));
        }
        JVM_COMPLETION result;
        receive_packet(pair.control, &result, sizeof(result));
        if (i == 2) {
            CHECK(result.result == JVM_AMBIGUOUS);
            CHECK(!ftruncate(file, SIZE) && lseek(file, 0, SEEK_SET) == 0 && write_perfdata_fixture(file));
        }
        else {
            CHECK(result.result == JVM_ACCEPTED);
            CHECK(result.reply.data.live_threads.value == FIXTURE_LIVE_THREADS);
        }
    }
    jvm_pair_stop(&pair);
    for (unsigned n = 0; n < WAIT_POLLS && !jvm_pair_reaped(&pair); n++)
        poll(NULL, 0, POLL_MS);
    CHECK(!pair.broker && !pair.decoder);
    CHECK(!munmap(control, sizeof(*control)));
    control = NULL;
}

static void test_worker_lifecycle(JVM_OWNER owner) {
    test_supervision(owner);
    test_overlapping_scan(owner);
    test_delayed_reap(owner);
    test_failure(owner, JVM_WORKER_EXIT, (JVM_READER_FAILURES){.exits = 1});
    test_failure(owner, JVM_BAD_RESULT, (JVM_READER_FAILURES){.invalid_replies = 1});
    test_failure(owner, JVM_CHANNEL_ERROR, (JVM_READER_FAILURES){.transport = 1});
    test_failure(owner, JVM_AMBIGUOUS, (JVM_READER_FAILURES){0});
}

int main(void) {
    if (!getuid() || !getgid()) {
        fprintf(stderr, "Run this Linux test under a non-root account.\n");
        return 77;
    }
    CHECK(!prctl(PR_SET_NAME, "java", 0, 0, 0));
    JVM_OWNER owner = {(uint64_t)getpid(), birth(), geteuid()};
    JVM_SOURCE pin, second;
    CHECK(jvm_source_open(owner, &pin) == JVM_NO_FILE);

    test_late_failure();
    char dir[] = "/tmp/hsperfdata_nd-XXXXXX";
    CHECK(mkdtemp(dir));
    snprintf(path, sizeof(path), "%s/%d", dir, getpid());
    snprintf(alt, sizeof(alt), "%s/original", dir);
    int fd = create_image(path, SIZE);
    CHECK(jvm_source_open(owner, &pin) == JVM_NO_FILE);
    void *address = mmap(NULL, SIZE, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
    CHECK(address != MAP_FAILED);
    CHECK(jvm_source_open(owner, &pin) == JVM_ACCEPTED);
    CHECK(jvm_source_verify(owner, &pin) == JVM_ACCEPTED);
    CHECK(!prctl(PR_SET_NAME, "other", 0, 0, 0));
    CHECK(jvm_source_verify(owner, &pin) == JVM_AMBIGUOUS);
    CHECK(!prctl(PR_SET_NAME, "java", 0, 0, 0));
    JVM_OWNER wrong = owner;
    wrong.start_ticks++;
    CHECK(jvm_source_open(wrong, &second) == JVM_AMBIGUOUS);
    wrong = owner;
    wrong.uid++;
    CHECK(jvm_source_open(wrong, &second) == JVM_AMBIGUOUS);
    CHECK(!fchmod(fd, 0644));
    CHECK(jvm_source_verify(owner, &pin) == JVM_AMBIGUOUS);
    CHECK(!fchmod(fd, 0600) && !link(path, alt));
    CHECK(jvm_source_open(owner, &second) == JVM_AMBIGUOUS);
    CHECK(!unlink(alt));
    void *duplicate = mmap(NULL, SIZE, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
    CHECK(duplicate != MAP_FAILED);
    CHECK(jvm_source_open(owner, &second) == JVM_AMBIGUOUS);
    CHECK(!munmap(duplicate, SIZE));
    CHECK(!ftruncate(fd, SIZE + 4096));
    CHECK(jvm_source_open(owner, &second) == JVM_AMBIGUOUS);
    CHECK(!ftruncate(fd, SIZE));
    test_reader_resume(owner, fd);
    test_worker_lifecycle(owner);

    CHECK(!rename(path, alt) && !mkfifo(path, 0600));
    CHECK(jvm_source_verify(owner, &pin) != JVM_ACCEPTED);
    CHECK(!unlink(path) && !symlink(alt, path));
    CHECK(jvm_source_verify(owner, &pin) != JVM_ACCEPTED);
    CHECK(!unlink(path));
    int next = create_image(path, SIZE);
    duplicate = mmap(NULL, SIZE, PROT_READ | PROT_WRITE, MAP_SHARED, next, 0);
    CHECK(duplicate != MAP_FAILED && jvm_source_open(owner, &second) == JVM_ACCEPTED);
    CHECK(jvm_source_verify(owner, &pin) == JVM_AMBIGUOUS);
    jvm_source_close(&pin);
    CHECK(!munmap(duplicate, SIZE) && !munmap(address, SIZE));
    CHECK(jvm_source_verify(owner, &second) == JVM_NO_FILE);
    jvm_source_close(&second);
    CHECK(!close(fd) && !close(next) && !unlink(path) && !unlink(alt) && !rmdir(dir));
    puts("JVM source and supervision tests passed");
    return 0;
}

// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "broker.h"
#include "source.h"

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <linux/capability.h>
#include <poll.h>
#include <signal.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/resource.h>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <sys/stat.h>
#include <sys/xattr.h>
#include <sys/wait.h>
#include <unistd.h>

static JVM_IO readable(int fd) {
    struct pollfd p = {.fd = fd, .events = POLLIN};
    if (poll(&p, 1, -1) != 1)
        return JVM_IO_ERROR;
    if (p.revents & POLLIN)
        return JVM_IO_OK;
    return (p.revents & POLLHUP) ? JVM_IO_LOST : JVM_IO_ERROR;
}

static JVM_ATTEMPT acquire(int channel, JVM_COMPLETION *completion) {
    JVM_JOB job = completion->reply.job;
    JVM_SOURCE source;
    JVM_ATTEMPT result = jvm_source_open(job.owner, &source);
    if (result != JVM_ACCEPTED)
        return result;

    JVM_IO io = jvm_send_job(channel, &job, source.fd);
    if (io == JVM_IO_OK)
        io = readable(channel);
    // The pinned file can change after open. Local validation rejects it before any send.
    if (io == JVM_IO_INVALID)
        result = JVM_AMBIGUOUS;
    else if (io != JVM_IO_OK)
        result = jvm_channel_failure(io);
    else {
        io = jvm_receive_reply(channel, &job, &completion->reply);
        if (io == JVM_IO_OK)
            result = jvm_source_verify(job.owner, &source);
        else if (io == JVM_IO_INVALID || io == JVM_IO_INCOMPATIBLE)
            result = JVM_BAD_RESULT;
        else
            result = jvm_channel_failure(io);
    }
    jvm_source_close(&source);
    return result;
}

// The decoder never receives the control socket. Only the apps supervisor selects a target.
// Stay within the post-fork subset here, including the proc parser. No logging or heap allocation.
static void broker_loop(int control, int channel) {
    uint64_t hello = 0;
    if (readable(channel) != JVM_IO_OK || recv(channel, &hello, sizeof(hello), MSG_TRUNC) != sizeof(hello))
        return;
    if (send(control, &hello, sizeof(hello), MSG_NOSIGNAL) != sizeof(hello) || hello != JVM_READER_HELLO)
        return;

    struct pollfd input[2] = {{.fd = control, .events = POLLIN}, {.fd = channel, .events = POLLIN}};
    while (poll(input, 2, -1) == 1 && (input[0].revents & POLLIN)) {
        JVM_COMPLETION result = {0};
        JVM_JOB *job = &result.reply.job;
        if (recv(control, job, sizeof(*job), MSG_TRUNC) != sizeof(*job))
            break;
        result.result = acquire(channel, &result);
        if (send(control, &result, sizeof(result), MSG_NOSIGNAL) != sizeof(result) ||
            jvm_pair_failed(result.result))
            break;
    }
}

static void child_setup(pid_t parent, int first, int second) {
#ifndef SYS_close_range
    (void)first;
    (void)second;
    _exit(1);
#else
    // Duplicate above all destinations before replacing anything, even with missing standard fds.
    int a = fcntl(first, F_DUPFD_CLOEXEC, 5);
    int b = second < 0 ? -1 : fcntl(second, F_DUPFD_CLOEXEC, 5);
    if (a < 0 || dup2(a, 3) < 0 || (second >= 0 && (b < 0 || dup2(b, 4) < 0)) ||
        syscall(SYS_close_range, second >= 0 ? 5U : 4U, UINT_MAX, 0) ||
        syscall(SYS_close_range, 0U, 2U, 0))
        _exit(1);

#endif
    struct rlimit zero = {0};
    if (prctl(PR_SET_PDEATHSIG, SIGKILL, 0, 0, 0) || getppid() != parent ||
        prctl(PR_SET_DUMPABLE, 0, 0, 0, 0) || prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) ||
        setrlimit(RLIMIT_CORE, &zero) || chdir("/"))
        _exit(1);
}

#ifdef NETDATA_JVM_INSTALLED
// After dropping privileges, pin the installed executable through root-owned directories.
// Even an unprivileged replacement could copy a descriptor received from the broker.
static int installed_reader(const char *path) {
    if (*path++ != '/')
        return -1;
    int fd = open("/", O_DIRECTORY | O_PATH | O_CLOEXEC);
    while (fd >= 0) {
        struct stat st;
        if (fstat(fd, &st) || st.st_uid || (st.st_mode & (S_IWGRP | S_IWOTH)))
            return -1;
        if (!path) {
            if (!S_ISREG(st.st_mode) || (st.st_mode & (S_ISUID | S_ISGID)) ||
                fgetxattr(fd, "security.capability", NULL, 0) >= 0 || (errno != ENODATA && errno != ENOTSUP))
                return -1;
            return fd;
        }
        const char *end = strchr(path, '/');
        size_t len = end ? (size_t)(end - path) : strlen(path);
        if (!len || len > NAME_MAX)
            return -1;
        char component[NAME_MAX + 1];
        memcpy(component, path, len);
        component[len] = '\0';
        int flags = end ? O_DIRECTORY | O_PATH : O_RDONLY | O_NONBLOCK;
        int next = openat(fd, component, flags | O_CLOEXEC | O_NOFOLLOW);
        close(fd);
        fd = next;
        path = end ? end + 1 : NULL;
    }
    return -1;
}
#endif

static void reader_exec(pid_t parent, int channel, const char *reader) {
    uid_t uid = getuid();
    gid_t gid = getgid();
    if (!uid || !gid)
        _exit(1);

    // Use per-task syscalls in the fork child. libc set*id wrappers coordinate with other threads.
    if ((!geteuid() && syscall(SYS_setgroups, 0, NULL)) ||
        syscall(SYS_setresgid, gid, gid, gid) || syscall(SYS_setresuid, uid, uid, uid))
        _exit(1);
    struct __user_cap_header_struct h = {.version = _LINUX_CAPABILITY_VERSION_3};
    struct __user_cap_data_struct empty[2] = {0};
    if (syscall(SYS_capset, &h, empty))
        _exit(1);

    // ID changes clear PDEATHSIG. Arm it afterwards and check the parent again.
    child_setup(parent, channel, -1);
    char *const argv[] = {"apps-jvm-reader", NULL};
    char *const env[] = {NULL};
#ifdef NETDATA_JVM_INSTALLED
    int fd = installed_reader(reader);
#ifdef SYS_execveat
    if (fd >= 0)
        syscall(SYS_execveat, fd, "", argv, env, AT_EMPTY_PATH);
#else
    (void)fd;
#endif
#else
    execve(reader, argv, env);
#endif
    _exit(1);
}

bool jvm_pair_start(JVM_PAIR *pair, const char *reader) {
    int control[2], channel[2];
    if (!jvm_channel_open(control))
        return false;
    if (!jvm_channel_open(channel)) {
        close(control[0]);
        close(control[1]);
        return false;
    }

    pid_t parent = getpid();
    pair->control = control[0];
    pid_t broker = fork();
    if (!broker) {
        child_setup(parent, control[1], channel[0]);
        prctl(PR_SET_NAME, "apps-jvm-broker", 0, 0, 0);
        broker_loop(3, 4);
        _exit(0);
    }
    close(control[1]);
    close(channel[0]);
    if (broker > 0) {
        pair->broker = broker;
        pid_t decoder = fork();
        if (!decoder)
            reader_exec(parent, channel[1], reader);
        if (decoder > 0)
            pair->decoder = decoder;
    }
    close(channel[1]);
    return pair->broker && pair->decoder;
}

// This thread is the sole reaper. Never reuse a slot while either child remains unreaped.
static void reap(pid_t *child, bool stop) {
    if (*child <= 0)
        return;
    pid_t result = waitpid(*child, NULL, WNOHANG);
    if (result > 0 || (result < 0 && errno == ECHILD))
        *child = 0;
    else if (!result && stop)
        kill(*child, SIGKILL);
}

bool jvm_pair_reaped(JVM_PAIR *pair) {
    reap(&pair->broker, false);
    reap(&pair->decoder, false);
    return !pair->broker && !pair->decoder;
}

void jvm_pair_stop(JVM_PAIR *pair) {
    if (pair->control >= 0) {
        close(pair->control);
        pair->control = -1;
    }
    reap(&pair->broker, true);
    reap(&pair->decoder, true);
}

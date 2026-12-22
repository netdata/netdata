// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "protocol.h"

#include <errno.h>
#include <fcntl.h>
#include <linux/audit.h>
#include <linux/capability.h>
#include <linux/filter.h>
#include <linux/seccomp.h>
#include <poll.h>
#include <signal.h>
#include <sys/prctl.h>
#include <sys/socket.h>
#include <sys/resource.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <unistd.h>

#define CHANNEL 3

// Capability-only installations cannot drop supplementary groups. Restrict the reader to
// its inherited channel and checked file descriptors before any untrusted input is read.
static bool sandbox(void) {
#if defined(__x86_64__) || defined(__aarch64__)
#if defined(__x86_64__)
#define JVM_AUDIT_ARCH AUDIT_ARCH_X86_64
#else
#define JVM_AUDIT_ARCH AUDIT_ARCH_AARCH64
#endif
#define PERMIT(name) BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_##name, 0, 1), BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_ALLOW)
    struct sock_filter filter[] = {
        BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, arch)),
        BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, JVM_AUDIT_ARCH, 1, 0),
        BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_KILL_PROCESS),
        BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, nr)),
        PERMIT(recvmsg), PERMIT(sendmsg), PERMIT(close), PERMIT(pread64),
        PERMIT(clock_gettime), PERMIT(ppoll), PERMIT(exit_group), PERMIT(exit), PERMIT(rt_sigreturn),
#ifdef SYS_poll
        PERMIT(poll), PERMIT(restart_syscall), // Linux resumes an interrupted poll after SIGCONT.
#endif
#ifdef SYS_fstat
        PERMIT(fstat),
#endif
        BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_fcntl, 0, 3),
        BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, args[1])),
        BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, F_GETFL, 0, 1),
        BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_ALLOW),
        BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_KILL_PROCESS),
    };
#undef PERMIT
    struct sock_fprog program = {.len = sizeof(filter) / sizeof(filter[0]), .filter = filter};
    return prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER, &program, 0, 0) == 0;
#else
    return false;
#endif
}

static bool isolated(void) {
    uid_t u, e, s;
    gid_t g, eg, sg;
    struct __user_cap_header_struct h = {.version = _LINUX_CAPABILITY_VERSION_3};
    struct __user_cap_data_struct caps[2];
    if (getresuid(&u, &e, &s) || !u || u != e || u != s ||
        getresgid(&g, &eg, &sg) || !g || g != eg || g != sg ||
        syscall(SYS_capget, &h, caps) || prctl(PR_GET_NO_NEW_PRIVS, 0, 0, 0, 0) != 1 ||
        prctl(PR_SET_DUMPABLE, 0, 0, 0, 0) || *environ)
        return false;
    for (unsigned i = 0; i < 2; i++)
        if (caps[i].effective || caps[i].permitted || caps[i].inheritable)
            return false;
    // Socket 3 stays open. Only fd 0 can be allocated for a received file, even if a
    // faulty reader were to retain it and acknowledge another job.
    struct rlimit one = {.rlim_cur = 1, .rlim_max = 1};
    return !setrlimit(RLIMIT_NOFILE, &one) && sandbox();
}

static bool decode_one(void) {
    int fd;
    JVM_REPLY reply = {0};
    size_t size;
    JVM_IO result = jvm_receive_job(CHANNEL, &reply.job, &fd, &size);
    if (result != JVM_IO_OK && result != JVM_IO_SOURCE_CHANGED)
        return false;
    if (!jvm_time_now(&reply.observed))
        return false;

    reply.status = JVM_PERFDATA_CHANGED;
    if (result == JVM_IO_OK) {
        uint8_t bytes[JVM_PERFDATA_MAX_BYTES];
        JVM_PERFDATA_HEADER check;
        bool complete = pread(fd, bytes, size, 0) == (ssize_t)size &&
                        pread(fd, &check, sizeof(check), 0) == sizeof(check);
        close(fd);
        reply.status = complete ? jvm_perfdata_decode(bytes, size, &check, &reply.data) : JVM_PERFDATA_INCOMPLETE;
    }
    return jvm_send_reply(CHANNEL, &reply) == JVM_IO_OK;
}

int main(void) {
    if (!isolated())
        _exit(1);

    uint64_t hello = JVM_READER_HELLO;
    struct iovec vec = {.iov_base = &hello, .iov_len = sizeof(hello)};
    struct msghdr msg = {.msg_iov = &vec, .msg_iovlen = 1};
    if (sendmsg(CHANNEL, &msg, MSG_NOSIGNAL) != sizeof(hello))
        _exit(1);

    struct pollfd input = {.fd = CHANNEL, .events = POLLIN};
    for (;;) {
        int n = poll(&input, 1, -1);
        if (n < 0 && errno == EINTR)
            continue;
        if (n != 1 || !(input.revents & POLLIN) || !decode_one())
            _exit(1);
    }
}

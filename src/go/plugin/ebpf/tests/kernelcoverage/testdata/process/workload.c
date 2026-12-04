// SPDX-License-Identifier: GPL-3.0-or-later

#define _GNU_SOURCE
#include <errno.h>
#include <linux/filter.h>
#include <linux/sched.h>
#include <linux/seccomp.h>
#include <pthread.h>
#include <signal.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/prctl.h>
#include <sys/resource.h>
#include <sys/syscall.h>
#include <sys/wait.h>
#include <unistd.h>

static void check(bool ok, const char *what)
{
    if (!ok) {
        perror(what);
        exit(EXIT_FAILURE);
    }
}

static void expect(const char *command)
{
    char line[64];
    check(fgets(line, sizeof(line), stdin) != NULL, "read workload command");
    line[strcspn(line, "\n")] = '\0';
    check(strcmp(line, command) == 0, command);
}

static void reply(const char *command)
{
    check(puts(command) != EOF && fflush(stdout) == 0, "write workload response");
}

static void send_byte(int fd)
{
    check(write(fd, "x", 1) == 1, "signal workload phase");
}

static void receive_byte(int fd)
{
    char byte;
    check(read(fd, &byte, 1) == 1 && byte == 'x', "wait for workload phase");
}

static void reap(pid_t child)
{
    int status;
    check(waitpid(child, &status, 0) == child, "waitpid");
    check(WIFEXITED(status) && WEXITSTATUS(status) == 0, "workload child exit status");
}

static void plain_fork(void)
{
    expect("plain-fork");
    pid_t child = fork();
    check(child >= 0, "fork without exec");
    if (child == 0)
        _exit(EXIT_SUCCESS);
    reap(child);
    reply("plain-fork");
}

static void fork_exec(void)
{
    int commands[2], responses[2];
    check(pipe(commands) == 0 && pipe(responses) == 0, "create child pipes");

    expect("fork");
    pid_t child = fork();
    check(child >= 0, "fork before exec");
    if (child == 0) {
        close(commands[1]);
        close(responses[0]);
        close(STDIN_FILENO);
        close(STDOUT_FILENO);
        receive_byte(commands[0]);
        char input[16], output[16];
        snprintf(input, sizeof(input), "%d", commands[0]);
        snprintf(output, sizeof(output), "%d", responses[1]);
        execl("/proc/self/exe", "process-workload", "exec-child", input, output, (char *)NULL);
        perror("exec workload child");
        _exit(EXIT_FAILURE);
    }
    close(commands[0]);
    close(responses[1]);
    reply("fork");

    expect("exec");
    send_byte(commands[1]);
    receive_byte(responses[0]);
    close(responses[0]);
    reply("exec");

    expect("zombie");
    send_byte(commands[1]);
    close(commands[1]);
    siginfo_t info = {0};
    check(waitid(P_PID, child, &info, WEXITED | WNOWAIT) == 0, "wait for an unreaped exit");
    check(info.si_pid == child && info.si_code == CLD_EXITED && info.si_status == 0, "unreaped child exit status");
    reply("zombie");

    expect("reap");
    reap(child);
    reply("reap");
}

static void *hold_thread(void *arg)
{
    int *fds = arg;
    receive_byte(fds[0]);
    return NULL;
}

static void thread_lifecycle(void)
{
    int commands[2];
    check(pipe(commands) == 0, "create thread pipe");

    expect("thread-start");
    pthread_t thread;
    errno = pthread_create(&thread, NULL, hold_thread, commands);
    check(errno == 0, "pthread_create");
    reply("thread-start");

    expect("thread-join");
    send_byte(commands[1]);
    errno = pthread_join(thread, NULL);
    check(errno == 0, "pthread_join");
    close(commands[0]);
    close(commands[1]);
    reply("thread-join");
}

static long invalid_clone(void)
{
    return syscall(SYS_clone, CLONE_THREAD | SIGCHLD, NULL, NULL, NULL, 0);
}

static void handler_errors(void)
{
    expect("handler-errors");
    check(invalid_clone() == -1 && errno == EINVAL, "clone rejects invalid flags");
    struct clone_args args = {.flags = CLONE_THREAD, .exit_signal = SIGCHLD};
    check(syscall(SYS_clone3, &args, sizeof(args)) == -1 && errno == EINVAL, "clone3 rejects invalid flags");

#ifdef __x86_64__
    // fork and vfork have no invalid arguments. Deny creation inside their handlers.
    struct rlimit original;
    check(getrlimit(RLIMIT_NPROC, &original) == 0, "get process limit");
    struct rlimit limited = {.rlim_cur = 0, .rlim_max = original.rlim_max};
    check(setrlimit(RLIMIT_NPROC, &limited) == 0, "set process limit");
    long result = syscall(SYS_fork);
    if (result == 0)
        _exit(EXIT_FAILURE);
    check(result == -1 && errno == EAGAIN, "fork rejects process limit");
    result = syscall(SYS_vfork);
    if (result == 0)
        _exit(EXIT_FAILURE);
    check(result == -1 && errno == EAGAIN, "vfork rejects process limit");
    check(setrlimit(RLIMIT_NPROC, &original) == 0, "restore process limit");
#endif
    reply("handler-errors");
}

static void seccomp_denial(void)
{
    expect("seccomp-denial");
    struct sock_filter filter[] = {
        BPF_STMT(BPF_LD | BPF_W | BPF_ABS, offsetof(struct seccomp_data, nr)),
        BPF_JUMP(BPF_JMP | BPF_JEQ | BPF_K, SYS_clone, 0, 1),
        BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_ERRNO | EACCES),
        BPF_STMT(BPF_RET | BPF_K, SECCOMP_RET_ALLOW),
    };
    struct sock_fprog program = {.len = sizeof(filter) / sizeof(filter[0]), .filter = filter};
    check(prctl(PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) == 0, "enable no_new_privs");
    check(prctl(PR_SET_SECCOMP, SECCOMP_MODE_FILTER, &program) == 0, "install clone seccomp filter");
    check(invalid_clone() == -1 && errno == EACCES, "seccomp rejects clone before the handler");
    reply("seccomp-denial");
}

int main(int argc, char **argv)
{
    if (argc == 4 && strcmp(argv[1], "exec-child") == 0) {
        send_byte(atoi(argv[3]));
        receive_byte(atoi(argv[2]));
        return EXIT_SUCCESS;
    }

    if (geteuid() == 0)
        check(setgid(65534) == 0 && setuid(65534) == 0, "drop workload privileges");

    reply("ready");
    plain_fork();
    fork_exec();
    thread_lifecycle();
    handler_errors();
    seccomp_denial();
    check(getchar() == EOF && feof(stdin), "wait for reader to close");
    return EXIT_SUCCESS;
}

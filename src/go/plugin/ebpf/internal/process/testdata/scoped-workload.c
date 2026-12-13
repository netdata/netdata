// SPDX-License-Identifier: GPL-3.0-or-later

#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <linux/sched.h>
#include <pthread.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mount.h>
#include <sys/prctl.h>
#include <sys/ptrace.h>
#include <sys/stat.h>
#include <sys/syscall.h>
#include <sys/wait.h>
#include <unistd.h>

static const char *executable;

static void *exec_from_thread(void *arg)
{
    char fd[24];
    snprintf(fd, sizeof(fd), "%d", *(int *)arg);
    execl(executable, executable, "exec-wait", fd, (char *)NULL);
    _exit(10);
}

static int wait_after_exec(const char *fd)
{
    puts("exec-ready");
    fflush(stdout);
    char go;
    return read(atoi(fd), &go, 1) == 1 && go == 'y' ? 0 : 22;
}

static int observe_while_execing(void)
{
    pid_t child = fork();
    if (child < 0)
        return 23;
    if (!child) {
        if (ptrace(PTRACE_TRACEME, 0, NULL, NULL))
            _exit(24);
        raise(SIGSTOP);
        execl(executable, executable, "exit", (char *)NULL);
        _exit(25);
    }
    int status;
    if (waitpid(child, &status, 0) != child || !WIFSTOPPED(status) ||
        ptrace(PTRACE_SETOPTIONS, child, NULL, (void *)(PTRACE_O_TRACEEXEC | PTRACE_O_EXITKILL)) ||
        ptrace(PTRACE_CONT, child, NULL, NULL) || waitpid(child, &status, 0) != child ||
        !WIFSTOPPED(status) || (unsigned int)status >> 16 != PTRACE_EVENT_EXEC)
        return 26;

    // PTRACE_EVENT_EXEC stops the new image before the kernel clears in_execve.
    printf("%d\n", child);
    fflush(stdout);
    if (getchar() != 'x' || ptrace(PTRACE_CONT, child, NULL, NULL) ||
        waitpid(child, &status, 0) != child || !WIFEXITED(status) || WEXITSTATUS(status))
        return 27;
    return 0;
}

static int observe_in_pid_namespace(void)
{
    if (mount(NULL, "/", NULL, MS_REC | MS_PRIVATE, NULL) || mount("proc", "/proc", "proc", 0, NULL)) {
        perror("mount namespace procfs");
        return 14;
    }
    struct stat pidns;
    if (stat("/proc/self/ns/pid", &pidns))
        return 15;
    printf("%lu\n", (unsigned long)pidns.st_ino);
    fflush(stdout);
    if (getchar() != 'x')
        return 16;
    char buf[64];
    int fd = open("/proc/1/stat", O_RDONLY | O_CLOEXEC);
    if (fd < 0 || read(fd, buf, sizeof(buf)) <= 0)
        return 17;
    close(fd);
    return 0;
}

static int reuse_pid(void)
{
    pid_t pid = 0;
    for (unsigned int generation = 0; generation < 2; generation++) {
        struct clone_args args = {
            .exit_signal = SIGCHLD,
            .set_tid = generation ? (uintptr_t)&pid : 0,
            .set_tid_size = generation,
        };
        pid_t child = syscall(SYS_clone3, &args, sizeof(args));
        if (child < 0) {
            perror("clone3 set_tid");
            return 18;
        }
        if (!child) {
            if (prctl(PR_SET_PDEATHSIG, SIGKILL) || getppid() == 1)
                _exit(21);
            raise(SIGSTOP);
            _exit(0);
        }
        pid = child;
        int status;
        if (waitpid(child, &status, WUNTRACED) != child || !WIFSTOPPED(status))
            return 19;
        printf("%d\n", child);
        fflush(stdout);
        if (getchar() != 'x' || kill(child, SIGCONT) || waitpid(child, NULL, 0) != child)
            return 20;
    }
    return 0;
}

int main(int argc, char **argv)
{
    if (argc == 3 && !strcmp(argv[1], "exec-wait"))
        return wait_after_exec(argv[2]);
    if (argc != 2)
        return 2;
    executable = argv[0];
    if (!strcmp(argv[1], "exit"))
        return 0;
    if (!strcmp(argv[1], "namespace"))
        return observe_in_pid_namespace();
    if (!strcmp(argv[1], "reuse"))
        return reuse_pid();
    if (!strcmp(argv[1], "trace-exec"))
        return observe_while_execing();

    int start[2];
    if (pipe(start))
        return 3;
    struct clone_args args = {
        .flags = CLONE_INTO_CGROUP,
        .exit_signal = SIGCHLD,
        .cgroup = INT_MAX,
    };
    if (syscall(SYS_clone3, &args, sizeof(args)) != -1 || errno != EBADF) {
        perror("invalid destination clone3");
        return 4;
    }
    int cgroup = open(argv[1], O_PATH | O_DIRECTORY | O_CLOEXEC);
    if (cgroup < 0)
        return 5;
    args.cgroup = cgroup;
    pid_t child = syscall(SYS_clone3, &args, sizeof(args));
    if (child < 0) {
        perror("clone3 into cgroup");
        return 6;
    }
    if (!child) {
        char go;
        close(start[1]);
        if (read(start[0], &go, 1) != 1)
            _exit(7);
        pthread_t thread;
        if (pthread_create(&thread, NULL, exec_from_thread, &start[0]))
            _exit(8);
        pthread_join(thread, NULL);
        _exit(9);
    }
    close(start[0]);
    printf("%d\n", child);
    fflush(stdout);
    if (getchar() != 'x' || write(start[1], "x", 1) != 1)
        return 11;
    if (getchar() != 'y' || write(start[1], "y", 1) != 1)
        return 28;

    siginfo_t status;
    if (waitid(P_PID, child, &status, WEXITED | WNOWAIT) || status.si_code != CLD_EXITED || status.si_status)
        return 12;
    puts("zombie");
    fflush(stdout);
    if (getchar() != 'w' || waitpid(child, NULL, 0) != child)
        return 13;
    return 0;
}

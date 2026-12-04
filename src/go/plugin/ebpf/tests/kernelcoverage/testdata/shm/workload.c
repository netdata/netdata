// SPDX-License-Identifier: GPL-3.0-or-later
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <sched.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/shm.h>
#include <sys/syscall.h>
#include <unistd.h>

static const key_t segment_key = 0x4e445441;

static void check(int success, const char *operation)
{
    if (!success) {
        perror(operation);
        exit(EXIT_FAILURE);
    }
}

static void expect_error(long result, int expected, const char *operation)
{
    if (result != -1 || errno != expected) {
        fprintf(stderr, "%s: returned %ld with errno %d, expected errno %d\n",
                operation, result, errno, expected);
        exit(EXIT_FAILURE);
    }
}

static void join_cgroup(const char *group)
{
    int directory = open(group, O_DIRECTORY | O_RDONLY | O_CLOEXEC);
    check(directory >= 0, group);
    int file = openat(directory, "cgroup.procs", O_WRONLY | O_CLOEXEC);
    check(file >= 0, "open cgroup.procs");
    check(write(file, "0\n", 2) == 2, "join workload cgroup");
    close(file);
    close(directory);
}

static void join_owner_namespace(const char *pid)
{
    char name[64];
    int size = snprintf(name, sizeof(name), "/proc/%s/ns/ipc", pid);
    check(size > 0 && (size_t)size < sizeof(name), "format owner IPC namespace path");
    int fd = open(name, O_RDONLY | O_CLOEXEC);
    check(fd >= 0, "open owner IPC namespace");
    check(setns(fd, CLONE_NEWIPC) == 0, "join owner IPC namespace");
    close(fd);
}

static int successful_calls(int owner)
{
    long id = syscall(SYS_shmget, segment_key, 4096, owner ? IPC_CREAT | IPC_EXCL | 0600 : 0);
    check(id >= 0, "shmget shared segment");
    char *data = (char *)syscall(SYS_shmat, id, NULL, 0);
    check(data != (void *)-1, "shmat shared segment");
    if (owner)
        data[0] = 'N';
    else if (data[0] != 'N') {
        fprintf(stderr, "shared segment did not contain the owner's marker\n");
        exit(EXIT_FAILURE);
    }
    check(syscall(SYS_shmdt, data) == 0, "shmdt shared segment");
    struct shmid_ds status;
    check(syscall(SYS_shmctl, id, IPC_STAT, &status) == 0, "shmctl IPC_STAT");
    return (int)id;
}

static void failed_calls(void)
{
    // Distinct counts catch a transposition of the four host counters.
    expect_error(syscall(SYS_shmget, IPC_PRIVATE, 0, 0600), EINVAL, "shmget zero size");
    for (int i = 0; i < 2; i++)
        expect_error(syscall(SYS_shmat, -1, NULL, 0), EINVAL, "shmat invalid ID");
    for (int i = 0; i < 3; i++)
        expect_error(syscall(SYS_shmdt, NULL), EINVAL, "shmdt invalid address");
    for (int i = 0; i < 4; i++) {
        struct shmid_ds status;
        expect_error(syscall(SYS_shmctl, -1, IPC_STAT, &status), EINVAL, "shmctl invalid ID");
    }
}

static void reply(const char *message)
{
    check(puts(message) >= 0, "write worker response");
    check(fflush(stdout) == 0, "flush worker response");
}

int main(int argc, char **argv)
{
    int owner = argc == 3 && strcmp(argv[1], "owner") == 0;
    if (!owner && !(argc == 4 && strcmp(argv[1], "peer") == 0)) {
        fprintf(stderr, "usage: %s owner CGROUP or %s peer CGROUP OWNER_PID\n", argv[0], argv[0]);
        return EXIT_FAILURE;
    }
    join_cgroup(argv[2]);
    if (owner)
        check(unshare(CLONE_NEWIPC) == 0, "create private IPC namespace");
    else
        join_owner_namespace(argv[3]);

    reply("ready");
    int id = -1;
    char command;
    ssize_t n;
    while ((n = read(STDIN_FILENO, &command, 1)) == 1) {
        if (command == 's')
            id = successful_calls(owner);
        else if (command == 'f')
            failed_calls();
        else if (command == 'r' && owner && id >= 0) {
            check(syscall(SYS_shmctl, id, IPC_RMID, NULL) == 0, "shmctl IPC_RMID");
            id = -1;
        } else {
            fprintf(stderr, "unexpected worker command %d\n", command);
            return EXIT_FAILURE;
        }
        reply("done");
    }
    check(n == 0, "read worker command");
    return EXIT_SUCCESS;
}

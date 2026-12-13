// SPDX-License-Identifier: GPL-3.0-or-later
#define _GNU_SOURCE
#include <errno.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/syscall.h>
#include <unistd.h>

enum { control = 3, data = 4 };

static void check(ssize_t got, ssize_t want, const char *operation)
{
    if (got != want) {
        fprintf(stderr, "%s returned %zd, expected %zd (errno %d)\n", operation, got, want, errno);
        exit(EXIT_FAILURE);
    }
}

static char receive(void)
{
    char command;
    check(recv(control, &command, 1, 0), 1, "receive command");
    return command;
}

static void reply(char response)
{
    check(send(control, &response, 1, MSG_NOSIGNAL), 1, "reply");
}

static void transfer(unsigned int repetitions)
{
    const char payload[] = "vfs-data";
    char buffer[sizeof(payload) - 1];
    for (unsigned int i = 0; i < repetitions; i++) {
        check(pwrite(data, payload, sizeof(buffer), 0), sizeof(buffer), "write fixture");
        check(pread(data, buffer, sizeof(buffer), 0), sizeof(buffer), "read fixture");
        check(memcmp(buffer, payload, sizeof(buffer)), 0, "verify read data");
    }
}

static void serve_transfers(void)
{
    while (1) {
        char command = receive();
        if (command == 'b') {
            transfer(5);
            reply('d');
        } else {
            check(command, 'q', "final command");
            transfer(7);
            reply('d');
            return;
        }
    }
}

static void *after_leader(void *unused)
{
    (void)unused;
    reply('l');
    serve_transfers();
    return NULL;
}

static void *exec_from_sibling(void *unused)
{
    (void)unused;
    transfer(3);
    execl("/proc/self/exe", "vfs-lifetime", "post-exec", (char *)NULL);
    perror("exec from sibling");
    exit(EXIT_FAILURE);
}

int main(int argc, char **argv)
{
    if (argc == 2 && !strcmp(argv[1], "post-exec")) {
        transfer(1);
        reply('x');
        serve_transfers();
        return EXIT_SUCCESS;
    }
    if (argc == 2 && !strcmp(argv[1], "cgroup")) {
        reply('r');
        serve_transfers();
        return EXIT_SUCCESS;
    }
    if (argc != 2 || (strcmp(argv[1], "leader-exit") && strcmp(argv[1], "sibling-exec")))
        return EXIT_FAILURE;

    int leader_exit = !strcmp(argv[1], "leader-exit");
    transfer(1);
    reply('r');
    check(receive(), leader_exit ? 'l' : 'x', "start lifecycle transition");
    pthread_t sibling;
    check(pthread_create(&sibling, NULL, leader_exit ? after_leader : exec_from_sibling, NULL), 0,
          "start sibling");

    if (leader_exit) {
        // libc's pthread_exit can load libgcc. The direct thread-only system
        // call keeps those loader reads out of the measured transfer delta.
        syscall(SYS_exit, 0);
        return EXIT_FAILURE;
    }
    for (;;)
        pause();
}

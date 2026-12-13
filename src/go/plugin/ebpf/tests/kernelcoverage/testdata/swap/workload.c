// SPDX-License-Identifier: GPL-3.0-or-later

#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>

static void check(int success, const char *operation)
{
    if (!success) {
        perror(operation);
        exit(EXIT_FAILURE);
    }
}

static int open_cgroup_file(const char *group, const char *name)
{
    int directory = open(group, O_DIRECTORY | O_RDONLY | O_CLOEXEC);
    check(directory >= 0, group);
    int file = openat(directory, name, O_WRONLY | O_CLOEXEC);
    check(file >= 0, name);
    close(directory);
    return file;
}

static void wait_for_start(void)
{
    puts("ready");
    check(fflush(stdout) == 0, "flush ready");
    char command;
    check(read(STDIN_FILENO, &command, 1) == 1 && command == 'g', "wait for start");
}

static void memory_worker(int zero)
{
    size_t page = sysconf(_SC_PAGESIZE);
    size_t size = 24 * 1024 * 1024;
    unsigned char value = zero ? 0 : 7;
    volatile unsigned char *pages = mmap(NULL, size, PROT_READ | PROT_WRITE,
                                         MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    check(pages != MAP_FAILED, "mmap anonymous pages");
    check(madvise((void *)pages, size, MADV_NOHUGEPAGE) == 0, "disable huge pages");
    for (size_t offset = 0; offset < size; offset += page)
        pages[offset] = value;

    wait_for_start();
    unsigned long sum = 0;
    for (size_t offset = 0; offset < size; offset += page)
        sum += pages[offset];
    check(sum == value * (size / page), "verify anonymous page contents");
}

static void reclaim_worker(const char *owner)
{
    int file = open_cgroup_file(owner, "memory.reclaim");
    static const char request[] = "12M swappiness=200\n";

    wait_for_start();
    // Proactive reclaim can make progress and still return EAGAIN.
    ssize_t written = write(file, request, sizeof(request) - 1);
    check(written == sizeof(request) - 1 || (written < 0 && errno == EAGAIN), "reclaim anonymous pages");
    close(file);
}

int main(int argc, char **argv)
{
    if (argc != 4) {
        fprintf(stderr, "usage: %s memory CGROUP backing|zero or %s reclaim CGROUP OWNER\n", argv[0], argv[0]);
        return EXIT_FAILURE;
    }
    int group = open_cgroup_file(argv[2], "cgroup.procs");
    check(write(group, "0\n", 2) == 2, "join workload cgroup");
    close(group);

    if (strcmp(argv[1], "reclaim") == 0)
        reclaim_worker(argv[3]);
    else if (strcmp(argv[1], "memory") == 0)
        memory_worker(strcmp(argv[3], "zero") == 0);
    else
        return EXIT_FAILURE;

    puts("done");
    check(fflush(stdout) == 0, "flush done");
    // Keep the process identity available until the checks are complete.
    char command;
    check(read(STDIN_FILENO, &command, 1) == 0, "wait for close");
    return EXIT_SUCCESS;
}

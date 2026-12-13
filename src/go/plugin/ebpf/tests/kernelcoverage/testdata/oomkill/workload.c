// SPDX-License-Identifier: GPL-3.0-or-later

#define _POSIX_C_SOURCE 200809L
#define _DEFAULT_SOURCE

#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <unistd.h>

static int fixture_guest(void)
{
    FILE *cmdline = fopen("/proc/cmdline", "r");
    if (!cmdline)
        return 0;

    char *line = NULL;
    size_t capacity = 0;
    int enabled = 0;
    if (getline(&line, &capacity, cmdline) > 0) {
        char *save;
        for (char *arg = strtok_r(line, " \t\n", &save); arg;
             arg = strtok_r(NULL, " \t\n", &save)) {
            if (strcmp(arg, "netdata_oom_fixture=1") == 0) {
                enabled = 1;
                break;
            }
        }
    }

    free(line);
    fclose(cmdline);
    return enabled;
}

int main(int argc, char **argv)
{
    if (argc != 2 || (strcmp(argv[1], "victim") != 0 && strcmp(argv[1], "allocator") != 0))
        return 2;
    if (!fixture_guest()) {
        fputs("boot a disposable guest with netdata_oom_fixture=1\n", stderr);
        return 2;
    }

    // The test releases the worker only after putting it in the capped hierarchy.
    if (getchar() != 'g')
        return 2;

    int victim = strcmp(argv[1], "victim") == 0;
    size_t bytes = (victim ? 16 : 24) * (size_t)1024 * 1024;
    long page = sysconf(_SC_PAGESIZE);
    if (page <= 0)
        return 1;

    volatile unsigned char *memory = mmap(NULL, bytes, PROT_READ | PROT_WRITE,
                                          MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
    if (memory == MAP_FAILED) {
        perror("mmap");
        return 1;
    }

    for (size_t offset = 0; offset < bytes; offset += (size_t)page)
        memory[offset] = 1;

    if (victim) {
        if (puts("ready") == EOF || fflush(stdout) == EOF)
            return 1;
        // Hold the charge until the OOM killer runs or the controller closes stdin.
        if (getchar() != EOF)
            return 1;
    }

    return 0;
}

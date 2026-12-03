// SPDX-License-Identifier: GPL-3.0-or-later

#include <dirent.h>
#include <errno.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#include <bpf/libbpf.h>
#include "../internal/cachestat/reader_libbpf.h"
#include "../internal/dcstat/reader_libbpf.h"
#include "../internal/fd/reader_libbpf.h"

static int attach_attempts;
static int fail_at;

struct bpf_link *__real_bpf_program__attach_kprobe(const struct bpf_program *, bool, const char *);

struct bpf_link *__wrap_bpf_program__attach_kprobe(const struct bpf_program *prog, bool retprobe, const char *target)
{
    if (++attach_attempts == fail_at) {
        errno = ENOENT;
        return NULL;
    }
    return __real_bpf_program__attach_kprobe(prog, retprobe, target);
}

static int count_fds(void)
{
    DIR *dir = opendir("/proc/self/fd");
    if (!dir) {
        perror("opendir /proc/self/fd");
        exit(EXIT_FAILURE);
    }
    int count = 0;
    struct dirent *entry;
    errno = 0;
    while ((entry = readdir(dir))) {
        if (entry->d_name[0] != '.')
            count++;
    }
    if (errno) {
        perror("readdir /proc/self/fd");
        exit(EXIT_FAILURE);
    }
    closedir(dir);
    return count - 1; // Exclude the directory descriptor used for this scan.
}

// These programs only count entries or inspect a return register. One traceable
// symbol exercises real link ownership independently of kernel-specific target names.
static const char target[] = "d_lookup";

static int open_cachestat(bool pids, const char **operation)
{
    const struct nd_cachestat_probe probes[] = {
        {target, pids ? "cstat_map_add" : "cstat_add"},
        {target, pids ? "cstat_map_access" : "cstat_access"},
        {target, pids ? "cstat_map_dirtied" : "cstat_dirtied"},
        {target, pids ? "cstat_map_buffer" : "cstat_buffer"},
    };
    struct nd_cachestat_reader *reader = NULL;
    struct nd_cachestat_open_error failure;
    int counts;
    int err = nd_cachestat_open(&reader, probes, pids, &counts, &failure);
    *operation = failure.operation;
    if (!err)
        nd_cachestat_close(reader);
    return err;
}

static int open_dcstat(bool pids, const char **operation)
{
    struct nd_dcstat_reader *reader = NULL;
    int events, counts;
    int err = nd_dcstat_open(&reader, target, pids, &events, &counts, operation);
    if (!err)
        nd_dcstat_close(reader);
    return err;
}

static int open_fd(bool pids, const char **operation)
{
    struct nd_fd_reader *reader = NULL;
    int events, counts;
    int err = nd_fd_open(&reader, target, target, target, pids, &events, &counts, operation);
    if (!err)
        nd_fd_close(reader);
    return err;
}

static const struct reader_case {
    const char *name;
    int (*open_and_close)(bool, const char **);
    int links;
} cases[] = {{"cachestat", open_cachestat, 4}, {"dcstat", open_dcstat, 2}, {"fd", open_fd, 3}};

static int check_open(const struct reader_case *test, bool pids, bool reject_last)
{
    const char *operation = NULL;
    int before = count_fds();
    fail_at = reject_last ? test->links : 0;
    attach_attempts = 0;
    int err = test->open_and_close(pids, &operation);
    int after = count_fds();
    if (err != (reject_last ? -ENOENT : 0) || attach_attempts != test->links || after != before) {
        fprintf(stderr, "%s pids=%d reject_last=%d: %s: %s; %d/%d attach attempts, fd count %d -> %d\n",
                test->name, pids, reject_last, operation, strerror(-err), attach_attempts, test->links, before, after);
        return 1;
    }
    return 0;
}

int main(void)
{
    for (size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        for (int pids = 0; pids <= 1; pids++) {
            if (check_open(&cases[i], pids, true) || check_open(&cases[i], pids, false))
                return EXIT_FAILURE;
            printf("%s pids=%d: partial-open cleanup and retry passed\n", cases[i].name, pids);
        }
    }
    return EXIT_SUCCESS;
}

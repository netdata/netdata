// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPFGO_SHARED_MEMORY_H
#define NETDATA_EBPFGO_SHARED_MEMORY_H 1

#include "libnetdata/libnetdata.h"

#if defined(OS_LINUX)

#include <semaphore.h>
#include <sys/stat.h>

#include "../ebpf.plugin/ebpfgo.plugin/apps_ebpf_shared_pid_row.h"

// Reader-local identity. The base producer can publish new intervals with the same ct.
typedef struct {
    uint64_t ct;
    struct ebpf_cachestat current, prev;
} ebpfgo_cachestat_interval_t;

static inline bool ebpfgo_cachestat_same_interval(const ebpfgo_cachestat_interval_t *last,
                                                  const struct ebpf_publish_cachestat *sample)
{
    return last->ct == sample->ct &&
           memcmp(&last->current, &sample->current, sizeof(last->current)) == 0 &&
           memcmp(&last->prev, &sample->prev, sizeof(last->prev)) == 0;
}

static inline bool ebpfgo_cachestat_take_interval(ebpfgo_cachestat_interval_t *last,
                                                  const struct ebpf_publish_cachestat *sample)
{
    if (!sample->ct || ebpfgo_cachestat_same_interval(last, sample))
        return false;

    *last = (ebpfgo_cachestat_interval_t){ .ct = sample->ct, .current = sample->current, .prev = sample->prev };
    return true;
}

// Established page-cache charts report 100% in an interval with no counted accesses.
static inline uint64_t ebpfgo_cachestat_hit_ratio(uint64_t hits, uint64_t misses)
{
    if (!misses)
        return 100;

    if (hits <= UINT64_MAX / 100 && misses <= UINT64_MAX - hits)
        return hits * 100 / (hits + misses);

    // Split the total into 100 * whole + remainder without overflowing.
    uint64_t remainder = hits % 100 + misses % 100;
    uint64_t whole = hits / 100 + misses / 100 + remainder / 100;
    remainder %= 100;

    // At this scale whole is larger than 100. Ignoring the remainder can
    // overestimate the percentage by at most one. Test the exact boundary.
    uint64_t percent = hits / whole;
    uint64_t extra_hits = (percent * remainder + 99) / 100;
    return hits % whole < extra_hits ? percent - 1 : percent;
}

typedef struct netdata_ebpfgo_shared_pid_memory {
    void *mapping;                  /* raw mmap base (for munmap and header read) */
    struct ebpf_pid_stat *shm;      /* = (char*)mapping + sizeof(ebpfgo_shm_header) */
    struct ebpf_pid_stat *snapshot;
    uint32_t shm_flags;             /* EBPFGO_SHM_FLAG_* bits from last refresh */
    uint32_t update_every_s;        /* publish interval from SHM header; 0 = unknown */
    uint64_t last_publish_ut;       /* monotonic usec of the payload in snapshot */
    usec_t snapshot_age_ut;         /* age sampled during the most recent refresh */
    size_t shm_total;
    size_t mapped_size;             /* byte length passed to mmap; used verbatim by munmap */
    size_t snapshot_total;          /* valid sorted entries in snapshot (= live_count from header) */
    size_t snapshot_cap;            /* allocated capacity of the snapshot buffer */
    int shm_fd;
    sem_t *sem;
    dev_t shm_dev;
    ino_t shm_ino;
} netdata_ebpfgo_shared_pid_memory_t;

bool netdata_ebpfgo_shared_pid_memory_refresh(
    netdata_ebpfgo_shared_pid_memory_t *ctx,
    const char *shm_name,
    const char *sem_name);

const struct ebpf_pid_stat *netdata_ebpfgo_shared_pid_memory_lookup(
    const netdata_ebpfgo_shared_pid_memory_t *ctx,
    pid_t pid);

uint32_t netdata_ebpfgo_shared_pid_memory_flags(const netdata_ebpfgo_shared_pid_memory_t *ctx);

void netdata_ebpfgo_shared_pid_memory_close(netdata_ebpfgo_shared_pid_memory_t *ctx);

#endif

#endif

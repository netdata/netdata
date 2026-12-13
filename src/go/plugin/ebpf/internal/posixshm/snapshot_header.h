// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_SNAPSHOT_HEADER_H
#define NETDATA_GO_EBPF_SNAPSHOT_HEADER_H

#include <stddef.h>
#include <stdint.h>

/* Shared with the released PID v6 and DNS v2 readers. The row array follows
 * this header at byte 24. Writers update last_publish_ut last. */
struct ebpfgo_shm_header {
    uint32_t flags;           /* EBPFGO_SHM_FLAG_* bits set by the active publisher(s) */
    uint32_t update_every_s;  /* publish interval in seconds; 0 = unknown (old writer) */
    uint64_t last_publish_ut; /* CLOCK_MONOTONIC, usec; 0 means no live producer */
    uint32_t live_count;      /* entries written this cycle; reader copies only this many */
    uint32_t publisher_pid;   /* PID of the current segment owner; 0 = no live producer */
};

_Static_assert(sizeof(struct ebpfgo_shm_header) == 24, "snapshot header size");
_Static_assert(offsetof(struct ebpfgo_shm_header, last_publish_ut) == 8, "snapshot timestamp offset");
_Static_assert(offsetof(struct ebpfgo_shm_header, live_count) == 16, "snapshot row count offset");
_Static_assert(offsetof(struct ebpfgo_shm_header, publisher_pid) == 20, "snapshot publisher PID offset");

#endif

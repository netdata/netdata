// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PROCESS_COUNTERS_H
#define NETDATA_GO_EBPF_PROCESS_COUNTERS_H

enum nd_process_counter {
    ND_PROCESS_START,
    ND_PROCESS_THREAD_START,
    ND_PROCESS_EXIT,
    ND_PROCESS_RELEASE,
    ND_PROCESS_FAILED_CREATE,
    ND_PROCESS_COUNTERS,
};

enum nd_process_event_kind {
    ND_PROCESS_EVENT_START,
    ND_PROCESS_EVENT_THREAD_START,
    ND_PROCESS_EVENT_EXIT,
    ND_PROCESS_EVENT_RELEASE,
    ND_PROCESS_EVENT_FAILED_CREATE,
    ND_PROCESS_EVENT_PROC_WITNESS,
    ND_PROCESS_EVENT_SWAP_READ,
    ND_PROCESS_EVENT_SWAP_WRITE,
    ND_PROCESS_EVENT_SHM_GET,
    ND_PROCESS_EVENT_SHM_AT,
    ND_PROCESS_EVENT_SHM_DT,
    ND_PROCESS_EVENT_SHM_CTL,
    ND_PROCESS_EVENT_VFS_READ,
    ND_PROCESS_EVENT_VFS_WRITE,
    ND_PROCESS_EVENT_VFS_OPEN,
    ND_PROCESS_EVENT_VFS_CREATE,
    ND_PROCESS_EVENT_VFS_UNLINK,
    ND_PROCESS_EVENT_VFS_FSYNC,
    ND_PROCESS_EVENT_OOM_VICTIM,
};

enum nd_process_scoped_counter {
    ND_PROCESS_SCOPE_LOSS,
    ND_PROCESS_WITNESS_LOSS,
    ND_PROCESS_RELEASE_LOSS,
    ND_PROCESS_SCOPE_COUNTERS,
    ND_PROCESS_EXIT_SEQUENCE = ND_PROCESS_SCOPE_COUNTERS,
    ND_PROCESS_SCOPED_COUNTERS,
};

// The C reader and BPF object exchange these fixed-width records.
struct nd_process_event {
    unsigned long long time_ns;
    unsigned long long group_birth_ns;
    unsigned long long image_id;
    unsigned long long cgroup_id;
    unsigned long long detail; // exit sequence for exit/release, signed return bits for VFS
    unsigned int kind;
    unsigned int tgid;
    unsigned int exit_cpu;
    unsigned int reader_pidns;
    unsigned int reader_tid;
    unsigned int subject_pid;
};

#endif

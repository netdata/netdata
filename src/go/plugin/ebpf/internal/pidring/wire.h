// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_RING_WIRE_H
#define NETDATA_GO_EBPF_PID_RING_WIRE_H

// The fd and dcstat probes and the userspace reader share this record.
// The BPF compiler includes it without target system headers.
struct nd_pid_event {
    unsigned long long time;
    unsigned int tgid;
    unsigned char action;
    unsigned char error;
    unsigned char padding[2];
};
_Static_assert(sizeof(struct nd_pid_event) == 16, "PID event payload size");
_Static_assert(__builtin_offsetof(struct nd_pid_event, tgid) == 8, "PID TGID offset");
_Static_assert(__builtin_offsetof(struct nd_pid_event, action) == 12, "PID action offset");
_Static_assert(__builtin_offsetof(struct nd_pid_event, error) == 13, "PID error offset");

#endif

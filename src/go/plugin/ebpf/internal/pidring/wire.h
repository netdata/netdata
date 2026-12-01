// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_RING_WIRE_H
#define NETDATA_GO_EBPF_PID_RING_WIRE_H

// The released fd probe and the development dcstat probe use this record.
// The BPF compiler and userspace both include it without target system headers.
struct nd_wire_event {
    unsigned long long time;
    unsigned int tid;
    unsigned int tgid;
    unsigned char ignored[24];
    unsigned char action;
    unsigned char error;
    unsigned char padding[6];
};
_Static_assert(sizeof(struct nd_wire_event) == 48, "PID event payload size");
_Static_assert(__builtin_offsetof(struct nd_wire_event, tgid) == 12, "PID TGID offset");
_Static_assert(__builtin_offsetof(struct nd_wire_event, action) == 40, "PID action offset");
_Static_assert(__builtin_offsetof(struct nd_wire_event, error) == 41, "PID error offset");

#endif

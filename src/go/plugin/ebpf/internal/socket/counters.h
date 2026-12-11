// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_SOCKET_COUNTERS_H
#define NETDATA_GO_EBPF_SOCKET_COUNTERS_H

// Value layout shared by the BPF task storage and its userspace loader.
struct nd_socket_zerocopy {
    unsigned long long socket;
    unsigned long long bytes;
};

#endif

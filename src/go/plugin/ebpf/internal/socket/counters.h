// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_SOCKET_COUNTERS_H
#define NETDATA_GO_EBPF_SOCKET_COUNTERS_H

// Keys in tbl_socket_host. Only errors observable by the entry probes are stored.
enum nd_socket_counter {
    ND_SOCKET_TCP_RECEIVED,
    ND_SOCKET_TCP_SENT,
    ND_SOCKET_TCP_ERRORS,
    ND_SOCKET_TCP_CLOSE,
    ND_SOCKET_TCP_RETRANSMITS,
    ND_SOCKET_TCP_CONNECT_IPV4,
    ND_SOCKET_TCP_CONNECT_IPV6,
    ND_SOCKET_TCP_ACCEPTED,
    ND_SOCKET_UDP_RECEIVED,
    ND_SOCKET_UDP_SENT,
    ND_SOCKET_UDP_ACCEPTED,
    ND_SOCKET_COUNTERS,
};

#endif

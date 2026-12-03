// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_DNS_SHM_V2_H
#define NETDATA_GO_EBPF_DNS_SHM_V2_H

#include "../posixshm/snapshot_header.h"

/* Copied from apps_ebpf_shared_dns_row.h. The installed DNS reader requires
 * the full v2 region and copies only the first hdr.live_count records. */
#define NETDATA_EBPFGO_DNS_SHM_NAME "/netdata_shm_ebpfgo_dns_v2"
#define NETDATA_EBPFGO_DNS_SEM_NAME "/netdata_sem_ebpfgo_dns_v2"
#define NETDATA_EBPFGO_DNS_FLOW_RING_CAP 1000
#define NETDATA_EBPFGO_DNS_DOMAIN_MAX 256

struct ebpfgo_dns_flow_record {
    uint64_t timestamp_us;
    uint64_t latency_us;
    uint32_t server_ip[4]; /* network-order bytes */
    uint32_t client_ip[4];
    char domain[NETDATA_EBPFGO_DNS_DOMAIN_MAX];
    uint16_t client_port;
    uint16_t query_type;
    uint16_t rcode;
    uint8_t protocol;
    uint8_t ip_version;
    uint8_t timed_out;
    uint8_t _pad[7];
};

struct ebpfgo_dns_shared {
    struct ebpfgo_shm_header hdr;
    struct ebpfgo_dns_flow_record ring[NETDATA_EBPFGO_DNS_FLOW_RING_CAP];
};

_Static_assert(sizeof(struct ebpfgo_dns_flow_record) == 320, "DNS v2 record size");
_Static_assert(offsetof(struct ebpfgo_dns_flow_record, domain) == 48, "DNS v2 domain offset");
_Static_assert(offsetof(struct ebpfgo_dns_flow_record, client_port) == 304, "DNS v2 port offset");
_Static_assert(offsetof(struct ebpfgo_dns_flow_record, timed_out) == 312, "DNS v2 timeout offset");
_Static_assert(offsetof(struct ebpfgo_dns_shared, ring) == 24, "DNS v2 records offset");
_Static_assert(sizeof(struct ebpfgo_dns_shared) == 320024, "DNS v2 mapping size");

#endif

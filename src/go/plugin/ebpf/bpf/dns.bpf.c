// SPDX-License-Identifier: GPL-3.0-or-later

#include "probe.h"
#include <bpf/bpf_endian.h>

// Stable Linux socket-filter context prefix, through the interface index.
struct __sk_buff {
    __u32 len;
    __u32 pkt_type;
    __u32 mark;
    __u32 queue_mapping;
    __u32 protocol;
    __u32 vlan_present;
    __u32 vlan_tci;
    __u32 vlan_proto;
    __u32 priority;
    __u32 ingress_ifindex;
    __u32 ifindex;
};

enum {
    ETH_P_IP = 0x0800,
    ETH_P_IPV6 = 0x86dd,
    ETH_P_8021Q = 0x8100,
    ETH_P_8021AD = 0x88a8,
    IPPROTO_TCP = 6,
    IPPROTO_UDP = 17,
    PACKET_OUTGOING = 4,
    LOOPBACK_IFINDEX = 1,
    DNS_PORT = 53,
};

static __always_inline int load_u16(struct __sk_buff *skb, __u32 offset)
{
    __be16 value;
    if (bpf_skb_load_bytes(skb, offset, &value, sizeof(value)))
        return -1;
    return bpf_ntohs(value);
}

SEC("socket")
int dns_port_filter(struct __sk_buff *skb)
{
    // AF_PACKET also receives the incoming copy of every loopback frame.
    if (skb->ifindex == LOOPBACK_IFINDEX && skb->pkt_type == PACKET_OUTGOING)
        return 0;

    __u32 offset = 14;
    int ethertype = load_u16(skb, 12);
#pragma unroll
    for (int i = 0; i < 2; i++) {
        if (ethertype != ETH_P_8021Q && ethertype != ETH_P_8021AD)
            break;
        ethertype = load_u16(skb, offset + 2);
        offset += 4;
    }

    unsigned char protocol;
    if (ethertype == ETH_P_IP) {
        unsigned char ip[10];
        if (bpf_skb_load_bytes(skb, offset, ip, sizeof(ip)))
            return 0;
        __u32 ihl = (ip[0] & 15) * 4;
        __u32 total = ((__u32)ip[2] << 8) | ip[3];
        if (ip[0] >> 4 != 4 || ihl < 20 || total < ihl + 4)
            return 0;
        // Reject noninitial and more-fragments packets.
        if ((ip[6] & 0x3f) || ip[7])
            return 0;
        protocol = ip[9];
        offset += ihl;
    } else if (ethertype == ETH_P_IPV6) {
        unsigned char ip[7];
        if (bpf_skb_load_bytes(skb, offset, ip, sizeof(ip)))
            return 0;
        if (ip[0] >> 4 != 6 || (ip[4] == 0 && ip[5] < 4))
            return 0;
        protocol = ip[6];
        offset += 40;
    } else {
        return 0;
    }

    if (protocol != IPPROTO_TCP && protocol != IPPROTO_UDP)
        return 0;
    int source = load_u16(skb, offset);
    int destination = load_u16(skb, offset + 2);
    return source >= 0 && destination >= 0 && (source == DNS_PORT || destination == DNS_PORT) ? skb->len : 0;
}

char LICENSE[] SEC("license") = "GPL";

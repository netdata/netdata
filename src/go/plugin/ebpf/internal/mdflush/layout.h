// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_MDFLUSH_LAYOUT_H
#define NETDATA_GO_EBPF_MDFLUSH_LAYOUT_H

enum { ND_MDFLUSH_MAX_DEVICES = 4096 };

struct nd_mdflush_device {
    unsigned int major;
    unsigned int minor;
};

_Static_assert(sizeof(struct nd_mdflush_device) == 8, "MD flush map key size");

#endif

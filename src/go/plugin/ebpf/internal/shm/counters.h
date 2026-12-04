// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_SHM_COUNTERS_H
#define NETDATA_GO_EBPF_SHM_COUNTERS_H

enum nd_shm_counter {
    ND_SHM_GET,
    ND_SHM_AT,
    ND_SHM_DT,
    ND_SHM_CTL,
    ND_SHM_COUNTERS,
};

#endif

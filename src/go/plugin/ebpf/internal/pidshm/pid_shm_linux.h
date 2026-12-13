// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_SHM_LINUX_H
#define NETDATA_GO_EBPF_PID_SHM_LINUX_H

#include "pid_shm_v6.h"

#define PID_SHM_MAX_ROWS 32768u /* v6 consumers reject larger mappings. */

#endif

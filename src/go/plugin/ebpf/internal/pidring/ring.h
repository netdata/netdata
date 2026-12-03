// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_PID_RING_H
#define NETDATA_GO_EBPF_PID_RING_H

#include <stdint.h>
#include "wire.h"

enum { ND_PID_BATCH_SIZE = 256 };

struct nd_pid_ring;
int nd_pid_ring_open(struct nd_pid_ring **out, int fd, uint8_t max_action);
int nd_pid_ring_read(struct nd_pid_ring *ring, const struct nd_pid_event **out);
void nd_pid_ring_close(struct nd_pid_ring *ring);

#endif

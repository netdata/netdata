// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_IRQ_READER_H
#define NETDATA_GO_EBPF_IRQ_READER_H

#include <stdbool.h>
#include <stdint.h>
#include "layout.h"

struct nd_irq_reader;

struct nd_irq_device_sample {
    uint64_t nanoseconds;
    uint32_t irq;
};

int nd_irq_open(struct nd_irq_reader **out, bool hard, uint32_t *attached, const char **operation);
const char *nd_irq_vector_name(bool hard, uint32_t key);
int nd_irq_read(struct nd_irq_reader *reader, uint64_t vectors[ND_IRQ_VECTOR_SLOTS],
                struct nd_irq_device_sample *devices, uint32_t *device_count,
                const char **operation, uint32_t *failed_key);
int nd_irq_prune_device(struct nd_irq_reader *reader, uint32_t irq);
void nd_irq_close(struct nd_irq_reader *reader);

#endif

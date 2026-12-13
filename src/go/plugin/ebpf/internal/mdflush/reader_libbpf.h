// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_MDFLUSH_READER_H
#define NETDATA_GO_EBPF_MDFLUSH_READER_H

#include <stdbool.h>
#include <stdint.h>
#include "layout.h"

struct nd_mdflush_reader;

int nd_mdflush_open(struct nd_mdflush_reader **out, const char *target, bool legacy, const char **operation);
int nd_mdflush_count(struct nd_mdflush_reader *reader, const struct nd_mdflush_device *device, uint64_t *count);
int nd_mdflush_forget(struct nd_mdflush_reader *reader, const struct nd_mdflush_device *device);
void nd_mdflush_close(struct nd_mdflush_reader *reader);

#endif

// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_DISK_READER_H
#define NETDATA_GO_EBPF_DISK_READER_H

#include "layout.h"

struct nd_disk_reader;

int nd_disk_open(struct nd_disk_reader **out, const char **operation);
int nd_disk_read(struct nd_disk_reader *reader, unsigned long long sequence, struct nd_disk_snapshot *snapshot);
int nd_disk_forget(struct nd_disk_reader *reader, unsigned long long sequence);
void nd_disk_close(struct nd_disk_reader *reader);

#endif

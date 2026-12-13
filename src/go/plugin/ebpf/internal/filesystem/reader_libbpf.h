// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_FILESYSTEM_READER_H
#define NETDATA_GO_EBPF_FILESYSTEM_READER_H

#include <stdbool.h>
#include "layout.h"

struct nd_filesystem_reader;
struct nd_filesystem_link;

int nd_filesystem_open(struct nd_filesystem_reader **out, const char **operation);
int nd_filesystem_attach(struct nd_filesystem_reader *reader, const char *target, unsigned int slot,
                         struct nd_filesystem_link **out, bool *unavailable, const char **operation);
int nd_filesystem_read(struct nd_filesystem_reader *reader, unsigned int slot,
                       struct nd_filesystem_snapshot *snapshot);
void nd_filesystem_detach(struct nd_filesystem_link *link);
void nd_filesystem_close(struct nd_filesystem_reader *reader);

#endif

// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_EBPF_SOCKET_READER_H
#define NETDATA_GO_EBPF_SOCKET_READER_H

struct nd_socket_reader;

int nd_socket_open(struct nd_socket_reader **out, int *counts_fd,
                   const char **operation, const char **target);
int nd_socket_refresh_targets(struct nd_socket_reader *reader, const char **target);
void nd_socket_close(struct nd_socket_reader *reader);

#endif

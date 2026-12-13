// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

#include <errno.h>
#include <sys/socket.h>

#include "netdata_dns.elf.h"
#include "../bpf_object.h"

int nd_dns_attach_filter(int socket_fd, const char **operation)
{
    *operation = "open embedded socket filter";
    struct bpf_object *object = nd_bpf_object_open(netdata_dns_elf, sizeof(netdata_dns_elf), "netdata_dns");
    int status = libbpf_get_error(object);
    if (status)
        return status;

    *operation = "load socket filter";
    status = bpf_object__load(object);
    if (status)
        goto done;

    *operation = "find socket filter";
    struct bpf_program *program = bpf_object__find_program_by_name(object, "dns_port_filter");
    if (!program) {
        status = -ENOENT;
        goto done;
    }
    int filter_fd = bpf_program__fd(program);
    if (filter_fd < 0) {
        status = filter_fd;
        goto done;
    }

    *operation = "attach socket filter";
    if (setsockopt(socket_fd, SOL_SOCKET, SO_ATTACH_BPF, &filter_fd, sizeof(filter_fd)) < 0)
        status = -errno;

done:
    // A successful attachment retains the filter until the socket closes.
    bpf_object__close(object);
    return status;
}

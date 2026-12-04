// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPF_PROCESS_SCOPES_H
#define NETDATA_EBPF_PROCESS_SCOPES_H

// The development eBPF plugin shares these classifiers across scoped jobs.
// It owns the protected directory and listeners. Publishers connect to them.
#include "libnetdata/os/run_dir.h"

#include <errno.h>
#include <poll.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/un.h>
#include <unistd.h>

#define EBPF_SCOPE_PACKET_MAX 65536
#define EBPF_SCOPE_PEER_INITIALIZER { .fd = -1 }

struct ebpf_scope_peer {
    int fd;
    uint64_t generation;
};

static inline void ebpf_scope_disconnect(struct ebpf_scope_peer *peer) {
    if (peer->fd >= 0)
        close(peer->fd);
    peer->fd = -1;
}

static inline bool ebpf_scope_connect(struct ebpf_scope_peer *peer, const char *role) {
    if (peer->fd >= 0) {
        struct pollfd watch = { .fd = peer->fd };
        if (poll(&watch, 1, 0) <= 0 || !(watch.revents & (POLLERR | POLLHUP | POLLNVAL)))
            return true;
        ebpf_scope_disconnect(peer);
    }

    const char *run_dir = os_run_dir(false);
    if (!run_dir || run_dir[0] != '/') {
        errno = EINVAL;
        return false;
    }

    struct sockaddr_un address = { .sun_family = AF_UNIX };
    size_t dir_len = strlen(run_dir);
    while (dir_len > 1 && run_dir[dir_len - 1] == '/')
        dir_len--;
    if (dir_len >= sizeof(address.sun_path)) {
        errno = ENAMETOOLONG;
        return false;
    }
    int len = snprintf(address.sun_path, sizeof(address.sun_path), "%.*s%sebpf-process/%s.sock",
                       (int)dir_len, run_dir, dir_len == 1 ? "" : "/", role);
    if (len < 0)
        return false;
    if ((size_t)len >= sizeof(address.sun_path)) {
        errno = ENAMETOOLONG;
        return false;
    }

    int fd = socket(AF_UNIX, SOCK_SEQPACKET | SOCK_NONBLOCK | SOCK_CLOEXEC, 0);
    if (fd < 0)
        return false;

    if (connect(fd, (struct sockaddr *)&address, offsetof(struct sockaddr_un, sun_path) + (size_t)len + 1) != 0)
        goto failed;

    // Authenticate the connected endpoint. A prior pathname check could not
    // identify the peer after concurrent replacement of the pathname.
    struct ucred owner;
    socklen_t owner_size = sizeof(owner);
    if (getsockopt(fd, SOL_SOCKET, SO_PEERCRED, &owner, &owner_size) != 0)
        goto failed;
    if (owner_size != sizeof(owner) || (owner.uid != getuid() && owner.uid != 0)) {
        errno = EPERM;
        goto failed;
    }

    peer->fd = fd;
    peer->generation++;
    return true;

failed: {
    int error = errno;
    close(fd);
    errno = error;
    return false;
}
}

static inline bool ebpf_scope_send(struct ebpf_scope_peer *peer, const char *data, size_t len) {
    if (!len || len > EBPF_SCOPE_PACKET_MAX) {
        errno = EMSGSIZE;
        return false;
    }
    ssize_t sent;
    do {
        sent = send(peer->fd, data, len, MSG_DONTWAIT | MSG_NOSIGNAL);
    } while (sent < 0 && errno == EINTR);
    if (sent == (ssize_t)len)
        return true;
    if (sent < 0 && (errno == EAGAIN || errno == EWOULDBLOCK))
        return false;
    int error = sent < 0 ? errno : EIO;
    ebpf_scope_disconnect(peer);
    errno = error;
    return false;
}

#endif

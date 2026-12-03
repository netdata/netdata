// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_EBPF_PROCESS_SCOPES_H
#define NETDATA_EBPF_PROCESS_SCOPES_H

// Opt-in classification feed for the native Linux process job. The abstract
// socket disappears with its owner; no privileged process creates a pathname.
#include <errno.h>
#include <poll.h>
#include <stdbool.h>
#include <stddef.h>
#include <stdint.h>
#include <stdio.h>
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

    struct sockaddr_un address = { .sun_family = AF_UNIX };
    uid_t uid = getuid();
    int len = snprintf(address.sun_path + 1, sizeof(address.sun_path) - 1,
                       "netdata.ebpf.process.v1.%u.%s", (unsigned)uid, role);
    if (len < 0 || (size_t)len >= sizeof(address.sun_path) - 1)
        return false;

    int fd = socket(AF_UNIX, SOCK_SEQPACKET | SOCK_NONBLOCK | SOCK_CLOEXEC, 0);
    if (fd < 0)
        return false;

    struct ucred owner;
    socklen_t owner_size = sizeof(owner);
    if (connect(fd, (struct sockaddr *)&address, offsetof(struct sockaddr_un, sun_path) + 1 + (size_t)len) != 0 ||
        getsockopt(fd, SOL_SOCKET, SO_PEERCRED, &owner, &owner_size) != 0 || owner_size != sizeof(owner) ||
        (owner.uid != uid && owner.uid != 0)) {
        close(fd);
        return false;
    }

    peer->fd = fd;
    peer->generation++;
    return true;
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

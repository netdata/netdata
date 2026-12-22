// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_SOCKET_H
#define NETDATA_SOCKET_H

#include "../libnetdata.h"

#define ND_CHECK_CANCELLABILITY_WHILE_WAITING_EVERY_MS 100

ssize_t send_timeout(NETDATA_SSL *ssl,int sockfd, void *buf, size_t len, int flags, time_t timeout);
int wait_on_socket_or_cancel_with_timeout(NETDATA_SSL *ssl, int fd, int timeout_ms, short int poll_events, short int *revents);

bool fd_is_socket(int fd);
bool is_socket_closed(int fd);

// Creates a connected socket pair suitable for Windows WSAPoll wakeups.
// POSIX callers may continue to use pipes where that is the established contract.
bool sock_create_loopback_pair(int fds[2]);

// A wake-up channel between threads: fds[0] is the read end, fds[1] the write end.
// A pipe on POSIX; a loopback socket pair on Windows, where poll() (WSAPoll) only accepts sockets.
// cloexec creates the pipe with pipe2(O_CLOEXEC); it is ignored on macOS (no pipe2()) and Windows.
// On failure both ends are -1.
bool nd_wakeup_create(int fds[2], bool nonblock_read, bool nonblock_write, bool cloexec);

// The Windows wake-up sockets are non-blocking at both ends, so a full channel never blocks
// the sender; the POSIX pipes of the same callers block.
#if defined(OS_WINDOWS)
#define ND_WAKEUP_NONBLOCK_ON_WINDOWS true
#else
#define ND_WAKEUP_NONBLOCK_ON_WINDOWS false
#endif
// Closes one end and sets it to -1; an end that is already -1 is left alone.
void nd_wakeup_close(int *fd);
// read()/write() on a wake-up channel end. A non-blocking end that would block fails with EAGAIN.
ssize_t nd_wakeup_write(int fd, const void *buf, size_t size);
ssize_t nd_wakeup_read(int fd, void *buf, size_t size);

// Returns -1 for errors, 0 if TCP_DEFER_ACCEPT is unset, 1 if TCP_DEFER_ACCEPT is set
int sock_set_tcp_defer_accept(int fd, bool defer);

// Returns -1 for errors, 0 if FD_CLOEXEC is unset, 1 if FD_CLOEXEC is set
int sock_setcloexec(int fd, bool cloexec);

// Returns -1 for errors, 0 if O_NONBLOCK is unset, 1 if O_NONBLOCK is set
int sock_setnonblock(int fd, bool nonblock);

// Returns -1 for errors, 0 if SO_REUSEADDR is unset, 1 if SO_REUSEADDR is set
int sock_setreuse_addr(int fd, bool reuse);

// Returns -1 for errors, 0 if SO_REUSEPORT is unset, 1 if SO_REUSEPORT is set
int sock_setreuse_port(int fd, bool reuse);

// Returns -1 for errors, current buffer size if successful
int sock_enlarge_rcv_buf(int fd);

// Returns -1 for errors, current buffer size if successful
int sock_enlarge_snd_buf(int fd);

// returns -1 for errors, 0 if cork is unset, 1 if cork is set
int sock_setcork(int fd, bool cork);

int connection_allowed(int fd, char *client_ip, char *client_host, size_t hostsize,
                              SIMPLE_PATTERN *access_list, const char *patname, int allow_dns);
int accept_socket(int fd, int flags, char *client_ip, size_t ipsize, char *client_port, size_t portsize,
                         char *client_host, size_t hostsize, SIMPLE_PATTERN *access_list, int allow_dns);

#ifndef HAVE_ACCEPT4
int accept4(int sock, struct sockaddr *addr, socklen_t *addrlen, int flags);
#endif /* #ifndef HAVE_ACCEPT4 */

#ifdef SOCK_CLOEXEC
#define DEFAULT_SOCKET_FLAGS SOCK_CLOEXEC
#else
#define DEFAULT_SOCKET_FLAGS 0
#endif

// Portable socket close: Winsock SOCKETs require closesocket(), not CRT close()
#if defined(OS_WINDOWS)
#  define sock_close(fd) closesocket((SOCKET)(fd))
#else
#  define sock_close(fd) close(fd)
#endif


bool ip_to_hostname(const char *ip, char *dst, size_t dst_len);

#endif //NETDATA_SOCKET_H

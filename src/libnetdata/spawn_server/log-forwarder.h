// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_LOG_FORWARDER_H
#define NETDATA_LOG_FORWARDER_H

#include "../common.h"

typedef struct LOG_FORWARDER LOG_FORWARDER;
typedef uint64_t LOG_FORWARDER_TOKEN;

#define LOG_FORWARDER_TOKEN_NONE 0

LOG_FORWARDER *log_forwarder_start(void); // done once, at spawn_server_create()
// Adopt fd (made non-blocking): its lines are logged with cmd as the syslog identifier and pid as the child's pid,
// and the forwarder closes it. On LOG_FORWARDER_TOKEN_NONE the caller still owns fd.
// Callers of add/del must have returned before log_forwarder_stop() is called.
LOG_FORWARDER_TOKEN log_forwarder_add_fd(LOG_FORWARDER *lf, int fd, const char *cmd, pid_t pid);
bool log_forwarder_del_and_close_token(LOG_FORWARDER *lf, LOG_FORWARDER_TOKEN token); // to remove an fd
void log_forwarder_stop(LOG_FORWARDER *lf); // done once, at spawn_server_destroy()

#endif //NETDATA_LOG_FORWARDER_H

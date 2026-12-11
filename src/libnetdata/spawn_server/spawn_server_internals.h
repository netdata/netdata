// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_SPAWN_SERVER_INTERNALS_H
#define NETDATA_SPAWN_SERVER_INTERNALS_H

#include "../libnetdata.h"
#include "spawn_server.h"
#include "spawn_library.h"
#include "log-forwarder.h"

// grace period spawn_server_exec_kill() waits after SIGTERM before escalating to SIGKILL,
// used when the caller passes a non-positive timeout_ms (i.e. no explicit grace)
#define SPAWN_KILL_DEFAULT_GRACE_MS 2000

#if defined(OS_WINDOWS)
#define SPAWN_SERVER_VERSION_WINDOWS 1
// #define SPAWN_SERVER_VERSION_UV 1
// #define SPAWN_SERVER_VERSION_POSIX_SPAWN 1
#else
#define SPAWN_SERVER_VERSION_NOFORK 1
// #define SPAWN_SERVER_VERSION_UV 1
// #define SPAWN_SERVER_VERSION_POSIX_SPAWN 1
#endif

struct spawn_server {
    size_t request_id;
    const char *name;

#if defined(SPAWN_SERVER_VERSION_UV)
    uv_loop_t *loop;
    uv_thread_t thread;
    uv_async_t async;
    bool stopping;

    SPINLOCK spinlock;
    struct work_item *work_queue;
#endif

#if defined(SPAWN_SERVER_VERSION_NOFORK)
    SPAWN_SERVER_OPTIONS options;

    int pipe[2];
    int control_fd;         // creator's private control socket
    int control_peer_fd;    // forked server's private control socket
    pid_t creator_pid;
    pid_t server_pid;
    usec_t request_ack_timeout_ut; // how long a request waits for the server to take its socket
    spawn_request_callback_t cb;

    int argc;
    const char **argv;
#endif

#if defined(SPAWN_SERVER_VERSION_POSIX_SPAWN)
#endif

#if defined(SPAWN_SERVER_VERSION_WINDOWS)
    LOG_FORWARDER *log_forwarder;
#endif
};

struct popen_instance {
    SPAWN_INSTANCE *si;
    bool strict_status;
    FILE *child_stdin_fp;
    FILE *child_stdout_fp;
};

struct spawn_instance {
    size_t request_id;
    int sock;
    int write_fd;       // the child's input pipe, writing side
    int read_fd;        // the child's output pipe, reading side
    int stderr_fd;
    pid_t child_pid;
    bool process_group;

#if defined(SPAWN_SERVER_VERSION_UV)
    uv_process_t process;
    int exit_code;
    uv_sem_t sem;
#endif

#if defined(SPAWN_SERVER_VERSION_NOFORK)
    // The command line, kept client-side so a failure to signal the child can name it. The spawn
    // server has its own copy (SPAWN_REQUEST.cmdline), but the kills are issued from this side and
    // the server logs a command line only at child creation (DEBUG) and at child death - neither of
    // which fires for a child that refuses to die, which is exactly when we need to report it.
    const char *cmdline;
#endif

#if defined(SPAWN_SERVER_VERSION_POSIX_SPAWN)
    const char *cmdline;
    bool exited;
    int waitpid_status;
    struct spawn_instance *prev, *next;
#endif

#if defined(SPAWN_SERVER_VERSION_WINDOWS)
    HANDLE process_handle;
    HANDLE job_handle;  // the child and all its descendants; killed on close until the child exits normally
    DWORD dwProcessId;
    LOG_FORWARDER_TOKEN stderr_log_token;
#endif
};

#endif //NETDATA_SPAWN_SERVER_INTERNALS_H

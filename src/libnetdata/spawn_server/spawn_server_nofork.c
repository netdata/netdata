// SPDX-License-Identifier: GPL-3.0-or-later

#include "spawn_server_internals.h"

#if defined(SPAWN_SERVER_VERSION_NOFORK)

// the child's output pipe, reading side
int spawn_server_instance_read_fd(SPAWN_INSTANCE *si) { return si->read_fd; }

// the child's input pipe, writing side
int spawn_server_instance_write_fd(SPAWN_INSTANCE *si) { return si->write_fd; }

void spawn_server_instance_read_fd_unset(SPAWN_INSTANCE *si) { si->read_fd = -1; }
void spawn_server_instance_write_fd_unset(SPAWN_INSTANCE *si) { si->write_fd = -1; }
pid_t spawn_server_instance_pid(SPAWN_INSTANCE *si) { return si->child_pid; }

pid_t spawn_server_pid(SPAWN_SERVER *server) { return server->server_pid; }

#ifdef __APPLE__
#include <crt_externs.h>
#define environ (*_NSGetEnviron())
#else
extern char **environ;
#endif

static volatile sig_atomic_t spawn_server_exit = false;
static volatile sig_atomic_t spawn_server_sigchld = false;
static SPAWN_REQUEST *spawn_server_requests = NULL;

#define SPAWN_SERVER_IOV_MAX 10

// The server writes this byte on a request socket as soon as it receives it.
#define SPAWN_SERVER_REQUEST_ACK 'A'
#define SPAWN_SERVER_REQUEST_ACK_TIMEOUT_UT (10 * USEC_PER_SEC)

// Use the socketpair flag when the running kernel accepts it. The fallback also
// works on older kernels and BSDs; spawn children explicitly close unwanted FDs.
static bool spawn_server_socketpair(int type, int fds[2]) {
#ifdef SOCK_CLOEXEC
    if(socketpair(AF_UNIX, type | SOCK_CLOEXEC, 0, fds) == 0)
        return true;
    if(errno != EINVAL && errno != EPROTONOSUPPORT)
        return false;
#endif
    if(socketpair(AF_UNIX, type, 0, fds) != 0)
        return false;

    if(sock_setcloexec(fds[0], true) == 1 && sock_setcloexec(fds[1], true) == 1)
        return true;

    int saved_errno = errno;
    close(fds[0]);
    close(fds[1]);
    fds[0] = fds[1] = -1;
    errno = saved_errno;
    return false;
}

// --------------------------------------------------------------------------------------------------------------------
// Encoding and decoding of spawn server request argv type of data

// Function to encode argv or envp
static void* argv_encode(const char **argv, size_t *out_size) {
    size_t buffer_size = 1024; // Initial buffer size
    size_t buffer_used = 0;
    char *buffer = mallocz(buffer_size);

    if(argv) {
        for (const char **p = argv; *p != NULL; p++) {
            if (strlen(*p) == 0)
                continue; // Skip empty strings

            size_t len = strlen(*p) + 1;
            size_t wanted_size = buffer_used + len + 1;

            if (wanted_size >= buffer_size) {
                buffer_size *= 2;

                if(buffer_size < wanted_size)
                    buffer_size = wanted_size;

                buffer = reallocz(buffer, buffer_size);
            }

            memcpy(&buffer[buffer_used], *p, len);
            buffer_used += len;
        }
    }

    buffer[buffer_used++] = '\0'; // Final empty string
    *out_size = buffer_used;

    return buffer;
}

static const char *argv_find_next(const char *ptr, const char *end) {
    return memchr(ptr, '\0', (size_t)(end - ptr));
}

// Function to decode argv or envp
static const char** argv_decode(const char *buffer, size_t size) {
    if(!buffer || !size || buffer[size - 1] != '\0')
        return NULL;

    size_t count = 0;
    const char *ptr = buffer;
    const char *end = buffer + size;
    bool found_final_empty_string = false;
    while (ptr < end) {
        if(*ptr) {
            const char *next = argv_find_next(ptr, end);
            if(!next)
                return NULL;

            count++;
            ptr = next + 1;
        }
        else {
            if(ptr != end - 1)
                return NULL;

            found_final_empty_string = true;
            break;
        }
    }

    if(!found_final_empty_string)
        return NULL;

    const char **argv = mallocz((count + 1) * sizeof(char *));

    ptr = buffer;
    for (size_t i = 0; i < count; i++) {
        argv[i] = ptr;
        ptr = argv_find_next(ptr, end) + 1;
    }
    argv[count] = NULL; // Null-terminate the array

    return argv;
}

// --------------------------------------------------------------------------------------------------------------------
// status reports

typedef enum {
    STATUS_REPORT_NONE = 0,
    STATUS_REPORT_STARTED,
    STATUS_REPORT_FAILED,
    STATUS_REPORT_EXITED,
} STATUS_REPORT;

#define STATUS_REPORT_MAGIC 0xBADA55EE

struct status_report {
    uint32_t magic;
    STATUS_REPORT status;
    union {
        struct {
            pid_t pid;
        } started;

        struct {
            int err_no;
        } failed;

        struct {
            int waitpid_status;
        } exited;
    };
};

static void spawn_server_send_status_success(SPAWN_REQUEST *rq) {
    const struct status_report sr = {
        .magic = STATUS_REPORT_MAGIC,
        .status = STATUS_REPORT_STARTED,
        .started = {
            .pid = rq->pid,
        },
    };

    if(write(rq->sock, &sr, sizeof(sr)) != sizeof(sr))
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
            "SPAWN SERVER: Cannot send success status report for pid %d, request %zu: %s",
            rq->pid, rq->request_id, rq->cmdline);
}

static void spawn_server_send_status_failure(SPAWN_REQUEST *rq) {
    struct status_report sr = {
        .magic = STATUS_REPORT_MAGIC,
        .status = STATUS_REPORT_FAILED,
        .failed = {
            .err_no = errno,
        },
    };

    if(write(rq->sock, &sr, sizeof(sr)) != sizeof(sr))
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
            "SPAWN SERVER: Cannot send failure status report for request %zu: %s",
            rq->request_id, rq->cmdline);
}

static void spawn_server_send_status_exit(SPAWN_REQUEST *rq, int waitpid_status) {
    struct status_report sr = {
        .magic = STATUS_REPORT_MAGIC,
        .status = STATUS_REPORT_EXITED,
        .exited = {
            .waitpid_status = waitpid_status,
        },
    };

    if(write(rq->sock, &sr, sizeof(sr)) != sizeof(sr))
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
            "SPAWN SERVER: Cannot send exit status (%d) report for pid %d, request %zu: %s",
            waitpid_status, rq->pid, rq->request_id, rq->cmdline);
}

// --------------------------------------------------------------------------------------------------------------------
// execute a received request

static void request_free(SPAWN_REQUEST *rq) {
    if(rq->fds[0] != -1) close(rq->fds[0]);
    if(rq->fds[1] != -1) close(rq->fds[1]);
    if(rq->fds[2] != -1) close(rq->fds[2]);
    if(rq->fds[3] != -1) close(rq->fds[3]);
    if(rq->sock != -1) close(rq->sock);
    freez((void *)rq->argv);
    freez((void *)rq->envp);
    freez((void *)rq->data);
    freez((void *)rq->cmdline);
    freez((void *)rq);
}

static bool spawn_external_command(SPAWN_SERVER *server __maybe_unused, SPAWN_REQUEST *rq) {
    // Close custom_fd - it is not needed for exec mode
    if(rq->fds[3] != -1) { close(rq->fds[3]); rq->fds[3] = -1; }

    if(!rq->argv) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: there is no argv pointer to exec");
        return false;
    }

    if(rq->fds[0] == -1 || rq->fds[1] == -1 || rq->fds[2] == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: stdio fds are missing from the request");
        return false;
    }

    CLEAN_BUFFER *wb = argv_to_cmdline_buffer(rq->argv);
    rq->cmdline = strdupz(buffer_tostring(wb));

    posix_spawn_file_actions_t file_actions;
    if (posix_spawn_file_actions_init(&file_actions) != 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: posix_spawn_file_actions_init() failed: %s", rq->cmdline);
        return false;
    }

    posix_spawn_file_actions_adddup2(&file_actions, rq->fds[0], STDIN_FILENO);
    posix_spawn_file_actions_adddup2(&file_actions, rq->fds[1], STDOUT_FILENO);
    posix_spawn_file_actions_adddup2(&file_actions, rq->fds[2], STDERR_FILENO);
    posix_spawn_file_actions_addclose(&file_actions, rq->fds[0]);
    posix_spawn_file_actions_addclose(&file_actions, rq->fds[1]);
    posix_spawn_file_actions_addclose(&file_actions, rq->fds[2]);

    posix_spawnattr_t attr;
    if (posix_spawnattr_init(&attr) != 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: posix_spawnattr_init() failed: %s", rq->cmdline);
        posix_spawn_file_actions_destroy(&file_actions);
        return false;
    }

    // Set the flags to reset the signal mask and signal actions
    sigset_t empty_mask;
    sigemptyset(&empty_mask);
    if (posix_spawnattr_setsigmask(&attr, &empty_mask) != 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: posix_spawnattr_setsigmask() failed: %s", rq->cmdline);
        goto cleanup_attr;
    }

    // POSIX_SPAWN_SETSIGDEF only forces to default the signals that are MEMBERS of the
    // spawn-sigdefault set, and posix_spawnattr_init() leaves that set empty - so the flag alone
    // resets nothing. We must populate it explicitly.
    //
    // This matters because SIG_IGN dispositions survive execve(). netdata ignores SIGPIPE
    // (NETDATA_SIGNAL_IGNORE in src/daemon/signal-handler.c), and without this the child inherits
    // that ignore: closing the child's stdio then yields EPIPE instead of killing it, so a
    // long-running child never exits when we stop reading it.
    //
    // SIGPIPE is the only signal netdata sets to SIG_IGN, so resetting just it is sufficient and
    // keeps us from overriding dispositions we never set (e.g. ones inherited from the service
    // manager). Keep this in sync with signals_waiting[] in src/daemon/signal-handler.c.
    sigset_t default_signals;
    sigemptyset(&default_signals);
    sigaddset(&default_signals, SIGPIPE);
    if (posix_spawnattr_setsigdefault(&attr, &default_signals) != 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: posix_spawnattr_setsigdefault() failed: %s", rq->cmdline);
        goto cleanup_attr;
    }

    short flags = POSIX_SPAWN_SETSIGMASK | POSIX_SPAWN_SETSIGDEF;
    if(rq->type == SPAWN_INSTANCE_TYPE_EXEC_GROUP) {
        // A zero pgroup creates a private group whose ID is the new child PID, atomically.
        if(posix_spawnattr_setpgroup(&attr, 0) != 0)
            goto cleanup_attr;
        flags |= POSIX_SPAWN_SETPGROUP;
    }
    if (posix_spawnattr_setflags(&attr, flags) != 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: posix_spawnattr_setflags() failed: %s", rq->cmdline);
        goto cleanup_attr;
    }

    int fds_to_keep[] = {
        rq->fds[0],
        rq->fds[1],
        rq->fds[2],
        nd_log_systemd_journal_fd(),
    };
    os_close_all_non_std_open_fds_except(fds_to_keep, _countof(fds_to_keep), CLOSE_RANGE_CLOEXEC);

    errno_clear();
    if (posix_spawn(&rq->pid, rq->argv[0], &file_actions, &attr, (char * const *)rq->argv, (char * const *)rq->envp) != 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: posix_spawn() failed: %s", rq->cmdline);

        posix_spawnattr_destroy(&attr);
        posix_spawn_file_actions_destroy(&file_actions);
        return false;
    }

    // Destroy the posix_spawnattr_t and posix_spawn_file_actions_t structures
    posix_spawnattr_destroy(&attr);
    posix_spawn_file_actions_destroy(&file_actions);

    // Close the read end of the stdin pipe and the write end of the stdout pipe in the parent process
    close(rq->fds[0]); rq->fds[0] = -1;
    close(rq->fds[1]); rq->fds[1] = -1;
    close(rq->fds[2]); rq->fds[2] = -1;

    nd_log(NDLS_COLLECTORS, NDLP_DEBUG, "SPAWN SERVER: process created with pid %d: %s", rq->pid, rq->cmdline);
    return true;

cleanup_attr:
    // Shared by the attr-configuration failures above; they all own exactly the same two objects.
    // The request's fds belong to the caller and are closed by request_free().
    posix_spawn_file_actions_destroy(&file_actions);
    posix_spawnattr_destroy(&attr);
    return false;
}

static bool spawn_server_run_callback(SPAWN_SERVER *server __maybe_unused, SPAWN_REQUEST *rq) {
    rq->cmdline = strdupz("callback() function");

    if(server->cb == NULL) {
        errno = ENOSYS;
        return false;
    }

    // Do not let the callback child run the spawn server's private signal handlers before it can reset them.
    sigset_t callback_signals, previous_mask;
    sigemptyset(&callback_signals);
    sigaddset(&callback_signals, SIGTERM);
    sigaddset(&callback_signals, SIGCHLD);

    int mask_rc = pthread_sigmask(SIG_BLOCK, &callback_signals, &previous_mask);
    if(mask_rc != 0) {
        errno = mask_rc;
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Failed to block callback child signals before fork().");
        return false;
    }

    pid_t pid = fork();
    int fork_errno = errno;

    if(pid != 0) {
        mask_rc = pthread_sigmask(SIG_SETMASK, &previous_mask, NULL);
        if(mask_rc != 0) {
            if(pid > 0) {
                kill(pid, SIGKILL);

                while(waitpid(pid, NULL, 0) == -1 && errno == EINTR) { }
            }

            spawn_server_exit = true;
            nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Failed to restore signal mask after callback fork().");
            errno = mask_rc;
            return false;
        }
    }

    if (pid < 0) {
        // fork failed

        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Failed to fork() child for callback.");
        errno = fork_errno;
        return false;
    }
    else if (pid == 0) {
        // the child

        struct sigaction sa = {
            .sa_handler = SIG_DFL,
        };
        sigemptyset(&sa.sa_mask);

        // SIGPIPE is reset too: netdata ignores it, fork() inherits the ignore, and a callback
        // child that keeps running on EPIPE instead of dying cannot be stopped by closing its pipes.
        if(sigaction(SIGTERM, &sa, NULL) == -1 || sigaction(SIGCHLD, &sa, NULL) == -1 ||
           sigaction(SIGPIPE, &sa, NULL) == -1) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Failed to reset callback child signal handlers.");
            _exit(EXIT_FAILURE);
        }

        // The disposition alone is not enough: SIGPIPE is also BLOCKED here. The block is ours, not
        // inherited - spawn_server_event_loop() calls signals_block_all() and unblocks only SIGTERM
        // and SIGCHLD, so previous_mask always carries SIGPIPE blocked, whatever the daemon's mask
        // was. A blocked SIGPIPE makes write() return EPIPE with the signal left pending, so the
        // child would survive a closed pipe exactly as if the disposition were still SIG_IGN.
        // Restore the inherited mask minus SIGPIPE.
        sigset_t child_mask = previous_mask;
        sigdelset(&child_mask, SIGPIPE);

        mask_rc = pthread_sigmask(SIG_SETMASK, &child_mask, NULL);
        if(mask_rc != 0) {
            errno = mask_rc;
            nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Failed to restore callback child signal mask.");
            _exit(EXIT_FAILURE);
        }

        // close the server sockets;
        close(server->control_peer_fd); server->control_peer_fd = -1;
        if(server->pipe[0] != -1) { close(server->pipe[0]); server->pipe[0] = -1; }
        if(server->pipe[1] != -1) { close(server->pipe[1]); server->pipe[1] = -1; }

        // set the process name
        os_setproctitle("spawn-callback", server->argc, server->argv);

        // close all open file descriptors of the parent, but keep ours
        int fds_to_keep[] = {
            rq->fds[0],
            rq->fds[1],
            rq->fds[2],
            rq->fds[3],
            nd_log_systemd_journal_fd(),
        };
        os_close_all_non_std_open_fds_except(fds_to_keep, _countof(fds_to_keep), 0);
        nd_log_reopen_log_files_for_spawn_server("spawn-callback");

        // get the fds from the request
        int stdin_fd = rq->fds[0];
        int stdout_fd = rq->fds[1];
        int stderr_fd = rq->fds[2];
        int custom_fd = rq->fds[3]; (void)custom_fd;

        // change stdio fds to the ones in the request
        if (dup2(stdin_fd, STDIN_FILENO) == -1) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN SERVER: cannot dup2(%d) stdin of request No %zu: %s",
                   stdin_fd, rq->request_id, rq->cmdline);
            exit(EXIT_FAILURE);
        }
        if (dup2(stdout_fd, STDOUT_FILENO) == -1) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN SERVER: cannot dup2(%d) stdin of request No %zu: %s",
                   stdout_fd, rq->request_id, rq->cmdline);
            exit(EXIT_FAILURE);
        }
        if (dup2(stderr_fd, STDERR_FILENO) == -1) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN SERVER: cannot dup2(%d) stderr of request No %zu: %s",
                   stderr_fd, rq->request_id, rq->cmdline);
            exit(EXIT_FAILURE);
        }

        // close the excess fds
        close(stdin_fd); stdin_fd = rq->fds[0] = STDIN_FILENO;
        close(stdout_fd); stdout_fd = rq->fds[1] = STDOUT_FILENO;
        close(stderr_fd); stderr_fd = rq->fds[2] = STDERR_FILENO;

        // overwrite the process environment
        environ = (char **)rq->envp;

        // run the callback and return its code
        exit(server->cb(rq));
    }

    // the parent
    rq->pid = pid;

    return true;
}

static void spawn_server_execute_request(SPAWN_SERVER *server, SPAWN_REQUEST *rq) {
    bool done;
    switch(rq->type) {
        case SPAWN_INSTANCE_TYPE_EXEC_GROUP:
        case SPAWN_INSTANCE_TYPE_EXEC:
            done = spawn_external_command(server, rq);
            break;

        case SPAWN_INSTANCE_TYPE_CALLBACK:
            done = spawn_server_run_callback(server, rq);
            break;

        default:
            errno = EINVAL;
            done = false;
            break;
    }

    if(!done) {
        spawn_server_send_status_failure(rq);
        request_free(rq);
        return;
    }

    // let the parent know
    spawn_server_send_status_success(rq);

    // do not keep data we don't need at the parent
    freez((void *)rq->envp); rq->envp = NULL;
    freez((void *)rq->argv); rq->argv = NULL;
    freez((void *)rq->data); rq->data = NULL;
    rq->data_size = 0;

    // do not keep fds we don't need at the parent
    if(rq->fds[0] != -1) { close(rq->fds[0]); rq->fds[0] = -1; }
    if(rq->fds[1] != -1) { close(rq->fds[1]); rq->fds[1] = -1; }
    if(rq->fds[2] != -1) { close(rq->fds[2]); rq->fds[2] = -1; }
    if(rq->fds[3] != -1) { close(rq->fds[3]); rq->fds[3] = -1; }

    // keep it in the list
    DOUBLE_LINKED_LIST_APPEND_ITEM_UNSAFE(spawn_server_requests, rq, prev, next);
}

// --------------------------------------------------------------------------------------------------------------------
// Sending and receiving requests

typedef enum __attribute__((packed)) {
    SPAWN_SERVER_MSG_INVALID = 0,
    SPAWN_SERVER_MSG_REQUEST,
} SPAWN_SERVER_MSG;

static void spawn_server_close_received_fds(void *control, size_t controllen) {
    const size_t header_len = CMSG_LEN(0);

    if(!control || controllen < header_len)
        return;

    unsigned char *current = control;
    size_t remaining = controllen;

    while(remaining >= header_len) {
        struct cmsghdr *cmsg = (struct cmsghdr *)current;
        if(cmsg->cmsg_len < header_len)
            break;

        if(cmsg->cmsg_level != SOL_SOCKET || cmsg->cmsg_type != SCM_RIGHTS ||
           cmsg->cmsg_len < CMSG_LEN(sizeof(int)))
            goto next_cmsg;

        uintptr_t data_start = (uintptr_t)CMSG_DATA(cmsg);
        uintptr_t control_end = (uintptr_t)current + remaining;
        if(data_start < (uintptr_t)current || data_start >= control_end)
            goto next_cmsg;

        size_t fd_bytes = cmsg->cmsg_len - CMSG_LEN(0);
        size_t available_bytes = control_end - data_start;
        if(fd_bytes > available_bytes)
            fd_bytes = available_bytes;

        int *fds = (int *)(void *)data_start;
        for(size_t i = 0; i < fd_bytes / sizeof(int); i++)
            close(fds[i]);

next_cmsg:
        if(cmsg->cmsg_len > remaining)
            break;

        size_t next_cmsg_len = CMSG_SPACE(cmsg->cmsg_len - header_len);
        if(!next_cmsg_len || next_cmsg_len > remaining)
            break;

        current += next_cmsg_len;
        remaining -= next_cmsg_len;
    }
}

static bool spawn_server_iov_total_size(const struct iovec *iov, size_t iovlen, size_t *total) {
    size_t bytes = 0;

    for(size_t i = 0; i < iovlen; i++) {
        if(unlikely(iov[i].iov_len > SIZE_MAX - bytes))
            return false;

        bytes += iov[i].iov_len;
    }

    *total = bytes;
    return true;
}

static void spawn_server_iov_advance(struct iovec *iov, size_t iovlen, size_t *first, size_t bytes) {
    while(bytes && *first < iovlen) {
        if(bytes < iov[*first].iov_len) {
            iov[*first].iov_base = (char *)iov[*first].iov_base + bytes;
            iov[*first].iov_len -= bytes;
            return;
        }

        bytes -= iov[*first].iov_len;
        (*first)++;
    }
}

static bool spawn_server_recvmsg_fully(int sock, const struct iovec *iov, size_t iovlen,
                                       void *control, size_t controllen, size_t *received_controllen,
                                       const char *description) {
    if(received_controllen)
        *received_controllen = 0;

    if(unlikely(iovlen > SPAWN_SERVER_IOV_MAX)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN SERVER: cannot recvmsg() %s: too many iovecs (%zu)",
               description, iovlen);
        return false;
    }

    struct iovec pending[SPAWN_SERVER_IOV_MAX];
    memcpy(pending, iov, sizeof(*iov) * iovlen);

    size_t remaining;
    if(unlikely(!spawn_server_iov_total_size(pending, iovlen, &remaining))) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN SERVER: cannot recvmsg() %s: iovec byte count overflows",
               description);
        return false;
    }

    size_t first = 0;
    size_t control_received = 0;

    while(remaining) {
        struct msghdr msg = {
            .msg_iov = &pending[first],
            .msg_iovlen = iovlen - first,
        };

        if(control && !control_received) {
            msg.msg_control = control;
            msg.msg_controllen = controllen;
        }

        ssize_t bytes = recvmsg(sock, &msg, 0);
        if(bytes < 0) {
            if(errno == EINTR)
                continue;

            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN SERVER: failed to recvmsg() %s.",
                   description);
            spawn_server_close_received_fds(control, control_received);
            return false;
        }

        if(bytes == 0) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN SERVER: peer closed socket while receiving %s.",
                   description);
            spawn_server_close_received_fds(control, control_received);
            return false;
        }

        if(msg.msg_flags & MSG_CTRUNC) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN SERVER: received truncated control message while receiving %s.",
                   description);
            spawn_server_close_received_fds(control, msg.msg_controllen);
            return false;
        }

        if(control && !control_received && msg.msg_controllen)
            control_received = msg.msg_controllen;

        if(unlikely((size_t)bytes > remaining)) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN SERVER: recvmsg() returned more bytes than requested while receiving %s.",
                   description);
            spawn_server_close_received_fds(control, control_received);
            return false;
        }

        spawn_server_iov_advance(pending, iovlen, &first, (size_t)bytes);
        remaining -= (size_t)bytes;
    }

    if(received_controllen)
        *received_controllen = control_received;

    return true;
}

static bool spawn_server_sendmsg_fully(int sock, const struct iovec *iov, size_t iovlen,
                                       void *control, size_t controllen, const char *description) {
    if(unlikely(iovlen > SPAWN_SERVER_IOV_MAX)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: cannot sendmsg() %s: too many iovecs (%zu)",
               description, iovlen);
        return false;
    }

    struct iovec pending[SPAWN_SERVER_IOV_MAX];
    memcpy(pending, iov, sizeof(*iov) * iovlen);

    size_t remaining;
    if(unlikely(!spawn_server_iov_total_size(pending, iovlen, &remaining))) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: cannot sendmsg() %s: iovec byte count overflows",
               description);
        return false;
    }

    size_t first = 0;
    bool control_sent = !control || !controllen;

    while(remaining) {
        struct msghdr msg = {
            .msg_iov = &pending[first],
            .msg_iovlen = iovlen - first,
        };

        if(!control_sent) {
            msg.msg_control = control;
            msg.msg_controllen = controllen;
        }

        ssize_t bytes = sendmsg(sock, &msg, 0);
        if(bytes < 0) {
            if(errno == EINTR)
                continue;

            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN PARENT: failed to sendmsg() %s.",
                   description);
            return false;
        }

        if(bytes == 0) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN PARENT: sendmsg() made no progress while sending %s.",
                   description);
            return false;
        }

        control_sent = true;

        if(unlikely((size_t)bytes > remaining)) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                   "SPAWN PARENT: sendmsg() returned more bytes than requested while sending %s.",
                   description);
            return false;
        }

        spawn_server_iov_advance(pending, iovlen, &first, (size_t)bytes);
        remaining -= (size_t)bytes;
    }

    return true;
}

// One datagram carries one descriptor. No stream framing or cross-thread lock is
// needed: each sendmsg is one record, and request data uses its own stream pair.
static bool spawn_server_send_control_fd(int control_fd, int request_fd) {
    char marker = 'R';
    struct iovec iov = { .iov_base = &marker, .iov_len = sizeof(marker) };
    char control[CMSG_SPACE(sizeof(int))] __attribute__((aligned(sizeof(size_t))));
    struct msghdr msg = { .msg_iov = &iov, .msg_iovlen = 1,
                          .msg_control = control, .msg_controllen = sizeof(control) };
    struct cmsghdr *cmsg = CMSG_FIRSTHDR(&msg);
    cmsg->cmsg_level = SOL_SOCKET;
    cmsg->cmsg_type = SCM_RIGHTS;
    cmsg->cmsg_len = CMSG_LEN(sizeof(int));
    memcpy(CMSG_DATA(cmsg), &request_fd, sizeof(request_fd));

    // The server can be stuck receiving another caller's incomplete request.
    // Do not let a full control queue block every other calling thread forever.
    usec_t deadline = now_monotonic_usec() + 2 * USEC_PER_SEC;
    for(;;) {
#ifdef MSG_NOSIGNAL
        ssize_t sent = sendmsg(control_fd, &msg, MSG_NOSIGNAL);
#else
        ssize_t sent = sendmsg(control_fd, &msg, 0);
#endif
        if(sent == sizeof(marker))
            return true;
        int send_errno = sent < 0 ? errno : 0;
        if(send_errno == EINTR)
            continue;

        bool queue_full = send_errno == EAGAIN || send_errno == EWOULDBLOCK;
#if defined(OS_MACOS) || defined(OS_FREEBSD)
        // A full datagram queue reports ENOBUFS here, and POLLOUT does not wait for room.
        bool no_buffers = send_errno == ENOBUFS;
        queue_full = queue_full || no_buffers;
#endif

        if(queue_full) {
            if(now_monotonic_usec() >= deadline) {
                errno = ETIMEDOUT;
                break;
            }
#if defined(OS_MACOS) || defined(OS_FREEBSD)
            if(no_buffers) {
                sleep_usec(10 * USEC_PER_MS);
                continue;
            }
#endif
            struct pollfd pfd = { .fd = control_fd, .events = POLLOUT };
            if(poll(&pfd, 1, 100) < 0 && errno != EINTR)
                break;
            continue;
        }
        break;
    }

    nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: cannot pass request socket to spawn server");
    return false;
}

static int spawn_server_receive_control_fd(int control_fd) {
    char marker = 0;
    struct iovec iov = { .iov_base = &marker, .iov_len = sizeof(marker) };
    char control[CMSG_SPACE(sizeof(int) * 4)] __attribute__((aligned(sizeof(size_t))));
    struct msghdr msg = { .msg_iov = &iov, .msg_iovlen = 1,
                          .msg_control = control, .msg_controllen = sizeof(control) };
    ssize_t received;
    do {
        received = recvmsg(control_fd, &msg, 0);
    } while(received < 0 && errno == EINTR);

    if(received < 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: cannot receive control message");
        return -1;
    }

    struct cmsghdr *cmsg = CMSG_FIRSTHDR(&msg);
    if(received != sizeof(marker) || marker != 'R' || (msg.msg_flags & (MSG_TRUNC | MSG_CTRUNC)) ||
       !cmsg || cmsg->cmsg_level != SOL_SOCKET || cmsg->cmsg_type != SCM_RIGHTS ||
       cmsg->cmsg_len != CMSG_LEN(sizeof(int)) || CMSG_NXTHDR(&msg, cmsg)) {
        spawn_server_close_received_fds(control, msg.msg_controllen);
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: invalid control message");
        return -1;
    }

    int request_fd;
    memcpy(&request_fd, CMSG_DATA(cmsg), sizeof(request_fd));
    if(sock_setcloexec(request_fd, true) != 1) {
        close(request_fd);
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: cannot set close-on-exec on request socket");
        return -1;
    }

    // Tell the creator we hold the socket, so it can close its copy. A creator
    // that already gave up has closed both ends, and this write fails.
    char ack = SPAWN_SERVER_REQUEST_ACK;
    ssize_t written;
    do {
        written = write(request_fd, &ack, sizeof(ack));
    } while(written < 0 && errno == EINTR);

    if(written != sizeof(ack)) {
        close(request_fd);
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: cannot acknowledge request socket");
        return -1;
    }

    return request_fd;
}

// The creator keeps its copy of the request socket until the server has it.
// macOS garbage-collects a unix socket that is referenced only by a message
// queued on another socket which is not itself in transit, such as the control
// channel: the queued request is flushed and the server reads end-of-file.
static bool spawn_server_wait_request_ack(SPAWN_SERVER *server, int sock) {
    usec_t deadline = now_monotonic_usec() + server->request_ack_timeout_ut;
    struct pollfd fds[2] = {
        { .fd = sock, .events = POLLIN },
        // the server holds the only write end of the status pipe: any event means it exited
        { .fd = server->pipe[0], .events = POLLIN },
    };

    for(;;) {
        usec_t now = now_monotonic_usec();
        if(now >= deadline) {
            errno = ETIMEDOUT;
            break;
        }

        int ret = poll(fds, 2, (int)((deadline - now + USEC_PER_MS - 1) / USEC_PER_MS));
        if(ret < 0) {
            if(errno == EINTR)
                continue;
            break;
        }

        if(fds[0].revents) {
            char ack = 0;
            ssize_t bytes;
            do {
                bytes = read(sock, &ack, sizeof(ack));
            } while(bytes < 0 && errno == EINTR);

            if(bytes == sizeof(ack) && ack == SPAWN_SERVER_REQUEST_ACK)
                return true;

            if(bytes >= 0)
                errno = bytes ? EPROTO : EPIPE;
            break;
        }

        if(fds[1].revents) {
            errno = EPIPE;
            break;
        }
    }

    nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: spawn server did not take the request socket");
    return false;
}

static bool spawn_server_send_request(SPAWN_REQUEST *request) {
    bool ret = false;

    size_t env_size = 0;
    size_t argv_size = 0;

    void *encoded_env = argv_encode(request->envp, &env_size);
    void *encoded_argv = argv_encode(request->argv, &argv_size);

    struct msghdr msg = {0};
    struct cmsghdr *cmsg;
    SPAWN_SERVER_MSG msg_type = SPAWN_SERVER_MSG_REQUEST;
    char cmsgbuf[CMSG_SPACE(sizeof(int) * SPAWN_SERVER_TRANSFER_FDS)] __attribute__((aligned(sizeof(size_t))));
    struct iovec iov[SPAWN_SERVER_IOV_MAX];

    // We send 1 request with 9 iovec in it
    // The request will be received in 2 parts
    // 1. the first 6 iovec which include the sizes of the memory allocations required
    // 2. the last 3 iovec which require the memory allocations to be received

    iov[0].iov_base = &msg_type;
    iov[0].iov_len = sizeof(msg_type);

    iov[1].iov_base = &request->request_id;
    iov[1].iov_len = sizeof(request->request_id);

    iov[2].iov_base = &env_size;
    iov[2].iov_len = sizeof(env_size);

    iov[3].iov_base = &argv_size;
    iov[3].iov_len = sizeof(argv_size);

    iov[4].iov_base = &request->data_size;
    iov[4].iov_len = sizeof(request->data_size);

    iov[5].iov_base = &request->type;
    iov[5].iov_len = sizeof(request->type);

    iov[6].iov_base = encoded_env;
    iov[6].iov_len = env_size;

    iov[7].iov_base = encoded_argv;
    iov[7].iov_len = argv_size;

    iov[8].iov_base = (char *)request->data;
    iov[8].iov_len = request->data_size;

    msg.msg_control = cmsgbuf;
    msg.msg_controllen = CMSG_SPACE(sizeof(int) * SPAWN_SERVER_TRANSFER_FDS);

    cmsg = CMSG_FIRSTHDR(&msg);
    cmsg->cmsg_level = SOL_SOCKET;
    cmsg->cmsg_type = SCM_RIGHTS;
    cmsg->cmsg_len = CMSG_LEN(sizeof(int) * SPAWN_SERVER_TRANSFER_FDS);

    memcpy(CMSG_DATA(cmsg), request->fds, sizeof(int) * SPAWN_SERVER_TRANSFER_FDS);

    if(!spawn_server_sendmsg_fully(request->sock, iov, 9, cmsgbuf, CMSG_SPACE(sizeof(int) * SPAWN_SERVER_TRANSFER_FDS),
                                   "request to spawn server"))
        goto cleanup;

    ret = true;
    // fprintf(stderr, "PARENT: sent request %zu on socket %d (fds: %d, %d, %d, %d) from tid %d\n",
    //     request->request_id, request->socket, request->fds[0], request->fds[1], request->fds[2], request->fds[3], os_gettid());

cleanup:
    freez(encoded_env);
    freez(encoded_argv);
    return ret;
}

static void spawn_server_receive_request(int sock, SPAWN_SERVER *server) {
    struct msghdr msg = {0};
    struct iovec iov[6];
    SPAWN_SERVER_MSG msg_type = SPAWN_SERVER_MSG_INVALID;
    size_t request_id;
    size_t env_size;
    size_t argv_size;
    size_t data_size;
    SPAWN_INSTANCE_TYPE type;
    char cmsgbuf[CMSG_SPACE(sizeof(int) * SPAWN_SERVER_TRANSFER_FDS)] __attribute__((aligned(sizeof(size_t))));
    char *envp_encoded = NULL, *argv_encoded = NULL, *data = NULL;
    const char **envp_decoded = NULL, **argv_decoded = NULL;
    int stdin_fd = -1, stdout_fd = -1, stderr_fd = -1, custom_fd = -1;

    // First recvmsg() to read sizes and control message
    iov[0].iov_base = &msg_type;
    iov[0].iov_len = sizeof(msg_type);

    iov[1].iov_base = &request_id;
    iov[1].iov_len = sizeof(request_id);

    iov[2].iov_base = &env_size;
    iov[2].iov_len = sizeof(env_size);

    iov[3].iov_base = &argv_size;
    iov[3].iov_len = sizeof(argv_size);

    iov[4].iov_base = &data_size;
    iov[4].iov_len = sizeof(data_size);

    iov[5].iov_base = &type;
    iov[5].iov_len = sizeof(type);

    msg.msg_iov = iov;
    msg.msg_iovlen = 6;
    msg.msg_control = cmsgbuf;
    msg.msg_controllen = sizeof(cmsgbuf);

    memset(cmsgbuf, 0, sizeof(cmsgbuf));
    size_t received_controllen = 0;
    if(!spawn_server_recvmsg_fully(sock, iov, 6, cmsgbuf, sizeof(cmsgbuf), &received_controllen,
                                   "the first part of the request")) {
        close(sock);
        return;
    }

    if(msg_type != SPAWN_SERVER_MSG_REQUEST) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN SERVER: invalid request message type %u. Rejecting request.",
               (unsigned)msg_type);
        spawn_server_close_received_fds(cmsgbuf, received_controllen);
        close(sock);
        return;
    }

    msg.msg_controllen = received_controllen;

    // Extract file descriptors from control message
    struct cmsghdr *cmsg = CMSG_FIRSTHDR(&msg);
    if (cmsg == NULL || cmsg->cmsg_len != CMSG_LEN(sizeof(int) * SPAWN_SERVER_TRANSFER_FDS)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN SERVER: Received invalid control message (expected %zu bytes, received %zu bytes)",
               (size_t)(CMSG_LEN(sizeof(int) * SPAWN_SERVER_TRANSFER_FDS)), (size_t)(cmsg?cmsg->cmsg_len:0));
        spawn_server_close_received_fds(cmsgbuf, received_controllen);
        close(sock);
        return;
    }

    if (cmsg->cmsg_level != SOL_SOCKET || cmsg->cmsg_type != SCM_RIGHTS) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Received unexpected control message type.");
        spawn_server_close_received_fds(cmsgbuf, received_controllen);
        close(sock);
        return;
    }

    int *fds = (int *)CMSG_DATA(cmsg);
    stdin_fd = fds[0];
    stdout_fd = fds[1];
    stderr_fd = fds[2];
    custom_fd = fds[3];

    if (stdin_fd < 0 || stdout_fd < 0 || stderr_fd < 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
            "SPAWN SERVER: invalid file descriptors received, stdin = %d, stdout = %d, stderr = %d",
            stdin_fd, stdout_fd, stderr_fd);
        goto cleanup;
    }

    if((type == SPAWN_INSTANCE_TYPE_EXEC || type == SPAWN_INSTANCE_TYPE_EXEC_GROUP) &&
       !(server->options & SPAWN_SERVER_OPTION_EXEC)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
            "SPAWN SERVER: Request %zu wants to exec, but exec is not allowed for this spawn server. "
            "Rejecting request.",
            request_id);
        goto cleanup;
    }

    if(type == SPAWN_INSTANCE_TYPE_CALLBACK && !(server->options & SPAWN_SERVER_OPTION_CALLBACK)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
            "SPAWN SERVER: Request %zu wants to run a callback, but callbacks are not allowed for this spawn server. "
            "Rejecting request.",
            request_id);
        goto cleanup;
    }

    if(env_size == 0 || argv_size == 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN SERVER: invalid encoded request sizes, env = %zu, argv = %zu",
               env_size, argv_size);
        goto cleanup;
    }

    // Second recvmsg() to read buffer contents
    iov[0].iov_base = envp_encoded = mallocz(env_size);
    iov[0].iov_len = env_size;
    iov[1].iov_base = argv_encoded = mallocz(argv_size);
    iov[1].iov_len = argv_size;
    iov[2].iov_base = data = data_size ? mallocz(data_size) : NULL;
    iov[2].iov_len = data_size;

    msg.msg_iov = iov;
    msg.msg_iovlen = data_size ? 3 : 2;
    msg.msg_control = NULL;
    msg.msg_controllen = 0;

    if(!spawn_server_recvmsg_fully(sock, iov, msg.msg_iovlen, NULL, 0, NULL,
                                   "the second part of the request"))
        goto cleanup;

    envp_decoded = argv_decode(envp_encoded, env_size);
    argv_decoded = argv_decode(argv_encoded, argv_size);
    if(!envp_decoded || !argv_decoded) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN SERVER: received malformed encoded argv/envp buffers for request %zu",
               request_id);
        goto cleanup;
    }

    // fprintf(stderr, "SPAWN SERVER: received request %zu (fds: %d, %d, %d, %d)\n", request_id,
    //     stdin_fd, stdout_fd, stderr_fd, custom_fd);

    SPAWN_REQUEST *rq = mallocz(sizeof(*rq));
    *rq = (SPAWN_REQUEST){
        .pid = 0,
        .request_id = request_id,
        .sock = sock,
        .fds = {
            [0] = stdin_fd,
            [1] = stdout_fd,
            [2] = stderr_fd,
            [3] = custom_fd,
        },
        .envp = envp_decoded,
        .argv = argv_decoded,
        .data = data,
        .data_size = data_size,
        .type = type
    };
    envp_decoded = NULL;
    argv_decoded = NULL;

    // all allocations given to the request are now handled by this
    spawn_server_execute_request(server, rq);

    // since we make rq->argv and rq->environment NULL when we keep it,
    // we don't need these anymore.
    freez(envp_encoded);
    freez(argv_encoded);
    return;

cleanup:
    close(sock);
    if(stdin_fd != -1) close(stdin_fd);
    if(stdout_fd != -1) close(stdout_fd);
    if(stderr_fd != -1) close(stderr_fd);
    if(custom_fd != -1) close(custom_fd);
    freez((void *)envp_decoded);
    freez((void *)argv_decoded);
    freez(envp_encoded);
    freez(argv_encoded);
    freez(data);
}

// --------------------------------------------------------------------------------------------------------------------
// the spawn server main event loop

static void spawn_server_sigchld_handler(int signo __maybe_unused) {
    spawn_server_sigchld = true;
}

static void spawn_server_sigterm_handler(int signo __maybe_unused) {
    spawn_server_exit = true;
}

static SPAWN_REQUEST *find_request_by_pid(pid_t pid) {
    for(SPAWN_REQUEST *rq = spawn_server_requests; rq ;rq = rq->next)
        if(rq->pid == pid)
            return rq;

    return NULL;
}

static void spawn_server_process_sigchld(void) {
    // nd_log(NDLS_COLLECTORS, NDLP_INFO, "SPAWN SERVER: checking for exited children");

    spawn_server_sigchld = false;

    int status;
    pid_t pid;

    // Observe without reaping: an owned zombie pins its PID/group identity until cleanup.
    for(;;) {
        siginfo_t info = { 0 };
        if(waitid(P_ALL, 0, &info, WEXITED | WNOHANG | WNOWAIT) == -1) {
            if(errno == EINTR) continue;
            break;
        }
        if(!info.si_pid) break;
        pid = info.si_pid;
        SPAWN_REQUEST *rq = find_request_by_pid(pid);
        if(rq && rq->type == SPAWN_INSTANCE_TYPE_EXEC_GROUP) {
            // The leader can exit with descendants still holding stdout. Kill them before
            // releasing its identity; never signal a saved numeric PGID after waitpid().
            if(!rq->group_kill_sent && kill(-pid, SIGKILL) != 0 && errno != ESRCH) {
                ND_LOG_FIELD_PRIORITY priority = NDLP_ERR;
#if defined(OS_MACOS)
                // Darwin returns EPERM for a group containing only its zombie leader.
                // Live-group TERM/KILL failures remain errors in the cancellation path.
                if(errno == EPERM) priority = NDLP_DEBUG;
#endif
                nd_log(NDLS_COLLECTORS, priority,
                       "SPAWN SERVER: cannot clean group %d for request %zu: %s",
                       pid, rq->request_id, strerror(errno));
            }
        }
        pid_t reaped;
        do { reaped = waitpid(pid, &status, 0); } while(reaped == -1 && errno == EINTR);
        if(reaped != pid) break;
        errno_clear();
        size_t request_id = rq ? rq->request_id : 0;
        bool send_report_remove_request = false;

        if(WIFEXITED(status)) {
            if(WEXITSTATUS(status))
                nd_log(NDLS_COLLECTORS, NDLP_WARNING,
                    "SPAWN SERVER: child with pid %d (request %zu) exited with exit code %d: %s",
                    pid, request_id, WEXITSTATUS(status), rq ? rq->cmdline : "[request not found]");
            send_report_remove_request = true;
        }
        else if(WIFSIGNALED(status)) {
            // SIGPIPE and SIGTERM are how we stop children on purpose: we close their pipes, or we
            // signal them. spawn_popen_status_rc() already reports both as a clean exit (rc 0), so
            // they are not warnings here either - otherwise every recycled plugin logs one.
            int sig = WTERMSIG(status);
            ND_LOG_FIELD_PRIORITY prio =
                (sig == SIGPIPE || sig == SIGTERM) ? NDLP_DEBUG : NDLP_WARNING;

            if(WCOREDUMP(status))
                nd_log(NDLS_COLLECTORS, NDLP_WARNING,
                    "SPAWN SERVER: child with pid %d (request %zu) coredump'd due to signal %d: %s",
                    pid, request_id, sig, rq ? rq->cmdline : "[request not found]");
            else
                nd_log(NDLS_COLLECTORS, prio,
                    "SPAWN SERVER: child with pid %d (request %zu) killed by signal %d: %s",
                    pid, request_id, sig, rq ? rq->cmdline : "[request not found]");
            send_report_remove_request = true;
        }
        else if(WIFSTOPPED(status)) {
            nd_log(NDLS_COLLECTORS, NDLP_WARNING,
                "SPAWN SERVER: child with pid %d (request %zu) stopped due to signal %d: %s",
                pid, request_id, WSTOPSIG(status), rq ? rq->cmdline : "[request not found]");
            send_report_remove_request = false;
        }
        else if(WIFCONTINUED(status)) {
            nd_log(NDLS_COLLECTORS, NDLP_WARNING,
                "SPAWN SERVER: child with pid %d (request %zu) continued due to signal %d: %s",
                pid, request_id, SIGCONT, rq ? rq->cmdline : "[request not found]");
            send_report_remove_request = false;
        }
        else {
            nd_log(NDLS_COLLECTORS, NDLP_WARNING,
                "SPAWN SERVER: child with pid %d (request %zu) reports unhandled status: %s",
                pid, request_id, rq ? rq->cmdline : "[request not found]");
            send_report_remove_request = false;
        }

        if(send_report_remove_request && rq) {
            spawn_server_send_status_exit(rq, status);
            DOUBLE_LINKED_LIST_REMOVE_ITEM_UNSAFE(spawn_server_requests, rq, prev, next);
            request_free(rq);
        }
    }
}

// A half-close on the request's own socket asks for cancellation. The server alone owns
// both signalling and reaping, so a delayed cancellation can never target a recycled PID.
static void spawn_server_cancel_groups(void) {
    usec_t now = now_monotonic_usec();
    for(SPAWN_REQUEST *rq = spawn_server_requests; rq; rq = rq->next) {
        if(rq->type != SPAWN_INSTANCE_TYPE_EXEC_GROUP || rq->group_kill_sent)
            continue;
        if(!rq->group_kill_deadline_ut) {
            char unused;
            ssize_t rc = recv(rq->sock, &unused, 1, MSG_DONTWAIT);
            if(rc < 0 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR))
                continue;
            if(kill(-rq->pid, SIGTERM) != 0 && errno != ESRCH)
                nd_log(NDLS_COLLECTORS, NDLP_ERR,
                       "SPAWN SERVER: cannot terminate group %d for request %zu: %s",
                       rq->pid, rq->request_id, strerror(errno));
            rq->group_kill_deadline_ut = now + SPAWN_KILL_DEFAULT_GRACE_MS * USEC_PER_MS;
        }
        else if(now >= rq->group_kill_deadline_ut) {
            if(kill(-rq->pid, SIGKILL) != 0 && errno != ESRCH)
                nd_log(NDLS_COLLECTORS, NDLP_ERR,
                       "SPAWN SERVER: cannot kill group %d for request %zu: %s",
                       rq->pid, rq->request_id, strerror(errno));
            rq->group_kill_sent = true;
        }
    }
}

static void spawn_server_signal_all_children(int signo) {
    for(SPAWN_REQUEST *rq = spawn_server_requests; rq ; rq = rq->next) {
        if(kill(rq->type == SPAWN_INSTANCE_TYPE_EXEC_GROUP ? -rq->pid : rq->pid, signo) != 0)
            nd_log(NDLS_COLLECTORS, signo == SIGKILL ? NDLP_ERR : NDLP_WARNING,
                   "SPAWN SERVER: failed to send signal %d to child pid %d (request %zu): %s",
                   signo, rq->pid, rq->request_id, strerror(errno));
    }
}

static bool spawn_server_wait_for_children_to_exit(usec_t timeout_ut) {
    usec_t deadline_ut = now_monotonic_usec() + timeout_ut;

    while(spawn_server_requests) {
        spawn_server_process_sigchld();
        if(!spawn_server_requests)
            return true;

        if(now_monotonic_usec() >= deadline_ut)
            return false;

        sleep_usec(10 * USEC_PER_MS);
    }

    return true;
}

static int spawn_server_event_loop(SPAWN_SERVER *server) {
    int pipe_fd = server->pipe[1];
    close(server->pipe[0]); server->pipe[0] = -1;

    signals_block_all();
    int wanted_signals[] = {SIGTERM, SIGCHLD};
    signals_unblock(wanted_signals, _countof(wanted_signals));

    // Set up the signal handler for SIGCHLD and SIGTERM
    struct sigaction sa;
    sa.sa_handler = spawn_server_sigchld_handler;
    sigemptyset(&sa.sa_mask);
    sa.sa_flags = SA_RESTART | SA_NOCLDSTOP;
    if (sigaction(SIGCHLD, &sa, NULL) == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: sigaction() failed for SIGCHLD");
        return 1;
    }

    sa.sa_handler = spawn_server_sigterm_handler;
    if (sigaction(SIGTERM, &sa, NULL) == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: sigaction() failed for SIGTERM");
        return 1;
    }

    struct status_report sr = {
        .status = STATUS_REPORT_STARTED,
        .started = {
            .pid = getpid(),
        },
    };
    if (write(pipe_fd, &sr, sizeof(sr)) != sizeof(sr)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: failed to write initial status report.");
        return 1;
    }

    struct pollfd fds[2];
    fds[0].fd = server->control_peer_fd;
    fds[0].events = POLLIN;
    fds[1].fd = pipe_fd;
    fds[1].events = POLLHUP | POLLERR;

    while(!spawn_server_exit) {
        spawn_server_cancel_groups();
        int ret = poll(fds, 2, 500);
        if (spawn_server_sigchld || ret == 0) {
            spawn_server_process_sigchld();
            errno_clear();

            if(ret == -1 || ret == 0)
                continue;
        }

        if (ret == -1) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: poll() failed");
            break;
        }

        if (fds[1].revents & (POLLHUP|POLLERR)) {
            // Pipe has been closed (parent has exited)
            nd_log(NDLS_COLLECTORS, NDLP_DEBUG, "SPAWN SERVER: Parent process closed socket (exited?)");
            break;
        }

        if (fds[0].revents & POLLIN) {
            int sock = spawn_server_receive_control_fd(server->control_peer_fd);
            if(sock != -1)
                spawn_server_receive_request(sock, server);
        }

        if(fds[0].revents & (POLLHUP | POLLERR | POLLNVAL))
            break;
    }

    // Cleanup before exiting
    // stop all children
    if(spawn_server_requests) {
        spawn_server_signal_all_children(SIGTERM);

        if(!spawn_server_wait_for_children_to_exit((usec_t)SPAWN_KILL_DEFAULT_GRACE_MS * USEC_PER_MS)) {
            nd_log(NDLS_COLLECTORS, NDLP_WARNING,
                   "SPAWN SERVER: children did not exit after SIGTERM; sending SIGKILL");

            spawn_server_signal_all_children(SIGKILL);

            if(!spawn_server_wait_for_children_to_exit((usec_t)SPAWN_KILL_DEFAULT_GRACE_MS * USEC_PER_MS))
                nd_log(NDLS_COLLECTORS, NDLP_ERR,
                       "SPAWN SERVER: giving up waiting for children after SIGKILL");
        }
    }

    return 0;
}

// --------------------------------------------------------------------------------------------------------------------
// management of the spawn server

void spawn_server_destroy(SPAWN_SERVER *server) {
    if(!server) return;
    if(server->pipe[0] != -1) close(server->pipe[0]);
    if(server->pipe[1] != -1) close(server->pipe[1]);
    if(server->control_fd != -1) close(server->control_fd);
    if(server->control_peer_fd != -1) close(server->control_peer_fd);

    if(server->server_pid) {
        kill(server->server_pid, SIGTERM);
        waitpid(server->server_pid, NULL, 0);
    }

    freez((void *)server->name);
    freez(server);
}

static void replace_stdio_with_dev_null() {
    // we cannot log in this function - the logger is not yet initialized after fork()

    int dev_null_fd = open("/dev/null", O_RDWR);
    if (dev_null_fd == -1) {
        // nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Failed to open /dev/null: %s", strerror(errno));
        return;
    }

    // Redirect stdin (fd 0)
    if (dup2(dev_null_fd, STDIN_FILENO) == -1) {
        // nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Failed to redirect stdin to /dev/null: %s", strerror(errno));
        close(dev_null_fd);
        return;
    }

    // Redirect stdout (fd 1)
    if (dup2(dev_null_fd, STDOUT_FILENO) == -1) {
        // nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Failed to redirect stdout to /dev/null: %s", strerror(errno));
        close(dev_null_fd);
        return;
    }

    // Close the original /dev/null file descriptor
    close(dev_null_fd);
}

SPAWN_SERVER* spawn_server_create(SPAWN_SERVER_OPTIONS options, const char *name, spawn_request_callback_t child_callback, int argc, const char **argv) {
    SPAWN_SERVER *server = callocz(1, sizeof(SPAWN_SERVER));
    server->pipe[0] = -1;
    server->pipe[1] = -1;
    server->control_fd = -1;
    server->control_peer_fd = -1;
    server->cb = child_callback;
    server->argc = argc;
    server->argv = argv;
    server->options = options;
    server->creator_pid = getpid();
    server->request_ack_timeout_ut = SPAWN_SERVER_REQUEST_ACK_TIMEOUT_UT;

    server->name = strdupz(name && *name ? name : "unnamed");

    int control[2] = { -1, -1 };
    if(!spawn_server_socketpair(SOCK_DGRAM, control)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: cannot create private control socketpair");
        goto cleanup;
    }
    server->control_fd = control[0];
    server->control_peer_fd = control[1];
    if(sock_setnonblock(server->control_fd, true) != 1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: cannot make control socket nonblocking");
        goto cleanup;
    }

    if (pipe(server->pipe) == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Cannot create status pipe()");
        goto cleanup;
    }

    pid_t pid = fork();
    if (pid == 0) {
        // the child - the spawn server

        close(server->control_fd); server->control_fd = -1;

        char buf[16];
        snprintfz(buf, sizeof(buf), "spawn-%s", server->name);
        os_setproctitle(buf, server->argc, server->argv);

        replace_stdio_with_dev_null();

        if(nd_log_collectors_fd() != STDERR_FILENO)
            dup2(nd_log_collectors_fd(), STDERR_FILENO);

        int fds_to_keep[] = {
            server->control_peer_fd,
            server->pipe[1],
            nd_log_systemd_journal_fd(),
        };
        os_close_all_non_std_open_fds_except(fds_to_keep, _countof(fds_to_keep), 0);
        nd_log_reopen_log_files_for_spawn_server(buf);
        _exit(spawn_server_event_loop(server));
    }
    else if (pid > 0) {
        // the parent
        server->server_pid = pid;
        close(server->control_peer_fd); server->control_peer_fd = -1;
        close(server->pipe[1]); server->pipe[1] = -1;

        struct status_report sr = { 0 };
        if (read(server->pipe[0], &sr, sizeof(sr)) != sizeof(sr)) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: cannot read() initial status report from spawn server");
            goto cleanup;
        }

        if(sr.status != STATUS_REPORT_STARTED) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: server did not respond with success.");
            goto cleanup;
        }

        if(sr.started.pid != server->server_pid) {
            nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: server sent pid %d but we have created %d.", sr.started.pid, server->server_pid);
            goto cleanup;
        }

        nd_log(NDLS_COLLECTORS, NDLP_DEBUG, "SPAWN SERVER: server created on pid %d", server->server_pid);

        return server;
    }

    nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN SERVER: Cannot fork()");

cleanup:
    spawn_server_destroy(server);
    return NULL;
}

// --------------------------------------------------------------------------------------------------------------------
// creating spawn server instances

// Report a child we could not signal. This is not a cosmetic log: a child that cannot be signalled
// is never terminated by us, and if it also does not exit on its own it leaks for the lifetime of
// the machine. EPERM here means the child is running with a uid we cannot signal - the usual cause
// is a setuid-root helper (e.g. ndsudo) that execve()d the target, which puts the child's real uid
// at 0 while netdata and its spawn server run unprivileged.
static void spawn_server_log_kill_failure(SPAWN_INSTANCE *instance, int signo) {
    int e = errno;
    nd_log(NDLS_COLLECTORS, e == ESRCH ? NDLP_DEBUG : NDLP_ERR,
           "SPAWN PARENT: cannot send signal %d to child pid %d (request %zu): %s%s: %s",
           signo, instance->child_pid, instance->request_id, strerror(e),
           e == EPERM ? " - the child runs with a uid we cannot signal, so it will not be terminated"
                      : "",
           instance->cmdline ? instance->cmdline : "[no command line]");
    errno = e;
}

void spawn_server_exec_destroy(SPAWN_INSTANCE *instance) {
    if(!instance->process_group && instance->child_pid && kill(instance->child_pid, SIGTERM) != 0)
        spawn_server_log_kill_failure(instance, SIGTERM);
    if(instance->write_fd != -1) close(instance->write_fd);
    if(instance->read_fd != -1) close(instance->read_fd);
    if(instance->sock != -1) close(instance->sock);
    freez((void *)instance->cmdline);
    freez(instance);
}

static void log_invalid_magic(SPAWN_INSTANCE *instance, struct status_report *sr) {
    unsigned char buf[sizeof(*sr) + 1];
    memcpy(buf, sr, sizeof(*sr));
    buf[sizeof(buf) - 1] = '\0';

    for(size_t i = 0; i < sizeof(buf) - 1; i++) {
        if (iscntrl(buf[i]) || !isprint(buf[i]))
            buf[i] = '_';
    }

    nd_log(NDLS_COLLECTORS, NDLP_ERR,
           "SPAWN PARENT: invalid final status report for child %d, request %zu (invalid magic %#x in response, reads like '%s')",
           instance->child_pid, instance->request_id, sr->magic, buf);
}

// Terminal cleanup must still give the child its grace period when its caller is cancelled.
// Use an absolute deadline so repeated signals cannot extend that grace indefinitely.
static int spawn_server_wait_status(SPAWN_INSTANCE *instance, int timeout_ms, bool cancellable, bool drain_output) {
    usec_t deadline = now_monotonic_usec() + (usec_t)timeout_ms * USEC_PER_MS;
    struct pollfd pfd[] = {
        { .fd = instance->sock, .events = POLLIN },
        { .fd = drain_output ? instance->read_fd : -1, .events = POLLIN },
    };
    for(;;) {
        if(cancellable && nd_thread_signaled_to_cancel()) {
            errno = ECANCELED;
            return -1;
        }

        usec_t now = now_monotonic_usec();
        if(now >= deadline) {
            errno = ETIMEDOUT;
            return 1;
        }

        int wait_ms = (int)((deadline - now + USEC_PER_MS - 1) / USEC_PER_MS);
        if(cancellable && wait_ms > ND_CHECK_CANCELLABILITY_WHILE_WAITING_EVERY_MS)
            wait_ms = ND_CHECK_CANCELLABILITY_WHILE_WAITING_EVERY_MS;
        int rc = poll(pfd, _countof(pfd), wait_ms);
        if(rc < 0) {
            if(errno == EINTR || errno == EAGAIN)
                continue;
            return 2;
        }
        // Authoritative status takes priority over output from a noisy child.
        if(pfd[0].revents)
            return pfd[0].revents & POLLIN ? 0 : 2;
        if(pfd[1].revents) {
            // The parser has detached. Discard final protocol bytes so cleanup writes can finish.
            char buffer[16384];
            ssize_t bytes = read(pfd[1].fd, buffer, sizeof(buffer));
            if(bytes == 0 || (bytes < 0 && errno != EINTR && errno != EAGAIN)) {
                close(instance->read_fd);
                instance->read_fd = pfd[1].fd = -1;
            }
        }
    }
}

static int spawn_server_exec_wait_internal(SPAWN_INSTANCE *instance, bool keep_on_error);

static SPAWN_TIMEDWAIT_RESULT spawn_server_exec_timedwait_internal(SPAWN_SERVER *server __maybe_unused, SPAWN_INSTANCE *instance,
                                                                 int timeout_ms, int *status, bool cancellable, bool drain_output) {
    if(!instance) { if(status) *status = -1; return SPAWN_TIMEDWAIT_EXITED; }

    // EOF requests shutdown; protocol plugins may still need stdout for their final cleanup.
    if(instance->write_fd != -1) { close(instance->write_fd); instance->write_fd = -1; }
    if(!drain_output && instance->read_fd != -1) { close(instance->read_fd); instance->read_fd = -1; }

    // A non-positive timeout still performs a bounded, minimal poll.
    if(timeout_ms <= 0) timeout_ms = 1;

    // the spawn server sends the final status report on instance->sock when the child exits
    int rc = spawn_server_wait_status(instance, timeout_ms, cancellable, drain_output);
    if(rc == -1 /* thread cancelled */ || rc == 1 /* timeout */)
        // Nothing was observed - the poll expired, or the wait was cancelled before observing
        // anything at all. Usually the child is still running, but this is not proof of it; see the
        // RUNNING note on spawn_server_exec_timedwait() in spawn_server.h.
        return SPAWN_TIMEDWAIT_RUNNING;

    if(rc == 2 /* error on the socket */) {
        // the status channel to the spawn server is broken (the spawn server itself died). We
        // cannot confirm the child exited, so we must NOT resolve as EXITED and free the instance
        // (that could leak a still-alive child). But this is terminal, not a transient "still
        // running" state, so we must NOT report RUNNING either (a caller looping on RUNNING with a
        // 0/"wait forever" timeout would spin forever). Report ERROR: the caller keeps the instance
        // and reclaims it via spawn_server_exec_kill(). For group instances, a dead server
        // prevents guaranteed termination: the client cannot safely reuse a numeric PGID.
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: status socket error for request No %zu, pid %d",
               instance->request_id, instance->child_pid);
        return SPAWN_TIMEDWAIT_ERROR;
    }

    // EOF is also readable. Terminal cleanup must retain the child when no valid exit report
    // exists, so the remaining signal sequence still runs if the spawn server has died.
    int st = spawn_server_exec_wait_internal(instance, !cancellable);
    if(st == -1 && !cancellable)
        return SPAWN_TIMEDWAIT_ERROR;
    if(status) *status = st;
    return SPAWN_TIMEDWAIT_EXITED;
}

SPAWN_TIMEDWAIT_RESULT spawn_server_exec_timedwait(SPAWN_SERVER *server, SPAWN_INSTANCE *instance, int timeout_ms, int *status) {
    return spawn_server_exec_timedwait_internal(server, instance, timeout_ms, status, true, false);
}

static int spawn_server_exec_wait_internal(SPAWN_INSTANCE *instance, bool keep_on_error) {
    int rc = -1;

    // close the child pipes, to make it exit
    if(instance->write_fd != -1) { close(instance->write_fd); instance->write_fd = -1; }
    if(instance->read_fd != -1) { close(instance->read_fd); instance->read_fd = -1; }

    // get the result
    struct status_report sr = { 0 };
    ssize_t bytes = keep_on_error ? recv(instance->sock, &sr, sizeof(sr), MSG_DONTWAIT)
                                 : read(instance->sock, &sr, sizeof(sr));
    if(bytes != sizeof(sr))
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
            "SPAWN PARENT: failed to read final status report for child %d, request %zu",
            instance->child_pid, instance->request_id);

    else if(sr.magic != STATUS_REPORT_MAGIC)
        log_invalid_magic(instance, &sr);
    else {
        switch (sr.status) {
            case STATUS_REPORT_EXITED:
                rc = sr.exited.waitpid_status;
                break;

            case STATUS_REPORT_STARTED:
            case STATUS_REPORT_FAILED:
            default:
                errno = 0;
                nd_log(
                    NDLS_COLLECTORS, NDLP_ERR,
                    "SPAWN PARENT: invalid status report to exec spawn request %zu for pid %d (status = %u)",
                    instance->request_id, instance->child_pid, sr.status);
                break;
        }
    }

    if(rc == -1 && keep_on_error)
        return rc;

    instance->child_pid = 0;
    spawn_server_exec_destroy(instance);
    return rc;
}

int spawn_server_exec_wait(SPAWN_SERVER *server __maybe_unused, SPAWN_INSTANCE *instance) {
    return spawn_server_exec_wait_internal(instance, false);
}

// NOTE on pid safety: the legacy single-process kills below can hit a recycled pid. Our spawn server reaps
// the child and only then writes the status report, and it writes none at all if the pid is not in
// its request list - so "no report yet" (SPAWN_TIMEDWAIT_RUNNING) does not mean the pid is still ours.
// Closing the window needs the signalling to move into the spawn server, keyed by request id, so the
// process that reaps is the one that signals. Opt-in group requests already use this ownership;
// the legacy single-process mode retains its existing race.
// A failed status channel skips grace and may lose buffered output. Do not add an unobserved delay
// before signalling the legacy PID; safe grace after server failure needs stable child identity.
// *signalled (optional) tells the caller whether a status it gets back can be the result of this call's own
// termination: it is set when the call signalled the child, or asked the spawn server to terminate its group,
// even if that signal failed. A shutdown polls once before signalling, even with a non-positive timeout_ms, so
// a child that had already exited is reported as not signalled.
static int spawn_server_exec_kill_internal(SPAWN_SERVER *server, SPAWN_INSTANCE *instance, int timeout_ms, bool drain_output,
                                           bool *signalled) {
    if(signalled) *signalled = false;
    if(!instance) return -1;

    if(instance->write_fd != -1) { close(instance->write_fd); instance->write_fd = -1; }
    if(!drain_output && instance->read_fd != -1) { close(instance->read_fd); instance->read_fd = -1; }

    bool wait_before_signalling = timeout_ms > 0 || drain_output;

    if(instance->process_group) {
        int status;
        if(wait_before_signalling &&
           spawn_server_exec_timedwait_internal(server, instance, timeout_ms, &status, false, drain_output) == SPAWN_TIMEDWAIT_EXITED)
            return status;

        // No PID crosses this cancellation boundary. Half-close is nonblocking and leaves
        // the status direction open while the server terminates its owned group.
        if(signalled) *signalled = true;
        (void)shutdown(instance->sock, SHUT_WR);
        if(spawn_server_exec_timedwait_internal(server, instance, 2 * SPAWN_KILL_DEFAULT_GRACE_MS, &status, false, drain_output) == SPAWN_TIMEDWAIT_EXITED)
            return status;

        // Broken server or uninterruptible child: reclaim locally without unsafe PID signalling.
        spawn_server_exec_destroy(instance);
        return -1;
    }

    if(wait_before_signalling) {
        int status;
        if(spawn_server_exec_timedwait_internal(server, instance, timeout_ms, &status, false, drain_output) == SPAWN_TIMEDWAIT_EXITED)
            return status;
    }

    // we still have a pid recorded for this child - not a liveness check (see the note above)
    if(instance->child_pid) {
        if(signalled) *signalled = true;
        if(kill(instance->child_pid, SIGTERM) != 0)
            spawn_server_log_kill_failure(instance, SIGTERM);

        // wait a bounded grace for the child to exit after SIGTERM. NOTE: timeout_ms is already
        // consumed above as the pre-kill grace (voluntary exit before SIGTERM); the post-SIGTERM
        // grace uses the fixed default so the caller's grace is not applied twice.
        // EXITED here is authoritative (the server reaps before it reports); RUNNING is not - see
        // the pid-safety note above this function.
        int status;
        if(spawn_server_exec_timedwait_internal(server, instance, SPAWN_KILL_DEFAULT_GRACE_MS, &status, false, drain_output) == SPAWN_TIMEDWAIT_EXITED)
            return status;

        // still not gone: force-kill, then wait another bounded grace. We must NOT fall through to
        // an unbounded blocking wait here - a child we cannot signal (e.g. SIGKILL returns EPERM)
        // would otherwise hang the caller (and shutdown) forever, the very thing this path prevents.
        if(kill(instance->child_pid, SIGKILL) != 0)
            spawn_server_log_kill_failure(instance, SIGKILL);

        if(spawn_server_exec_timedwait_internal(server, instance, SPAWN_KILL_DEFAULT_GRACE_MS, &status, false, drain_output) == SPAWN_TIMEDWAIT_EXITED)
            return status;

        // could not confirm the child exited within the bounded waits; reclaim the instance so we
        // neither leak it nor block. The spawn server reaps the child if/when it actually dies.
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: giving up waiting for pid %d after SIGKILL (request No %zu) - reclaiming, "
               "the child is left running: %s",
               instance->child_pid, instance->request_id,
               instance->cmdline ? instance->cmdline : "[no command line]");
        instance->child_pid = 0; // already signalled; skip the SIGTERM in destroy
        spawn_server_exec_destroy(instance);
        return -1;
    }

    return spawn_server_exec_wait(server, instance);
}

int spawn_server_exec_kill(SPAWN_SERVER *server, SPAWN_INSTANCE *instance, int timeout_ms) {
    return spawn_server_exec_kill_internal(server, instance, timeout_ms, false, NULL);
}

int spawn_server_exec_shutdown(SPAWN_SERVER *server, SPAWN_INSTANCE *instance, int timeout_ms, bool *signalled) {
    return spawn_server_exec_kill_internal(server, instance, timeout_ms, true, signalled);
}

SPAWN_INSTANCE* spawn_server_exec(SPAWN_SERVER *server, int stderr_fd, int custom_fd, const char **argv, const void *data, size_t data_size, SPAWN_INSTANCE_TYPE type) {
    if(!server) return NULL;
    // Forked descendants may inherit the descriptor, but must not use this API
    // to submit work to their creator's server.
    if(getpid() != server->creator_pid) {
        errno = EPERM;
        return NULL;
    }

    int pipe_stdin[2] = { -1, -1 }, pipe_stdout[2] = { -1, -1 };
    int request_pair[2] = { -1, -1 };

    SPAWN_INSTANCE *instance = callocz(1, sizeof(SPAWN_INSTANCE));
    instance->read_fd = -1;
    instance->write_fd = -1;
    instance->sock = -1;
    instance->process_group = type == SPAWN_INSTANCE_TYPE_EXEC_GROUP;

    if(argv) {
        CLEAN_BUFFER *wb = argv_to_cmdline_buffer(argv);
        instance->cmdline = strdupz(buffer_tostring(wb));
    }

    if(!spawn_server_socketpair(SOCK_STREAM, request_pair)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: cannot create request socketpair");
        goto cleanup;
    }
    instance->sock = request_pair[0]; request_pair[0] = -1;

    if (pipe(pipe_stdin) == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: Cannot create stdin pipe()");
        goto cleanup;
    }

    if (pipe(pipe_stdout) == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "SPAWN PARENT: Cannot create stdout pipe()");
        goto cleanup;
    }

    SPAWN_REQUEST request = {
        .request_id = __atomic_add_fetch(&server->request_id, 1, __ATOMIC_RELAXED),
        .sock = instance->sock,
        .fds = {
            [0] = pipe_stdin[0],
            [1] = pipe_stdout[1],
            [2] = stderr_fd,
            [3] = custom_fd,
        },
        .envp = (const char **)environ,
        .argv = argv,
        .data = data,
        .data_size = data_size,
        .type = type
    };

    if(!spawn_server_send_control_fd(server->control_fd, request_pair[1]) ||
       !spawn_server_wait_request_ack(server, instance->sock))
        goto cleanup;
    close(request_pair[1]); request_pair[1] = -1;

    if(!spawn_server_send_request(&request))
        goto cleanup;

    close(pipe_stdin[0]); pipe_stdin[0] = -1;
    instance->write_fd = pipe_stdin[1]; pipe_stdin[1] = -1;

    close(pipe_stdout[1]); pipe_stdout[1] = -1;
    instance->read_fd = pipe_stdout[0]; pipe_stdout[0] = -1;

    // copy the request id to the instance
    instance->request_id = request.request_id;

    struct status_report sr = { 0 };
    if(read(instance->sock, &sr, sizeof(sr)) != sizeof(sr)) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
            "SPAWN PARENT: Failed to exec spawn request %zu (cannot get initial status report)",
            request.request_id);
        goto cleanup;
    }

    if(sr.magic != STATUS_REPORT_MAGIC) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
            "SPAWN PARENT: Failed to exec spawn request %zu (invalid magic %#x in response)",
            request.request_id, sr.magic);
        goto cleanup;
    }

    switch(sr.status) {
        case STATUS_REPORT_STARTED:
            instance->child_pid = sr.started.pid;
            return instance;

        case STATUS_REPORT_FAILED:
            errno = sr.failed.err_no;
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                "SPAWN PARENT: Failed to exec spawn request %zu (server reports failure, errno is updated)",
                request.request_id);
            errno = 0;
            break;

        case STATUS_REPORT_EXITED:
            errno = ENOEXEC;
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                "SPAWN PARENT: Failed to exec spawn request %zu (server reports exit, errno is updated)",
                request.request_id);
            errno = 0;
            break;

        default:
            errno = 0;
            nd_log(NDLS_COLLECTORS, NDLP_ERR,
                "SPAWN PARENT: Invalid status report to exec spawn request %zu (received invalid data)",
                request.request_id);
            break;
    }

cleanup:
    if(request_pair[0] >= 0) close(request_pair[0]);
    if(request_pair[1] >= 0) close(request_pair[1]);
    if (pipe_stdin[0] >= 0) close(pipe_stdin[0]);
    if (pipe_stdin[1] >= 0) close(pipe_stdin[1]);
    if (pipe_stdout[0] >= 0) close(pipe_stdout[0]);
    if (pipe_stdout[1] >= 0) close(pipe_stdout[1]);
    spawn_server_exec_destroy(instance);
    return NULL;
}

#endif

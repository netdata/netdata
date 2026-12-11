// SPDX-License-Identifier: GPL-3.0-or-later

#include "spawn_popen.h"

struct popen_instance {
    SPAWN_INSTANCE *si;
    bool strict_status;
    FILE *child_stdin_fp;
    FILE *child_stdout_fp;
};

SPAWN_SERVER *netdata_main_spawn_server = NULL;
static SPINLOCK netdata_main_spawn_server_spinlock = SPINLOCK_INITIALIZER;

bool netdata_main_spawn_server_init(const char *name, int argc, const char **argv) {
    if(netdata_main_spawn_server == NULL) {
        spinlock_lock(&netdata_main_spawn_server_spinlock);
        if(netdata_main_spawn_server == NULL)
            netdata_main_spawn_server = spawn_server_create(SPAWN_SERVER_OPTION_EXEC, name, NULL, argc, argv);
        spinlock_unlock(&netdata_main_spawn_server_spinlock);
    }

    return netdata_main_spawn_server != NULL;
}

void netdata_main_spawn_server_cleanup(void) {
    if(netdata_main_spawn_server) {
        spinlock_lock(&netdata_main_spawn_server_spinlock);
        if(netdata_main_spawn_server) {
            spawn_server_destroy(netdata_main_spawn_server);
            netdata_main_spawn_server = NULL;
        }
        spinlock_unlock(&netdata_main_spawn_server_spinlock);
    }
}

FILE *spawn_popen_stdin(POPEN_INSTANCE *pi) {
    if(!pi->child_stdin_fp)
        pi->child_stdin_fp = fdopen(spawn_server_instance_write_fd(pi->si), "w");

    if(!pi->child_stdin_fp)
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "Cannot open FILE on child's stdin on fd %d.",
               spawn_server_instance_write_fd(pi->si));

    return pi->child_stdin_fp;
}

FILE *spawn_popen_stdout(POPEN_INSTANCE *pi) {
    if(!pi->child_stdout_fp)
        pi->child_stdout_fp = fdopen(spawn_server_instance_read_fd(pi->si), "r");

    if(!pi->child_stdout_fp)
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "Cannot open FILE on child's stdout on fd %d.",
               spawn_server_instance_read_fd(pi->si));

    return pi->child_stdout_fp;
}

static POPEN_INSTANCE *spawn_popen_run_argv_type(const char **argv, SPAWN_INSTANCE_TYPE type) {
    netdata_main_spawn_server_init(NULL, 0, NULL);

    SPAWN_INSTANCE *si = spawn_server_exec(netdata_main_spawn_server, nd_log_collectors_fd(),
        0, argv, NULL, 0, type);

    if(si == NULL) return NULL;

    POPEN_INSTANCE *pi = callocz(1, sizeof(*pi));
    pi->si = si;
    pi->strict_status = type == SPAWN_INSTANCE_TYPE_EXEC_GROUP;
    return pi;
}

POPEN_INSTANCE *spawn_popen_run_argv(const char **argv) {
    return spawn_popen_run_argv_type(argv, SPAWN_INSTANCE_TYPE_EXEC);
}

POPEN_INSTANCE *spawn_popen_run_argv_group(const char **argv) {
    return spawn_popen_run_argv_type(argv, SPAWN_INSTANCE_TYPE_EXEC_GROUP);
}

POPEN_INSTANCE *spawn_popen_run_variadic(const char *cmd, ...) {
    va_list args;
    va_list args_copy;
    int argc = 0;

    // Start processing variadic arguments
    va_start(args, cmd);

    // Make a copy of args to count the number of arguments
    va_copy(args_copy, args);
    while (va_arg(args_copy, char *) != NULL) argc++;
    va_end(args_copy);

    // Allocate memory for argv array (+2 for cmd and NULL terminator)
    const char **argv = callocz(argc + 2, sizeof(*argv));

    // Populate the argv array
    argv[0] = cmd;

    for (int i = 1; i <= argc; i++)
        argv[i] = va_arg(args, const char *);

    argv[argc + 1] = NULL; // NULL-terminate the array

    // End processing variadic arguments
    va_end(args);

    POPEN_INSTANCE *pi = spawn_popen_run_argv(argv);
    freez(argv);

    return pi;
}

POPEN_INSTANCE *spawn_popen_run(const char *cmd) {
    if(!cmd || !*cmd) return NULL;

//#if defined(OS_WINDOWS)
//    if(strncmp(cmd, "exec ", 5) == 0) {
//        size_t len = strlen(cmd);
//        char cmd_copy[strlen(cmd) + 1];
//        memcpy(cmd_copy, cmd, len + 1);
//        char *words[100];
//        size_t num_words = quoted_strings_splitter(cmd_copy, words, 100, isspace_map_pluginsd);
//        char *exec = get_word(words, num_words, 0);
//        char *prog = get_word(words, num_words, 1);
//        if (strcmp(exec, "exec") == 0 &&
//            prog &&
//            strendswith(prog, ".plugin") &&
//            !strendswith(prog, "charts.d.plugin")) {
//            const char *argv[num_words - 1 + 1]; // remove exec, add terminator
//
//            size_t dst = 0;
//            for (size_t i = 1; i < num_words; i++)
//                argv[dst++] = get_word(words, num_words, i);
//
//            argv[dst] = NULL;
//            return spawn_popen_run_argv(argv);
//        }
//    }
//#endif

    const char *argv[] = {
        "/bin/sh",
        "-c",
        cmd,
        NULL
    };
    return spawn_popen_run_argv(argv);
}

static int spawn_popen_status_rc(int status, bool strict_status) {
    if(status == -1)
        return -1;
    if(WIFEXITED(status))
        return WEXITSTATUS(status);

    if(WIFSIGNALED(status)) {
        if(strict_status)
            return -1;
        int sig = WTERMSIG(status);
        switch(sig) {
            case SIGTERM:
            case SIGPIPE:
                return 0;

            default:
                return -1;
        }
    }

    return -1;
}

static void spawn_popen_close_files(POPEN_INSTANCE *pi) {
    if(pi->child_stdin_fp) {
        fclose(pi->child_stdin_fp);
        pi->child_stdin_fp = NULL;
        spawn_server_instance_write_fd_unset(pi->si);
    }

    if(pi->child_stdout_fp) {
        fclose(pi->child_stdout_fp);
        pi->child_stdout_fp = NULL;
        spawn_server_instance_read_fd_unset(pi->si);
    }
}

int spawn_popen_wait(POPEN_INSTANCE *pi) {
    if(!pi) return -1;

    spawn_popen_close_files(pi);
    int status = spawn_server_exec_wait(netdata_main_spawn_server, pi->si);
    int rc = spawn_popen_status_rc(status, pi->strict_status);
    freez(pi);
    return rc;
}

SPAWN_TIMEDWAIT_RESULT spawn_popen_timedwait(POPEN_INSTANCE *pi, int timeout_ms, int *code) {
    if(!pi) {
        if(code) *code = -1;
        return SPAWN_TIMEDWAIT_EXITED;
    }

    spawn_popen_close_files(pi);

    int status = 0;
    SPAWN_TIMEDWAIT_RESULT rc = spawn_server_exec_timedwait(netdata_main_spawn_server, pi->si, timeout_ms, &status);
    if(rc != SPAWN_TIMEDWAIT_EXITED)
        // RUNNING or ERROR: pi->si is still valid, so pi stays alive for the caller
        return rc;

    // EXITED: spawn_server_exec_timedwait() has freed pi->si; free the wrapper too
    if(code) *code = spawn_popen_status_rc(status, pi->strict_status);
    freez(pi);
    return SPAWN_TIMEDWAIT_EXITED;
}

static int spawn_popen_terminate(POPEN_INSTANCE *pi, int timeout_ms, bool drain_output) {
    if(!pi) return -1;

    spawn_popen_close_files(pi);
    bool signalled = false;
    int status = drain_output ? spawn_server_exec_shutdown(netdata_main_spawn_server, pi->si, timeout_ms, &signalled)
                              : spawn_server_exec_kill(netdata_main_spawn_server, pi->si, timeout_ms);

    int rc;
    if(drain_output && !signalled && !pi->strict_status &&
       status != -1 && WIFSIGNALED(status) && WTERMSIG(status) == SIGKILL)
        // Killed from outside (the OOM killer, an operator, a service manager), not by this call:
        // report it the way a shell does. A child can also exit with this code by itself; both are
        // error exits for the caller, so the value is not proof of a signal.
        rc = SPAWN_POPEN_RC_KILLED;
    else
        rc = spawn_popen_status_rc(status, pi->strict_status);

    freez(pi);
    return rc;
}

int spawn_popen_kill(POPEN_INSTANCE *pi, int timeout_ms) {
    return spawn_popen_terminate(pi, timeout_ms, false);
}

int spawn_popen_shutdown(POPEN_INSTANCE *pi, int timeout_ms) {
    return spawn_popen_terminate(pi, timeout_ms, true);
}

pid_t spawn_popen_pid(POPEN_INSTANCE *pi) {
    if(!pi) return -1;
    return spawn_server_instance_pid(pi->si);
}

int spawn_popen_read_fd(POPEN_INSTANCE *pi) {
    if(!pi) return -1;
    return spawn_server_instance_read_fd(pi->si);
}

int spawn_popen_write_fd(POPEN_INSTANCE *pi) {
    if(!pi) return -1;
    return spawn_server_instance_write_fd(pi->si);
}

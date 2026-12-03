// SPDX-License-Identifier: GPL-3.0-or-later

#include "spawn_server_internals.h"

#if defined(SPAWN_SERVER_VERSION_WINDOWS)

int spawn_server_instance_read_fd(SPAWN_INSTANCE *si) { return si->read_fd; }
int spawn_server_instance_write_fd(SPAWN_INSTANCE *si) { return si->write_fd; }
void spawn_server_instance_read_fd_unset(SPAWN_INSTANCE *si) { si->read_fd = -1; }
void spawn_server_instance_write_fd_unset(SPAWN_INSTANCE *si) { si->write_fd = -1; }

pid_t spawn_server_instance_pid(SPAWN_INSTANCE *si) {
    if(si->child_pid != -1)
        return si->child_pid;

    return (pid_t)si->dwProcessId;
}

static void update_cygpath_env(void) {
    static volatile bool done = false;

    if(done) return;
    done = true;

#if defined(__CYGWIN__) || defined(__MSYS__)
    char win_path[MAX_PATH];
    // Convert Cygwin root path to Windows path
    errno_clear();
    if(cygwin_conv_path(CCP_POSIX_TO_WIN_A, "/", win_path, sizeof(win_path)) != 0) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR, "Cannot convert Cygwin/MSYS2 base path to Windows path: %s", strerror(errno));
        return;
    }
    nd_setenv("NETDATA_CYGWIN_BASE_PATH", win_path, 1);
    nd_log(NDLS_COLLECTORS, NDLP_INFO, "Cygwin/MSYS2 base path set to '%s'", win_path);
#else
    CLEAN_CHAR_P *runtime_prefix = nd_windows_detect_install_prefix();
    const char *install_prefix = runtime_prefix ? runtime_prefix : NETDATA_WINDOWS_PATH_PREFIX;
    nd_setenv("NETDATA_CYGWIN_BASE_PATH", install_prefix, 1);
    nd_log(NDLS_COLLECTORS, NDLP_INFO, "Windows install prefix set to '%s'", install_prefix);
#endif
}

SPAWN_SERVER* spawn_server_create(SPAWN_SERVER_OPTIONS options __maybe_unused, const char *name, spawn_request_callback_t cb  __maybe_unused, int argc __maybe_unused, const char **argv __maybe_unused) {
    update_cygpath_env();

    SPAWN_SERVER* server = callocz(1, sizeof(SPAWN_SERVER));
    if(name)
        server->name = strdupz(name);
    else
        server->name = strdupz("unnamed");

    server->log_forwarder = log_forwarder_start();

    return server;
}

void spawn_server_destroy(SPAWN_SERVER *server) {
    if (server) {
        if (server->log_forwarder) {
            log_forwarder_stop(server->log_forwarder);
            server->log_forwarder = NULL;
        }
        freez((void *)server->name);
        freez(server);
    }
}

static BUFFER *argv_to_windows(const char **argv) {
    // argv[0] is the path
#if defined(__CYGWIN__) || defined(__MSYS__)
    ssize_t converted_size = cygwin_conv_path(CCP_POSIX_TO_WIN_A | CCP_ABSOLUTE, argv[0], NULL, 0);
    if(converted_size <= 0)
        return NULL;

    size_t b_size = (size_t)converted_size;
    CLEAN_CHAR_P *b = mallocz(b_size);
    if(cygwin_conv_path(CCP_POSIX_TO_WIN_A | CCP_ABSOLUTE, argv[0], b, b_size) != 0)
        return NULL;
#else
    CLEAN_CHAR_P *translated_argv0 = os_translate_msys_to_windows_path(argv[0]);
    CLEAN_CHAR_P *b = strdupz(translated_argv0);
#endif

    BUFFER *wb = buffer_create(0, NULL);

    for(size_t i = 0; argv[i] ;i++) {
        const char *s = (i == 0) ? b : argv[i];
        size_t len = strlen(s);
        buffer_need_bytes(wb, len * 2 + 1);

        bool needs_quotes = false;
        for(const char *c = s; !needs_quotes && *c ; c++) {
            switch(*c) {
                case ' ':
                case '\v':
                case '\t':
                case '\n':
                case '"':
                    needs_quotes = true;
                    break;

                default:
                    break;
            }
        }

        if(buffer_strlen(wb)) {
            if (needs_quotes)
                buffer_strcat(wb, " \"");
            else
                buffer_putc(wb, ' ');
        }
        else if (needs_quotes)
            buffer_putc(wb, '"');

        for(const char *c = s; *c ; c++) {
            switch(*c) {
                case '"':
                    buffer_putc(wb, '\\');
                    // fall through

                default:
                    buffer_putc(wb, *c);
                    break;
            }
        }

        if(needs_quotes)
            buffer_strcat(wb, "\"");
    }

    return wb;
}

int set_fd_blocking(int fd) {
    // Windows anonymous pipes are blocking by default.  The fcntl(F_SETFL)
    // stub in os/os-ucrt64-compat.h uses ioctlsocket, which only accepts socket handles;
    // calling it on a pipe handle yields WSAENOTSOCK (10038).  Nothing to do.
    (void)fd;
    return 0;
}

static void spawn_server_release_stderr_fd(SPAWN_SERVER *server, SPAWN_INSTANCE *si) {
    if(si->stderr_fd == -1)
        return;

    if(si->stderr_log_token != LOG_FORWARDER_TOKEN_NONE) {
        // a valid token means the forwarder adopted the fd and closes it on
        // every path (worker delete, or thread-exit cleanup); a false return
        // means it is already closed or about to be - raw-closing the number
        // here could close an unrelated, recycled descriptor
        log_forwarder_del_and_close_token(server->log_forwarder, si->stderr_log_token);
        si->stderr_log_token = LOG_FORWARDER_TOKEN_NONE;
    }
    else
        close(si->stderr_fd);

    si->stderr_fd = -1;
}


// Each child runs in a job of its own. An MSYS exec() starts a new Windows process, so a plugin is
// usually a chain of processes (sh -> bash -> ...), and only the job reaches all of them. The job is
// killed when its last handle closes, which also takes the children down when the agent dies.
static HANDLE spawn_server_job_create(void) {
    HANDLE job = CreateJobObject(NULL, NULL);
    if(!job)
        return NULL;

    JOBOBJECT_EXTENDED_LIMIT_INFORMATION info = { 0 };
    info.BasicLimitInformation.LimitFlags = JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE;
    if(!SetInformationJobObject(job, JobObjectExtendedLimitInformation, &info, sizeof(info))) {
        DWORD err = GetLastError();
        CloseHandle(job);
        SetLastError(err);
        return NULL;
    }

    return job;
}

// Closing the job kills whatever still runs in it, unless keep_descendants: a child that exited by itself
// leaves its background processes running, as on the other platforms.
static void spawn_server_job_close(SPAWN_INSTANCE *si, bool keep_descendants) {
    if(!si->job_handle)
        return;

    JOBOBJECT_EXTENDED_LIMIT_INFORMATION info = { 0 };
    if(keep_descendants &&
       !SetInformationJobObject(si->job_handle, JobObjectExtendedLimitInformation, &info, sizeof(info)))
        nd_log(NDLS_COLLECTORS, NDLP_WARNING,
               "SPAWN PARENT: cannot release the job of request No %zu (err %lu), its remaining processes will be killed",
               si->request_id, (unsigned long)GetLastError());

    CloseHandle(si->job_handle);
    si->job_handle = NULL;
}

#ifndef PROC_THREAD_ATTRIBUTE_JOB_LIST
#define PROC_THREAD_ATTRIBUTE_JOB_LIST 0x0002000D
#endif

// Set once Windows reports that it cannot put a process in a job at creation (before Windows 10 / Server 2016).
static bool spawn_server_job_list_unsupported = false;

// Prepares the attributes of CreateProcess():
// - the handle list restricts inheritance to exactly the given handles, so no other inheritable handle of the
//   parent leaks into the child;
// - the job list puts the process in the job before it runs, so there is no moment when it, or anything it
//   starts, is outside the job. When Windows cannot do this, *in_job is false and the process must be started
//   suspended and assigned to the job before it runs (see spawn_server_job_join()).
// Both arrays must stay valid until CreateProcess() returns. Returns NULL, with GetLastError() set, only when the
// launch cannot proceed. It runs inside the spawn critical section, so it does not log: *job_err is the error to
// report with spawn_server_job_list_log() afterwards, or 0 when there is nothing to report.
static LPPROC_THREAD_ATTRIBUTE_LIST spawn_server_process_attributes(HANDLE *job, HANDLE *inherit_handles, size_t inherit_handles_count, bool *in_job, DWORD *job_err) {
    *in_job = false;
    *job_err = 0;

    bool try_job = !__atomic_load_n(&spawn_server_job_list_unsupported, __ATOMIC_RELAXED);

    for(;;) {
        DWORD count = try_job ? 2 : 1;
        SIZE_T size = 0;
        InitializeProcThreadAttributeList(NULL, count, 0, &size);
        if(!size)
            return NULL;

        LPPROC_THREAD_ATTRIBUTE_LIST attrs = mallocz(size);
        if(!InitializeProcThreadAttributeList(attrs, count, 0, &size)) {
            DWORD err = GetLastError();
            freez(attrs);
            SetLastError(err);
            return NULL;
        }

        if(!UpdateProcThreadAttribute(attrs, 0, PROC_THREAD_ATTRIBUTE_HANDLE_LIST,
                                      inherit_handles, inherit_handles_count * sizeof(*inherit_handles), NULL, NULL)) {
            DWORD err = GetLastError();
            DeleteProcThreadAttributeList(attrs);
            freez(attrs);
            SetLastError(err);
            return NULL;
        }

        if(!try_job)
            return attrs;

        if(UpdateProcThreadAttribute(attrs, 0, PROC_THREAD_ATTRIBUTE_JOB_LIST, job, sizeof(*job), NULL, NULL)) {
            *in_job = true;
            return attrs;
        }

        DWORD err = GetLastError();
        DeleteProcThreadAttributeList(attrs);
        freez(attrs);

        // ERROR_NOT_SUPPORTED is reported once; any other error with every launch it affects
        if(err != ERROR_NOT_SUPPORTED || !__atomic_exchange_n(&spawn_server_job_list_unsupported, true, __ATOMIC_RELAXED))
            *job_err = err;

        try_job = false;
    }
}

static void spawn_server_job_list_log(DWORD job_err, size_t request_id) {
    if(!job_err)
        return;

    if(job_err == ERROR_NOT_SUPPORTED)
        nd_log(NDLS_COLLECTORS, NDLP_NOTICE,
               "SPAWN PARENT: this Windows cannot put a process in a job when it is created (err %lu); "
               "processes will be started suspended and join their job before they run",
               (unsigned long)job_err);
    else
        nd_log(NDLS_COLLECTORS, NDLP_WARNING,
               "SPAWN PARENT: cannot set the job of the process at creation (err %lu) for request No %zu; "
               "it will be started suspended and join its job before it runs",
               (unsigned long)job_err, request_id);
}

// For a process created suspended: put it in its job, then let it run. On failure the process is terminated,
// before anything is logged, so that it does not stay outside the job longer than needed.
static bool spawn_server_job_join(HANDLE job, PROCESS_INFORMATION *pi, size_t request_id, const char *command) {
    if(!AssignProcessToJobObject(job, pi->hProcess)) {
        DWORD err = GetLastError();
        DWORD terminate_err = TerminateProcess(pi->hProcess, 1) ? 0 : GetLastError();

        SetLastError(err);
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: cannot assign the process to its job (err %lu) for request No %zu, command: %s",
               (unsigned long)err, request_id, command);

        if(terminate_err) {
            SetLastError(terminate_err);
            nd_log(NDLS_COLLECTORS, NDLP_WARNING,
                   "SPAWN PARENT: cannot terminate the suspended process (err %lu) of request No %zu",
                   (unsigned long)terminate_err, request_id);
        }
        return false;
    }

    // the previous suspend count of a thread created suspended is 1
    DWORD count = ResumeThread(pi->hThread);
    if(count != 1) {
        DWORD err = (count == (DWORD)-1) ? GetLastError() : 0;
        DWORD terminate_err = TerminateJobObject(job, 1) ? 0 : GetLastError();

        SetLastError(err);
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: cannot resume the process (suspend count %ld, err %lu) for request No %zu, command: %s",
               (long)(int32_t)count, (unsigned long)err, request_id, command);

        if(terminate_err) {
            SetLastError(terminate_err);
            nd_log(NDLS_COLLECTORS, NDLP_WARNING,
                   "SPAWN PARENT: cannot terminate the job (err %lu) of request No %zu",
                   (unsigned long)terminate_err, request_id);
        }
        return false;
    }

    return true;
}

static void spawn_server_process_attributes_free(LPPROC_THREAD_ATTRIBUTE_LIST *attrs) {
    if(!*attrs)
        return;

    DeleteProcThreadAttributeList(*attrs);
    freez(*attrs);
    *attrs = NULL;
}

SPAWN_INSTANCE* spawn_server_exec(SPAWN_SERVER *server, int stderr_fd __maybe_unused, int custom_fd __maybe_unused, const char **argv, const void *data __maybe_unused, size_t data_size __maybe_unused, SPAWN_INSTANCE_TYPE type) {
    static SPINLOCK spinlock = SPINLOCK_INITIALIZER;

    if (type != SPAWN_INSTANCE_TYPE_EXEC) {
        errno = ENOTSUP;
        return NULL;
    }

    if(!argv || !argv[0] || !*argv[0])
        return NULL;

    int pipe_stdin[2] = { -1, -1 }, pipe_stdout[2] = { -1, -1 }, pipe_stderr[2] = { -1, -1 };
    HANDLE job = NULL;
    LPPROC_THREAD_ATTRIBUTE_LIST attrs = NULL;

    errno_clear();

    SPAWN_INSTANCE *instance = callocz(1, sizeof(*instance));
    instance->request_id = __atomic_add_fetch(&server->request_id, 1, __ATOMIC_RELAXED);

    CLEAN_BUFFER *wb = argv_to_windows(argv);
    if(!wb) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: Cannot convert command path for request No %zu, command: %s",
               instance->request_id, argv[0]);
        goto cleanup;
    }

    char *command = (char *)buffer_tostring(wb);
    // Keep this byte-based check conservative: CreateProcess enforces its limit
    // after converting the narrow command line to UTF-16, so multibyte input may
    // be rejected below that limit, but an over-limit command cannot slip through.
    if (buffer_strlen(wb) > SPAWN_SERVER_WINDOWS_MAX_COMMAND_LENGTH) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: command line exceeds the Windows CreateProcess limit for request No %zu",
               instance->request_id);
        goto cleanup;
    }

    if (pipe(pipe_stdin) == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: Cannot create stdin pipe() for request No %zu, command: %s",
               instance->request_id, command);
        goto cleanup;
    }

    if (pipe(pipe_stdout) == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: Cannot create stdout pipe() for request No %zu, command: %s",
               instance->request_id, command);
        goto cleanup;
    }

    if (pipe(pipe_stderr) == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: Cannot create stderr pipe() for request No %zu, command: %s",
               instance->request_id, command);
        goto cleanup;
    }

    // Ensure pipes are in blocking mode; the stderr read end is left to the log forwarder,
    // which makes it non-blocking (its worker must never block on it)
    if (set_fd_blocking(pipe_stdin[PIPE_READ]) == -1 || set_fd_blocking(pipe_stdin[PIPE_WRITE]) == -1 ||
        set_fd_blocking(pipe_stdout[PIPE_READ]) == -1 || set_fd_blocking(pipe_stdout[PIPE_WRITE]) == -1 ||
        set_fd_blocking(pipe_stderr[PIPE_WRITE]) == -1) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: Failed to set blocking I/O on pipes for request No %zu, command: %s",
               instance->request_id, command);
        goto cleanup;
    }

    job = spawn_server_job_create();
    if(!job) {
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: Cannot create a job object (err %lu) for request No %zu, command: %s",
               (unsigned long)GetLastError(), instance->request_id, command);
        goto cleanup;
    }

    // do not run multiple times this section
    // to prevent handles leaking
    spinlock_lock(&spinlock);

    // Convert POSIX file descriptors to Windows handles
    HANDLE stdin_read_handle = (HANDLE)_get_osfhandle(pipe_stdin[PIPE_READ]);
    HANDLE stdout_write_handle = (HANDLE)_get_osfhandle(pipe_stdout[PIPE_WRITE]);
    HANDLE stderr_write_handle = (HANDLE)_get_osfhandle(pipe_stderr[PIPE_WRITE]);

    if (stdin_read_handle == INVALID_HANDLE_VALUE || stdout_write_handle == INVALID_HANDLE_VALUE || stderr_write_handle == INVALID_HANDLE_VALUE) {
        spinlock_unlock(&spinlock);
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: Invalid handle value(s) for request No %zu, command: %s",
               instance->request_id, command);
        goto cleanup;
    }

    // Set handle inheritance
    if (!SetHandleInformation(stdin_read_handle, HANDLE_FLAG_INHERIT, HANDLE_FLAG_INHERIT) ||
        !SetHandleInformation(stdout_write_handle, HANDLE_FLAG_INHERIT, HANDLE_FLAG_INHERIT) ||
        !SetHandleInformation(stderr_write_handle, HANDLE_FLAG_INHERIT, HANDLE_FLAG_INHERIT)) {
        spinlock_unlock(&spinlock);
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: Cannot set handle(s) inheritance for request No %zu, command: %s",
               instance->request_id, command);
        goto cleanup;
    }

    HANDLE inherit_handles[3] = { stdin_read_handle, stdout_write_handle, stderr_write_handle };
    bool in_job = false;
    DWORD job_err = 0;
    attrs = spawn_server_process_attributes(&job, inherit_handles, _countof(inherit_handles), &in_job, &job_err);
    if(!attrs) {
        DWORD err = GetLastError();
        spinlock_unlock(&spinlock);
        spawn_server_job_list_log(job_err, instance->request_id);
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: Cannot set the inherited handles of the process (err %lu) for request No %zu, command: %s",
               (unsigned long)err, instance->request_id, command);
        goto cleanup;
    }

    // Set up the STARTUPINFOEX structure
    STARTUPINFOEX si;
    PROCESS_INFORMATION pi;
    ZeroMemory(&si, sizeof(si));
    si.StartupInfo.cb = sizeof(si);
    si.StartupInfo.dwFlags = STARTF_USESTDHANDLES;
    si.StartupInfo.hStdInput = stdin_read_handle;
    si.StartupInfo.hStdOutput = stdout_write_handle;
    si.StartupInfo.hStdError = stderr_write_handle;
    si.lpAttributeList = attrs;

    // a process that cannot join its job at creation starts suspended and joins it before it runs
    DWORD creation_flags = EXTENDED_STARTUPINFO_PRESENT | (in_job ? 0 : CREATE_SUSPENDED);

    nd_log(NDLS_COLLECTORS, NDLP_INFO,
           "SPAWN PARENT: Running request No %zu, command: '%s'",
           instance->request_id, command);

    // EXTENDED_STARTUPINFO_PRESENT tells CreateProcess to honour lpAttributeList: the job (when supported),
    // and handle inheritance restricted to the three pipe ends listed above.
    // Pass NULL for lpEnvironment to inherit the parent's environment directly;
    // an explicit ANSI block (GetEnvironmentStrings) is capped at 32,767 chars
    // and fails with ERROR_INSUFFICIENT_BUFFER on machines with a large PATH.
    errno_clear();
    if (!CreateProcess(NULL, command, NULL, NULL, TRUE, creation_flags,
                       NULL, NULL, &si.StartupInfo, &pi)) {
        DWORD err = GetLastError();
        spinlock_unlock(&spinlock);
        spawn_server_job_list_log(job_err, instance->request_id);
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: cannot CreateProcess() (err %lu) for request No %zu, command: %s",
               (unsigned long)err, instance->request_id, command);
        goto cleanup;
    }

    // Close the child's ends of the pipes before another launch can sweep or inherit them
    close(pipe_stdin[PIPE_READ]); pipe_stdin[PIPE_READ] = -1;
    close(pipe_stdout[PIPE_WRITE]); pipe_stdout[PIPE_WRITE] = -1;
    close(pipe_stderr[PIPE_WRITE]); pipe_stderr[PIPE_WRITE] = -1;

    // end of the critical section
    spinlock_unlock(&spinlock);

    // When we create a process with the CreateProcess function, it returns two handles:
    // - one for the process (pi.hProcess) and
    // - one for the primary thread of the new process (pi.hThread).
    // Both of these handles need to be explicitly closed when they are no longer needed.
    // join first: a process outside its job is terminated before anything is logged
    bool joined = in_job || spawn_server_job_join(job, &pi, instance->request_id, command);
    spawn_server_job_list_log(job_err, instance->request_id);
    if(!joined) {
        CloseHandle(pi.hThread);
        CloseHandle(pi.hProcess);
        goto cleanup;
    }

    CloseHandle(pi.hThread);

    spawn_server_process_attributes_free(&attrs);

    // Store process information in instance
    instance->dwProcessId = pi.dwProcessId;
#if defined(__CYGWIN__) || defined(__MSYS__)
    instance->child_pid = cygwin_winpid_to_pid((pid_t)pi.dwProcessId);
#else
    // On UCRT64, the Windows process ID is the native PID directly.
    instance->child_pid = (pid_t)pi.dwProcessId;
#endif
    instance->process_handle = pi.hProcess;
    instance->job_handle = job;

    // Convert handles to POSIX file descriptors
    instance->write_fd = pipe_stdin[PIPE_WRITE];
    instance->read_fd = pipe_stdout[PIPE_READ];
    instance->stderr_fd = pipe_stderr[PIPE_READ];

    // Add stderr_fd to the log forwarder
    instance->stderr_log_token = log_forwarder_add_fd(server->log_forwarder, instance->stderr_fd,
                                                      command, spawn_server_instance_pid(instance));
    if(instance->stderr_log_token == LOG_FORWARDER_TOKEN_NONE) {
        // nobody would drain it: close it, so the child's stderr writes fail instead of blocking on a full pipe
        close(instance->stderr_fd);
        instance->stderr_fd = -1;
    }

    errno_clear();
    nd_log(NDLS_COLLECTORS, NDLP_INFO,
           "SPAWN PARENT: created process for request No %zu, pid %d (winpid %d), command: %s",
           instance->request_id, (int)instance->child_pid, (int)pi.dwProcessId, command);

    return instance;

    cleanup:
    spawn_server_process_attributes_free(&attrs);
    if (job) CloseHandle(job);
    if (pipe_stdin[PIPE_READ] >= 0) close(pipe_stdin[PIPE_READ]);
    if (pipe_stdin[PIPE_WRITE] >= 0) close(pipe_stdin[PIPE_WRITE]);
    if (pipe_stdout[PIPE_READ] >= 0) close(pipe_stdout[PIPE_READ]);
    if (pipe_stdout[PIPE_WRITE] >= 0) close(pipe_stdout[PIPE_WRITE]);
    if (pipe_stderr[PIPE_READ] >= 0) close(pipe_stderr[PIPE_READ]);
    if (pipe_stderr[PIPE_WRITE] >= 0) close(pipe_stderr[PIPE_WRITE]);
    freez(instance);
    return NULL;
}

static char* GetErrorString(DWORD errorCode) {
    DWORD lastError = GetLastError();

    LPVOID lpMsgBuf;
    DWORD bufLen = FormatMessage(
            FORMAT_MESSAGE_ALLOCATE_BUFFER |
            FORMAT_MESSAGE_FROM_SYSTEM |
            FORMAT_MESSAGE_IGNORE_INSERTS,
            NULL,
            errorCode,
            MAKELANGID(LANG_NEUTRAL, SUBLANG_DEFAULT),
            (LPTSTR) &lpMsgBuf,
            0, NULL );

    SetLastError(lastError);

    if (bufLen) {
        char* errorString = (char*)LocalAlloc(LMEM_FIXED, bufLen + 1);
        if (errorString) {
            strcpy(errorString, (char*)lpMsgBuf);
        }
        LocalFree(lpMsgBuf);
        return errorString;
    }

    return NULL;
}

int map_status_code_to_signal(DWORD status_code) {
    switch (status_code) {
        case STATUS_ACCESS_VIOLATION:
            return SIGSEGV;
        case STATUS_ILLEGAL_INSTRUCTION:
            return SIGILL;
        case STATUS_FLOAT_DIVIDE_BY_ZERO:
        case STATUS_INTEGER_DIVIDE_BY_ZERO:
        case STATUS_ARRAY_BOUNDS_EXCEEDED:
        case STATUS_FLOAT_OVERFLOW:
        case STATUS_FLOAT_UNDERFLOW:
        case STATUS_FLOAT_INVALID_OPERATION:
            return SIGFPE;
        case STATUS_BREAKPOINT:
        case STATUS_SINGLE_STEP:
            return SIGTRAP;
        case STATUS_STACK_OVERFLOW:
        case STATUS_INVALID_HANDLE:
        case STATUS_INVALID_PARAMETER:
        case STATUS_NO_MEMORY:
        case STATUS_PRIVILEGED_INSTRUCTION:
        case STATUS_DLL_NOT_FOUND:
        case STATUS_DLL_INIT_FAILED:
        case STATUS_ORDINAL_NOT_FOUND:
        case STATUS_ENTRYPOINT_NOT_FOUND:
        case STATUS_CONTROL_STACK_VIOLATION:
        case STATUS_STACK_BUFFER_OVERRUN:
        case STATUS_ASSERTION_FAILURE:
        case STATUS_INVALID_CRUNTIME_PARAMETER:
        case STATUS_HEAP_CORRUPTION:
            return SIGABRT;
        case STATUS_CONTROL_C_EXIT:
            return SIGTERM; // we use this internally as such
        case STATUS_FATAL_APP_EXIT:
            return SIGTERM;
        default:
            return (status_code & 0xFF) << 8;
    }
}

static int spawn_server_exec_reap(SPAWN_SERVER *server, SPAWN_INSTANCE *si, bool killed);

// *signalled (optional) is set unless the child had already exited before the termination below. The termination
// is always reported as SIGTERM (STATUS_CONTROL_C_EXIT), so no status here is ever SIGKILL.
static int spawn_server_exec_terminate(SPAWN_SERVER *server __maybe_unused, SPAWN_INSTANCE *si, int timeout_ms, bool *signalled) {
    if(signalled) *signalled = false;
    if(!si) return -1;

    // this gives some warnings at the spawn-tester, but it is generally better
    // to have them, to avoid abnormal shutdown of the plugins
    if(si->read_fd != -1) { close(si->read_fd); si->read_fd = -1; }
    if(si->write_fd != -1) { close(si->write_fd); si->write_fd = -1; }

    DWORD wait_rc = WaitForSingleObject(si->process_handle, timeout_ms > 0 ? (DWORD)timeout_ms : 0);
    if(signalled) *signalled = wait_rc != WAIT_OBJECT_0;

    errno_clear();
    if(si->child_pid != -1 && kill(si->child_pid, SIGTERM) != 0)
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: child of request No %zu, pid %d (winpid %u), failed to be killed",
               si->request_id, (int)si->child_pid, si->dwProcessId);

    // terminate the child and everything it started; if this fails, closing the job in reap does it
    errno_clear();
    if(TerminateJobObject(si->job_handle, STATUS_CONTROL_C_EXIT) == 0)
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: child of request No %zu, pid %d (winpid %u), failed to be terminated (err %lu)",
               si->request_id, (int)si->child_pid, si->dwProcessId, (unsigned long)GetLastError());

    spawn_server_release_stderr_fd(server, si);

    return spawn_server_exec_reap(server, si, true);
}

int spawn_server_exec_kill(SPAWN_SERVER *server, SPAWN_INSTANCE *si, int timeout_ms) {
    return spawn_server_exec_terminate(server, si, timeout_ms, NULL);
}

SPAWN_TIMEDWAIT_RESULT spawn_server_exec_timedwait(SPAWN_SERVER *server, SPAWN_INSTANCE *si, int timeout_ms, int *status) {
    if(!si) { if(status) *status = -1; return SPAWN_TIMEDWAIT_EXITED; }

    if(si->read_fd != -1) { close(si->read_fd); si->read_fd = -1; }
    if(si->write_fd != -1) { close(si->write_fd); si->write_fd = -1; }

    // a negative timeout would become a huge DWORD (~INFINITE) to WaitForSingleObject; clamp to poll-once
    if(timeout_ms < 0) timeout_ms = 0;

    DWORD wait_rc = WaitForSingleObject(si->process_handle, (DWORD)timeout_ms);
    if(wait_rc == WAIT_TIMEOUT)
        // the process is still running; the caller decides whether to keep waiting or kill it
        return SPAWN_TIMEDWAIT_RUNNING;

    if(wait_rc == WAIT_FAILED) {
        // the handle is unusable, so we cannot confirm the process exited. We must NOT resolve as
        // EXITED and free the instance (it may still be alive), and we must NOT report RUNNING
        // either (a caller looping on RUNNING with a 0/"wait forever" timeout would spin forever).
        // Report ERROR: the caller keeps the instance and reclaims it by killing it.
        nd_log(NDLS_COLLECTORS, NDLP_ERR,
               "SPAWN PARENT: WaitForSingleObject() failed (err %lu) for request No %zu, pid %d (winpid %u)",
               (unsigned long)GetLastError(), si->request_id, (int)si->child_pid, si->dwProcessId);
        return SPAWN_TIMEDWAIT_ERROR;
    }

    // WAIT_OBJECT_0: the process exited; the blocking wait returns immediately now.
    int st = spawn_server_exec_wait(server, si);
    if(status) *status = st;
    return SPAWN_TIMEDWAIT_EXITED;
}

// After a kill, the job is closed before the wait: closing it kills whatever the kill missed, so the wait
// cannot block on it and nothing in the job survives.
static int spawn_server_exec_reap(SPAWN_SERVER *server, SPAWN_INSTANCE *si, bool killed) {
    if(si->read_fd != -1) { close(si->read_fd); si->read_fd = -1; }
    if(si->write_fd != -1) { close(si->write_fd); si->write_fd = -1; }

    if(killed)
        spawn_server_job_close(si, false);

    // wait for the process to end
    DWORD wait_rc = WaitForSingleObject(si->process_handle, INFINITE);

    DWORD exit_code = -1;
    GetExitCodeProcess(si->process_handle, &exit_code);
    CloseHandle(si->process_handle);

    // keep its background processes only when we know the child exited by itself
    spawn_server_job_close(si, wait_rc == WAIT_OBJECT_0);

    char *err = GetErrorString(exit_code);

    nd_log(NDLS_COLLECTORS, NDLP_INFO,
           "SPAWN PARENT: child of request No %zu, pid %d (winpid %u), exited with code %u (0x%x): %s",
           si->request_id, (int)si->child_pid, si->dwProcessId,
           (unsigned)exit_code, (unsigned)exit_code, err ? err : "(no reason text)");

    if(err)
        LocalFree(err);

    spawn_server_release_stderr_fd(server, si);

    freez(si);
    return map_status_code_to_signal(exit_code);
}

int spawn_server_exec_wait(SPAWN_SERVER *server, SPAWN_INSTANCE *si) {
    return spawn_server_exec_reap(server, si, false);
}

// Output-draining shutdown is implemented by the nofork backend.
int spawn_server_exec_shutdown(SPAWN_SERVER *server, SPAWN_INSTANCE *si, int timeout_ms, bool *signalled) {
    return spawn_server_exec_terminate(server, si, timeout_ms, signalled);
}

#endif

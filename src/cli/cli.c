// SPDX-License-Identifier: GPL-3.0-or-later

#include "daemon/pipename.h"
#include "daemon/common.h"

static uv_pipe_t client_pipe;
static bool client_pipe_close_requested;
static uv_write_t write_req;
static uv_shutdown_t shutdown_req;

static char command_string[MAX_COMMAND_LENGTH];
static unsigned command_string_size;

static int exit_status;

#if defined(OS_WINDOWS)
static bool command_pipe_server_is_trusted(HANDLE pipe)
{
    ULONG server_pid = 0;
    HANDLE process = NULL, token = NULL, membership_source = NULL, membership_token = NULL;
    PSID system_sid = NULL, administrators_sid = NULL;
    bool trusted = false;
    TOKEN_USER *user = NULL;
    TOKEN_ELEVATION elevation = {0};
    DWORD size = 0;
    SID_IDENTIFIER_AUTHORITY nt_authority = SECURITY_NT_AUTHORITY;

    if (!GetNamedPipeServerProcessId(pipe, &server_pid) || !server_pid)
        goto cleanup;
    process = OpenProcess(PROCESS_QUERY_LIMITED_INFORMATION, FALSE, server_pid);
    if (!process || GetProcessId(process) != server_pid ||
        !OpenProcessToken(process, TOKEN_QUERY, &token))
        goto cleanup;

    if (!GetTokenInformation(token, TokenUser, NULL, 0, &size) && GetLastError() != ERROR_INSUFFICIENT_BUFFER)
        goto cleanup;
    user = mallocz(size);
    if (!user || !GetTokenInformation(token, TokenUser, user, size, &size))
        goto cleanup;

    if (!AllocateAndInitializeSid(&nt_authority, 1, SECURITY_LOCAL_SYSTEM_RID,
                                  0, 0, 0, 0, 0, 0, 0, &system_sid))
        goto cleanup;
    if (EqualSid(user->User.Sid, system_sid)) {
        trusted = true;
        goto cleanup;
    }

    if (!GetTokenInformation(token, TokenElevation, &elevation, sizeof(elevation), &size) ||
        !elevation.TokenIsElevated ||
        !AllocateAndInitializeSid(&nt_authority, 2, SECURITY_BUILTIN_DOMAIN_RID,
                                  DOMAIN_ALIAS_RID_ADMINS, 0, 0, 0, 0, 0, 0, &administrators_sid))
        goto cleanup;

    if (!OpenProcessToken(process, TOKEN_QUERY | TOKEN_DUPLICATE, &membership_source) ||
        !DuplicateToken(membership_source, SecurityIdentification, &membership_token))
        goto cleanup;

    BOOL is_admin = FALSE;
    if (CheckTokenMembership(membership_token, administrators_sid, &is_admin) && is_admin)
        trusted = true;

cleanup:
    if (trusted) {
        ULONG verified_pid = 0;
        if (!GetNamedPipeServerProcessId(pipe, &verified_pid) || verified_pid != server_pid)
            trusted = false;
    }
    if (administrators_sid) FreeSid(administrators_sid);
    if (system_sid) FreeSid(system_sid);
    freez(user);
    if (membership_token) CloseHandle(membership_token);
    if (membership_source) CloseHandle(membership_source);
    if (token) CloseHandle(token);
    if (process) CloseHandle(process);
    return trusted;
}
#endif

static void close_client_pipe(void)
{
    if (!client_pipe_close_requested) {
        client_pipe_close_requested = true;
        uv_close((uv_handle_t *)&client_pipe, NULL);
    }
}

struct command_context {
    uv_work_t work;
    uv_stream_t *client;
    cmd_t idx;
    char *args;
    char *message;
    cmd_status_t status;
};

static void parse_command_reply(BUFFER *buf)
{
    char *response_string = (char *) buffer_tostring(buf);
    unsigned response_string_size = buffer_strlen(buf);
    FILE *stream = NULL;
    char *pos;
    char *status_end;
    int syntax_error = 0;

    for (pos = response_string ;
         pos < response_string + response_string_size  && !syntax_error ;
         ++pos) {
        /* Skip white-space characters */
        for ( ; isspace((uint8_t)*pos) && ('\0' != *pos); ++pos) ;

        if ('\0' == *pos)
            continue;

        switch (*pos) {
        case CMD_PREFIX_EXIT_CODE:
            pos++;
            status_end = pos;
            while (status_end < response_string + response_string_size && isdigit((uint8_t)*status_end))
                status_end++;

            if (status_end == pos || status_end >= response_string + response_string_size || *status_end != '\0') {
                syntax_error = 1;
                fprintf(stderr, "Syntax error, failed to parse command response.\n");
            }
            else {
                exit_status = atoi(pos);
                pos = status_end;
            }
            break;
        case CMD_PREFIX_INFO:
            stream = stdout;
            break;
        case CMD_PREFIX_ERROR:
            stream = stderr;
            break;
        default:
            syntax_error = 1;
            fprintf(stderr, "Syntax error, failed to parse command response.\n");
            break;
        }
        if (stream) {
            fprintf(stream, "%s\n", ++pos);
            pos += strlen(pos);
            stream = NULL;
        }
    }
}

static void pipe_read_cb(uv_stream_t *client, ssize_t nread, const uv_buf_t *buf)
{
    BUFFER  *response = client->data;

    if (0 == nread)
        fprintf(stderr, "%s: Zero bytes read by command pipe.\n", __func__);
    else if (UV_EOF == nread)
       parse_command_reply(response);
    else if (nread < 0) {
       fprintf(stderr, "%s: %s\n", __func__, uv_strerror(nread));
       (void)uv_read_stop((uv_stream_t *)client);
    }
    else
        buffer_fast_rawcat(response, buf->base, nread);

    if (buf && buf->len)
        free(buf->base);
}

static void alloc_cb(uv_handle_t *handle, size_t suggested_size, uv_buf_t *buf)
{
    (void)handle;

    buf->base = malloc(suggested_size);
    buf->len = suggested_size;
}

static void shutdown_cb(uv_shutdown_t* req, int status)
{
    int ret;

    (void)req;
    (void)status;

    /* receive reply */
    client_pipe.data = req->data;

    ret = uv_read_start((uv_stream_t *)&client_pipe, alloc_cb, pipe_read_cb);
    if (ret) {
        fprintf(stderr, "uv_read_start(): %s\n", uv_strerror(ret));
        close_client_pipe();
        return;
    }
}

static void pipe_write_cb(uv_write_t* req, int status)
{
    int ret;

    (void)status;

    uv_pipe_t *clientp = req->data;
    shutdown_req.data = clientp->data;

    ret = uv_shutdown(&shutdown_req, (uv_stream_t *)&client_pipe, shutdown_cb);
    if (ret) {
        fprintf(stderr, "uv_shutdown(): %s\n", uv_strerror(ret));
        close_client_pipe();
        return;
    }
}

static void connect_cb(uv_connect_t* req, int status)
{
    int ret;
    uv_buf_t write_buf;
    char *s;

    (void)req;
    if (status) {
        fprintf(stderr, "uv_pipe_connect(): %s\n", uv_strerror(status));
        fprintf(stderr, "Cannot connect to '%s'.\nMake sure the netdata service is running.\n", daemon_pipename());
        exit(-1);
    }
    if (0 == command_string_size) {
        s = fgets(command_string, MAX_COMMAND_LENGTH - 1, stdin);
    }
    (void)s; /* We don't need input to communicate with the server */
    command_string_size = strlen(command_string);
    client_pipe.data = req->data;

    write_req.data = &client_pipe;
    write_buf.base = command_string;
    write_buf.len = command_string_size;
    ret = uv_write(&write_req, (uv_stream_t *)&client_pipe, &write_buf, 1, pipe_write_cb);
    if (ret) {
        fprintf(stderr, "uv_write(): %s\n", uv_strerror(ret));
        close_client_pipe();
    }
//  fprintf(stderr, "COMMAND: Sending command: \"%s\"\n", command_string);
}

int main(int argc, char **argv)
{
    nd_log_initialize_for_external_plugins("netdatacli");

    int ret, i;
    static uv_loop_t* loop;
    uv_connect_t req;

    exit_status = -1; /* default status for when there is no command response from server */

    loop = uv_default_loop();

    ret = uv_pipe_init(loop, &client_pipe, 1);
    if (ret) {
        fprintf(stderr, "uv_pipe_init(): %s\n", uv_strerror(ret));
        return exit_status;
    }

    command_string_size = 0;
    command_string[0] = '\0';
    for (i = 1 ; i < argc ; ++i) {
        size_t to_copy = MIN(strlen(argv[i]), MAX_COMMAND_LENGTH - 1 - command_string_size);
        memcpy(command_string + command_string_size, argv[i], to_copy);
        command_string_size += to_copy;
        command_string[command_string_size] = '\0';

        if (command_string_size < MAX_COMMAND_LENGTH - 1) {
            command_string[command_string_size++] = ' ';
        } else {
            break;
        }
    }

    req.data = buffer_create(128, NULL);

    const char *pipename = daemon_pipename();

#if defined(OS_WINDOWS)
    // libuv's Windows client open does not expose SQOS flags. Open natively so
    // the server receives identification-only access to this process token.
    int wide_len = MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS, pipename, -1, NULL, 0);
    if (!wide_len) {
        fprintf(stderr, "Invalid UTF-8 in command-pipe path (Win32 error %lu).\n",
                (unsigned long)GetLastError());
        close_client_pipe();
        uv_run(loop, UV_RUN_DEFAULT);
        buffer_free(req.data);
        return exit_status;
    }

    wchar_t *wide_pipename = malloc((size_t)wide_len * sizeof(*wide_pipename));
    if (!wide_pipename || !MultiByteToWideChar(CP_UTF8, MB_ERR_INVALID_CHARS,
                                                pipename, -1, wide_pipename, wide_len)) {
        fprintf(stderr, "Cannot convert command-pipe path to UTF-16.\n");
        free(wide_pipename);
        close_client_pipe();
        uv_run(loop, UV_RUN_DEFAULT);
        buffer_free(req.data);
        return exit_status;
    }

    HANDLE pipe_handle = INVALID_HANDLE_VALUE;
    DWORD pipe_error = ERROR_SUCCESS;
    for (unsigned attempt = 0; attempt < 10; ++attempt) {
        pipe_handle = CreateFileW(wide_pipename, GENERIC_READ | GENERIC_WRITE, 0, NULL, OPEN_EXISTING,
                                  FILE_FLAG_OVERLAPPED | SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION,
                                  NULL);
        if (pipe_handle != INVALID_HANDLE_VALUE)
            break;

        pipe_error = GetLastError();
        if (pipe_error != ERROR_PIPE_BUSY || attempt == 9 || !WaitNamedPipeW(wide_pipename, 1000))
            break;
    }
    free(wide_pipename);

    if (pipe_handle == INVALID_HANDLE_VALUE) {
        connect_cb(&req, uv_translate_sys_error((int)pipe_error));
    }
    else {
        if (!command_pipe_server_is_trusted(pipe_handle)) {
            fprintf(stderr, "The command-pipe server is not a trusted Netdata service process.\n");
            CloseHandle(pipe_handle);
            close_client_pipe();
            uv_run(loop, UV_RUN_DEFAULT);
            buffer_free(req.data);
            return 1;
        }
        uv_file pipe_fd = uv_open_osfhandle((uv_os_fd_t)pipe_handle);
        if (pipe_fd < 0) {
            int saved_errno = errno;
            fprintf(stderr, "Cannot convert command-pipe handle to a libuv descriptor.\n");
            CloseHandle(pipe_handle);
            int uv_error;
            switch (saved_errno) {
                case EMFILE: uv_error = UV_EMFILE; break;
                case ENOMEM: uv_error = UV_ENOMEM; break;
                case EINVAL: uv_error = UV_EINVAL; break;
                case EBADF: uv_error = UV_EBADF; break;
                case EACCES: uv_error = UV_EACCES; break;
                case EINTR: uv_error = UV_EINTR; break;
                case EAGAIN: uv_error = UV_EAGAIN; break;
                case EEXIST: uv_error = UV_EEXIST; break;
                case ENOSPC: uv_error = UV_ENOSPC; break;
                default: uv_error = UV_EIO; break;
            }
            connect_cb(&req, uv_error);
        }
        else {
            // Successful adoption transfers pipe_fd ownership to libuv; close_client_pipe() closes it.
            ret = uv_pipe_open(&client_pipe, pipe_fd); // NOSONAR (c:S2095)
            if (ret) {
                close(pipe_fd);
                connect_cb(&req, ret);
            }
            else
                connect_cb(&req, 0);
        }
    }
#else
    uv_pipe_connect(&req, &client_pipe, pipename, connect_cb);
#endif

    uv_run(loop, UV_RUN_DEFAULT);

    close_client_pipe();
    uv_run(loop, UV_RUN_DEFAULT); // Complete the asynchronous close before returning.
    buffer_free(client_pipe.data);

    return exit_status;
}

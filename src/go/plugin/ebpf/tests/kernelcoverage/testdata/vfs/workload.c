// SPDX-License-Identifier: GPL-3.0-or-later
#define _GNU_SOURCE
#include <errno.h>
#include <fcntl.h>
#include <grp.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/mman.h>
#include <sys/resource.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/uio.h>
#include <unistd.h>

enum { worker_id = 65534, control_socket = 3, sync_range_bytes = 65536 };

static void expect(long result, long expected, const char *operation)
{
    long actual = result == -1 ? -errno : result;
    if (actual != expected) {
        fprintf(stderr, "%s: returned %ld, expected %ld\n", operation, actual, expected);
        exit(EXIT_FAILURE);
    }
}

static int open_file(const char *path, int flags)
{
    int file = open(path, flags | O_CLOEXEC, 0600);
    if (file < 0) {
        perror(path);
        exit(EXIT_FAILURE);
    }
    return file;
}

static void prepare(const char *path)
{
    expect(mkdir(path, 0700), 0, "create fixture directory");
    expect(chdir(path), 0, "enter fixture directory");
    expect(mkdir("denied", 0755), 0, "create protected directory");
    expect(close(open_file("denied/file", O_WRONLY | O_CREAT | O_EXCL)), 0,
           "close protected file");
    expect(chmod("denied", 0555), 0, "make protected directory read-only");
    expect(close(open_file("transfer", O_WRONLY | O_CREAT | O_EXCL)), 0,
           "close transfer file");
    int range = open_file("range-sync", O_RDWR | O_CREAT | O_EXCL);
    expect(ftruncate(range, 2 * sync_range_bytes), 0, "extend range sync file");
    expect(close(range), 0, "close range sync file");
    expect(mkfifo("idle-fifo", 0600), 0, "create idle FIFO");
    expect(mkfifo("blocked-fifo", 0600), 0, "create blocking FIFO");
    expect(chown("transfer", worker_id, worker_id), 0, "assign transfer file to worker");
    expect(chown("range-sync", worker_id, worker_id), 0, "assign range sync file to worker");
    expect(chown("idle-fifo", worker_id, worker_id), 0, "assign idle FIFO to worker");
    expect(chown("blocked-fifo", worker_id, worker_id), 0, "assign blocking FIFO to worker");
    expect(chown(".", worker_id, worker_id), 0, "assign fixture directory to worker");
}

static void run_operations(void)
{
    char buffer[71] = "synthetic VFS test data";
    struct iovec vectors[] = {
        { .iov_base = buffer, .iov_len = 11 },
        { .iov_base = buffer + 11, .iov_len = 29 },
    };

    expect(close(open_file("transfer", O_PATH)), 0, "close path-only descriptor");
    int writer = open_file("transfer", O_WRONLY | O_TRUNC);
    expect(write(writer, buffer, 13), 13, "scalar write");
    expect(writev(writer, vectors, 2), 18, "short vector write at file size limit");
    expect(write(writer, buffer, 13), -EFBIG, "write at file size limit");
    expect(fsync(writer), 0, "sync regular file");
    expect(fdatasync(writer), 0, "sync regular file data");

    int reader = open_file("transfer", O_RDONLY);
    expect(read(reader, buffer, 7), 7, "scalar read");
    expect(readv(reader, vectors, 2), 24, "short vector read");
    expect(read(reader, buffer, sizeof(buffer)), 0, "read at EOF");
    expect(lseek(reader, 27, SEEK_SET), 27, "seek towards end of file");
    expect(read(reader, buffer, sizeof(buffer)), 4, "short scalar read");
    expect(read(writer, buffer, sizeof(buffer)), -EBADF, "read from write-only file");
    expect(readv(writer, vectors, 2), -EBADF, "readv from write-only file");
    expect(write(reader, buffer, sizeof(buffer)), -EBADF, "write to read-only file");
    expect(writev(reader, vectors, 2), -EBADF, "writev to read-only file");
    expect(close(reader), 0, "close reader");
    expect(close(writer), 0, "close writer");

    expect(open("idle-fifo", O_WRONLY | O_NONBLOCK), -ENXIO, "open FIFO without a reader");
    int fifo = open_file("idle-fifo", O_RDONLY | O_NONBLOCK);
    expect(fsync(fifo), -EINVAL, "sync FIFO");
    expect(fdatasync(fifo), -EINVAL, "sync FIFO data");
    expect(close(fifo), 0, "close idle FIFO");

    // Sync only the second half of an existing file.
    int range = open_file("range-sync", O_RDWR);
    char *mapping = mmap(NULL, sync_range_bytes, PROT_READ | PROT_WRITE, MAP_SHARED, range, sync_range_bytes);
    if (mapping == MAP_FAILED) {
        perror("map range sync file");
        exit(EXIT_FAILURE);
    }
    mapping[0] = 'n';
    expect(msync(mapping, sync_range_bytes, MS_SYNC), 0, "sync a mapped file range");
    expect(munmap(mapping, sync_range_bytes), 0, "unmap range sync file");
    expect(close(range), 0, "close range sync file");

    // O_CREAT can dispatch through the filesystem's atomic_open instead.
    expect(mknod("new", S_IFREG | 0600, 0), 0, "create regular file with mknod");
    expect(mknod("denied/new", S_IFREG | 0600, 0), -EACCES, "create in protected directory");
    expect(unlink("new"), 0, "unlink new file");
    expect(unlink("denied/file"), -EACCES, "unlink from protected directory");

    // These are rejected before reaching the measured VFS methods.
    expect(read(-1, buffer, sizeof(buffer)), -EBADF, "read from invalid descriptor");
    expect(fsync(-1), -EBADF, "sync invalid descriptor");
    expect(unlink("missing"), -ENOENT, "unlink nonexistent file");
}

static void reply(char response)
{
    expect(send(control_socket, &response, 1, MSG_NOSIGNAL), 1, "reply to controller");
}

static void serve(void)
{
    int blocked = open_file("blocked-fifo", O_RDONLY | O_NONBLOCK);
    expect(fcntl(blocked, F_SETFL, 0), 0, "enable blocking FIFO reads");
    reply('r');
    char command;
    ssize_t length;
    while ((length = recv(control_socket, &command, 1, 0)) == 1) {
        switch (command) {
        case 'a':
            run_operations();
            break;
        case 'm': {
            char buffer[4096];
            expect(read(blocked, buffer, sizeof(buffer)), 3, "blocked FIFO read");
            if (memcmp(buffer, "abc", 3) != 0) {
                fprintf(stderr, "blocked FIFO returned unexpected data\n");
                exit(EXIT_FAILURE);
            }
            break;
        }
        default:
            fprintf(stderr, "unexpected worker command %d\n", command);
            exit(EXIT_FAILURE);
        }
        reply('d');
    }
    expect(length, 0, "receive worker command");
    expect(close(blocked), 0, "close blocking FIFO");
}

int main(int argc, char **argv)
{
    if (argc == 3 && strcmp(argv[1], "prepare") == 0) {
        prepare(argv[2]);
        return EXIT_SUCCESS;
    }
    if (argc < 3 || argc > 4 ||
        (strcmp(argv[1], "run") != 0 && !(argc == 3 && strcmp(argv[1], "serve") == 0))) {
        fprintf(stderr, "usage: %s prepare DIR | serve DIR | run DIR [REPETITIONS]\n", argv[0]);
        return EXIT_FAILURE;
    }
    expect(chdir(argv[2]), 0, "enter fixture directory");
    expect(setgroups(0, NULL), 0, "clear supplementary groups");
    expect(setgid(worker_id), 0, "set worker GID");
    expect(setuid(worker_id), 0, "set worker UID");
    if (signal(SIGXFSZ, SIG_IGN) == SIG_ERR) {
        perror("ignore file size signal");
        return EXIT_FAILURE;
    }
    const struct rlimit size = { .rlim_cur = 31, .rlim_max = RLIM_INFINITY };
    expect(setrlimit(RLIMIT_FSIZE, &size), 0, "set file size limit");

    if (strcmp(argv[1], "serve") == 0) {
        serve();
    } else {
        char *end;
        const char *number = argc == 4 ? argv[3] : "1";
        errno = 0;
        long repetitions = strtol(number, &end, 10);
        if (errno || *end || repetitions < 1) {
            fprintf(stderr, "invalid repetition count: %s\n", number);
            return EXIT_FAILURE;
        }
        for (long i = 0; i < repetitions; i++)
            run_operations();
    }
    return EXIT_SUCCESS;
}

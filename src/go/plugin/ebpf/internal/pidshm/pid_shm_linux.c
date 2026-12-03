// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && cgo && netdata_ebpf_libbpf

#include "pid_shm_linux.h"

#include <fcntl.h>
#include <limits.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/file.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <unistd.h>

#define PID_SHM_SIZE (sizeof(struct ebpfgo_shm_header) + PID_SHM_MAX_ROWS * sizeof(struct ebpf_pid_stat))

struct pid_shm {
    char *shm_name;
    char *sem_name;
    char *sem_path;
    int fd;
    struct ebpfgo_shm_header *header;
    sem_t *sem;
    struct stat sem_stat;
    size_t previous_count;
    size_t reserved_count;
    unsigned int wait_timeouts;
    bool retiring;
};

static int failure(const char **operation, const char *description, int code)
{
    *operation = description;
    return code;
}

static bool same_inode(const struct stat *left, const struct stat *right)
{
    return left->st_dev == right->st_dev && left->st_ino == right->st_ino;
}

// Look up the current name separately. A racing opener can hold an fd for a retired inode.
static int check_shm_name(const struct pid_shm *ctx, int expected_fd)
{
    int named_fd = shm_open(ctx->shm_name, O_RDONLY, 0);
    if (named_fd < 0)
        return errno;

    struct stat expected, named;
    int error = 0;
    if (fstat(expected_fd, &expected) != 0 || fstat(named_fd, &named) != 0)
        error = errno;
    else if (!same_inode(&expected, &named))
        error = ESTALE;
    close(named_fd);
    return error;
}

static int check_sem_name(const struct pid_shm *ctx, const struct stat *expected)
{
    struct stat named;
    if (lstat(ctx->sem_path, &named) != 0)
        return errno;
    if (!same_inode(expected, &named) || named.st_uid != expected->st_uid || named.st_size != expected->st_size)
        return ESTALE;
    return 0;
}

// Keep the SHM inode locked until after its name is removed. New-format writers cannot
// claim the old inode or create the next one until the semaphore has been removed.
static int retire_names(const struct pid_shm *ctx, int fd, const struct stat *sem, const char **operation)
{
    int error = check_shm_name(ctx, fd);
    if (error == ENOENT)
        return 0;
    if (error)
        return failure(operation, "verify v6 PID SHM name before removal", error);

    if (sem) {
        error = check_sem_name(ctx, sem);
        if (error && error != ENOENT)
            return failure(operation, "verify v6 PID semaphore name before removal", error);
        if (!error && sem_unlink(ctx->sem_name) != 0 && errno != ENOENT)
            return failure(operation, "remove retired v6 PID semaphore", errno);
    }

    if (shm_unlink(ctx->shm_name) != 0 && errno != ENOENT)
        return failure(operation, "remove retired v6 PID SHM", errno);
    return 0;
}

static void invalidate(struct ebpfgo_shm_header *header)
{
    // Even a reader that opens the old inode and the next semaphore sees a dead snapshot.
    // Atomic access is required because a dead semaphore holder cannot release the lock.
    // A reader that already saw the old commit stamp can finish copying its rows.
    __atomic_store_n(&header->last_publish_ut, 0, __ATOMIC_RELEASE);
}

static void release_generation(struct pid_shm *ctx)
{
    if (ctx->header)
        munmap(ctx->header, PID_SHM_SIZE);
    if (ctx->sem != SEM_FAILED)
        sem_close(ctx->sem);
    if (ctx->fd >= 0)
        close(ctx->fd);
    ctx->fd = -1;
    ctx->header = NULL;
    ctx->sem = SEM_FAILED;
    ctx->previous_count = 0;
    ctx->reserved_count = 0;
    ctx->wait_timeouts = 0;
    ctx->retiring = false;
}

static int existing_publisher(int fd, bool *has_rows, const char **operation)
{
    struct stat st;
    if (fstat(fd, &st) != 0)
        return failure(operation, "inspect existing v6 PID SHM", errno);
    if (!S_ISREG(st.st_mode) || st.st_uid != getuid())
        return failure(operation, "existing v6 PID SHM is not owned by the real UID", EACCES);

    // Incomplete initialization may have written the PID before sizing the mapping.
    const off_t header_size = sizeof(struct ebpfgo_shm_header);
    const off_t row_size = sizeof(struct ebpf_pid_stat);
    if (st.st_size < header_size || st.st_size > (off_t)PID_SHM_SIZE || (st.st_size - header_size) % row_size != 0)
        return failure(operation, "existing v6 PID SHM has an ambiguous size", EINVAL);

    struct ebpfgo_shm_header header;
    ssize_t bytes = pread(fd, &header, sizeof(header), 0);
    if (bytes < 0)
        return failure(operation, "read existing v6 PID SHM publisher", errno);
    if (bytes != (ssize_t)sizeof(header) || header.publisher_pid == 0 || header.publisher_pid > INT_MAX)
        return failure(operation, "existing v6 PID SHM lacks a verifiable publisher PID", EINVAL);

    if (kill((pid_t)header.publisher_pid, 0) == 0 || errno == EPERM)
        return failure(operation, "existing v6 PID SHM publisher is alive", EBUSY);
    if (errno != ESRCH)
        return failure(operation, "check existing v6 PID SHM publisher liveness", errno);

    if (header.live_count > (uint32_t)((st.st_size - header_size) / row_size) ||
        (st.st_size == header_size && (header.flags || header.last_publish_ut || header.update_every_s)))
        return failure(operation, "existing v6 PID SHM has an inconsistent header", EINVAL);
    *has_rows = st.st_size > header_size;
    return 0;
}

static int retire_dead_publisher(const struct pid_shm *ctx, const char **operation)
{
    int fd = shm_open(ctx->shm_name, O_RDONLY, 0);
    if (fd < 0)
        return failure(operation, "open existing v6 PID SHM for inspection", errno);

    bool has_rows;
    int error = existing_publisher(fd, &has_rows, operation);
    if (error)
        goto done;
    // Re-check the inode and the owner after excluding competing recovery attempts.
    if (flock(fd, LOCK_EX | LOCK_NB) != 0) {
        error = failure(operation, "lock existing v6 PID SHM for recovery", errno);
        goto done;
    }
    error = check_shm_name(ctx, fd);
    if (error) {
        error = failure(operation, "verify v6 PID SHM name during recovery", error);
        goto done;
    }
    error = existing_publisher(fd, &has_rows, operation);
    if (error)
        goto done;

    struct stat sem_stat;
    struct stat *sem = NULL;
    if (lstat(ctx->sem_path, &sem_stat) == 0) {
        // The creator sizes its mapping only after exclusive semaphore creation.
        // A PID-only header cannot establish ownership of an existing semaphore.
        if (!has_rows) {
            error = failure(operation, "incomplete v6 PID SHM beside an unverified semaphore; use a clean IPC namespace", EEXIST);
            goto done;
        }
        if (!S_ISREG(sem_stat.st_mode) || sem_stat.st_uid != getuid()) {
            error = failure(operation, "existing v6 PID semaphore is not owned by the real UID", EACCES);
            goto done;
        }
        if (sem_stat.st_size != (off_t)sizeof(sem_t)) {
            error = failure(operation, "existing v6 PID semaphore has an ambiguous size", EINVAL);
            goto done;
        }
        sem = &sem_stat;
    } else if (errno != ENOENT) {
        error = failure(operation, "inspect existing v6 PID semaphore", errno);
        goto done;
    }

    // Open for writing only after verifying ownership and the dead publisher.
    int write_fd = shm_open(ctx->shm_name, O_RDWR, 0);
    if (write_fd < 0) {
        error = failure(operation, "open retired v6 PID SHM for invalidation", errno);
        goto done;
    }
    struct stat writable, observed;
    if (fstat(fd, &observed) != 0 || fstat(write_fd, &writable) != 0)
        error = failure(operation, "inspect writable retired v6 PID SHM", errno);
    else if (!same_inode(&observed, &writable))
        error = failure(operation, "verify writable retired v6 PID SHM inode", ESTALE);
    else {
        struct ebpfgo_shm_header *header = mmap(NULL, sizeof(*header), PROT_READ | PROT_WRITE, MAP_SHARED, write_fd, 0);
        if (header == MAP_FAILED)
            error = failure(operation, "map retired v6 PID SHM header", errno);
        else {
            invalidate(header);
            munmap(header, sizeof(*header));
            error = retire_names(ctx, fd, sem, operation);
        }
    }
    close(write_fd);

done:
    close(fd);
    return error;
}

static int set_semaphore_permissions(struct pid_shm *ctx, const char **operation)
{
    // Linux sem_open has no fd or ownership API. Its named backing file is
    // also how we can verify ownership before forcibly retiring a stale name.
    int fd = open(ctx->sem_path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0)
        return failure(operation, "open new v6 PID semaphore backing file", errno);
    struct stat st;
    int error = 0;
    if (fstat(fd, &st) != 0)
        error = failure(operation, "inspect new v6 PID semaphore backing file", errno);
    else if (!same_inode(&ctx->sem_stat, &st))
        error = failure(operation, "verify new v6 PID semaphore inode", ESTALE);
    else if (fchown(fd, getuid(), getgid()) != 0)
        error = failure(operation, "set v6 PID semaphore owner", errno);
    else {
        ctx->sem_stat.st_uid = getuid();
        if (fchmod(fd, 0660) != 0)
            error = failure(operation, "set v6 PID semaphore permissions", errno);
    }
    close(fd);
    return error;
}

static int create_generation(struct pid_shm *ctx, const char **operation)
{
    int fd = shm_open(ctx->shm_name, O_CREAT | O_EXCL | O_RDWR, 0640);
    if (fd < 0 && errno == EEXIST) {
        int error = retire_dead_publisher(ctx, operation);
        if (error)
            return error;
        fd = shm_open(ctx->shm_name, O_CREAT | O_EXCL | O_RDWR, 0640);
    }
    if (fd < 0)
        return failure(operation, "create v6 PID SHM", errno);

    // The fd and name are exclusively ours. Store the PID before exposing a
    // full-size mapping to readers. A zero-length initializer has no verifiable owner.
    ctx->fd = fd;
    const struct stat *created_sem = NULL;
    int error;
    if (flock(fd, LOCK_EX | LOCK_NB) != 0) {
        error = failure(operation, "lock new v6 PID SHM", errno);
        goto fail;
    }
    if (fchown(fd, getuid(), getgid()) != 0 || fchmod(fd, 0640) != 0) {
        error = failure(operation, "set v6 PID SHM ownership and permissions", errno);
        goto fail;
    }
    uint32_t pid = (uint32_t)getpid();
    ssize_t bytes = pwrite(fd, &pid, sizeof(pid), offsetof(struct ebpfgo_shm_header, publisher_pid));
    if (bytes != (ssize_t)sizeof(pid)) {
        error = failure(operation, "write v6 PID SHM publisher PID", bytes < 0 ? errno : EIO);
        goto fail;
    }

    ctx->sem = sem_open(ctx->sem_name, O_CREAT | O_EXCL, 0660, 1);
    if (ctx->sem == SEM_FAILED) {
        const char *description = errno == EEXIST ?
            "v6 PID semaphore exists without a verified generation; use a clean IPC namespace" :
            "create v6 PID semaphore";
        error = failure(operation, description, errno);
        goto fail;
    }
    if (lstat(ctx->sem_path, &ctx->sem_stat) != 0) {
        error = failure(operation, "inspect new v6 PID semaphore name", errno);
        goto fail;
    }
    if (!S_ISREG(ctx->sem_stat.st_mode) || ctx->sem_stat.st_uid != geteuid() ||
        ctx->sem_stat.st_size != (off_t)sizeof(sem_t)) {
        error = failure(operation, "verify new v6 PID semaphore owner", ESTALE);
        goto fail;
    }
    created_sem = &ctx->sem_stat;

    error = set_semaphore_permissions(ctx, operation);
    if (error)
        goto fail;
    if (ftruncate(fd, PID_SHM_SIZE) != 0) {
        error = failure(operation, "size v6 PID SHM", errno);
        goto fail;
    }
    void *mapping = mmap(NULL, PID_SHM_SIZE, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
    if (mapping == MAP_FAILED) {
        error = failure(operation, "map v6 PID SHM", errno);
        goto fail;
    }
    ctx->header = mapping;
    return 0;

fail:;
    const char *cleanup_operation;
    retire_names(ctx, fd, created_sem, &cleanup_operation);
    release_generation(ctx);
    return error;
}

static bool valid_name(const char *name)
{
    return name[0] == '/' && name[1] && !strchr(name + 1, '/');
}

int pid_shm_open(struct pid_shm **out, const char *shm_name, const char *sem_name, const char **operation)
{
    if (!shm_name)
        shm_name = NETDATA_EBPFGO_INTEGRATION_NAME;
    if (!sem_name)
        sem_name = NETDATA_EBPFGO_SHM_INTEGRATION_NAME;
    if (!valid_name(shm_name) || !valid_name(sem_name))
        return failure(operation, "validate v6 PID SHM options", EINVAL);

    struct pid_shm *ctx = calloc(1, sizeof(*ctx));
    if (!ctx)
        return failure(operation, "allocate v6 PID SHM writer", errno);
    ctx->fd = -1;
    ctx->sem = SEM_FAILED;
    ctx->shm_name = strdup(shm_name);
    ctx->sem_name = strdup(sem_name);

    const size_t sem_path_size = sizeof(PID_SHM_SEM_PATH_PREFIX) + strlen(sem_name + 1);
    ctx->sem_path = malloc(sem_path_size);
    if (!ctx->shm_name || !ctx->sem_name || !ctx->sem_path) {
        pid_shm_close(ctx);
        return failure(operation, "allocate v6 PID SHM names", ENOMEM);
    }
    snprintf(ctx->sem_path, sem_path_size, PID_SHM_SEM_PATH_PREFIX "%s", sem_name + 1);

    int error = create_generation(ctx, operation);
    if (error) {
        pid_shm_close(ctx);
        return error;
    }

    *out = ctx;
    return 0;
}

static int replace_generation(struct pid_shm *ctx, const char **operation)
{
    if (ctx->header) {
        ctx->retiring = true;
        invalidate(ctx->header);
        int error = retire_names(ctx, ctx->fd, &ctx->sem_stat, operation);
        if (error)
            return error;
        release_generation(ctx);
    }

    return create_generation(ctx, operation);
}

static int publish_locked(struct pid_shm *ctx, const struct ebpf_pid_stat *rows, size_t count, uint32_t flags,
                          uint32_t update_every_s, const char **operation)
{
    if (count > ctx->reserved_count) {
        // The mapping is sparse. Reserve space before touching new pages so a full
        // tmpfs yields a publish error instead of SIGBUS in the running plugin.
        off_t offset = sizeof(*ctx->header) + ctx->reserved_count * sizeof(*rows);
        off_t length = (count - ctx->reserved_count) * sizeof(*rows);
        int error = posix_fallocate(ctx->fd, offset, length);
        if (error)
            return failure(operation, "reserve v6 PID SHM rows", error);
        ctx->reserved_count = count;
    }

    uint64_t now = ebpfgo_shm_now_monotonic_usec();
    if (!now)
        return failure(operation, "read v6 PID SHM monotonic clock", EIO);

    struct ebpf_pid_stat *entries = (struct ebpf_pid_stat *)((char *)ctx->header + sizeof(*ctx->header));
    __atomic_store_n(&ctx->header->update_every_s, update_every_s, __ATOMIC_RELEASE);
    __atomic_store_n(&ctx->header->flags, flags, __ATOMIC_RELEASE);
    if (count)
        memcpy(entries, rows, count * sizeof(*rows));
    if (ctx->previous_count > count)
        memset(entries + count, 0, (ctx->previous_count - count) * sizeof(*rows));
    ctx->previous_count = count;
    __atomic_store_n(&ctx->header->live_count, (uint32_t)count, __ATOMIC_RELEASE);
    __atomic_store_n(&ctx->header->last_publish_ut, now, __ATOMIC_RELEASE);
    return 0;
}

int pid_shm_publish(struct pid_shm *ctx, const struct ebpf_pid_stat *rows, size_t count, uint32_t flags,
                   uint32_t update_every_s, const char **operation)
{
    if (count > PID_SHM_MAX_ROWS)
        return failure(operation, "validate v6 PID SHM row count", EINVAL);

    if (!ctx->header || ctx->retiring) {
        int error = replace_generation(ctx, operation);
        if (error)
            return error;
    }

    int error = check_shm_name(ctx, ctx->fd);
    if (error)
        return failure(operation, "verify v6 PID SHM name before publication", error);
    error = check_sem_name(ctx, &ctx->sem_stat);
    if (error)
        return failure(operation, "verify v6 PID semaphore name before publication", error);

    if (!ebpfgo_shm_sem_wait(ctx->sem)) {
        int wait_error = errno;
        if (wait_error != ETIMEDOUT) {
            ctx->wait_timeouts = 0;
            return failure(operation, "wait for v6 PID semaphore", wait_error);
        }
        // POSIX semaphores remain held when a reader dies. Rotate a generation
        // we already own only after repeated timeouts so readers remap both objects.
        if (++ctx->wait_timeouts < 3)
            return failure(operation, "wait for v6 PID semaphore", wait_error);
        error = replace_generation(ctx, operation);
        if (error)
            return error;
        if (!ebpfgo_shm_sem_wait(ctx->sem))
            return failure(operation, "wait for replacement v6 PID semaphore", errno);
    }
    ctx->wait_timeouts = 0;

    error = publish_locked(ctx, rows, count, flags, update_every_s, operation);
    if (sem_post(ctx->sem) != 0) {
        int post_error = errno;
        // The producer cannot acknowledge a snapshot it failed to release.
        invalidate(ctx->header);
        ctx->retiring = true;
        if (!error)
            return failure(operation, "release v6 PID semaphore", post_error);
    }
    return error;
}

void pid_shm_close(struct pid_shm *ctx)
{
    if (!ctx)
        return;

    if (ctx->header) {
        const char *operation;
        invalidate(ctx->header);
        retire_names(ctx, ctx->fd, &ctx->sem_stat, &operation);
    }
    release_generation(ctx);
    free(ctx->shm_name);
    free(ctx->sem_name);
    free(ctx->sem_path);
    free(ctx);
}

// SPDX-License-Identifier: GPL-3.0-or-later
#ifndef _GNU_SOURCE
#define _GNU_SOURCE
#endif
#include "source.h"

#include <errno.h>
#include <fcntl.h>
#include <limits.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/sysmacros.h>
#include <unistd.h>

// Read only bounded kernel records. No NSS, directory enumeration, allocation or file body reads here.
#define MAPS_LIMIT (2U * 1024U * 1024U)
#define OPEN_DIR (O_PATH | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)

static JVM_ATTEMPT unavailable(void) {
    switch (errno) {
        case EACCES:
        case EPERM: return JVM_DENIED;
        case EMFILE:
        case ENFILE:
        case ENOMEM: return JVM_BUDGET;
        case ENOENT:
        case ESRCH: return JVM_NO_FILE;
        default: return JVM_AMBIGUOUS;
    }
}

static char *decimal(char buf[32], uint64_t n) {
    char *end = buf + 31;
    *end = 0;
    do {
        *--end = (char)('0' + n % 10);
        n /= 10;
    } while (n);
    return end;
}

static bool number(const char **cursor, unsigned base, uint64_t *value) {
    const char *p = *cursor;
    while (*p == ' ' || *p == '\t')
        p++;
    const char *start = p;
    uint64_t n = 0;
    for (;; p++) {
        unsigned digit;
        if (*p >= '0' && *p <= '9')
            digit = (unsigned)(*p - '0');
        else if (*p >= 'a' && *p <= 'f')
            digit = (unsigned)(*p - 'a') + 10;
        else
            break;
        if (digit >= base || n > (UINT64_MAX - digit) / base)
            return false;
        n = n * base + digit;
    }
    *cursor = p;
    *value = n;
    return p != start;
}

static JVM_ATTEMPT record(int task, const char *name, char *buf, size_t size) {
    int fd = openat(task, name, O_RDONLY | O_CLOEXEC | O_NOFOLLOW);
    if (fd < 0)
        return unavailable();
    size_t used = 0;
    JVM_ATTEMPT reason = JVM_BUDGET;
    while (used < size - 1) {
        ssize_t n = read(fd, buf + used, size - used - 1);
        if (n <= 0) {
            reason = n < 0 ? unavailable() : JVM_ACCEPTED;
            break;
        }
        used += n;
    }
    close(fd);
    buf[used] = 0;
    return reason;
}

static JVM_ATTEMPT identity(int task, JVM_OWNER owner, uint64_t *inner_pid) {
    char buf[16384];
    JVM_ATTEMPT status = record(task, "stat", buf, sizeof(buf));
    if (status != JVM_ACCEPTED)
        return status;
    const char *p = buf;
    uint64_t n;
    if (!number(&p, 10, &n) || n != owner.pid || strncmp(p, " (java) ", 8) || strrchr(p, ')') != p + 6)
        return JVM_AMBIGUOUS;
    p += 8;
    for (unsigned field = 3; field < 22; field++) {
        p = strchr(p, ' ');
        if (!p)
            return JVM_AMBIGUOUS;
        p++;
    }
    if (!number(&p, 10, &n) || n != owner.start_ticks || *p != ' ')
        return JVM_AMBIGUOUS;

    status = record(task, "status", buf, sizeof(buf));
    if (status != JVM_ACCEPTED)
        return status;
    p = strstr(buf, "\nUid:");
    if (!p)
        return JVM_AMBIGUOUS;
    p += 5;
    for (unsigned i = 0; i < 4; i++)
        if (!number(&p, 10, &n) || n != owner.uid)
            return JVM_AMBIGUOUS;
    p = strstr(buf, "\nNSpid:");
    if (!p)
        return JVM_AMBIGUOUS;
    p += 7;
    if (!number(&p, 10, &n) || n != owner.pid)
        return JVM_AMBIGUOUS;
    while (*p != '\n')
        if (!number(&p, 10, &n) || !n || n > INT32_MAX)
            return JVM_AMBIGUOUS;
    *inner_pid = n;
    return JVM_ACCEPTED;
}

typedef struct {
    char directory[NAME_MAX + 1];
    dev_t device;
    ino_t inode;
    uint64_t length;
} MAPPING;

// Match a shared writable mapping at offset zero. The pathname only selects a single
// validated basename beneath the target's tmp. Device and inode must match the open pin.
static bool mapping(const char *line, const char *pid, MAPPING *map) {
    const char *p = line;
    uint64_t start, end, offset, maj, min, inode;
    if (!number(&p, 16, &start) || *p++ != '-' || !number(&p, 16, &end) || end <= start ||
        strncmp(p, " rw-s ", 6))
        return true;
    p += 6;
    if (!number(&p, 16, &offset) || offset || !number(&p, 16, &maj) || *p++ != ':' ||
        !number(&p, 16, &min) || !number(&p, 10, &inode) || !inode)
        return true;
    while (*p == ' ')
        p++;
    const char *slash = strrchr(p, '/');
    if (!slash || strcmp(slash + 1, pid))
        return true;
    const char *dir = slash;
    while (dir > p && dir[-1] != '/')
        dir--;
    size_t len = (size_t)(slash - dir);
    const char prefix[] = "hsperfdata_";
    if (len < sizeof(prefix) || strncmp(dir, prefix, sizeof(prefix) - 1))
        return true;
    if (len >= sizeof(map->directory) || map->inode || maj > UINT_MAX || min > UINT_MAX ||
        (uint64_t)(ino_t)inode != inode || end - start > JVM_PERFDATA_MAX_BYTES)
        return false;
    memcpy(map->directory, dir, len);
    map->directory[len] = 0;
    map->device = makedev((unsigned)maj, (unsigned)min);
    map->inode = (ino_t)inode;
    map->length = end - start;
    return true;
}

static JVM_ATTEMPT find_mapping(int task, const char *pid, MAPPING *map) {
    int fd = openat(task, "maps", O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (fd < 0)
        return unavailable();

    char buf[16384];
    size_t used = 0, total = 0;
    JVM_ATTEMPT status = JVM_BUDGET;
    while (total < MAPS_LIMIT && used < sizeof(buf)) {
        size_t bytes = sizeof(buf) - used;
        if (bytes > MAPS_LIMIT - total)
            bytes = MAPS_LIMIT - total;
        ssize_t n = read(fd, buf + used, bytes);
        if (n < 0) {
            status = unavailable();
            break;
        }
        if (!n) {
            status = used ? JVM_AMBIGUOUS : map->inode ? JVM_ACCEPTED : JVM_NO_FILE;
            break;
        }
        total += n;
        used += n;
        char *line = buf, *next;
        while ((next = memchr(line, '\n', (size_t)(buf + used - line)))) {
            *next = 0;
            if (!mapping(line, pid, map)) {
                close(fd);
                return JVM_AMBIGUOUS;
            }
            line = next + 1;
        }
        used = (size_t)(buf + used - line);
        memmove(buf, line, used);
    }
    close(fd);
    return status;
}

static bool private_file(const struct stat *st, JVM_OWNER owner, const MAPPING *map) {
    return S_ISREG(st->st_mode) && st->st_uid == owner.uid && !(st->st_mode & 0077) &&
           st->st_nlink == 1 && st->st_dev == map->device && st->st_ino == map->inode &&
           st->st_size >= JVM_PERFDATA_HEADER_BYTES && (uint64_t)st->st_size == map->length;
}

static JVM_ATTEMPT locate(JVM_OWNER owner, JVM_SOURCE *src) {
    uint64_t inner;
    JVM_ATTEMPT result = identity(src->task, owner, &inner);
    if (result != JVM_ACCEPTED)
        return result;

    char digits[32];
    const char *pid = decimal(digits, inner);
    MAPPING map = {0};
    result = find_mapping(src->task, pid, &map);
    if (result != JVM_ACCEPTED)
        return result;

    // Follow only the kernel task-root link. Pin every subsequent component without following links.
    int root = openat(src->task, "root", O_PATH | O_DIRECTORY | O_CLOEXEC);
    if (root < 0)
        return unavailable();
    int tmp = openat(root, "tmp", OPEN_DIR);
    int dir = tmp < 0 ? -1 : openat(tmp, map.directory, OPEN_DIR);
    int pin = dir < 0 ? -1 : openat(dir, pid, O_PATH | O_NOFOLLOW | O_CLOEXEC);
    struct stat st;
    if (pin < 0)
        result = unavailable();
    else if (fstat(dir, &st) || st.st_uid != owner.uid || (st.st_mode & 0022) ||
             fstat(pin, &st) || !private_file(&st, owner, &map))
        result = JVM_AMBIGUOUS;
    else {
        src->device = st.st_dev;
        src->inode = st.st_ino;
        src->size = st.st_size;
        src->inner_pid = inner;
        // Reopen the checked regular inode. Never open an unchecked device or FIFO for reading.
        int fds = open("/proc/self/fd", OPEN_DIR);
        if (fds < 0)
            result = unavailable();
        else {
            src->fd = openat(fds, decimal(digits, (unsigned)pin), O_RDONLY | O_CLOEXEC | O_NONBLOCK | O_NOCTTY);
            if (src->fd < 0)
                result = unavailable();
            else if (fstat(src->fd, &st) || !private_file(&st, owner, &map))
                result = JVM_AMBIGUOUS;
            close(fds);
        }
    }
    if (pin >= 0)
        close(pin);
    if (dir >= 0)
        close(dir);
    if (tmp >= 0)
        close(tmp);
    close(root);
    return result;
}

void jvm_source_close(JVM_SOURCE *src) {
    if (src->fd >= 0)
        close(src->fd);
    if (src->task >= 0)
        close(src->task);
    src->fd = src->task = -1;
}

JVM_ATTEMPT jvm_source_open(JVM_OWNER owner, JVM_SOURCE *src) {
    *src = (JVM_SOURCE){.fd = -1, .task = -1};
    if (!jvm_owner_valid(owner))
        return JVM_AMBIGUOUS;
    int proc = open("/proc", OPEN_DIR);
    if (proc < 0)
        return unavailable();
    char digits[32];
    src->task = openat(proc, decimal(digits, owner.pid), OPEN_DIR);
    JVM_ATTEMPT result = src->task < 0 ? unavailable() : locate(owner, src);
    close(proc);
    if (result != JVM_ACCEPTED)
        jvm_source_close(src);
    return result;
}

JVM_ATTEMPT jvm_source_verify(JVM_OWNER owner, const JVM_SOURCE *src) {
    JVM_SOURCE current = {.task = src->task, .fd = -1};
    JVM_ATTEMPT result = locate(owner, &current);
    if (result == JVM_ACCEPTED) {
        uint64_t inner;
        if (current.device != src->device || current.inode != src->inode || current.size != src->size ||
            current.inner_pid != src->inner_pid || identity(src->task, owner, &inner) != JVM_ACCEPTED ||
            inner != src->inner_pid)
            result = JVM_AMBIGUOUS;
    }
    if (current.fd >= 0)
        close(current.fd);
    return result;
}

// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_STATUS_FILE_IO_H
#define NETDATA_STATUS_FILE_IO_H

#include "libnetdata/libnetdata.h"
#include "status-file.h"

// Call once at startup, before any load or save, with the user become_daemon() will switch to.
void status_file_io_init(const char *user);

// cb gets the contents of the newest eligible copy (1 to 64 KiB).
bool status_file_io_load(const char *filename, bool (*cb)(const char *, size_t, void *), void *data, bool log);
void status_file_io_remove(const char *filename);
// sync_file: fsync the file before publishing it. Without it the save survives a process kill (the data is in the
// kernel page cache), but a power loss may leave the file empty or zero-filled.
bool status_file_io_save(const char *filename, const void *data, size_t size, bool log, bool sync_file);

// for tests: the checks status_file_io_init() makes on the shared directory, and a way to use another one
bool status_file_io_shared_dir_valid(const struct stat *st, uint32_t fs_type);
void status_file_io_set_shared_dir(const char *directory, uid_t uid, gid_t gid);

#endif //NETDATA_STATUS_FILE_IO_H

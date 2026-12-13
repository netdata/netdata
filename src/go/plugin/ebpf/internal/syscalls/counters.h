// SPDX-License-Identifier: GPL-3.0-or-later

#ifndef NETDATA_GO_SYSCALL_COUNTERS_H
#define NETDATA_GO_SYSCALL_COUNTERS_H

enum nd_syscall_counter {
    ND_MOUNT,
    ND_UMOUNT,
    ND_MOUNT_ERRORS,
    ND_UMOUNT_ERRORS,
    ND_SYNC,
    ND_SYNCFS,
    ND_MSYNC,
    ND_FSYNC,
    ND_FDATASYNC,
    ND_SYNC_FILE_RANGE,
    ND_SYSCALL_COUNTERS,
};

#endif

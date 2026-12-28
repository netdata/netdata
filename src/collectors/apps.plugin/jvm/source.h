// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include "snapshot.h"
#include <sys/types.h>

typedef struct {
    int task, fd;
    uint64_t inner_pid;
    dev_t device;
    ino_t inode;
    off_t size;
} JVM_SOURCE;

// Broker only. No path is accepted from a caller. On success retain both pins until post-read verification.
JVM_ATTEMPT jvm_source_open(JVM_OWNER owner, JVM_SOURCE *source);
JVM_ATTEMPT jvm_source_verify(JVM_OWNER owner, const JVM_SOURCE *source);
void jvm_source_close(JVM_SOURCE *source);

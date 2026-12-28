// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include "perfdata.h"

#include <stdbool.h>

#define JVM_PROTOCOL_VERSION 1U
#define JVM_READER_HELLO (UINT64_C(0x4a564d5200000000) | JVM_PROTOCOL_VERSION)

// Host PID, process birth in /proc ticks, effective UID. The producer epoch is scoped to one boot.
typedef struct {
    uint64_t pid, start_ticks, uid;
} JVM_OWNER;

static inline bool jvm_same_owner(JVM_OWNER a, JVM_OWNER b) {
    return a.pid == b.pid && a.start_ticks == b.start_ticks && a.uid == b.uid;
}

typedef struct {
    uint64_t boot_us, wall_us;
} JVM_TIME;

typedef struct {
    JVM_OWNER owner;
    uint64_t producer, reader, scan, request;
    JVM_TIME started; // before file lookup
} JVM_JOB;

typedef struct {
    JVM_JOB job;
    JVM_TIME observed; // sampled immediately before the read
    JVM_PERFDATA_STATUS status;
    JVM_PERFDATA data;
} JVM_REPLY;

bool jvm_time_now(JVM_TIME *now);
bool jvm_owner_valid(JVM_OWNER owner);
bool jvm_job_equal(const JVM_JOB *a, const JVM_JOB *b);
bool jvm_reply_valid(const JVM_REPLY *reply);

typedef enum {
    JVM_IO_OK,
    JVM_IO_AGAIN,
    JVM_IO_LOST, // peer closed the channel
    JVM_IO_ERROR,
    JVM_IO_INCOMPATIBLE,
    JVM_IO_INVALID,
    JVM_IO_SOURCE_CHANGED, // Valid request, but the file changed during descriptor transfer.
} JVM_IO;

JVM_IO jvm_io_error(int error);

// Private Linux socket pair. Send borrows the descriptor. Only a successful receive transfers ownership.
// The broker must independently verify process and file association before dispatch and after acquisition.
bool jvm_channel_open(int pair[2]);
JVM_IO jvm_send_job(int socket, const JVM_JOB *job, int fd);
// SOURCE_CHANGED returns the job for an error reply. Only OK returns a descriptor and size.
JVM_IO jvm_receive_job(int socket, JVM_JOB *job, int *fd, size_t *size);
JVM_IO jvm_send_reply(int socket, const JVM_REPLY *reply);
JVM_IO jvm_receive_reply(int socket, const JVM_JOB *expected, JVM_REPLY *reply);

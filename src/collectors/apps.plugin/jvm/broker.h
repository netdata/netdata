// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include "snapshot.h"
#include <sys/types.h>

// Trusted private control messages between apps and its forked broker, never exposed to the decoder.
typedef struct {
    JVM_ATTEMPT result;
    JVM_REPLY reply;
} JVM_COMPLETION;

static inline bool jvm_pair_failed(JVM_ATTEMPT result) {
    return result == JVM_WORKER_EXIT || result == JVM_CHANNEL_ERROR || result == JVM_BAD_RESULT;
}

static inline JVM_ATTEMPT jvm_channel_failure(JVM_IO status) {
    return status == JVM_IO_LOST ? JVM_WORKER_EXIT : JVM_CHANNEL_ERROR;
}

typedef struct {
    int control;
    pid_t broker, decoder;
} JVM_PAIR;

bool jvm_pair_start(JVM_PAIR *pair, const char *reader);
bool jvm_pair_reaped(JVM_PAIR *pair);
void jvm_pair_stop(JVM_PAIR *pair);

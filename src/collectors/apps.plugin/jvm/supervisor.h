// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include "snapshot.h"

typedef struct jvm_supervisor JVM_SUPERVISOR;

// Count each failed pair once, before stopping either child.
typedef struct {
    uint64_t timeouts, exits, invalid_replies, startup, transport;
} JVM_READER_FAILURES;

typedef struct {
    JVM_VIEW view;
    JVM_READER_FAILURES failures;
    JVM_ROLE roles[JVM_CACHE_MAX]; // aligned with confirmed view rows
    size_t excluded;
    bool idle;
} JVM_DISCOVERY;

// Single inventory producer. Stop after the last view user exits. No calls under apps locks.
JVM_SUPERVISOR *jvm_supervisor_start(bool enabled, uint64_t interval_us);
bool jvm_supervisor_submit(JVM_SUPERVISOR *supervisor, const JVM_INVENTORY *inventory);
bool jvm_supervisor_view(JVM_SUPERVISOR *supervisor, JVM_DISCOVERY *out);
int jvm_supervisor_events(JVM_SUPERVISOR *supervisor);
bool jvm_supervisor_current(JVM_SUPERVISOR *supervisor, const JVM_REPLY *sample);
void jvm_supervisor_stop(JVM_SUPERVISOR *supervisor);

// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include "../apps_plugin.h"
#include "supervisor.h"

#define JVM_ACCESS (HTTP_ACCESS_SIGNED_ID | HTTP_ACCESS_SAME_SPACE | HTTP_ACCESS_SENSITIVE_DATA)
#define JVM_DESCRIPTION "Compare estimated JVM heap use, process RSS and live platform threads. Open a row for collection details."

typedef enum {
    JVM_ADMITTED, JVM_OBSERVING, JVM_UNCERTAIN, JVM_LIMITED, JVM_UNCONFIRMED,
    JVM_OUTPUT_LOST, JVM_AWAITING_READ
} JVM_ADMISSION;

static inline bool jvm_signals_complete(const JVM_PERFDATA *d) {
    bool g1 = d->policy == JVM_GC_G1 && d->java_major >= 11;
    return d->heap_used_bytes.state == JVM_SIGNAL_PRESENT && d->live_threads.state == JVM_SIGNAL_PRESENT &&
           d->loaded_classes.state == JVM_SIGNAL_PRESENT && d->young_collections.state == JVM_SIGNAL_PRESENT &&
           d->full_collections.state == JVM_SIGNAL_PRESENT && (!g1 || d->g1_concurrent_phases.state == JVM_SIGNAL_PRESENT);
}

static inline unsigned jvm_rate_mask(const JVM_PERFDATA *d) {
    return (d->young_collections.state == JVM_SIGNAL_PRESENT ? 1U : 0U) |
           (d->full_collections.state == JVM_SIGNAL_PRESENT ? 2U : 0U) |
           (d->g1_concurrent_phases.state == JVM_SIGNAL_PRESENT ? 4U : 0U);
}

#define JVM_HISTORY_KEY_SIZE 40U

typedef struct {
    char key[JVM_HISTORY_KEY_SIZE];
    JVM_ADMISSION state;
    unsigned defined; // chart contexts already published for this history
    bool baseline;
} JVM_PUBLICATION;

typedef struct {
    JVM_DISCOVERY discovery;
    JVM_PUBLICATION owners[JVM_CACHE_MAX];
    uint64_t boot_s, dropped;
} JVM_REPORT;

bool jvm_publisher_start(JVM_SUPERVISOR *supervisor);
void jvm_publisher_scanning(uint64_t revision);
void jvm_publisher_stop(void);
void jvm_report_copy(JVM_REPORT *report);
void jvm_chart_contexts_json(BUFFER *wb, unsigned defined);
void function_jvm(const char *transaction, char *function, usec_t *stop, bool *cancelled, BUFFER *payload,
                  HTTP_ACCESS access, const char *source, void *data);

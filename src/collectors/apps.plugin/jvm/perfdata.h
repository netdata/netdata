// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include <stddef.h>
#include <stdint.h>

#define JVM_PERFDATA_MAX_BYTES (64U * 1024U)
#define JVM_PERFDATA_HEADER_BYTES 32U

typedef enum {
    JVM_PERFDATA_OK,
    JVM_PERFDATA_MALFORMED,
    JVM_PERFDATA_UNSUPPORTED,
    JVM_PERFDATA_INCOMPLETE,
    JVM_PERFDATA_CHANGED,
    JVM_PERFDATA_LIMIT,
    JVM_PERFDATA_DUPLICATE,
} JVM_PERFDATA_STATUS;

typedef enum {
    JVM_SIGNAL_MISSING = 0,
    JVM_SIGNAL_PRESENT,
    JVM_SIGNAL_INVALID,
    JVM_SIGNAL_UNSUPPORTED,
} JVM_SIGNAL_STATE;

typedef struct {
    JVM_SIGNAL_STATE state;
    uint64_t value; // meaningful only when PRESENT, always fits a signed 64-bit dimension
} JVM_SIGNAL;

typedef enum {
    JVM_GC_UNKNOWN = 0,
    JVM_GC_SERIAL,
    JVM_GC_PARALLEL,
    JVM_GC_G1,
} JVM_GC_POLICY;

typedef struct {
    unsigned java_major; // zero for unrecognized specification versions
    JVM_GC_POLICY policy;
    JVM_SIGNAL live_threads;
    JVM_SIGNAL loaded_classes;
    JVM_SIGNAL heap_used_bytes;
    JVM_SIGNAL young_collections;
    JVM_SIGNAL full_collections;
    JVM_SIGNAL g1_concurrent_phases;
    JVM_SIGNAL ticks; // optional progress evidence, never a sample timestamp
} JVM_PERFDATA;

typedef struct {
    uint8_t bytes[JVM_PERFDATA_HEADER_BYTES];
} JVM_PERFDATA_HEADER;

// Supply an immutable private copy and a separate, complete prologue reread from the same
// open source. The caller owns identity checks. On failure no field is marked present.
JVM_PERFDATA_STATUS jvm_perfdata_decode(const uint8_t *image, size_t length,
                                        const JVM_PERFDATA_HEADER *confirmed, JVM_PERFDATA *out);

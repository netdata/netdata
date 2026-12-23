// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include "launch.h"
#include "protocol.h"

#define JVM_CACHE_MAX 64U
#define JVM_PROCESS_SIGHTINGS 3U
#define JVM_HASH_SIZE 33U

// A scan, its work queue and the resulting samples share the same freshness window.
static inline uint64_t jvm_lifetime_us(uint64_t interval_us) {
    return interval_us + interval_us / 2;
}

typedef enum { JVM_PROCESS, JVM_SERVICE, JVM_DOCKER } JVM_SCOPE;

typedef struct {
    JVM_SCOPE scope;
    char key[JVM_HASH_SIZE]; // hash of the full verified unit or container ID
    char service[81], container[81], image[97], name[JVM_NAME_SIZE];
    uint8_t name_min_java;
    bool primary;
    unsigned sightings;
    JVM_SIGNAL rss; // from this process scan, independent of PerfData
    uint64_t parent_pid, parent_start_ticks;
    bool same_cgroup, init_parent;
} JVM_ROLE;

typedef enum {
    JVM_SCAN_NONE,
    JVM_SCAN_COMPLETE,
    JVM_SCAN_PARTIAL,
    JVM_SCAN_FAILED,
} JVM_SCAN_STATE;

typedef struct {
    uint64_t producer, revision, boot_us;
    JVM_SCAN_STATE state;
    size_t count, omitted; // reported owners and known losses from incomplete discovery
    size_t deferred; // known candidates outside the selection, independent of discovery loss
} JVM_SCAN;

typedef struct {
    JVM_SCAN scan;
    JVM_OWNER owners[JVM_CACHE_MAX];
    JVM_ROLE roles[JVM_CACHE_MAX];
    size_t excluded;
    bool idle; // confirmed empty beyond the restart grace period
} JVM_INVENTORY;

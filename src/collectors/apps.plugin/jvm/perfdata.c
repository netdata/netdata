// SPDX-License-Identifier: GPL-3.0-or-later

#include "perfdata.h"

#include <stdbool.h>
#include <string.h>

// HotSpot PerfData v2, little-endian payload. The magic has a fixed byte order.
enum { ENTRY_HEADER = 20, MAX_ENTRIES = 1024 };
enum { UNITS_NONE = 1, UNITS_BYTES, UNITS_TICKS, UNITS_EVENTS, UNITS_STRING };
enum { CONSTANT = 1, MONOTONIC, VARIABLE };

typedef enum {
    VERSION, POLICY, THREADS, LOADED, SHARED, TICKS,
    YOUNG_SPACES, OLD_SPACES,
    EDEN_NAME, S0_NAME, S1_NAME, OLD_NAME,
    EDEN_USED, S0_USED, S1_USED, OLD_USED,
    GC0_NAME, GC1_NAME, GC2_NAME, GC0_COUNT, GC1_COUNT, GC2_COUNT,
    KEY_COUNT,
} KEY;

static const char *const keys[KEY_COUNT] = {
    [VERSION] = "java.property.java.vm.specification.version",
    [POLICY] = "sun.gc.policy.name",
    [THREADS] = "java.threads.live",
    [LOADED] = "java.cls.loadedClasses",
    [SHARED] = "java.cls.sharedLoadedClasses",
    [TICKS] = "sun.os.hrt.ticks",
    [YOUNG_SPACES] = "sun.gc.generation.0.spaces",
    [OLD_SPACES] = "sun.gc.generation.1.spaces",
    [EDEN_NAME] = "sun.gc.generation.0.space.0.name",
    [S0_NAME] = "sun.gc.generation.0.space.1.name",
    [S1_NAME] = "sun.gc.generation.0.space.2.name",
    [OLD_NAME] = "sun.gc.generation.1.space.0.name",
    [EDEN_USED] = "sun.gc.generation.0.space.0.used",
    [S0_USED] = "sun.gc.generation.0.space.1.used",
    [S1_USED] = "sun.gc.generation.0.space.2.used",
    [OLD_USED] = "sun.gc.generation.1.space.0.used",
    [GC0_NAME] = "sun.gc.collector.0.name",
    [GC1_NAME] = "sun.gc.collector.1.name",
    [GC2_NAME] = "sun.gc.collector.2.name",
    [GC0_COUNT] = "sun.gc.collector.0.invocations",
    [GC1_COUNT] = "sun.gc.collector.1.invocations",
    [GC2_COUNT] = "sun.gc.collector.2.invocations",
};

// Only references into the private image. Nothing here escapes the decode call.
typedef struct {
    const uint8_t *entries[KEY_COUNT];
    bool extra_heap_space;
} INDEX;

static uint32_t le32(const uint8_t *p) {
    return p[0] | ((uint32_t)p[1] << 8) | ((uint32_t)p[2] << 16) | ((uint32_t)p[3] << 24);
}

static JVM_PERFDATA_STATUS build_index(const uint8_t *image, size_t length, INDEX *index) {
    static const uint8_t magic[] = {0xca, 0xfe, 0xc0, 0xc0};
    if (memcmp(image, magic, sizeof(magic)) != 0)
        return JVM_PERFDATA_MALFORMED;
    if (image[4] != 1 || image[5] != 2 || image[6] != 0)
        return JVM_PERFDATA_UNSUPPORTED;
    if (image[7] != 1 || le32(image + 12) != 0)
        return JVM_PERFDATA_INCOMPLETE;

    size_t used = le32(image + 8), offset = le32(image + 24);
    uint32_t count = le32(image + 28);
    if (count > MAX_ENTRIES)
        return JVM_PERFDATA_LIMIT;
    if (offset != JVM_PERFDATA_HEADER_BYTES || used > length || offset > used ||
        !count || count > (used - offset) / ENTRY_HEADER)
        return JVM_PERFDATA_MALFORMED;

    for (uint32_t i = 0; i < count; i++) {
        if (used - offset < ENTRY_HEADER)
            return JVM_PERFDATA_MALFORMED;
        const uint8_t *entry = image + offset;
        size_t size = le32(entry), name = le32(entry + 4), vector = le32(entry + 8), data = le32(entry + 16);
        if (size > used - offset || size % 8 || name != ENTRY_HEADER || data <= name || data >= size ||
            !entry[name] || !memchr(entry + name, 0, data - name))
            return JVM_PERFDATA_MALFORMED;

        if (entry[12] == 'J') {
            if (vector || data % 8 || size - data != 8)
                return JVM_PERFDATA_MALFORMED;
        }
        else if (entry[12] == 'B') {
            if (!vector || vector > size - data || !memchr(entry + data, 0, vector))
                return JVM_PERFDATA_MALFORMED;
        }
        else
            return JVM_PERFDATA_UNSUPPORTED;

        const char *key_name = (const char *)entry + name;
        size_t key;
        for (key = 0; key < KEY_COUNT; key++) {
            if (strcmp(key_name, keys[key]) != 0)
                continue;
            if (index->entries[key])
                return JVM_PERFDATA_DUPLICATE;
            index->entries[key] = entry;
            break;
        }
        // Reject an inconsistent four-space layout even if the declared space counts look right.
        if (key == KEY_COUNT && strncmp(key_name, "sun.gc.generation.", sizeof("sun.gc.generation.") - 1) == 0) {
            size_t len = strlen(key_name);
            if (strstr(key_name, ".space.") && strcmp(key_name + len - 5, ".used") == 0)
                index->extra_heap_space = true;
        }
        offset += size;
    }
    return offset == used ? JVM_PERFDATA_OK : JVM_PERFDATA_MALFORMED;
}

static JVM_SIGNAL number(const uint8_t *entry, uint8_t units, uint8_t variability) {
    if (!entry)
        return (JVM_SIGNAL){.state = JVM_SIGNAL_MISSING};
    if (entry[12] != 'J' || entry[14] != units || entry[15] != variability)
        return (JVM_SIGNAL){.state = JVM_SIGNAL_INVALID};

    const uint8_t *data = entry + le32(entry + 16);
    uint64_t value = le32(data) | ((uint64_t)le32(data + 4) << 32);
    if (value > INT64_MAX)
        return (JVM_SIGNAL){.state = JVM_SIGNAL_INVALID};
    return (JVM_SIGNAL){.state = JVM_SIGNAL_PRESENT, .value = value};
}

static JVM_SIGNAL_STATE constant_string(const uint8_t *entry, const char **value) {
    if (!entry)
        return JVM_SIGNAL_MISSING;
    if (entry[12] != 'B' || entry[14] != UNITS_STRING || entry[15] != CONSTANT)
        return JVM_SIGNAL_INVALID;
    const char *data = (const char *)entry + le32(entry + 16);
    size_t length = le32(entry + 8);
    if (strlen(data) + 1 != length)
        return JVM_SIGNAL_INVALID;
    *value = data;
    return JVM_SIGNAL_PRESENT;
}

static JVM_SIGNAL_STATE label(const uint8_t *entry, const char *expected) {
    const char *value;
    JVM_SIGNAL_STATE state = constant_string(entry, &value);
    if (state != JVM_SIGNAL_PRESENT)
        return state;
    return strcmp(value, expected) == 0 ? JVM_SIGNAL_PRESENT : JVM_SIGNAL_UNSUPPORTED;
}

static JVM_SIGNAL add(JVM_SIGNAL a, JVM_SIGNAL b) {
    if (a.state != JVM_SIGNAL_PRESENT)
        return a;
    if (b.state != JVM_SIGNAL_PRESENT)
        return b;
    if (a.value > INT64_MAX - b.value)
        return (JVM_SIGNAL){.state = JVM_SIGNAL_INVALID};
    a.value += b.value;
    return a;
}

static unsigned java_major(const char *version) {
    static const struct { const char *name; unsigned major; } versions[] = {
        {"1.8", 8}, {"11", 11}, {"17", 17}, {"21", 21}, {"25", 25},
    };
    for (size_t i = 0; i < sizeof(versions) / sizeof(versions[0]); i++)
        if (strcmp(version, versions[i].name) == 0)
            return versions[i].major;
    return 0;
}

static JVM_GC_POLICY gc_policy(const char *policy) {
    if (strcmp(policy, "Copy:MSC") == 0)
        return JVM_GC_SERIAL;
    if (strcmp(policy, "ParScav:MSC") == 0)
        return JVM_GC_PARALLEL;
    if (strcmp(policy, "GarbageFirst") == 0)
        return JVM_GC_G1;
    return JVM_GC_UNKNOWN;
}

static JVM_SIGNAL heap_used(const INDEX *index, JVM_GC_POLICY policy) {
    const uint8_t *const *e = index->entries;
    JVM_SIGNAL young = number(e[YOUNG_SPACES], UNITS_NONE, CONSTANT);
    JVM_SIGNAL old = number(e[OLD_SPACES], UNITS_NONE, CONSTANT);
    if (young.state != JVM_SIGNAL_PRESENT)
        return young;
    if (old.state != JVM_SIGNAL_PRESENT)
        return old;
    if (index->extra_heap_space || young.value != 3 || old.value != 1)
        return (JVM_SIGNAL){.state = JVM_SIGNAL_UNSUPPORTED};

    const char *names[] = {"eden", "s0", "s1", policy == JVM_GC_G1 ? "space" : "old"};
    JVM_SIGNAL bytes = {.state = JVM_SIGNAL_PRESENT};
    for (size_t i = 0; i < 4; i++) {
        JVM_SIGNAL_STATE state = label(e[EDEN_NAME + i], names[i]);
        if (state != JVM_SIGNAL_PRESENT)
            return (JVM_SIGNAL){.state = state};
        bytes = add(bytes, number(e[EDEN_USED + i], UNITS_BYTES, VARIABLE));
    }
    return bytes;
}

static JVM_SIGNAL event(const INDEX *index, unsigned slot, const char *name) {
    if (!name)
        return (JVM_SIGNAL){.state = JVM_SIGNAL_UNSUPPORTED};
    JVM_SIGNAL_STATE state = label(index->entries[GC0_NAME + slot], name);
    if (state != JVM_SIGNAL_PRESENT)
        return (JVM_SIGNAL){.state = state};
    return number(index->entries[GC0_COUNT + slot], UNITS_EVENTS, MONOTONIC);
}

static void project_gc(const INDEX *index, JVM_PERFDATA *out) {
    // Match each event to its own label. A missing sibling does not invalidate it.
    static const char *const legacy[][3] = {
        [JVM_GC_SERIAL] = {"Copy", "MSC", NULL},
        [JVM_GC_PARALLEL] = {"PSScavenge", "PSParallelCompact", NULL},
        [JVM_GC_G1] = {"G1 incremental collections", "G1 stop-the-world full collections", "G1 stop-the-world phases"},
    };
    static const char *const modern[][3] = {
        [JVM_GC_SERIAL] = {"Serial young collection pauses", "Serial full collection pauses", NULL},
        [JVM_GC_PARALLEL] = {"Parallel young collection pauses", "Parallel full collection pauses", NULL},
        [JVM_GC_G1] = {"G1 young collection pauses", "G1 full collection pauses", "G1 concurrent cycle pauses"},
    };
    const char *const *names = out->java_major <= 11 ? legacy[out->policy] : modern[out->policy];
    out->young_collections = event(index, 0, names[0]);
    out->full_collections = event(index, 1, names[1]);
    out->g1_concurrent_phases = event(index, 2, out->java_major == 8 ? NULL : names[2]);
}

JVM_PERFDATA_STATUS jvm_perfdata_decode(const uint8_t *image, size_t length,
                                        const JVM_PERFDATA_HEADER *confirmed, JVM_PERFDATA *out) {
    if (!out)
        return JVM_PERFDATA_MALFORMED;
    *out = (JVM_PERFDATA){0};
    if (!image || !confirmed || length < JVM_PERFDATA_HEADER_BYTES)
        return JVM_PERFDATA_MALFORMED;
    if (length > JVM_PERFDATA_MAX_BYTES)
        return JVM_PERFDATA_LIMIT;
    if (memcmp(image, confirmed->bytes, JVM_PERFDATA_HEADER_BYTES) != 0)
        return JVM_PERFDATA_CHANGED;

    INDEX index = {0};
    JVM_PERFDATA_STATUS status = build_index(image, length, &index);
    if (status != JVM_PERFDATA_OK)
        return status;

    const uint8_t *const *e = index.entries;
    out->live_threads = number(e[THREADS], UNITS_NONE, VARIABLE);
    if (out->live_threads.state == JVM_SIGNAL_PRESENT &&
        (!out->live_threads.value || out->live_threads.value > INT32_MAX))
        out->live_threads = (JVM_SIGNAL){.state = JVM_SIGNAL_INVALID};
    out->loaded_classes = add(number(e[LOADED], UNITS_EVENTS, MONOTONIC),
                              number(e[SHARED], UNITS_EVENTS, MONOTONIC));
    out->ticks = number(e[TICKS], UNITS_TICKS, MONOTONIC);

    const char *version, *policy;
    JVM_SIGNAL_STATE version_state = constant_string(e[VERSION], &version);
    JVM_SIGNAL_STATE policy_state = constant_string(e[POLICY], &policy);
    if (version_state == JVM_SIGNAL_PRESENT)
        out->java_major = java_major(version);
    if (policy_state == JVM_SIGNAL_PRESENT)
        out->policy = gc_policy(policy);
    if (out->java_major && out->policy != JVM_GC_UNKNOWN) {
        out->heap_used_bytes = heap_used(&index, out->policy);
        project_gc(&index, out);
    }
    else {
        JVM_SIGNAL unavailable = {.state = JVM_SIGNAL_UNSUPPORTED};
        if (version_state == JVM_SIGNAL_INVALID || policy_state == JVM_SIGNAL_INVALID)
            unavailable.state = JVM_SIGNAL_INVALID;
        else if (version_state == JVM_SIGNAL_MISSING || policy_state == JVM_SIGNAL_MISSING)
            unavailable.state = JVM_SIGNAL_MISSING;
        out->heap_used_bytes = unavailable;
        out->young_collections = out->full_collections = out->g1_concurrent_phases = unavailable;
    }
    return JVM_PERFDATA_OK;
}

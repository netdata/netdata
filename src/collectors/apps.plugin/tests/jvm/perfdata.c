// SPDX-License-Identifier: GPL-3.0-or-later
#include "../../jvm/perfdata.h"

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define CHECK(test) do { if (!(test)) { fprintf(stderr, "%s:%d: %s\n", __FILE__, __LINE__, #test); abort(); } } while (0)

typedef struct {
    uint8_t bytes[4096];
    size_t size;
    unsigned count;
} FIXTURE;

static void put32(uint8_t *p, uint32_t v) {
    for (unsigned i = 0; i < 4; i++)
        p[i] = (uint8_t)(v >> (8 * i));
}

static FIXTURE start(void) {
    FIXTURE image = {.bytes = {0xca, 0xfe, 0xc0, 0xc0, 1, 2, 0, 1}, .size = 32};
    put32(image.bytes + 24, 32);
    return image;
}

static uint8_t *entry(FIXTURE *f, const char *key, size_t vector, unsigned units, unsigned variability) {
    size_t offset = 20 + strlen(key) + 1;
    if (!vector)
        offset = (offset + 7) & ~(size_t)7;
    size_t length = (offset + (vector ? vector : 8) + 7) & ~(size_t)7;
    CHECK(length <= sizeof(f->bytes) - f->size);
    uint8_t *p = f->bytes + f->size;
    f->size += length;
    put32(f->bytes + 8, f->size);
    put32(f->bytes + 28, ++f->count);
    put32(p, length);
    put32(p + 4, 20);
    put32(p + 8, vector);
    p[12] = vector ? 'B' : 'J';
    p[14] = units;
    p[15] = variability;
    put32(p + 16, offset);
    memcpy(p + 20, key, strlen(key) + 1);
    return p + offset;
}

static void number(FIXTURE *f, const char *key, uint64_t value, unsigned units, unsigned variability) {
    uint8_t *p = entry(f, key, 0, units, variability);
    put32(p, value);
    put32(p + 4, value >> 32);
}

static void text(FIXTURE *f, const char *key, const char *value) {
    size_t size = strlen(value) + 1;
    memcpy(entry(f, key, size, 5, 1), value, size);
}

static FIXTURE sample(const char *version, const char *policy) {
    FIXTURE f = start();
    text(&f, "java.property.java.vm.specification.version", version);
    text(&f, "sun.gc.policy.name", policy);
    number(&f, "java.threads.live", 9, 1, 3);
    number(&f, "java.cls.loadedClasses", 61, 4, 2);
    number(&f, "java.cls.sharedLoadedClasses", 400, 4, 2);
    number(&f, "sun.gc.generation.0.spaces", 3, 1, 1);
    number(&f, "sun.gc.generation.1.spaces", 1, 1, 1);
    text(&f, "sun.gc.generation.0.space.0.name", "eden");
    text(&f, "sun.gc.generation.0.space.1.name", "s0");
    text(&f, "sun.gc.generation.0.space.2.name", "s1");
    text(&f, "sun.gc.generation.1.space.0.name", "space");
    number(&f, "sun.gc.generation.0.space.0.used", 1024, 2, 3);
    number(&f, "sun.gc.generation.0.space.1.used", 0, 2, 3);
    number(&f, "sun.gc.generation.0.space.2.used", 128, 2, 3);
    text(&f, "sun.gc.collector.0.name", "G1 young collection pauses");
    number(&f, "sun.gc.collector.0.invocations", 0, 4, 2);
    text(&f, "sun.gc.collector.1.name", "G1 full collection pauses");
    text(&f, "sun.gc.collector.2.name", "G1 concurrent cycle pauses");
    number(&f, "sun.gc.collector.2.invocations", 4, 4, 2);
    return f;
}

#ifndef JVM_PERFDATA_FUZZ
static JVM_PERFDATA decode(const FIXTURE *f, JVM_PERFDATA_STATUS expected) {
    JVM_PERFDATA result;
    memset(&result, 0xff, sizeof(result));
    JVM_PERFDATA_HEADER check;
    memcpy(check.bytes, f->bytes, sizeof(check.bytes));
    CHECK(jvm_perfdata_decode(f->bytes, f->size, &check, &result) == expected);
    if (expected != JVM_PERFDATA_OK)
        CHECK(result.live_threads.state == JVM_SIGNAL_MISSING && result.java_major == 0 &&
              result.young_collections.state == JVM_SIGNAL_MISSING);
    return result;
}

static void test_signals(void) {
    FIXTURE f = sample("25", "GarbageFirst");
    JVM_PERFDATA p = decode(&f, JVM_PERFDATA_OK);
    CHECK(p.java_major == 25 && p.policy == JVM_GC_G1);
    CHECK(p.live_threads.state == JVM_SIGNAL_PRESENT && p.live_threads.value == 9);
    CHECK(p.loaded_classes.state == JVM_SIGNAL_PRESENT && p.loaded_classes.value == 461);
    CHECK(p.ticks.state == JVM_SIGNAL_MISSING && p.heap_used_bytes.state == JVM_SIGNAL_MISSING);
    CHECK(p.young_collections.state == JVM_SIGNAL_PRESENT && p.young_collections.value == 0);
    CHECK(p.full_collections.state == JVM_SIGNAL_MISSING);
    CHECK(p.g1_concurrent_phases.state == JVM_SIGNAL_PRESENT && p.g1_concurrent_phases.value == 4);

    number(&f, "sun.gc.generation.1.space.0.used", 1ULL << 40, 2, 3);
    number(&f, "sun.gc.collector.1.invocations", 3, 4, 2);
    text(&f, "unrelated", "ignored");
    p = decode(&f, JVM_PERFDATA_OK);
    CHECK(p.heap_used_bytes.state == JVM_SIGNAL_PRESENT && p.heap_used_bytes.value == (1ULL << 40) + 1152);
    CHECK(p.full_collections.state == JVM_SIGNAL_PRESENT && p.full_collections.value == 3);

    number(&f, "sun.gc.generation.0.space.3.used", 1, 2, 3);
    p = decode(&f, JVM_PERFDATA_OK);
    CHECK(p.heap_used_bytes.state == JVM_SIGNAL_UNSUPPORTED && p.young_collections.state == JVM_SIGNAL_PRESENT);

    f = sample("11", "GarbageFirst");
    number(&f, "sun.gc.generation.1.space.0.used", INT64_MAX, 2, 3);
    p = decode(&f, JVM_PERFDATA_OK);
    CHECK(p.heap_used_bytes.state == JVM_SIGNAL_INVALID);
    CHECK(p.young_collections.state == JVM_SIGNAL_UNSUPPORTED);
    CHECK(p.g1_concurrent_phases.state == JVM_SIGNAL_UNSUPPORTED);
    f = sample("1.8", "GarbageFirst");
    CHECK(decode(&f, JVM_PERFDATA_OK).g1_concurrent_phases.state == JVM_SIGNAL_UNSUPPORTED);
    f = sample("26", "GarbageFirst");
    p = decode(&f, JVM_PERFDATA_OK);
    CHECK(!p.java_major && p.young_collections.state == JVM_SIGNAL_UNSUPPORTED && p.live_threads.value == 9);
    f = sample("21", "unknown");
    p = decode(&f, JVM_PERFDATA_OK);
    CHECK(!p.policy && p.heap_used_bytes.state == JVM_SIGNAL_UNSUPPORTED && p.loaded_classes.value == 461);

    f = sample("21", "GarbageFirst");
    f.bytes[32 + 15] = 3; // A variable property cannot identify the VM version.
    p = decode(&f, JVM_PERFDATA_OK);
    CHECK(p.heap_used_bytes.state == JVM_SIGNAL_INVALID && p.young_collections.state == JVM_SIGNAL_INVALID);
    CHECK(p.live_threads.state == JVM_SIGNAL_PRESENT && p.loaded_classes.value == 461);

    f = start();
    text(&f, "java.property.java.vm.specification.version", "17");
    CHECK(decode(&f, JVM_PERFDATA_OK).full_collections.state == JVM_SIGNAL_MISSING);
    number(&f, "sun.gc.policy.name", 1, 1, 1);
    p = decode(&f, JVM_PERFDATA_OK);
    CHECK(p.full_collections.state == JVM_SIGNAL_INVALID && p.g1_concurrent_phases.state == JVM_SIGNAL_INVALID);

    f = start();
    number(&f, "java.cls.loadedClasses", INT64_MAX, 4, 2);
    CHECK(decode(&f, JVM_PERFDATA_OK).loaded_classes.state == JVM_SIGNAL_MISSING);
    number(&f, "java.cls.sharedLoadedClasses", 1, 4, 2);
    number(&f, "java.threads.live", 0, 1, 3);
    number(&f, "sun.os.hrt.ticks", UINT64_MAX, 3, 2);
    p = decode(&f, JVM_PERFDATA_OK);
    CHECK(p.loaded_classes.state == JVM_SIGNAL_INVALID && p.live_threads.state == JVM_SIGNAL_INVALID);
    CHECK(p.ticks.state == JVM_SIGNAL_INVALID);
    f = start();
    number(&f, "java.cls.loadedClasses", 1200, 4, 2);
    number(&f, "java.cls.sharedLoadedClasses", 0, 4, 2);
    number(&f, "java.threads.live", 7, 2, 3);
    text(&f, "sun.os.hrt.ticks", "invalid");
    p = decode(&f, JVM_PERFDATA_OK);
    CHECK(p.loaded_classes.state == JVM_SIGNAL_PRESENT && p.loaded_classes.value == 1200);
    CHECK(p.live_threads.state == JVM_SIGNAL_INVALID && p.ticks.state == JVM_SIGNAL_INVALID);
}

static void test_envelope(void) {
    FIXTURE f = sample("21", "GarbageFirst");
    JVM_PERFDATA_HEADER check;
    JVM_PERFDATA result;
    memcpy(check.bytes, f.bytes, sizeof(check.bytes));
    CHECK(jvm_perfdata_decode(NULL, 0, &check, &result) == JVM_PERFDATA_MALFORMED);
    CHECK(jvm_perfdata_decode(f.bytes, f.size, NULL, &result) == JVM_PERFDATA_MALFORMED);
    CHECK(jvm_perfdata_decode(f.bytes, f.size, &check, NULL) == JVM_PERFDATA_MALFORMED);
    CHECK(jvm_perfdata_decode(f.bytes, JVM_PERFDATA_MAX_BYTES + 1, &check, &result) == JVM_PERFDATA_LIMIT);
    for (size_t size = 0; size < f.size; size++)
        CHECK(jvm_perfdata_decode(f.bytes, size, &check, &result) == JVM_PERFDATA_MALFORMED);

    CHECK(jvm_perfdata_decode(f.bytes, sizeof(f.bytes), &check, &result) == JVM_PERFDATA_OK);
    CHECK(result.live_threads.state == JVM_SIGNAL_PRESENT);
    for (size_t i = 0; i < sizeof(check.bytes); i++) {
        check.bytes[i] ^= 1;
        CHECK(jvm_perfdata_decode(f.bytes, f.size, &check, &result) == JVM_PERFDATA_CHANGED);
        CHECK(!result.live_threads.value && result.live_threads.state == JVM_SIGNAL_MISSING);
        check.bytes[i] ^= 1;
    }

    number(&f, "java.threads.live", 9, 1, 3);
    decode(&f, JVM_PERFDATA_DUPLICATE);
    f = start();
    number(&f, "java.threads.live", 7, 1, 3);
    const struct { unsigned pos; uint32_t value; JVM_PERFDATA_STATUS status; } cases[] = {
        {0, 0, JVM_PERFDATA_MALFORMED}, {4, 0, JVM_PERFDATA_UNSUPPORTED},
        {4, 0x01000301, JVM_PERFDATA_UNSUPPORTED}, {4, 0x00000201, JVM_PERFDATA_INCOMPLETE},
        {8, UINT32_MAX, JVM_PERFDATA_MALFORMED}, {12, 1, JVM_PERFDATA_INCOMPLETE},
        {24, 0, JVM_PERFDATA_MALFORMED}, {28, 1025, JVM_PERFDATA_LIMIT},
        {28, 0, JVM_PERFDATA_MALFORMED}, {28, 2, JVM_PERFDATA_MALFORMED},
        {32, 0, JVM_PERFDATA_MALFORMED}, {32, UINT32_MAX, JVM_PERFDATA_MALFORMED},
        {36, 16, JVM_PERFDATA_MALFORMED}, {40, 1, JVM_PERFDATA_MALFORMED},
        {44, 'D', JVM_PERFDATA_UNSUPPORTED}, {48, 20, JVM_PERFDATA_MALFORMED},
        {48, UINT32_MAX, JVM_PERFDATA_MALFORMED}, {48, 39, JVM_PERFDATA_MALFORMED},
    };
    for (size_t i = 0; i < sizeof(cases) / sizeof(cases[0]); i++) {
        FIXTURE copy = f;
        put32(copy.bytes + cases[i].pos, cases[i].value);
        decode(&copy, cases[i].status);
    }
    memset(f.bytes + 52, 'a', f.size - 52);
    decode(&f, JVM_PERFDATA_MALFORMED);
    f = start();
    text(&f, "sun.gc.policy.name", "GarbageFirst");
    FIXTURE copy = f;
    put32(copy.bytes + 40, UINT32_MAX);
    decode(&copy, JVM_PERFDATA_MALFORMED);
    memset(f.bytes + 52 + sizeof("sun.gc.policy.name"), 'x', sizeof("GarbageFirst"));
    decode(&f, JVM_PERFDATA_MALFORMED);
}

int main(void) {
    test_signals();
    test_envelope();
    puts("JVM PerfData tests passed");
    return 0;
}
#else
// Exercise both arbitrary prologues and entry mutations behind a valid header.
int LLVMFuzzerTestOneInput(const uint8_t *data, size_t size) {
    JVM_PERFDATA_HEADER check = {0};
    JVM_PERFDATA result;
    if (size >= sizeof(check.bytes))
        memcpy(check.bytes, data, sizeof(check.bytes));
    jvm_perfdata_decode(data, size, &check, &result);

    FIXTURE f = sample("21", "GarbageFirst");
    for (size_t i = 0; i + 2 < size && i < 96; i += 3) {
        size_t pos = ((size_t)data[i] * 256 + data[i+1]) % f.size;
        f.bytes[pos] ^= data[i+2];
    }
    memcpy(check.bytes, f.bytes, sizeof(check.bytes));
    if (jvm_perfdata_decode(f.bytes, f.size, &check, &result) == JVM_PERFDATA_OK) {
        CHECK(result.loaded_classes.value <= INT64_MAX && result.heap_used_bytes.value <= INT64_MAX);
        CHECK(result.live_threads.value <= INT32_MAX);
    }
    else
        CHECK(!result.java_major && !result.live_threads.value);
    return 0;
}
#endif

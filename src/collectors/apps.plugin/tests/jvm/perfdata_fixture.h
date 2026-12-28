// SPDX-License-Identifier: GPL-3.0-or-later
#pragma once

#include <stdbool.h>
#include <stdint.h>
#include <string.h>
#include <unistd.h>

enum { FIXTURE_LIVE_THREADS = 17, FIXTURE_BYTES = 80 };

// One HotSpot v2 long scalar with a known value. Callers own the file and its mapping.
static inline bool write_perfdata_fixture(int fd) {
    uint8_t bytes[FIXTURE_BYTES] = {
        0xca, 0xfe, 0xc0, 0xc0, 1, 2, 0, 1, [8] = FIXTURE_BYTES, [24] = 32, [28] = 1,
        [32] = 48, [36] = 20, [44] = 'J', [46] = 1, [47] = 3, [48] = 40, [72] = FIXTURE_LIVE_THREADS,
    };
    memcpy(bytes + 52, "java.threads.live", sizeof("java.threads.live"));
    return write(fd, bytes, sizeof(bytes)) == sizeof(bytes);
}

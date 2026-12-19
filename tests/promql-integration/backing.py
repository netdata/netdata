# SPDX-License-Identifier: GPL-3.0-or-later
"""Exercise the actual backing I/O, including sparse offsets above 2 GiB.

Also the helpers the other C probes share: each compiles production sources with shims in a private directory.
"""

import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import time

import places

REPO = places.REPOSITORY
# The longest a compiler or a probe may run.
COMMAND_SECONDS = 600

# Keep the I/O owner unchanged while isolating it from daemon accounting and control.
MEMORY_SHIM = r"""
#ifndef NETDATA_PROMQL_PROVIDER_MEMORY_H
#define NETDATA_PROMQL_PROVIDER_MEMORY_H
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <errno.h>
#include <fcntl.h>
#include <unistd.h>
#define MIN(a, b) ((a) < (b) ? (a) : (b))
#define MAX(a, b) ((a) > (b) ? (a) : (b))
typedef struct netdata_promql_accounting_context netdata_promql_accounting_context_t;
typedef struct { bool ready; } PROMQL_READ_FRAME;
static inline void *promql_malloc(const netdata_promql_accounting_context_t *account,
                                 uint32_t kind, size_t bytes) {
    (void)account; (void)kind;
    return calloc(1, bytes);
}
static inline void promql_free(void *memory) { free(memory); }
static inline bool promql_read_poll(PROMQL_READ_FRAME *frame) { return frame->ready; }
#endif
"""

PROBE = r"""
// The fixture's stat view is independent of the production I/O translation unit.
#define _FILE_OFFSET_BITS 64
#include "backing.h"
#include <inttypes.h>
#include <stdio.h>
#include <sys/stat.h>

static int failed(const char *stage, int error) {
    printf("{\"passed\":false,\"stage\":\"%s\",\"error\":%d}\n", stage, error);
    return 1;
}

int main(int argc, char **argv) {
    if(argc != 2) return failed("arguments", EINVAL);
    int error = 0, result = 1;
    PROMQL_FILE *file = promql_file_open(argv[1], NULL, 0, &error);
    if(!file) return failed("open", error);
    const uint64_t boundary = UINT64_C(1) << 31;
    const uint64_t large = UINT64_C(3) << 30;
    const char marker[] = "retained-query-window";
    const uint64_t offsets[] = {0, boundary - 4, boundary + 123, large + 7};
    if(!promql_file_size(file, large + 4096, &error)) {
        result = failed("resize-above-2GiB", error); goto done;
    }
    for(size_t i = 0; i < sizeof(offsets) / sizeof(offsets[0]); i++) {
        if(!promql_file_write(file, offsets[i], marker, sizeof(marker), NULL, &error)) {
            result = failed("write-above-2GiB", error); goto done;
        }
        char window[sizeof(marker)] = {0};
        if(!promql_file_read(file, offsets[i], window, sizeof(window), NULL, &error) ||
           memcmp(window, marker, sizeof(marker))) {
            result = failed("read-above-2GiB", error); goto done;
        }
    }
    struct stat retained;
    if(fstat(file->fd, &retained) || (uint64_t)retained.st_size != large + 4096 ||
       retained.st_blocks < 0 || (uint64_t)retained.st_blocks > 2048) {
        result = failed("sparse-storage", errno); goto done;
    }
    uint64_t length = file->length;
    if(promql_file_size(file, UINT64_MAX, &error) || error != EOVERFLOW || file->length != length) {
        result = failed("offset-overflow", error); goto done;
    }
    printf("{\"passed\":true,\"length\":%"PRIu64",\"allocated_bytes\":%"PRIu64
           ",\"windows\":%zu}\n", length, (uint64_t)retained.st_blocks * 512,
           sizeof(offsets) / sizeof(offsets[0]));
    result = 0;
done:
    promql_file_close(file);
    return result;
}
"""


def safe_directory(path):
    value = path.resolve(strict=True)
    if not value.is_dir() or len(value.parts) < 4 or len(str(value)) < 10:
        raise RuntimeError(f"unsafe fixture directory: {path}")
    return value


def private_directory(path):
    """`path`, resolved, when it is a directory that only this user can enter; else RuntimeError."""
    value = safe_directory(path)
    if value.stat().st_uid != os.getuid() or value.stat().st_mode & 0o077:
        raise RuntimeError(f"fixture ownership or permissions differ from the required private directory: {path}")
    return value


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def execute(run, name, command):
    with (run / f"{name}.stdout").open("w") as stdout, (run / f"{name}.stderr").open("w") as stderr:
        process = subprocess.Popen(command, cwd=run, stdout=stdout, stderr=stderr)
        (run / f"{name}.process.json").write_text(json.dumps({
            "pid": process.pid, "argv": command, "started": time.time(),
        }, indent=2) + "\n")
        try:
            status = process.wait(timeout=COMMAND_SECONDS)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()
            raise RuntimeError(f"{name} did not finish in {COMMAND_SECONDS} seconds and was stopped: "
                               f"{' '.join(command)}") from None
        except BaseException:
            # An interrupt: end and reap this exact child before the run removes its directory.
            process.kill()
            process.wait()
            raise
    (run / f"{name}.exit.json").write_text(json.dumps({"exit": status}) + "\n")
    return status


def json_lines(path):
    """The JSON object lines of a probe's output; a line that is not one is skipped (a crash leaves a partial one)."""
    rows = []
    for line in path.read_text().splitlines():
        try:
            row = json.loads(line)
        except ValueError:
            continue
        if isinstance(row, dict):
            rows.append(row)
    return rows


def compiled(run, status):
    """Raise RuntimeError with the compiler's messages when the compile step failed."""
    if status:
        raise RuntimeError(f"compiling the probe failed (exit {status}):\n"
                           + (run / "compile.stderr").read_text()[-4000:])


def finished(run, name, status, passed):
    """Raise RuntimeError with the probe's output when it failed."""
    if status or not passed:
        raise RuntimeError(f"the {name} step failed (exit {status}); its output:\n"
                           + (run / f"{name}.stdout").read_text()[-4000:]
                           + (run / f"{name}.stderr").read_text()[-2000:])


def check(run, compiler, emulator=()):
    """Compile and run the probe in the private directory `run`; return the receipt or raise RuntimeError.

    `compiler` and `emulator` are command words: the C compiler, and what runs the probe (none, or an emulator).
    """
    run = private_directory(run)
    sources = {str(Path(__file__).resolve().relative_to(REPO)): digest(Path(__file__).resolve())}
    for name in ("backing.c", "backing.h"):
        source = REPO / "src/web/api/promql" / name
        sources[str(source.relative_to(REPO))] = digest(source)
        shutil.copyfile(source, run / name)
    (run / "memory.h").write_text(MEMORY_SHIM)
    (run / "probe.c").write_text(PROBE)
    receipt = {"sources": sources, "passed": False,
               "scope": "actual backing I/O with isolated allocation/control shim; no daemon accounting assertion"}
    try:
        status = execute(run, "compile", [*compiler, "-D_GNU_SOURCE", "-std=c11", "-O2", "-Wall", "-Wextra",
                                          "-Werror", "backing.c", "probe.c", "-o", "probe"])
        compiled(run, status)
        receipt["binary_sha256"] = digest(run / "probe")
        status = execute(run, "probe", [*emulator, str(run / "probe"), str(run)])
        receipt["result"] = json_lines(run / "probe.stdout")
        receipt["passed"] = (not status and len(receipt["result"]) == 1
                             and receipt["result"][0].get("passed") is True)
        receipt["exit"] = status
        finished(run, "probe", status, receipt["passed"])
    finally:
        (run / "receipt.json").write_text(json.dumps(receipt, indent=2) + "\n")
    return receipt

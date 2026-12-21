# SPDX-License-Identifier: GPL-3.0-or-later
"""Exercise actual journal page searches with bounded mappings and reference controls."""

import json
import re

from c_probes import REPO, compiled, digest, execute, finished, json_lines, private_directory
from journal_lookup import SHIM, declaration, unextracted_calls

# The static functions of demand.c that the fixture compiles, in an order that defines each before its first use.
FUNCTIONS = ["journal_metric", "journal_crc", "journal_pages_verified", "journal_directory_verified",
             "better_candidate", "candidate_release", "journal_first_page", "journal_metric_overlaps",
             "remember_page_list", "journal_candidate"]

TYPES = r"""
#include "protected-access.h"
#include <time.h>
#include <limits.h>
#include <zlib.h>
#define MIN(a,b) ((a) < (b) ? (a) : (b))
#define USEC_PER_SEC 1000000U
#define RRDENG_BLOCK_SIZE 4096U
#define OFFSET_TO_BLOCK(value) ((value) / RRDENG_BLOCK_SIZE)
#define DATAFILE_ACQUIRE_PAGE_DETAILS 1
#define CHECKSUM_SZ 4
enum { RRDENG_READ_CANCELLED = 1, RRDENG_READ_IO, RRDENG_READ_CHECKSUM, RRDENG_READ_DESCRIPTOR };
typedef struct { unsigned code; } RRDENG_READ_ERROR;
typedef struct { unsigned polls, cancel_on; } TEST_CONTROL;
typedef struct { TEST_CONTROL *context; } RRDENG_READ_OPERATION;
static bool rrdeng_read_operation_poll(const RRDENG_READ_OPERATION *op) {
    if(!op) return true;
    return ++op->context->polls != op->context->cancel_on;
}
typedef struct { nd_uuid_t uuid; } RRDENG_READ_PROMISE;
typedef void PGC_PAGE;
// This fixture has no PGC hits. Releasing one would be a harness error.
#define rrdeng_release_observed_page(...) abort()
typedef struct { const RRDENG_READ_PROMISE *promise;
                 time_t last; uint32_t verified_file, verified_page; } RRDENG_READER;
struct rrdengine_journalfile {
    struct { void *data; uint32_t size; } mmap;
    int data_spinlock;
    bool read_directory_verified;
};
struct rrdengine_datafile { struct rrdengine_journalfile *journalfile; unsigned fileno, references; };
static bool datafile_acquire(struct rrdengine_datafile *file, int reason __maybe_unused) {
    file->references++;
    return true;
}
static void datafile_release(struct rrdengine_datafile *file, int reason __maybe_unused) {
    if(!file->references) abort();
    file->references--;
}
static void spinlock_tracked_lock(int *lock) { if((*lock)++) abort(); }
static void spinlock_tracked_unlock(int *lock) { if(--*lock) abort(); }
static bool nd_uuid_eq(const nd_uuid_t a, const nd_uuid_t b) { return !memcmp(a,b,sizeof(nd_uuid_t)); }
// Extent decoding is outside this fixture; the complete Agent checks its disk geometry.
static bool rrdeng_valid_extent_disk_size(size_t size) { return size == 4096; }
static size_t trace_first, trace_bytes;
static unsigned trace_count, trace_indices[64], list_copies;
"""

COPY = r"""
static bool journal_copy(struct rrdengine_journalfile *journal, size_t offset, void *out, size_t bytes) {
#ifdef TRACE_COPIES
    if(offset == trace_first && bytes > sizeof(struct journal_page_list)) list_copies++;
    if(bytes == sizeof(struct journal_page_list) && offset >= trace_first &&
       offset - trace_first < trace_bytes && (offset - trace_first) % sizeof(struct journal_page_list) == 0) {
        if(trace_count == sizeof(trace_indices) / sizeof(*trace_indices)) abort();
        trace_indices[trace_count++] = (offset - trace_first) / sizeof(struct journal_page_list);
    }
#endif
    return page_test_copy(journal, offset, out, bytes);
}
"""


def function(source, name):
    for match in re.finditer(r"^static (?:bool|void) " + name + r"\(", source, re.M):
        begin = match.start()
        if source.index(";", begin) < source.index("{", begin):
            continue
        return source[begin:source.index("\n}", begin) + 2]
    raise RuntimeError("missing function: " + name)


def check(run, compiler, emulator=()):
    """Compile and run the fixture in the private directory `run`; return the receipt or raise RuntimeError.

    `compiler` and `emulator` are command words: the C compiler, and what runs the fixture (none, or an emulator).
    """
    run = private_directory(run)
    paths = [REPO / name for name in (
        "src/database/engine/demand.c", "src/database/engine/journalfile.h",
        "src/daemon/protected-access.h", "src/daemon/protected-access.c",
        "tests/promql-integration/journal_pages.py", "tests/promql-integration/journal_pages_fixture.c",
        "tests/promql-integration/journal_lookup.py", "tests/promql-integration/c_probes.py")]
    sources = {str(p.relative_to(REPO)): digest(p) for p in paths}
    demand, journal, header, handler, _, fixture, _, _ = [p.read_text() for p in paths]
    magic = re.search(r"^#define JOURVAL_V2_MAGIC\s+\S+", journal, re.M)
    candidate = re.search(r"typedef struct \{\n    time_t first, last;.*?\n\} DEMAND_CANDIDATE;", demand, re.S)
    cadence = re.search(r"typedef struct \{\n    uint32_t expected;.*?\n\} CADENCE_CHECK;", demand, re.S)
    if not magic or not candidate or not cadence:
        raise RuntimeError("missing source declarations")
    names = ["journal_v2_header", "journal_extent_list", "journal_metric_list", "journal_page_header",
             "journal_page_list", "journal_v2_block_trailer"]
    code = TYPES + magic.group(0) + "\n" + "\n".join(declaration(journal, n) for n in names)
    code += "\n" + candidate.group(0) + "\n" + cadence.group(0) + "\n"
    code += function(demand, "check_page_cadence") + "\n"
    code += function(demand, "journal_copy").replace("journal_copy(", "page_test_copy(", 1) + COPY
    for name in FUNCTIONS:
        code += "\n" + function(demand, name) + "\n"
    unextracted_calls(code, demand, "src/database/engine/demand.c", SHIM + handler + fixture)
    (run / "libnetdata").mkdir()
    (run / "libnetdata/libnetdata.h").write_text(SHIM)
    (run / "protected-access.h").write_text(header)
    (run / "protected-access.c").write_text(handler)
    (run / "pages.inc").write_text(code)
    (run / "fixture.c").write_text(fixture)
    receipt = {"sources": sources, "passed": False,
               "scope": "actual page/metric searches, CRC checks and mapped access; isolated locks, references, "
                        "control and types; extent geometry accepts fixture size4096, not full disk decoding"}
    try:
        status = execute(run, "compile", [*compiler, "-D_GNU_SOURCE", "-DTRACE_COPIES", "-std=gnu11", "-O2", "-Wall",
                                          "-Wextra", "-Werror", "-I.", "fixture.c", "protected-access.c", "-lz",
                                          "-o", "fixture"])
        compiled(run, status)
        receipt["binary_sha256"] = digest(run / "fixture")
        status = execute(run, "check", [*emulator, str(run / "fixture")])
        receipt["records"] = json_lines(run / "check.stdout")
        receipt["exit"] = status
        receipt["passed"] = (
            not status and len(receipt["records"]) >= 10 and all(not r["errors"] for r in receipt["records"])
        )
        finished(run, "check", status, receipt["passed"])
        if sources != {str(p.relative_to(REPO)): digest(p) for p in paths}:
            raise RuntimeError("sources changed during the run")
    finally:
        receipt["artifacts"] = {str(p.relative_to(run)): digest(p) for p in sorted(run.rglob("*")) if p.is_file()}
        (run / "receipt.json").write_text(json.dumps(receipt, indent=2) + "\n")
    return receipt

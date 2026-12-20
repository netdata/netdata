#!/usr/bin/env python3
"""Qualify a built static engine library with actual C/C++ callers; no Agent integration.

It builds no library: pass the one to check and the native libraries it needs. Only --abort-check starts cargo,
for a dev-profile check that must fail.
"""

import argparse
import hashlib
import json
import os
import re
import shlex
import subprocess
import tempfile
import time
from pathlib import Path

from build import directory, scratch_root, tool_path
import layout

PREVIOUS_HEADER_COMMIT = "f14c541028a9047da34bed7eb41b705abe9bd741"
PREVIOUS_HEADER_SHA256 = "5e8227777044dfc75b3fa5a7da1a7e1edf57ba512ffd6a8ab0324b0f2b00bb00"
CROSS_TARGETS = {
    "aarch64-unknown-linux-gnu": (
        "aarch64-linux-gnu",
        "qemu-aarch64",
        "ld-linux-aarch64.so.1",
    ),
    "armv7-unknown-linux-gnueabihf": (
        "arm-linux-gnueabihf",
        "qemu-arm",
        "ld-linux-armhf.so.3",
    ),
}


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def source_hashes(root, crate):
    files = [
        crate / "Cargo.toml",
        crate.parent / "Cargo.toml",
        crate.parent / "Cargo.lock",
        layout.ROOT / "build.py",
        layout.C_SOURCES / "c_embedding.c",
        layout.C_SOURCES / "abi3-header.h",
        layout.C_SOURCES / "abi3-rejection.c",
        Path(__file__).resolve(),
    ]
    files += list((crate / "src").rglob("*.rs"))
    files += list((crate / "include").glob("*.h"))
    if digest(layout.C_SOURCES / "abi3-header.h") != PREVIOUS_HEADER_SHA256:
        raise ValueError("previous interface header differs from its pinned source")
    return {os.path.relpath(path, root): digest(path) for path in sorted(files)}


# A compile, link or program run of the qualification; it runs inside the test process too.
COMMAND_TIMEOUT = 1800


def command(task, name, args, root, env, expect_failure=False):
    args = list(map(str, args))
    args[0] = tool_path(args[0], env)
    print(f"{root} > {shlex.join(args)}", flush=True)
    started = time.time_ns()
    stdout = task / (name + ".stdout")
    stderr = task / (name + ".stderr")
    with stdout.open("xb") as out, stderr.open("xb") as err:
        process = subprocess.Popen(args, cwd=root, env=env, stdout=out, stderr=err)
        (task / (name + ".process.json")).write_text(
            json.dumps(
                {
                    "pid": process.pid,
                    "args": args,
                    "cwd": str(root),
                    "started_unix_ns": started,
                    "automatic_signal": False,
                }
            )
            + "\n"
        )
        try:
            returned = process.wait(timeout=COMMAND_TIMEOUT)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait(timeout=60)
            raise RuntimeError(f"command did not finish in {COMMAND_TIMEOUT} seconds: {shlex.join(args)}") from None
    result = subprocess.CompletedProcess(
        args, returned, stdout.read_bytes(), stderr.read_bytes()
    )
    (task / (name + ".command.json")).write_text(
        json.dumps(
            {
                "args": args,
                "pid": process.pid,
                "exit": returned,
                "elapsed_seconds": (time.time_ns() - started) / 1e9,
            }
        )
        + "\n"
    )
    if (result.returncode != 0) != expect_failure:
        raise RuntimeError(
            f"{name}: exit {result.returncode}; see {task / (name + '.stderr')}"
        )
    return result


def link_command(task, name, args, root, env, inputs, expected):
    def hashes():
        paths = inputs() if callable(inputs) else inputs
        return {str(path.resolve(strict=True)): digest(path) for path in paths}

    files = hashes()
    if files != expected:
        raise ValueError(name + ": link input or roster changed before command")
    result = command(task, name, args, root, env)
    if files != hashes():
        raise ValueError(name + ": link input or roster changed during command")
    (task / (name + ".link-inputs.json")).write_text(
        json.dumps(
            {
                "files": files,
                "unchanged": True,
            },
            indent=2,
        )
        + "\n"
    )
    return result


def snake(name):
    first = re.sub(r"(.)([A-Z][a-z]+)", r"\1_\2", name)
    return re.sub(r"([a-z0-9])([A-Z])", r"\1_\2", first).lower()


def layouts(crate):
    rust = (crate / "src/c_abi/types.rs").read_text()
    header = (crate / "include/netdata-promql.h").read_text()
    shapes = {}
    for name, body in re.findall(r"pub (?:struct|union) (\w+) \{([^}]+)\}", rust):
        shapes[snake(name)] = ("types::" + name, re.findall(r"pub (\w+):", body))
    shapes["span"] = ("types::Span", ["offset", "length"])
    c_shapes = {
        name: re.findall(r"\b(\w+)\s*(?:\[[^]]+\])?\s*;", body)
        for name, body in re.findall(
            r"typedef (?:struct|union) netdata_promql_(\w+)_t \{([^}]+)\}", header
        )
    }
    # C flattens the size-negotiated output table. Rust names its mandatory prefix.
    _, prefix = shapes["output"]
    kind, extension = shapes.pop("output_with_identity")
    if extension[0] != "prefix":
        raise ValueError("missing mandatory output prefix")
    shapes["output"] = (kind, [*prefix, *extension[1:]])
    if {name: fields for name, (_, fields) in shapes.items()} != c_shapes:
        raise ValueError("Rust/header structure and field rosters differ")
    callbacks = {
        snake(name): "Option<types::" + name + ">"
        for name in re.findall(r"pub type (\w+)", rust)
        if name != "Span"
    }
    if set(callbacks) != set(re.findall(r"\(\*netdata_promql_(\w+)_t\)", header)):
        raise ValueError("Rust/header callback rosters differ")
    constants = {
        name: "types::" + name for name in re.findall(r"pub const (\w+): u32", rust)
    }
    constants["MEMORY_KINDS"] = "netdata_promql_engine::base::accounting::MEMORY_KINDS"
    if not all("#define NETDATA_PROMQL_" + name + " " in header for name in constants):
        raise ValueError("missing shared C constant")
    return shapes, callbacks, constants, header


def probes(task, shapes, callbacks, constants):
    rust = [
        "use netdata_promql_engine::c_abi::types;",
        "use netdata_promql_engine::storage::{AdaptedPage, PageSamples, SamplePage};",
        "fn copy_traits<T: Copy + Clone + std::fmt::Debug + Send + Sync + std::panic::RefUnwindSafe + "
        "std::panic::UnwindSafe>() {}",
        "fn page_traits<T: std::fmt::Debug + Send + Sync + std::panic::RefUnwindSafe + std::panic::UnwindSafe>() {}",
        "fn narrow<'short, 'long: 'short>(page: PageSamples<'long>) -> PageSamples<'short> {",
        " match page { PageSamples::Views(v) => PageSamples::Views(v), "
        "PageSamples::Samples(v) => PageSamples::Samples(v), PageSamples::Adapted(v) => PageSamples::Adapted(v) }",
        "}",
        "fn narrow_adapted<'short, 'long: 'short>(page: AdaptedPage<'long>) -> AdaptedPage<'short> { page }",
        "fn narrow_page<'short, 'long: 'short>(page: SamplePage<'long>) -> SamplePage<'short> { page }",
        "fn layout<T>(name: &str, fields: &[(&str, usize)]) {",
        ' print!("{{\\"name\\":\\"{}\\",\\"size\\":{},\\"align\\":{},\\"fields\\":{{", name, size_of::<T>(), '
        'align_of::<T>());',
        " for (index, (field, offset)) in fields.iter().enumerate() {",
        '  if index != 0 { print!(","); } print!("\\"{}\\":{}", field, offset);',
        ' } println!("}}}}");',
        "}",
        "fn main() {",
        " copy_traits::<PageSamples<'_>>(); copy_traits::<AdaptedPage<'_>>(); page_traits::<SamplePage<'_>>();",
        " let samples = narrow(PageSamples::Views(&[])); assert!(samples.is_empty());",
        " let _ = (narrow_adapted, narrow_page);",
    ]
    c = [
        '#include "netdata-promql.h"',
        "#include <stdio.h>",
        "#include <inttypes.h>",
        "#ifdef __cplusplus",
        "#define ABI_ALIGN(T) alignof(T)",
        "#else",
        "#define ABI_ALIGN(T) _Alignof(T)",
        "#endif",
        "int main(void) {",
    ]
    for name, (kind, fields) in {
        **shapes,
        **{name: (kind, []) for name, kind in callbacks.items()},
    }.items():
        offsets = []
        for field in fields:
            rust_field = field
            if name == "output" and field != "final_identity":
                rust_field = "prefix." + field
            offsets.append(f'("{field}", std::mem::offset_of!({kind}, {rust_field}))')
        offsets = ", ".join(offsets)
        rust.append(f'layout::<{kind}>("{name}", &[{offsets}]);')
        c_kind = "netdata_promql_" + name + "_t"
        c.append(
            f'printf("{{\\"name\\":\\"{name}\\",\\"size\\":%zu,\\"align\\":%zu,\\"fields\\":{{", sizeof({c_kind}), '
            f'ABI_ALIGN({c_kind}));'
        )
        for index, field in enumerate(fields):
            c.append(
                f'printf("{"," if index else ""}\\"{field}\\":%zu", offsetof({c_kind}, {field}));'
            )
        c.append('puts("}}");')
    for name, expression in constants.items():
        rust.append(
            f'println!("{{{{\\"constant\\":\\"{name}\\",\\"value\\":{{}}}}}}", {expression});'
        )
        c.append(
            f'printf("{{\\"constant\\":\\"{name}\\",\\"value\\":%" PRIu64 "}}\\n", (uint64_t)NETDATA_PROMQL_{name});'
        )
    rust.append("}")
    c.append("return 0; }")
    (task / "layout.rs").write_text("\n".join(rust) + "\n")
    (task / "layout.c").write_text("\n".join(c) + "\n")


def records(output):
    return [json.loads(line) for line in output.splitlines()]


def instant_set_records(name, values):
    summary = {"instant_set_replay": "pass", "cases": 54, "page_sizes": 3, "request_kinds": 3}
    fields = {"instant_set_case", "page", "request_kind", "delayed", "arm", "status", "chunks",
              "commit_attempts", "failed_series", "fetched", "work"}
    expected = [(page, kind, arm) for page in (1, 17, 1024) for kind in range(3) for arm in range(6)]
    if len(values) != 55 or values[-1] != summary:
        raise ValueError(name + ": incomplete instant-set witnesses")
    for value, (page, kind, arm) in zip(values[:-1], expected, strict=True):
        if (
            set(value) != fields
            or value["instant_set_case"] != "pass"
            or any(type(value[key]) is not int or value[key] < 0 for key in fields - {"instant_set_case"})
            or (value["page"], value["request_kind"], value["arm"], value["delayed"]) != (page, kind, arm, 0)
            or value["status"] != (0, 5, 5, 3, 6, 6)[arm]
            or value["chunks"] != (4, 0, 0, 1, 1, 4)[arm]
        ):
            raise ValueError(name + ": invalid instant-set witness")
        if (value["commit_attempts"] != int(arm in (0, 5))
                or value["failed_series"] != (1 if arm == 1 else 4 if arm == 2 else 0)):
            raise ValueError(name + ": invalid instant-set failure phase")
    return values


def native_records(name, output):
    values = records(output)
    tail = [
        {"unused_temporary_callbacks": "pass", "cases": 11, "callback_phases": 0},
        {"completed_count_windows": "pass", "cases": 42},
        {"basic_statistics": "pass", "cases": 21, "page_sizes": 3},
        {
            "foreign_accounting": "pass",
            "callback_phases": 9,
            "overlap_bytes": 7340032,
            "retained_bytes": 4096,
        },
        {"foreign_early_abort": "pass", "cases": 11},
        {"histogram_buckets": "pass", "cases": 7},
        {"index_sort": "pass", "cases": 6},
        {"precise_requests": "pass", "cases": 2},
        {"protocol_primitives": "pass"},
        {"metadata_discovery": "pass", "cases": 7},
        {"label_field_boundary": "pass", "cases": 6},
        {"unique_binary_replay": "pass", "cases": 9, "page_sizes": 3},
        {"instant_numeric_folds": "pass", "cases": 6, "page_sizes": 3},
        {"scheduled_quantile_rank": "pass", "cases": 6, "page_sizes": 3},
        {"direct_rate_replay": "pass", "cases": 12, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "abs(m) / on(zone) m", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "m / on(zone) abs(m)", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "abs(m) / on(zone) abs(m)", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "ceil(m) / on(zone) m", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "m / on(zone) round(m)", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "sqrt(m) / on(zone) sqrt(m)", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "year(m) / on(zone) year(m)", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "round(m,.5) / on(zone) m", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "clamp_min(m,0) / on(zone) m", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "clamp_max(m,4) / on(zone) m", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "clamp(m,0,4) / on(zone) m", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "round(abs(m),.5) / on(zone) m", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "abs((m*1)) / on(zone) m", "cases": 9, "page_sizes": 3},
        {
            "direct_float_map_replay": "pass",
            "expression": "abs(timestamp(+m)) / on(zone) abs(timestamp(+m))",
            "cases": 9,
            "page_sizes": 3,
        },
        {"direct_float_map_replay": "pass", "expression": "m / on(zone) round(abs(m),.5)", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "(m*1) / on(zone) m", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "m / on(zone) (m*1)", "cases": 9, "page_sizes": 3},
        {"direct_float_map_replay": "pass", "expression": "(+m) / on(zone) m", "cases": 9, "page_sizes": 3},
        {
            "direct_float_map_replay": "pass",
            "expression": "label_join(m, \"zone\", \"\", \"zone\") / on(zone) m",
            "cases": 9,
            "page_sizes": 3,
        },
        {"average_read_reuse": "pass", "cases": 15, "page_sizes": 3},
        {"foreign_allocation_lifetime": "pass", "bytes": 16384, "abort_cases": 3},
        {"native_embedding": "pass"},
    ]
    at = tail.index({"instant_numeric_folds": "pass", "cases": 6, "page_sizes": 3})
    set_witnesses = instant_set_records(name, values[12 + at:12 + at + 55])
    tail[at:at] = set_witnesses
    at = tail.index({"average_read_reuse": "pass", "cases": 15, "page_sizes": 3})
    empty = values[12 + at:12 + at + 105]
    expected_empty = [(shape, page, scenario) for shape in range(5)
                      for page in (1, 17, 1024) for scenario in range(7)]
    if [(row.get("shape"), row.get("page"), row.get("scenario")) for row in empty] != expected_empty:
        raise ValueError(name + ": incomplete empty-group witnesses")
    for row in empty:
        scenario = row["scenario"]
        status = (0, 0, 6, 6, 7, 3, 3)[scenario]
        memory = row.get("memory", [])
        statistics = row.get("statistics", [])
        if (
            set(row) != {"empty_group_owner", "shape", "page", "scenario", "status", "work", "memory", "statistics"}
            or row["empty_group_owner"] != "pass"
            or row["status"] != status
            or len(memory) != 8
            or any(
                len(m) != 4 or any(type(n) is not int or n < 0 for n in m) or m[0] > m[1] or m[2] - m[3] != m[0]
                for m in memory
            )
            or len(statistics) != 3
            or statistics[:2] != [0, 0]
            or (scenario in (0, 1, 3) and statistics[2] <= 0)
        ):
            raise ValueError(name + ": invalid empty-group witness")
    tail[at:at] = empty
    expected = [(rows, size) for size in (1, 7, 1024) for rows in (8192, 65536)]
    actual = [(value.get("rows"), value.get("page_size")) for value in values[:6]]
    temporary = [
        (value.get("temporary_rows"), value.get("page_size")) for value in values[6:12]
    ]
    temporary_expected = [
        (rows, size) for size in (1, 17, 1024) for rows in (2048, 100000)
    ]
    if (
        len(values) != 12 + len(tail)
        or actual != expected
        or temporary != temporary_expected
        or values[12:] != tail
    ):
        raise ValueError(name + ": incomplete native witnesses")
    return values


def cross_runner(task, root, env, target, cc, cxx, nm):
    """Verify the target loader and record every tool used to build or run probes."""
    triplet, qemu, loader = CROSS_TARGETS[target]
    selected = (
        command(
            task, "target-loader", [cc, "-print-file-name=" + loader], root, env
        )
        .stdout.decode()
        .strip()
    )
    prefix = Path(selected).resolve(strict=True).parent.parent
    if (
        not prefix.is_absolute()
        or not prefix.is_dir()
        or prefix.name != triplet
        or not (prefix / "lib" / loader).is_file()
    ):
        raise ValueError(
            "target compiler did not supply the expected loader prefix"
        )
    runner = [qemu, "-L", str(prefix)]
    tools = {}
    for tool in [cc, cxx, nm, qemu, "rustc"]:
        executable = Path(tool_path(tool, env)).resolve(strict=True)
        tools[str(executable)] = digest(executable)
        command(
            task,
            "version-" + tool.replace("+", "p"),
            [tool, "--version"],
            root,
            env,
        )
    sysroot = Path(
        command(task, "rust-sysroot", ["rustc", "--print", "sysroot"], root, env)
        .stdout.decode()
        .strip()
    ).resolve(strict=True)
    for name in ["cargo", "rustc"]:
        executable = sysroot / "bin" / name
        if not executable.is_file():
            raise ValueError("selected Rust toolchain executable is missing")
        tools[str(executable)] = digest(executable)
    tools[str((prefix / "lib" / loader).resolve(strict=True))] = digest(
        (prefix / "lib" / loader).resolve(strict=True)
    )
    return runner, tools


def dependency_directories(output):
    """Older Cargo collects libraries in deps; newer Cargo gives each build unit its own folder."""
    if (output / "deps").is_dir():
        return [output / "deps"]
    return sorted({path.parent for path in (output / "build").glob("*/*/out/*.rlib")})


def check_exports(symbols, header):
    actual = {
        fields[-1]
        for line in symbols.decode().splitlines()
        if len(fields := line.split()) >= 3
        and len(fields[-2]) == 1
        and fields[-2].isalpha()
        and fields[-1].startswith("netdata_promql_")
    }
    expected = set(re.findall(r"uint32_t (netdata_promql_\w+)\(", header))
    if actual != expected:
        raise ValueError(
            f"export mismatch: missing={expected - actual}, extra={actual - expected}"
        )


def check_abort_rejected(task, scratch, root, env, target=()):
    """A cargo check of the library with panic=abort must fail on the crate's own guard.

    The check uses the dev profile and a target directory of its own, so it neither needs nor disturbs a build.
    """
    abort_target = scratch / "c-embedding-abort-target"
    abort_target.mkdir(exist_ok=True)
    directory(abort_target)
    abort_env = dict(env, CARGO_TARGET_DIR=str(abort_target), CARGO_PROFILE_DEV_PANIC="abort")
    negative = command(
        task,
        "abort-negative",
        ["cargo", "check", "--manifest-path", root / "Cargo.toml", "--locked", "--lib", *target],
        root,
        abort_env,
        True,
    )
    if b"requires panic=unwind" not in negative.stderr:
        raise ValueError(
            "abort-negative failed without the required panic guard diagnostic"
        )


class Library:
    """A static engine library and what a caller needs to link it, as one cargo build left them."""

    def __init__(self, archive, link, rlib=None, dependencies=()):
        self.archive = Path(archive).resolve(strict=True)
        # The native libraries rustc reported for the archive (`--print native-static-libs`).
        self.link = list(link)
        # The same build as a Rust library, and the folders holding its dependencies: the layout probe links them.
        self.rlib = Path(rlib).resolve(strict=True) if rlib else None
        self.dependencies = [Path(folder) for folder in dependencies]

    @classmethod
    def beside(cls, archive, link):
        """The library cargo built at archive, with its rlib and dependencies where cargo puts them."""
        archive = Path(archive).resolve(strict=True)
        rlib = archive.with_suffix(".rlib")
        return cls(archive, link, rlib if rlib.is_file() else None, dependency_directories(archive.parent))


COMPILERS = [
    ("gcc", "c", "c11"),
    ("g++", "c++", "c++17"),
    ("clang", "c", "c11"),
    ("clang++", "c++", "c++17"),
]


class Qualification:
    """The checks of one static library against the header and actual C and C++ callers.

    Builds nothing with cargo. Each command's output and the hashes of its inputs are kept in task.
    """

    def __init__(self, library, task, runner=(), tools=None, rust_target=(), nm="nm"):
        self.library = library
        self.task = directory(task)
        self.root = directory(layout.CRATE)
        self.env = dict(os.environ, NETDATA_PROMQL_FIXTURE_SCRATCH=str(self.task))
        self.runner = list(runner)
        self.tools = dict(tools or {})
        self.rust_target = list(rust_target)
        self.nm = nm
        self.archive_inputs = {str(library.archive): digest(library.archive)}
        self.rust_hashes = {}
        self.shapes, self.callbacks, self.constants, self.header = layouts(self.root)
        probes(self.task, self.shapes, self.callbacks, self.constants)
        self._rust_layout = None

    def execute(self, name, binary, env=None):
        executable_inputs = [binary, *[Path(path) for path in self.tools]]
        hashes = {str(path.resolve(strict=True)): digest(path) for path in executable_inputs}
        return link_command(self.task, name, [*self.runner, binary], self.root, env or self.env, executable_inputs,
                            hashes)

    def exports(self):
        """The archive exports exactly the functions the header declares."""
        archive = self.library.archive
        symbols = link_command(self.task, "symbols", [self.nm, "--defined-only", "-g", archive], self.root, self.env,
                               [archive], self.archive_inputs)
        check_exports(symbols.stdout, self.header)

    def _rust_inputs(self):
        return [
            self.library.rlib,
            *(
                path
                for folder in self.library.dependencies
                for pattern in ("*.rlib", "*.so")
                for path in sorted(folder.glob(pattern))
            ),
        ]

    def rust_layout(self):
        """Structure layouts, callback layouts and shared constants as Rust sees them; built once."""
        if isinstance(self._rust_layout, Exception):
            raise self._rust_layout
        if self._rust_layout is None:
            try:
                self._rust_layout = self._build_rust_layout()
            except Exception as failure:  # the probe's files exist now; a second build would only hide the cause
                self._rust_layout = failure
                raise
        return self._rust_layout

    def _build_rust_layout(self):
        if self.library.rlib is None:
            raise ValueError(f"the layout probe needs the rlib beside {self.library.archive}")
        inputs = self._rust_inputs()
        self.rust_hashes = {str(path.resolve(strict=True)): digest(path) for path in inputs}
        probe = self.task / "rust-layout"
        link_command(
            self.task,
            "rust-layout-build",
            [
                "rustc",
                "--edition",
                "2024",
                *self.rust_target,
                self.task / "layout.rs",
                "--extern",
                "netdata_promql_engine=" + str(self.library.rlib),
                *(
                    argument
                    for folder in self.library.dependencies
                    for argument in ("-L", "dependency=" + str(directory(folder)))
                ),
                "-o",
                probe,
            ],
            self.root,
            self.env,
            self._rust_inputs,
            self.rust_hashes,
        )
        layout = records(self.execute("rust-layout", probe).stdout)
        if len(layout) != len(self.shapes) + len(self.callbacks) + len(self.constants):
            raise ValueError("incomplete Rust layout and constant roster")
        return layout

    def callers(self, compiler, language, standard):
        """The layout probe, c_embedding.c and the ABI3 caller built by one compiler; returns their records.

        The layout is compared only when the library has an rlib for the Rust side.
        """
        name = compiler.replace("+", "p")
        archive, libs = self.library.archive, self.library.link
        flags = [compiler, "-x", language, "-std=" + standard, "-O2", "-Wall", "-Wextra", "-Werror",
                 "-I", self.root / "include"]
        if self.library.rlib is not None:
            layout_binary = self.task / (name + "-layout")
            command(self.task, name + "-layout-build", [*flags, self.task / "layout.c", "-o", layout_binary],
                    self.root, self.env)
            if records(self.execute(name + "-layout", layout_binary).stdout) != self.rust_layout():
                raise ValueError(name + ": C/Rust layout or shared constant mismatch")
        witnesses = {}
        binary = self.task / name
        link_command(self.task, name + "-build",
                     [*flags, layout.C_SOURCES / "c_embedding.c", "-x", "none", archive, *libs, "-o", binary],
                     self.root, self.env, [archive], self.archive_inputs)
        witnesses[name] = native_records(name, self.execute(name, binary).stdout)
        previous_name = name + "-abi3"
        previous_binary = self.task / previous_name
        previous_inputs = [archive, layout.C_SOURCES / "abi3-header.h", layout.C_SOURCES / "abi3-rejection.c"]
        previous_hashes = {str(path.resolve(strict=True)): digest(path) for path in previous_inputs}
        link_command(self.task, previous_name + "-build",
                     [*flags, layout.C_SOURCES / "abi3-rejection.c", "-x", "none", archive, *libs, "-o",
                      previous_binary],
                     self.root, self.env, previous_inputs, previous_hashes)
        previous = records(self.execute(previous_name, previous_binary).stdout)
        if previous != [{
            "old_header_rejected": "pass",
            "caller_abi": 3,
            "library_abi": 5,
            "engine_options": "rejected",
        }]:
            raise ValueError(previous_name + ": incomplete previous-header rejection")
        witnesses[previous_name] = previous
        return witnesses

    def sanitized(self):
        """c_embedding.c built by clang with ASan and UBSan; returns its records."""
        name = "clang-sanitized"
        binary = self.task / name
        link_command(
            self.task,
            name + "-build",
            [
                "clang",
                "-std=c11",
                "-O1",
                "-g",
                "-Wall",
                "-Wextra",
                "-Werror",
                "-fsanitize=address,undefined",
                "-fno-omit-frame-pointer",
                "-I",
                self.root / "include",
                layout.C_SOURCES / "c_embedding.c",
                self.library.archive,
                *self.library.link,
                "-o",
                binary,
            ],
            self.root,
            self.env,
            [self.library.archive],
            self.archive_inputs,
        )
        sanitizer_env = dict(
            self.env,
            ASAN_OPTIONS="detect_leaks=1:halt_on_error=1",
            UBSAN_OPTIONS="halt_on_error=1",
        )
        return {name: native_records(name, self.execute(name, binary, sanitizer_env).stdout)}


def qualify(library, sanitizers, abort_check, cross_target=None):
    if cross_target and (cross_target not in CROSS_TARGETS or sanitizers):
        raise ValueError(
            "cross qualification uses an installed GNU target without caller instrumentation"
        )
    root = directory(layout.CRATE)
    crate = root
    scratch = scratch_root()
    task = directory(tempfile.mkdtemp(prefix="c-embedding-", dir=scratch))
    print(json.dumps({"evidence": str(task)}), flush=True)
    sources = source_hashes(root, crate)
    (task / "source-sha256.json").write_text(json.dumps(sources, indent=2) + "\n")
    env = dict(os.environ, NETDATA_PROMQL_FIXTURE_SCRATCH=str(task))
    compilers = COMPILERS
    runner = []
    rust_target = []
    nm = "nm"
    tools = {}
    linker = None
    if cross_target:
        triplet = CROSS_TARGETS[cross_target][0]
        cc, cxx = triplet + "-gcc-14", triplet + "-g++-14"
        compilers = [(cc, "c", "c11"), (cxx, "c++", "c++17")]
        nm = triplet + "-nm"
        linker = tool_path(cc, env)
        rust_target = ["--target", cross_target, "-Clinker=" + linker]
        runner, tools = cross_runner(task, root, env, cross_target, cc, cxx, nm)
    check = Qualification(library, task, runner=runner, tools=tools, rust_target=rust_target, nm=nm)
    check.exports()
    check.rust_layout()
    witnesses = {}
    for compiler, language, standard in compilers:
        witnesses.update(check.callers(compiler, language, standard))
    if sanitizers:
        witnesses.update(check.sanitized())
    if abort_check:
        cargo_env = dict(env)
        target = ()
        if cross_target:
            target = ("--target", cross_target)
            cargo_env["CARGO_TARGET_" + cross_target.replace("-", "_").upper() + "_LINKER"] = linker
        check_abort_rejected(task, scratch, root, cargo_env, target)
    if sources != source_hashes(root, crate):
        raise ValueError("source changed during C embedding qualification")
    if any(digest(Path(path)) != value for path, value in tools.items()):
        raise ValueError(
            "target tool or loader changed during C embedding qualification"
        )
    (task / "witnesses.json").write_text(json.dumps(witnesses, indent=2) + "\n")
    artifacts = {
        str(path.relative_to(task)): digest(path)
        for path in sorted(task.rglob("*"))
        if path.is_file()
    }
    (task / "manifest.json").write_text(
        json.dumps(
            {
                "sources": sources,
                "artifacts": artifacts,
                "link_inputs": {
                    "static_archive": check.archive_inputs,
                    "rust_layout": check.rust_hashes,
                },
                "library": {"archive": str(library.archive), "link": library.link},
                "target": cross_target,
                "runner": runner,
                "tools": tools,
                "structures": len(check.shapes),
                "callbacks": len(check.callbacks),
                "shared_constants": len(check.constants),
                "sanitizers": sanitizers,
                "sanitizer_scope": "foreign caller; Rust core is not instrumented",
                "abort_negative": abort_check,
                "previous_interface": {
                    "version": 3,
                    "header_commit": PREVIOUS_HEADER_COMMIT,
                    "header_sha256": PREVIOUS_HEADER_SHA256,
                    "rejection": "version handshake and otherwise valid engine options",
                },
            },
            indent=2,
        )
        + "\n"
    )
    print(
        json.dumps(
            {
                "native_embedding": "pass",
                "target": cross_target,
                "evidence": str(task),
                "structures": len(check.shapes),
                "callbacks": len(check.callbacks),
                "shared_constants": len(check.constants),
            }
        ),
        flush=True,
    )
    return task


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--library",
        required=True,
        type=Path,
        help="the static library to qualify (libnetdata_promql_engine.a); its rlib and dependencies are "
        "taken from beside it, where cargo puts them",
    )
    parser.add_argument(
        "--link-libraries",
        required=True,
        help="the native libraries the library needs, as one argument: the line rustc prints for "
        "`cargo rustc --lib -- --print native-static-libs`",
    )
    parser.add_argument(
        "--target",
        choices=CROSS_TARGETS,
        help="compile and execute GNU target callers and layouts with the installed QEMU loader",
    )
    parser.add_argument(
        "--sanitizers",
        action="store_true",
        help="instrument foreign C caller with ASan/UBSan",
    )
    parser.add_argument(
        "--abort-check",
        action="store_true",
        help="also require that the library does not compile with panic=abort (runs a dev-profile cargo check)",
    )
    args = parser.parse_args()
    qualify(Library.beside(args.library, shlex.split(args.link_libraries)), args.sanitizers, args.abort_check,
            args.target)

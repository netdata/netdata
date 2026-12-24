# SPDX-License-Identifier: GPL-3.0-or-later
"""How build.py selects and runs tools, the panic setting that the crate refuses, and public functions without a user."""
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

import pytest

import build
from build import scratch_root
import layout


class ToolSelection(unittest.TestCase):
    def setUp(self):
        self.task = build.directory(tempfile.mkdtemp(prefix="tool-path-", dir=scratch_root()))
        self.addCleanup(shutil.rmtree, self.task, True)
        # Compilers and rustup shims use their invocation name to select a mode.
        self.alias = self.task / "compiler-alias"
        self.alias.symlink_to(sys.executable)

    def test_empty_path_searches_caller_directory(self):
        self.addCleanup(os.chdir, os.getcwd())
        os.chdir(self.task)
        self.assertEqual(build.tool_path(self.alias.name, {"PATH": ""}), str(self.alias))

    def test_missing_path_uses_system_default(self):
        with patch.dict(os.environ, PATH=str(self.task)):
            with self.assertRaises(FileNotFoundError):
                build.tool_path(self.alias.name, {})

    def test_relative_path_selects_the_same_tool_after_changing_directory(self):
        child = self.task / "child"
        child.mkdir()
        env = dict(os.environ, PATH=os.path.relpath(self.task))
        build.run([self.alias.name, "--version"], child, env)


def test_panic_abort_does_not_compile(toolbox):
    """A panic must be caught before it reaches C, which needs panic=unwind; another setting must not build."""
    toolbox.need("cargo")
    # A target directory of its own neither needs nor disturbs another build.
    env = dict(os.environ, CARGO_TARGET_DIR=str(scratch_root("panic-abort-target")), CARGO_PROFILE_DEV_PANIC="abort")
    done = subprocess.run(["cargo", "check", "--locked", "--lib"], cwd=layout.CRATE, env=env, capture_output=True,
                          text=True, timeout=1800)
    assert done.returncode != 0
    assert "requires panic=unwind" in done.stderr


ENTRY = "netdata_promql_respond"  # the one function that the Agent calls

EXAMPLE = "in_memory"  # the other user of the engine: a Rust program with a storage of its own

# Neither user has a storage with warnings of its own, but another one can have some.
FOR_OTHER_STORAGE = "::AnnotationBuilder>::add_provider"


def archive_crates():
    """The crates of this repository whose code gets into the Agent's archive, as Rust names them in symbols."""
    metadata = json.loads(subprocess.check_output(["cargo", "metadata", "--locked", "--format-version", "1"],
                                                  cwd=layout.CRATE, stderr=subprocess.DEVNULL, timeout=600))
    packages = {package["id"]: package for package in metadata["packages"]}
    nodes = {node["id"]: node for node in metadata["resolve"]["nodes"]}
    waiting = [name for name, package in packages.items() if Path(package["manifest_path"]).parent == layout.CRATE]
    found = set()
    while waiting:
        crate = waiting.pop()
        if crate not in found and packages[crate]["source"] is None:
            found.add(crate)
            # The kind is null for a normal dependency, and "dev" or "build" for the others.
            waiting += [dependency["pkg"] for dependency in nodes[crate]["deps"]
                        if any(kind["kind"] is None for kind in dependency["dep_kinds"])]
    return {packages[crate]["name"].replace("-", "_") for crate in found}


def functions(program, crates):
    """The functions of `crates` that `program` defines, except closures, generic ones and those of a trait.

    The names are demangled: the copy of an inline function in another crate has a symbol of its own.
    """
    lines = subprocess.run(["nm", "--defined-only", program], capture_output=True, text=True, timeout=600).stdout
    # Rust's v0 names: N is a path and v a value; then M for an inherent impl, the modules, and C for the crate.
    names = "|".join(f"{len(crate)}{crate}" for crate in crates)
    pattern = re.compile(rf"_RNv(?:M(?:s[0-9A-Za-z]*_)?)?(?:N[a-z])*C(?:s[0-9A-Za-z]*_)?({names})")
    found = {crate: set() for crate in crates}
    for line in lines.splitlines():
        kind, _, name = line.partition(" ")[2].partition(" ")
        match = pattern.match(name) if kind in ("t", "T") else None
        if match:
            found[match[1].lstrip("0123456789")].add(name)
    return {crate: set(demangled(names)) for crate, names in found.items()}


def demangled(names):
    done = subprocess.run(["c++filt"], input="\n".join(names), capture_output=True, text=True, timeout=60, check=True)
    return done.stdout.splitlines()


@pytest.mark.skipif(sys.platform != "linux", reason="the flags are those of the linkers on Linux")
def test_every_public_function_has_a_user(toolbox, tmp_path):
    """The compiler reports unused code only inside a crate. Here the linker drops what ENTRY and EXAMPLE do not reach.

    The build has no features, as in a packaged Agent, so it also fails on code that only tests or helper programs use.
    What it cannot see: generic and inlined functions, methods of traits, types and constants.
    """
    toolbox.need("cargo")
    target = scratch_root("unused-target")
    # Without optimisation no function is inlined, and so missing from the archive.
    env = dict(os.environ, CARGO_PROFILE_DEV_OPT_LEVEL="0", RUSTFLAGS="-Csymbol-mangling-version=v0")
    build.run(["cargo", "rustc", "--locked", "--lib", "--crate-type", "staticlib", "--target-dir", target],
              layout.CRATE, env)
    archive = target / "debug/libnetdata_promql.a"
    exported, linked = tmp_path / "exported", tmp_path / "linked.so"
    exported.write_text(f"{{ global: {ENTRY}; local: *; }};\n")
    build.run(["cc", "-shared", f"-Wl,--gc-sections,--version-script={exported},--unresolved-symbols=ignore-all",
               f"-Wl,-u,{ENTRY}", archive, "-o", linked], layout.CRATE, env)

    # Its own build uses the same compiled engine, so the names are the same.
    build.run(["cargo", "build", "--locked", "--example", EXAMPLE, "--target-dir", target], layout.CRATE, env)

    crates = archive_crates()
    every, used = functions(archive, crates), functions(linked, crates)
    for crate, names in functions(target / "debug/examples" / EXAMPLE, crates).items():
        used[crate] |= names
    unused = sorted(name for crate in crates for name in every[crate] - used[crate]
                    if not name.endswith(FOR_OTHER_STORAGE))
    assert not unused, "public functions without a user:\n" + "\n".join(unused)
    idle = sorted(crate for crate in crates if not every[crate])
    assert not idle, "crates that the archive depends on, but does not use"

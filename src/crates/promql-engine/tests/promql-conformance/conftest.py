# SPDX-License-Identifier: GPL-3.0-or-later
"""pytest driver for the PromQL conformance harness.

One command runs every check: `python3 -m pytest tests/promql-conformance` from the crate directory.
A check whose input is missing is reported as skipped with the reason. Name the inputs a run must have with
`--promql-require` (or NETDATA_PROMQL_REQUIRE) and a missing one fails the run instead.
"""
import contextlib
from dataclasses import dataclass
import fcntl
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import shlex
import shutil
import subprocess
import sys
import tempfile
import traceback
import unittest

import pytest
import build
from build import directory, scratch_root
import layout

# Every directory of harness modules goes on sys.path before pytest imports a test module.
layout.importable()
CONTRACT = json.loads((layout.ROOT / "contract.json").read_text())
GO_VERSION = CONTRACT["rust_frontend"]["reference_go"]
PROMETHEUS_MODULE = CONTRACT["reference"]["module"]
HELPERS = ("query", "kernel", "frontend", "protocol")
# What a run can lack. Each maps to the checks that need it through the `needs` of a test group.
INPUTS = ("helpers", "go", "prometheus", "testdata", "rustfmt", "library", "cc")
# Decoding caches of the comparison modules (module, function). A check run in this process empties them when it
# ends; full, each holds about 300 MB, which a worker would otherwise keep for the rest of the session.
CACHES = (("compare", "_bits"), ("compare", "_byte_value"), ("query", "_byte_base64"))
# Variables of the driver's environment (Toolbox.env: the pinned Go, the test data) that harness code needs.
EXPORTED = ("PATH", "GOROOT", "GOTOOLCHAIN", "GOFLAGS", "NETDATA_PROMQL_TESTDATA_DIR")
# Options that change what a run builds or reads. A rerun hint repeats them, so that following it reproduces the
# failure; the hint sets --promql-pages itself where the page size matters.
RERUN_OPTIONS = ("--promql-helpers", "--promql-library", "--promql-link-libraries", "--promql-scratch")
# The platform of every stored reference and of the oracle build (build.GO_PROFILE).
REFERENCE_PLATFORM = ("linux", "amd64")
# What harness code tried to do when it raised one of these instead of returning; only the driver decides outcomes.
ATTEMPTS = ((pytest.xfail.Exception, "mark the test as an expected failure (pytest.xfail)"),
            (pytest.skip.Exception, "skip the test (pytest.skip)"),
            (unittest.SkipTest, "skip the test (unittest.SkipTest)"),
            (SystemExit, "exit the process (SystemExit)"))


def pytest_addoption(parser):
    group = parser.getgroup("promql conformance")
    group.addoption("--promql-require", default=os.environ.get("NETDATA_PROMQL_REQUIRE", ""),
                    help="comma-separated inputs that must be present (" + ", ".join(INPUTS) + ", or all); "
                         "a missing one fails instead of skipping")
    group.addoption("--promql-helpers", default=os.environ.get("NETDATA_PROMQL_HELPERS"),
                    help="directory holding the promql-*-fixture helper programs; "
                         "default: build them with cargo in the dev profile")
    group.addoption("--promql-library", default=os.environ.get("NETDATA_PROMQL_LIBRARY"),
                    help="the engine's static library (libnetdata_promql_engine.a) the C programs link; "
                         "default: build it with cargo in the dev profile. Needs --promql-link-libraries")
    group.addoption("--promql-link-libraries", default=os.environ.get("NETDATA_PROMQL_LINK_LIBRARIES"),
                    help="the native libraries --promql-library needs, as rustc prints them for "
                         "--print native-static-libs; write it as --promql-link-libraries='-lm -ldl ...'")
    group.addoption("--promql-keep", action="store_true",
                    help="keep what this run builds in the scratch directory (captures, evidence, C programs)")
    group.addoption("--promql-scratch", default=os.environ.get("NETDATA_PROMQL_SCRATCH"),
                    help="directory for everything the harness builds and captures; "
                         "default: promql-conformance under cargo's target directory of the workspace")
    group.addoption("--promql-pages", default="1,17,1024",
                    help="page sizes the query replays use (default: 1,17,1024)")


@pytest.hookimpl(tryfirst=True)
def pytest_cmdline_main(config):
    # A parallel run (pytest-xdist, -n N) must keep the tests that share a capture or a build in one worker;
    # they carry an xdist_group mark. Plain load balancing would make every worker redo that work.
    if hasattr(config, "workerinput"):
        # A worker parses the command line again, where no --dist loadgroup stands, so it would not report the
        # groups of its tests and the controller would balance them one by one.
        if config.workerinput.get("promql_loadgroup"):
            config.option.loadgroup = True
    elif getattr(config.option, "numprocesses", None) and getattr(config.option, "dist", "no") in ("no", "load"):
        config.option.dist = "loadgroup"


@pytest.hookimpl(optionalhook=True)
def pytest_configure_node(node):
    node.workerinput["promql_loadgroup"] = node.config.option.dist == "loadgroup"


def rerun_options(config):
    """The RERUN_OPTIONS this run was given (on the command line or through their variables), as command words."""
    words = []
    for name in RERUN_OPTIONS:
        value = config.getoption(name, None)
        if value:
            if name != "--promql-link-libraries":
                # The hint is run from the crate directory; a relative path of this run may not start there.
                value = Path(value).resolve()
            words.append(f"{name}={shlex.quote(str(value))}")
    return words


def go_platform():
    """This machine as Go names it (GOOS, GOARCH)."""
    return sys.platform, {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())


def together(name):
    """Mark tests that share a capture or a build, so a parallel run gives them to one worker.

    pytest-xdist reads the group from the end of the test id, after the last "@", and ignores it when a "]" follows
    that "@": a name with brackets would leave its tests ungrouped, each worker making the capture again.
    """
    return pytest.mark.xdist_group(name.translate(str.maketrans("[]@", "()-")))


def pytest_configure(config):
    required = {name.strip() for name in config.getoption("--promql-require").split(",") if name.strip()}
    if "all" in required:
        required = set(INPUTS)
    unknown = required - set(INPUTS)
    if unknown:
        raise pytest.UsageError("--promql-require: unknown input " + ", ".join(sorted(unknown)))
    if os.environ.get("NETDATA_PROMQL_TESTDATA_REQUIRED") == "1":
        required.add("testdata")
    if "testdata" in required:
        # The unit tests ask reference_json for the test data themselves; this makes them fail instead of skip.
        os.environ["NETDATA_PROMQL_TESTDATA_REQUIRED"] = "1"
    try:
        config.promql_pages = [int(page) for page in config.getoption("--promql-pages").split(",")]
    except ValueError:
        raise pytest.UsageError("--promql-pages: expected comma-separated integers") from None
    config.promql_required = required
    if config.getoption("--promql-scratch"):
        # The scripts and helper programs this run starts, and the modules it imports, read the variable.
        os.environ["NETDATA_PROMQL_SCRATCH"] = str(Path(config.getoption("--promql-scratch")).resolve())


def pytest_generate_tests(metafunc):
    if "page_size" in metafunc.fixturenames:
        pages = metafunc.config.promql_pages
        metafunc.parametrize("page_size", pages, ids=[f"page{page}" for page in pages])


@dataclass
class Missing:
    """Why an input is absent from this machine. The checks that need it are skipped, or fail when required."""
    reason: str


@dataclass
class Broken:
    """Why an input that is present could not be prepared. The checks that need it always fail."""
    reason: str


class KnownFailure(pytest.fail.Exception):
    """A check that is marked as broken failed with its recorded symptom."""


class Toolbox:
    """Locates the inputs once per session and runs harness code with them."""

    def __init__(self, config):
        self.config = config
        self.env = os.environ.copy()
        # The pinned Go decides its own root, and harness code sets the flags it needs.
        self.env.pop("GOROOT", None)
        self.env.pop("GOFLAGS", None)
        self._found = {}
        self._captures = {}
        self._scratch = None
        self._preparing = False

    def run_root(self):
        """This run's directory in the scratch root; removed when the run ends, unless --promql-keep."""
        if self._scratch is None:
            self._scratch = Path(tempfile.mkdtemp(prefix="run-", dir=scratch_root()))
        return self._scratch

    def scratch(self, name):
        """A new directory in this run's directory, named after `name`; every call gets a directory of its own."""
        return Path(tempfile.mkdtemp(prefix=name + "-", dir=self.run_root()))

    def redact(self, text):
        """Replace paths in this run's directory, which the run removes, unless the run keeps them."""
        if self._scratch is None or self.config.getoption("--promql-keep"):
            return text
        return re.sub(re.escape(str(self._scratch)) + r"[^\s;,'\")]*",
                      "<in this run's scratch, removed when it ends; keep it with --promql-keep>", text)

    def close(self):
        if self._scratch is not None and not self.config.getoption("--promql-keep"):
            shutil.rmtree(self._scratch, ignore_errors=True)

    def export_environment(self):
        """Give harness code run in this process the driver's Go and test data settings (EXPORTED).

        The pinned Go comes first on PATH, GOROOT is its root (or unset), GOTOOLCHAIN is local, GOFLAGS is unset,
        and NETDATA_PROMQL_TESTDATA_DIR names the test data found. The session fixture calls this once, before the
        first test, so the tests of one process see the same environment whatever order they run in.
        """
        for name in ("go", "testdata"):
            try:
                self.find(name)
            except Exception:
                # Only the tests that need the input fail; the others run.
                self._found[name] = Broken(f"preparing {name} raised:\n" + traceback.format_exc()[-4000:])
        for name in EXPORTED:
            if name in self.env:
                os.environ[name] = self.env[name]
            else:
                os.environ.pop(name, None)

    # -- inputs -----------------------------------------------------------------------------------------------

    def need(self, *inputs):
        """Let the calling test run only when every input is ready.

        A broken input, or a missing one that was required, fails the test. Any other missing input skips it.
        """
        found = {name: self.find(name) for name in inputs}
        failures = [f"{name}: {state.reason}" for name, state in found.items()
                    if isinstance(state, Broken)
                    or (isinstance(state, Missing) and name in self.config.promql_required)]
        if failures:
            pytest.fail("\n".join(failures), pytrace=False)
        missing = [f"{name}: {state.reason}" for name, state in found.items() if isinstance(state, Missing)]
        if missing:
            pytest.skip("; ".join(missing))

    def need_tool(self, tool, owner):
        """Let the calling test run only when the program `tool` is installed; `owner` is the input it belongs to.

        The C program tests use more compilers and tools than the one the input `cc` finds. A missing one skips its
        test, or fails it when `owner` was required, as a missing input does.
        """
        if shutil.which(tool) is None:
            self.lack(owner, f"{tool} is not installed")

    def lack(self, owner, what):
        """Skip the calling test, or fail it when the input `owner` was required."""
        reason = f"{owner}: {what}"
        if owner in self.config.promql_required:
            pytest.fail(reason, pytrace=False)
        pytest.skip(reason)

    def find(self, name):
        if name not in self._found:
            with self._alone():
                self._found[name] = getattr(self, "_find_" + name)()
        return self._found[name]

    @contextlib.contextmanager
    def _alone(self):
        """Prepare inputs one process at a time: parallel workers and other runs build into the same places."""
        if self._preparing:
            yield  # one input is preparing another it depends on
            return
        with open(scratch_root() / "inputs.lock", "w") as handle:
            fcntl.flock(handle, fcntl.LOCK_EX)
            self._preparing = True
            try:
                yield
            finally:
                self._preparing = False

    def _find_helpers(self):
        directory = self.config.getoption("--promql-helpers")
        if directory is None:
            if shutil.which("cargo") is None:
                return Missing("cargo is not installed and --promql-helpers was not given")
            build = subprocess.run(
                ["cargo", "build", "--locked", "--features", "fixtures,qualification", "--bins",
                 "--message-format=json-render-diagnostics"],
                cwd=layout.CRATE, capture_output=True, text=True, timeout=1800)
            if build.returncode:
                return Broken("building the helper programs failed:\n" + build.stderr[-4000:])
            programs = {}
            for line in build.stdout.splitlines():
                try:
                    message = json.loads(line)
                except ValueError:
                    continue
                if message.get("reason") == "compiler-artifact" and message.get("executable"):
                    programs[message["target"]["name"]] = Path(message["executable"])
        else:
            programs = {f"promql-{name}-fixture": Path(directory).resolve() / f"promql-{name}-fixture"
                        for name in HELPERS}
        absent = [f"promql-{name}-fixture" for name in HELPERS
                  if not programs.get(f"promql-{name}-fixture", Path("/nonexistent")).is_file()]
        if absent:
            return Broken("helper programs not found"
                          + (f" in {directory}" if directory else " after the build") + ": " + ", ".join(absent))
        return {name: programs[f"promql-{name}-fixture"] for name in HELPERS}

    def _go_env(self, go):
        done = subprocess.run([go, "env", "-json", "GOVERSION", "GOMODCACHE", "GOROOT"],
                              env=dict(self.env, GOTOOLCHAIN="local"), capture_output=True, text=True, timeout=600)
        try:
            return json.loads(done.stdout) if done.returncode == 0 else {}
        except ValueError:
            return {}

    def _find_go(self):
        """The pinned Go release. Another release changes the reference arithmetic and Unicode tables."""
        if go_platform() != REFERENCE_PLATFORM:
            # The references hold amd64 arithmetic; a capture made elsewhere would not be a reference.
            return Missing("the reference is made on {}/{} only; this machine is {}/{}".format(
                *REFERENCE_PLATFORM, *go_platform()))
        go = shutil.which("go")
        if go is None:
            return Missing("go is not installed")
        found = self._go_env(go)
        cache = found.get("GOMODCACHE", "")
        if found.get("GOVERSION") != GO_VERSION:
            go = str(Path(cache) / "golang.org/toolchain@v0.0.1-{}.{}-{}".format(GO_VERSION, *go_platform()) / "bin/go")
            if not Path(go).is_file() or self._go_env(go).get("GOVERSION") != GO_VERSION:
                return Missing(f"the reference needs {GO_VERSION}; found {found.get('GOVERSION') or 'none'} "
                               f"(fetch it with: GOTOOLCHAIN={GO_VERSION} go version)")
            found = self._go_env(go)
        root = Path(found["GOROOT"]).resolve()
        if root.is_relative_to(Path(cache).resolve()):
            shadow = self._shadow_goroot(root)
            if isinstance(shadow, Broken):
                return shadow
            self.env["GOROOT"] = str(shadow)
            go = str(shadow / "bin/go")
        self.env["PATH"] = str(Path(go).parent) + os.pathsep + self.env.get("PATH", "")
        self.env["GOTOOLCHAIN"] = "local"
        return {"go": go, "modcache": Path(cache)}

    @staticmethod
    def _shadow_goroot(root):
        """The same Go files at a path outside the module cache.

        The numerical capture overlays a test into GOROOT, and the go command refuses overlays below the module
        cache, which is where GOTOOLCHAIN puts a toolchain. Entries are symlinks, except VERSION: the capture
        rejects symlinked source files.
        """
        shadow = scratch_root() / f"goroot-{GO_VERSION}"

        def faithful(directory):
            try:
                if {entry.name for entry in directory.iterdir()} != {entry.name for entry in root.iterdir()}:
                    return False
                for entry in root.iterdir():
                    copy = directory / entry.name
                    if entry.name == "VERSION":
                        if copy.is_symlink() or copy.read_bytes() != entry.read_bytes():
                            return False
                    elif not copy.is_symlink() or copy.resolve() != entry.resolve():
                        return False
            except OSError:
                return False
            return True

        if not faithful(shadow):
            if shadow.exists():
                # A run that started at the same time may be putting its copy in place right now.
                if faithful(shadow):
                    return shadow
                return Broken(f"{shadow} does not mirror {root}; remove it and run again")
            draft = Path(tempfile.mkdtemp(prefix=shadow.name + ".", dir=shadow.parent))
            for entry in root.iterdir():
                if entry.name == "VERSION":
                    shutil.copyfile(entry, draft / entry.name)
                else:
                    (draft / entry.name).symlink_to(entry)
            try:
                draft.rename(shadow)
            except OSError:  # a run that started at the same time put its copy in place first
                shutil.rmtree(draft)
                if not faithful(shadow):
                    return Broken(f"{shadow} does not mirror {root}; remove it and run again")
        return shadow

    def _find_prometheus(self):
        """The pinned Prometheus sources in the Go module cache, and the oracle built from them."""
        go = self.find("go")
        if isinstance(go, Missing):
            return go
        source = go["modcache"] / PROMETHEUS_MODULE
        if not source.is_dir():
            return Missing(f"{PROMETHEUS_MODULE} is not in the Go module cache {go['modcache']} "
                           "(see README.md, \"Getting the reference\")")
        oracle, stamp = scratch_root() / "oracle", scratch_root() / "oracle.built-from"
        # Build and test the oracle when its sources or the reference changed, not at every start: a rebuild
        # would replace the program while another worker of a parallel run is using it.
        state = hashlib.sha256()
        for part in (GO_VERSION, str(source), (layout.ROOT / "build.py").read_text(),
                     *sorted(str(path.relative_to(layout.ROOT)) + "\0" + path.read_text()
                             for path in layout.ORACLE.rglob("*") if path.is_file())):
            state.update(part.encode() + b"\0")
        if not oracle.is_file() or not stamp.is_file() or stamp.read_text() != state.hexdigest():
            # Built in this process, with the Go the export put in os.environ; its commands print to this test.
            try:
                build.build(go["modcache"])
            except Exception:
                return Broken("building the oracle failed:\n" + traceback.format_exc()[-4000:])
            stamp.write_text(state.hexdigest())
        return {"source": source, "oracle": oracle, "modcache": go["modcache"]}

    def _find_testdata(self):
        override = os.environ.get("NETDATA_PROMQL_TESTDATA_DIR")
        directory = Path(override) if override else layout.REPOSITORY / "src/go/testdata/promql"
        if not directory.is_dir():
            return Missing(f"no PromQL test data at {directory} "
                           "(set NETDATA_PROMQL_TESTDATA_DIR to the promql directory of netdata/testdata)")
        self.env["NETDATA_PROMQL_TESTDATA_DIR"] = str(directory)
        return {"directory": directory}

    def _find_rustfmt(self):
        return {} if shutil.which("rustfmt") else Missing("rustfmt is not installed")

    def _find_library(self):
        """The engine's static library, the native libraries it needs, and the same build as an rlib."""
        from c_embedding import Library

        archive = self.config.getoption("--promql-library")
        link = self.config.getoption("--promql-link-libraries")
        if (archive is None) != (link is None):
            return Broken("--promql-library and --promql-link-libraries go together")
        if archive is not None:
            if not Path(archive).is_file():
                return Broken(f"--promql-library: {archive} is not a file")
            return Library.beside(archive, shlex.split(link))
        if shutil.which("cargo") is None:
            return Missing("cargo is not installed and --promql-library was not given")
        # One command builds the library and reports its native libraries. Cargo replays the report when the
        # build is fresh. No color: CARGO_TERM_COLOR=always would put escape codes into the reported libraries.
        build = subprocess.run(
            ["cargo", "rustc", "--color=never", "--locked", "--lib", "--message-format=json-render-diagnostics",
             "--", "--print", "native-static-libs"],
            cwd=layout.CRATE, capture_output=True, text=True, timeout=1800)
        if build.returncode:
            return Broken("building the engine library failed:\n" + build.stderr[-4000:])
        files, dependencies = [], set()
        for line in build.stdout.splitlines():
            try:
                message = json.loads(line)
            except ValueError:
                continue
            if message.get("reason") != "compiler-artifact":
                continue
            if message["target"]["name"] == "netdata_promql_engine":
                files = [Path(name) for name in message["filenames"]]
            else:
                dependencies.update(Path(name).parent for name in message["filenames"] if name.endswith(".rlib"))
        archive = next((path for path in files if path.suffix == ".a"), None)
        rlib = next((path for path in files if path.suffix == ".rlib"), None)
        link = re.search(r"native-static-libs: (.*)", build.stderr)
        if archive is None or rlib is None or link is None:
            return Broken("cargo did not report the engine's static library, rlib and native libraries:\n"
                          + build.stderr[-4000:])
        # Another cargo command in the same target directory replaces these two files while the tests run.
        # Links in this run's directory keep the build that was just made.
        kept = self.scratch("library")
        for path in (archive, rlib):
            try:
                os.link(path, kept / path.name)
            except OSError:
                shutil.copy2(path, kept / path.name)
        return Library(kept / archive.name, shlex.split(link[1]), kept / rlib.name, sorted(dependencies))

    def _find_cc(self):
        command = shlex.split(os.environ.get("CC") or "cc")
        if not command or shutil.which(command[0]) is None:
            return Missing(f"no C compiler: {command[0] if command else 'CC'} is not installed (set CC)")
        return {"command": command}

    # -- running ----------------------------------------------------------------------------------------------

    def call(self, function):
        """Run harness code in this process and return what it returns.

        Only a plain test failure (pytest.fail), KeyboardInterrupt and pytest.exit pass through. Anything else it
        raises, a skip, an expected failure or SystemExit included, fails the calling test with the formatted
        traceback: harness code cannot decide a test's outcome. The exception is not kept: its frames would keep
        the data the code loaded alive. With --pdb it is raised as is, for post-mortem debugging.
        """
        try:
            return function()
        except (KeyboardInterrupt, pytest.exit.Exception):
            raise
        except BaseException as error:
            if (isinstance(error, pytest.fail.Exception) and not isinstance(error, pytest.xfail.Exception)
                    or self.config.getoption("usepdb")):
                raise
            attempt = next((what for kind, what in ATTEMPTS if isinstance(error, kind)), None)
            text = "".join(traceback.format_exception(error)).rstrip()
            if attempt is not None or not isinstance(error, Exception):
                text = (f"harness code tried to {attempt or 'raise ' + type(error).__name__}, which only the driver "
                        f"may decide; the test fails instead:\n{text}")
            text = self.redact(text)
        finally:
            for module, name in CACHES:
                if module in sys.modules:
                    getattr(sys.modules[module], name).cache_clear()
        # Raised outside the except clause, so the new failure does not chain to the original exception.
        pytest.fail(text, pytrace=False)

    def capture(self, name, produce):
        """Run a capture once per session and return the directory produce() returns.

        produce is called only when the capture has to run, so the captures it depends on run first. Its result
        must be an existing directory below the run's directory. A failed capture, a wrong result included, is remembered as
        text and fails every test that needs it, with the same message.
        """
        def produced():
            result = produce()
            try:
                found = directory(result)
            except (TypeError, OSError, ValueError):
                found = None
            inside = self.run_root()
            if found is None or not found.is_relative_to(inside):
                raise ValueError(f"the capture returned {result!r}, not a directory below {inside}")
            return found

        if name not in self._captures:
            try:
                self._captures[name] = self.call(produced)
            except pytest.fail.Exception as failure:
                self._captures[name] = f"the capture for {name} failed: {failure.msg}"
        if isinstance(self._captures[name], str):
            pytest.fail(self._captures[name], pytrace=False)
        return self._captures[name]


@pytest.fixture(scope="session")
def toolbox(pytestconfig):
    toolbox = Toolbox(pytestconfig)
    toolbox.export_environment()
    yield toolbox
    toolbox.close()


@pytest.fixture(autouse=True)
def _module_inputs(request, toolbox):
    """A test module names the inputs all its tests need in PROMQL_NEEDS."""
    needs = getattr(request.module, "PROMQL_NEEDS", ())
    if needs:
        toolbox.need(*needs)

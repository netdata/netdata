# SPDX-License-Identifier: GPL-3.0-or-later
"""pytest driver for the Agent-side PromQL checks.

One command runs every check: `python3 -m pytest tests/promql-integration` from the repository root.
A check whose input is missing is reported as skipped with the reason. Name the inputs a run must have with
`--promql-require` (or NETDATA_PROMQL_REQUIRE) and a missing one fails the run instead.
"""
from dataclasses import dataclass
import os
from pathlib import Path
import re
import secrets
import shlex
import shutil
import subprocess
import traceback
import unittest

import pytest

import live
import places

# Every directory of this directory's modules goes on sys.path before pytest imports a test module.
places.importable()
# What a run can lack. A test module names what all its tests need in PROMQL_NEEDS; other tests call need().
INPUTS = ("agent", "cc", "helpers")
CODECS = ("array", "gorilla")
# Options that change what a run builds or runs. A rerun hint repeats them, so that following it reproduces the
# failure. The values of the path options are made absolute: the hint may be run from another directory.
RERUN_OPTIONS = ("--promql-agent", "--promql-helpers", "--promql-emulator", "--promql-scratch")
PATH_OPTIONS = ("--promql-agent", "--promql-helpers", "--promql-scratch")
# What harness code tried to do when it raised one of these instead of returning; only the driver decides outcomes.
ATTEMPTS = ((pytest.xfail.Exception, "mark the test as an expected failure (pytest.xfail)"),
            (pytest.skip.Exception, "skip the test (pytest.skip)"),
            (unittest.SkipTest, "skip the test (unittest.SkipTest)"),
            (SystemExit, "exit the process (SystemExit)"))
# How an Agent answers `-W promql-http-fixture` without a fixture directory, by what it was built with.
FIXTURE_GUARD = "PromQL fixture requires a private owned directory"
UNKNOWN_ENTRY = "Unknown -W parameter 'promql-http-fixture'"
NO_UNITTESTS = "this agent was built with ENABLE_UNITTESTS turned off"
HELPER = "promql-query-fixture"
# The directories a run adds below the scratch root. The Agent's command pipe goes into a runtime directory directly
# in the run directory, so that its path does not depend on the name of a test's directory.
RUN_PREFIX = "promql-"
RUN_SUFFIX_BYTES = 4                      # random bytes, written as twice as many hex digits
AGENT_RUNTIME_PREFIX = "run"              # run1, run2, ...: one per Agent that a run starts
AGENT_RUNTIMES = 9                        # the most Agents one run (one xdist worker) starts
# The longest path the driver appends to the scratch root for a command pipe, and so the longest scratch root
# with which every pipe path stays under live.PIPE_BYTES (which counts the terminating NUL).
PIPE_SUFFIX = len(f"/{RUN_PREFIX}{'0' * 2 * RUN_SUFFIX_BYTES}/{AGENT_RUNTIME_PREFIX}{AGENT_RUNTIMES}/{live.PIPE_NAME}")
SCRATCH_ROOT_BYTES = live.PIPE_BYTES - 1 - PIPE_SUFFIX


def pytest_addoption(parser):
    group = parser.getgroup("promql integration")
    group.addoption("--promql-require", default=os.environ.get("NETDATA_PROMQL_REQUIRE", ""),
                    help="comma-separated inputs that must be present (" + ", ".join(INPUTS) + ", or all); "
                         "a missing one fails instead of skipping")
    group.addoption("--promql-agent", default=os.environ.get("NETDATA_PROMQL_AGENT"),
                    help="the Agent binary to test: built with DBengine, PromQL, ENABLE_UNITTESTS and "
                         "NETDATA_INTERNAL_CHECKS")
    group.addoption("--promql-helpers", default=os.environ.get("NETDATA_PROMQL_HELPERS"),
                    help=f"directory holding the engine's {HELPER} helper program; "
                         "default: the dev-profile build output src/crates/target/debug, when it is there")
    group.addoption("--promql-codecs", default="array,gorilla",
                    help="comma-separated DBengine page codecs of the Agent checks (default: array,gorilla)")
    group.addoption("--promql-emulator", default=os.environ.get("NETDATA_PROMQL_EMULATOR"),
                    help="command and arguments that run the compiled C probes, for a cross compiler given in CC; "
                         "write it as --promql-emulator='qemu-aarch64 -L /usr/aarch64-linux-gnu'")
    group.addoption("--promql-keep", action="store_true",
                    help="keep the directories of this run (logs, receipts, compiled probes, Agent data)")
    group.addoption("--promql-scratch", default=os.environ.get("NETDATA_PROMQL_SCRATCH"),
                    help="directory for the directories of each run; default: .tmp at the repository root")


@pytest.hookimpl(tryfirst=True)
def pytest_cmdline_main(config):
    # A parallel run (pytest-xdist, -n N) must keep the storage phases of one codec in one worker; they carry an
    # xdist_group mark. Plain load balancing would make each worker run the earlier phases again.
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


def pytest_configure(config):
    required = {name.strip() for name in config.getoption("--promql-require").split(",") if name.strip()}
    if "all" in required:
        required = set(INPUTS)
    unknown = required - set(INPUTS)
    if unknown:
        raise pytest.UsageError("--promql-require: unknown input " + ", ".join(sorted(unknown)))
    codecs = [name.strip() for name in config.getoption("--promql-codecs").split(",") if name.strip()]
    if not codecs or set(codecs) - set(CODECS) or len(set(codecs)) != len(codecs):
        raise pytest.UsageError("--promql-codecs: expected one or both of " + ", ".join(CODECS) + ", comma-separated")
    config.promql_required = required
    config.promql_codecs = codecs
    root = scratch_root(config)
    if len(os.fsencode(root)) > SCRATCH_ROOT_BYTES:
        raise pytest.UsageError(
            f"the scratch root {root} is {len(os.fsencode(root))} bytes long. The Agent's command pipe goes "
            f"{PIPE_SUFFIX} bytes below it, and a local socket path must stay under {live.PIPE_BYTES} bytes, so the "
            f"scratch root may have at most {SCRATCH_ROOT_BYTES} bytes. Give a shorter one with --promql-scratch DIR")


def scratch_root(config):
    """Where each run makes its directory: --promql-scratch, else the repository's ignored .tmp."""
    given = config.getoption("--promql-scratch")
    return Path(given).resolve() if given else places.SCRATCH


def rerun_options(config):
    """The RERUN_OPTIONS this run was given (on the command line or through their variables), as command words."""
    words = []
    for name in RERUN_OPTIONS:
        value = config.getoption(name, None)
        if value:
            if name in PATH_OPTIONS:
                value = Path(value).resolve()
            words.append(f"{name}={shlex.quote(str(value))}")
    return words


def together(name):
    """Mark tests that share a directory, so a parallel run gives them to one worker."""
    return pytest.mark.xdist_group(name)


@dataclass
class Missing:
    """Why an input is absent from this machine. The checks that need it are skipped, or fail when required."""
    reason: str


@dataclass
class Broken:
    """Why an input that is present cannot be used. The checks that need it always fail."""
    reason: str


class Toolbox:
    """Locates the inputs once per session, owns the run's directory and runs check code with them."""

    def __init__(self, config):
        self.config = config
        self._found = {}
        self._scratch = None

    # -- scratch ----------------------------------------------------------------------------------------------

    def scratch_root(self):
        """Where each run makes its directory (made when missing)."""
        root = scratch_root(self.config)
        root.mkdir(parents=True, exist_ok=True)
        return root

    def run_root(self):
        """This run's directory in the scratch root; removed when the run ends, unless --promql-keep."""
        if self._scratch is None:
            while self._scratch is None:
                try:
                    candidate = self.scratch_root() / (RUN_PREFIX + secrets.token_hex(RUN_SUFFIX_BYTES))
                    candidate.mkdir(mode=0o700)
                    self._scratch = candidate
                except FileExistsError:
                    continue
        return self._scratch

    def scratch(self, name):
        """A new private directory in this run's directory: `name`, or `name-2`, `name-3`, ... when it is taken."""
        for number in range(1, 10000):
            candidate = self.run_root() / (name if number == 1 else f"{name}-{number}")
            try:
                candidate.mkdir(mode=0o700)
                return candidate
            except FileExistsError:
                continue
        raise RuntimeError(f"no free directory name for {name} in {self.run_root()}")

    def agent_runtime(self):
        """A new private runtime directory for an Agent that this run starts, where its command pipe goes.

        It sits directly in the run directory (run1, run2, ...), so that the pipe path stays within PIPE_SUFFIX
        bytes of the scratch root.
        """
        for number in range(1, AGENT_RUNTIMES + 1):
            candidate = self.run_root() / f"{AGENT_RUNTIME_PREFIX}{number}"
            try:
                candidate.mkdir(mode=0o700)
                return candidate
            except FileExistsError:
                continue
        raise RuntimeError(f"a run starts at most {AGENT_RUNTIMES} Agents; raise AGENT_RUNTIMES (the scratch root "
                           "limit follows from it)")

    def redact(self, text):
        """Replace paths in this run's directory, which the run removes, unless the run keeps them."""
        if self._scratch is None or self.config.getoption("--promql-keep"):
            return text
        return re.sub(re.escape(str(self._scratch)) + r"[^\s;,'\")]*",
                      "<in this run's scratch, removed when it ends; keep it with --promql-keep>", text)

    def close(self):
        if self._scratch is not None and not self.config.getoption("--promql-keep"):
            shutil.rmtree(self._scratch, ignore_errors=True)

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

    def find(self, name):
        if name not in self._found:
            try:
                self._found[name] = getattr(self, "_find_" + name)()
            except Exception:
                # Only the tests that need the input fail; the others run.
                self._found[name] = Broken(f"preparing {name} raised:\n" + traceback.format_exc()[-4000:])
        return self._found[name]

    def _find_agent(self):
        """An Agent binary that has the test entries the checks start: verified by how it answers one of them."""
        given = self.config.getoption("--promql-agent")
        if not given:
            return Missing("no Agent binary: give --promql-agent PATH or set NETDATA_PROMQL_AGENT")
        binary = Path(given).resolve()
        if not binary.is_file() or not os.access(binary, os.X_OK):
            return Broken(f"{binary} is not an executable file")
        # Without PROMQL_FIXTURE_ROOT, a suitable build stops at the fixture's directory guard before it starts.
        environment = {key: value for key, value in os.environ.items()
                       if key != "PROMQL_FIXTURE_ROOT" and not key.startswith("NETDATA_")}
        try:
            done = subprocess.run([str(binary), "-W", "promql-http-fixture"], cwd=self.scratch("agent-probe"),
                                  env=environment, stdin=subprocess.DEVNULL, capture_output=True, text=True,
                                  errors="replace", timeout=60)
        except (OSError, subprocess.TimeoutExpired) as error:
            return Broken(f"{binary} -W promql-http-fixture did not answer: {error}")
        if done.returncode == 1 and FIXTURE_GUARD in done.stderr:
            return {"binary": binary}
        if UNKNOWN_ENTRY in done.stderr:
            return Broken(f"{binary} is not a build for these checks: it does not know -W promql-http-fixture. "
                          "Build it with DBengine, PromQL, ENABLE_UNITTESTS and NETDATA_INTERNAL_CHECKS "
                          "(see README.md)")
        if NO_UNITTESTS in done.stderr:
            return Broken(f"{binary} is built with ENABLE_UNITTESTS off; the checks start its -W test entries")
        return Broken(f"{binary} -W promql-http-fixture answered with exit {done.returncode}, not with the "
                      f"fixture's directory guard:\n{done.stderr[-2000:]}")

    def _find_cc(self):
        command = shlex.split(os.environ.get("CC") or "cc")
        if not command or shutil.which(command[0]) is None:
            return Missing(f"no C compiler: {command[0] if command else 'CC'} is not installed (set CC)")
        return {"command": command}

    def _find_helpers(self):
        """The engine's query helper program. The driver builds nothing: it uses what is there."""
        given = self.config.getoption("--promql-helpers")
        directory = Path(given).resolve() if given else places.DEV_HELPERS
        program = directory / HELPER
        if program.is_file() and os.access(program, os.X_OK):
            return {"query": program}
        if given:
            return Broken(f"--promql-helpers: no executable {HELPER} in {directory}")
        return Missing(f"no {HELPER} in {directory}: build it in src/crates/promql-engine with "
                       "`cargo build --locked --features fixtures,qualification --bins`, or give --promql-helpers DIR")

    def emulator(self):
        """The command words that run a compiled C probe (--promql-emulator); none by default."""
        return shlex.split(self.config.getoption("--promql-emulator") or "")

    # -- running ----------------------------------------------------------------------------------------------

    def call(self, function):
        """Run check code in this process and return what it returns.

        Only a plain test failure (pytest.fail), KeyboardInterrupt and pytest.exit pass through. Anything else it
        raises, a skip, an expected failure or SystemExit included, fails the calling test with the formatted
        traceback: check code cannot decide a test's outcome. With --pdb it is raised as is, for post-mortem
        debugging.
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
                text = (f"check code tried to {attempt or 'raise ' + type(error).__name__}, which only the driver "
                        f"may decide; the test fails instead:\n{text}")
            text = self.redact(text)
        # Raised outside the except clause, so the new failure does not chain to the original exception.
        pytest.fail(text, pytrace=False)

    def rerun_hint(self, node):
        """The command that runs this test again with the options of this run and keeps its evidence."""
        test = f"{Path(node.path).resolve()}::{node.nodeid.split('::', 1)[1]}"
        command = shlex.join(["python3", "-m", "pytest", test]) + "".join(
            " " + word for word in rerun_options(self.config)) + " --promql-keep"
        if os.environ.get("CC"):
            command = f"CC={shlex.quote(os.environ['CC'])} {command}"
        return "Run it again keeping the evidence: " + command

    def check(self, node, function, evidence=None):
        """Run a check with call(); a failure also names the evidence when the run keeps it, and the rerun hint."""
        try:
            return self.call(function)
        except pytest.fail.Exception as failure:
            lines = [failure.msg]
            if evidence is not None and self.config.getoption("--promql-keep"):
                lines.append(f"evidence: {evidence}")
            lines.append(self.rerun_hint(node))
            message = "\n".join(lines)
        pytest.fail(message, pytrace=False)


@pytest.fixture(scope="session")
def toolbox(pytestconfig):
    toolbox = Toolbox(pytestconfig)
    yield toolbox
    toolbox.close()


@pytest.fixture(autouse=True)
def _module_inputs(request, toolbox):
    """A test module names the inputs all its tests need in PROMQL_NEEDS."""
    needs = getattr(request.module, "PROMQL_NEEDS", ())
    if needs:
        toolbox.need(*needs)

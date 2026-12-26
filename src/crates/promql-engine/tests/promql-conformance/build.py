#!/usr/bin/env python3
"""Build the pinned reference offline, using existing module sources."""
import argparse
import difflib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import subprocess
import tempfile

import layout

# The Go build every stored reference was captured with; the oracle is built the same way.
GO_PROFILE = {"GOVERSION": "go1.27.1", "GOOS": "linux", "GOARCH": "amd64", "GOAMD64": "v1", "GOEXPERIMENT": ""}
# The pinned Prometheus, as its directory in the Go module cache; oracle/go.mod owns the version.
PROMETHEUS_MODULE = "@".join(re.search(r"^require (github\.com/prometheus/prometheus) (v\S+)$",
                                       (layout.ORACLE / "go.mod").read_text(), re.M).groups())


def directory(path):
    result = Path(path).expanduser().resolve(strict=True)
    if not result.is_dir() or len(result.parts) < 4:
        raise ValueError(f"unsafe directory: {path}")
    return result


def scratch_root(*parts):
    """The harness's scratch directory, or a directory below it: build products, captures and evidence."""
    # It sits with cargo's build output, outside the source tree. NETDATA_PROMQL_SCRATCH names another place; the
    # pytest driver sets that variable from --promql-scratch, and the helper programs read it too.
    root = Path(os.environ.get("NETDATA_PROMQL_SCRATCH") or layout.WORKSPACE / "target/promql-conformance", *parts)
    root.mkdir(parents=True, exist_ok=True)
    return directory(root)


def tool_path(name, env):
    """Keep the caller's tool selection when a build runs in another directory."""
    if os.path.isabs(name):
        return str(name)
    # An empty PATH searches the caller directory. An absent PATH uses os.defpath.
    search = os.pathsep.join(os.get_exec_path(env)) or os.curdir
    executable = shutil.which(name, path=search)
    if executable is None:
        raise FileNotFoundError(f"missing executable: {name}")
    # Resolving symlinks would change the name seen by rustup and compiler drivers.
    return str(Path(executable).absolute())


def run(command, cwd, env, timeout=1800):
    command = [tool_path(command[0], env), *command[1:]]
    print(f"{cwd} > {shlex.join(map(str, command))}", flush=True)
    try:
        result = subprocess.run(list(map(str, command)), cwd=cwd, env=env, timeout=timeout)  # nosec B603
    except subprocess.TimeoutExpired:
        raise RuntimeError(f"command did not finish in {timeout} seconds: {shlex.join(map(str, command))}") from None
    if result.returncode:
        raise RuntimeError(f"command failed ({result.returncode}): {shlex.join(map(str, command))}")


def formatted_rust(name, text, output):
    """Return generated Rust text in the formatting the committed files use."""
    # Formatting runs on a copy in a temporary directory below `output`, with the workspace's edition.
    import tomllib

    crate = directory(layout.CRATE)
    with (crate.parent / "Cargo.toml").open("rb") as stream:
        edition = tomllib.load(stream)["workspace"]["package"]["edition"]
    with tempfile.TemporaryDirectory(prefix="generated-rust-", dir=output) as scratch:
        draft = Path(scratch) / name
        draft.write_bytes(text.encode())
        env = os.environ.copy()
        result = subprocess.run(  # nosec B603
            [tool_path("rustfmt", env), "--edition", edition, str(draft)], cwd=crate, env=env,
            capture_output=True, text=True, timeout=600)
        if result.returncode:
            raise RuntimeError(f"rustfmt failed ({result.returncode}): {result.stderr}")
        return draft.read_bytes()


def generated_rust(files, output):
    """Check committed generated Rust files; return {name: whether it is current}."""
    # files maps each target path to its generated text, which is formatted below `output` first. refresh.py rewrites
    # the files.
    formatted = {target: formatted_rust(target.name, text, output) for target, text in files.items()}
    current = {}
    for target, text in formatted.items():
        name = target.relative_to(layout.WORKSPACE).as_posix()
        committed = target.read_bytes() if target.exists() else b""
        current[name] = True
        if committed == text:
            print(f"{name}: current", flush=True)
        else:
            diff = list(difflib.unified_diff(committed.decode().splitlines(), text.decode().splitlines(),
                                             f"{name} (committed)", f"{name} (generated)", lineterm=""))
            print(f"{name}: differs from the generated text; refresh.py replaces it", flush=True)
            print("\n".join(diff[:40] + ([f"... {len(diff) - 40} more diff lines"] if len(diff) > 40 else [])),
                  flush=True)
            current[name] = False
    return current


# Flags of every oracle build. Without -buildvcs=false the program would embed the git revision and differ per
# commit; -trimpath keeps the checkout and module-cache paths out of it, so its digest does not depend on them.
ORACLE_BUILD = ("-p", "4", "-buildvcs=false", "-trimpath")


def oracle_environment(mod_cache):
    """The environment of every oracle build: offline, on `mod_cache`, with the pinned Go profile."""
    # It checks the Go profile and verifies the oracle module's dependencies in the module cache (go mod verify).
    env = os.environ.copy()
    # GOAMD64=v1 keeps the compiler from fusing x*y+z, which changes results in the last bit; every reference
    # was captured that way. -trimpath keeps the directory out of the build cache's keys: the captures build and
    # test a copy of Prometheus in a new directory each run, and without it each run adds its packages again.
    env.update(GOMODCACHE=str(directory(mod_cache)), GOCACHE=str(scratch_root("go-build")), GOAMD64="v1",
               GOPROXY="off", GOSUMDB="off", GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="-mod=readonly -trimpath")
    oracle = layout.ORACLE
    found = json.loads(subprocess.check_output(  # nosec B603
        [tool_path("go", env), "env", "-json", "GOVERSION", "GOOS", "GOARCH", "GOAMD64", "GOEXPERIMENT"],
        cwd=oracle, env=env, text=True, timeout=1800))
    if found != GO_PROFILE:
        raise ValueError(f"the oracle needs the Go profile {GO_PROFILE}; this one is {found}")
    run(["go", "mod", "verify"], oracle, env)
    return env


def build(mod_cache, test=True):
    directory(layout.ROOT)
    output = scratch_root()
    env = oracle_environment(mod_cache)
    oracle = layout.ORACLE
    run(["go", "build", *ORACLE_BUILD, "-o", output / "oracle", "."], oracle, env)
    if test:
        run(["go", "test", "-p", "4", "-count=1", "./..."], oracle, env)
    return output / "oracle"


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--mod-cache", required=True, help="existing Go module cache; downloads are disabled")
    parser.add_argument("--no-test", action="store_true")
    args = parser.parse_args()
    build(args.mod_cache, not args.no_test)

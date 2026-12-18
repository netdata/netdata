"""Capture pinned public Go math behavior without changing installed sources."""
import reference_json
import hashlib
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import tempfile

from build import directory, run, scratch_root, tool_path
from histogram_reference import input_ledger as histogram_ledger, load as load_histograms

HERE = Path(__file__).resolve().parent
HOOK = "src/math/netdata_numerical_capture_test.go"


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True, separators=(",", ":")).encode()).hexdigest()


def source_manifest(root):
    paths = [path for path in (root / "src/math").iterdir() if path.is_file()]
    paths += [root / name for name in ("VERSION", "src/cmd/compile/internal/ssagen/intrinsics.go",
              "src/cmd/compile/internal/ssa/_gen/AMD64.rules", "src/cmd/compile/internal/ssa/_gen/ARM64.rules")]
    if any(path.is_symlink() for path in paths) or (root / HOOK).exists():
        raise ValueError("unsafe or previously altered Go math source")
    return {path.relative_to(root).as_posix(): hashlib.sha256(path.read_bytes()).hexdigest()
            for path in sorted(paths)}


def capture(histogram_capture, *, output, ledger_to=None):
    """Capture into a new directory below `output` and return it.

    ledger_to: write the input ledger made from this capture to this file instead of checking it against the
    stored one; only refresh.py passes it.
    """
    task = directory(tempfile.mkdtemp(prefix="numerical-capture-", dir=output))
    private_tmp = task / "tmp"
    private_tmp.mkdir(mode=0o700)
    env = os.environ.copy()
    go = tool_path("go", env)
    env.update(GOCACHE=str(scratch_root("go-build")), GOPROXY="off", GOSUMDB="off", GOTOOLCHAIN="local",
               GOWORK="off", GOFLAGS="-mod=readonly", GOAMD64="v1",
               TMPDIR=str(directory(private_tmp)), GOTMPDIR=str(private_tmp))
    profile = json.loads(
        subprocess.check_output(
            [go, "env", "-json", "GOROOT", "GOVERSION", "GOOS", "GOARCH", "GOAMD64", "GOEXPERIMENT"],
            cwd=HERE / "oracle",
            env=env,
            timeout=1800,
        )
    )
    root = directory(profile.pop("GOROOT"))
    if profile != {"GOVERSION": "go1.27.1", "GOOS": "linux", "GOARCH": "amd64", "GOAMD64": "v1", "GOEXPERIMENT": ""}:
        raise ValueError("unexpected Go numerical build profile")
    manifest = source_manifest(root)
    old_path = reference_json.fixture_path("numerical-original-inputs.json.gz", for_capture=ledger_to is not None)
    if old_path.exists() and reference_json.load(old_path)["source_manifest_sha256"] != digest(manifest):
        raise ValueError("Go numerical source pin changed")
    command = [go, "run", HERE / "capture/numerical_sources.go", root]
    print(f"{HERE / 'oracle'} > {shlex.join(map(str, command))}", flush=True)
    source_data = subprocess.check_output(command, cwd=HERE / "oracle", env=env, timeout=1800)
    definitions = json.loads(source_data)
    histograms, _ = load_histograms(histogram_capture)
    bounds = next(case["actual"] for case in histograms["cases"] if case["mode"] == "exponential-bound-table")
    bounds = [value for row in bounds for value in row]
    if len(bounds) != 511:
        raise ValueError("changed histogram bound inventory")
    (task / "bounds.json").write_text(json.dumps(bounds) + "\n")
    hook = (HERE / "capture/numerical_test.go.in").read_bytes()
    (task / "hook_test.go").write_bytes(hook)
    overlay = {"Replace": {str(root / HOOK): str(task / "hook_test.go")}}
    (task / "overlay.json").write_text(json.dumps(overlay) + "\n")
    env.update(
        NETDATA_NUMERICAL_CAPTURE=str(task / "numerical.json"), NETDATA_NUMERICAL_BOUNDS=str(task / "bounds.json")
    )
    run([go, "test", "-p", "4", "-count=1", "-timeout", "10m", "-overlay", task / "overlay.json",
         "-run", "^TestNetdataCaptureNumerical$", "math"], HERE / "oracle", env)
    if source_manifest(root) != manifest or (task / "hook_test.go").read_bytes() != hook:
        raise ValueError("Go numerical source or hook changed during capture")
    reference = task / "reference"
    reference.mkdir()
    directory(reference)
    for name, expected in manifest.items():
        destination = reference / name
        destination.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(root / name, destination)
        if hashlib.sha256(destination.read_bytes()).hexdigest() != expected:
            raise ValueError("Go numerical source copy changed")
    captured = (task / "numerical.json").read_bytes()
    from numerical_reference import validate_cases
    data = json.loads(captured)
    source = {"source_manifest_sha256": digest(manifest), "definitions": definitions,
              "histogram_source_manifest_sha256": histogram_ledger()["source_manifest_sha256"], "bounds": bounds}
    ledger = source | {
        "schema_version": 1,
        "go_version": "go1.27.1",
        "profile": profile,
        "cases": [{key: row[key] for key in ("id", "mode", "request", "declared")} for row in data["cases"]],
    }
    if ledger_to is None:
        ledger = reference_json.load(old_path)
        if any(ledger[key] != value for key, value in source.items()):
            raise ValueError("numerical source bindings changed")
    counts = validate_cases(data, ledger)
    if ledger_to is not None:
        if old_path.exists():
            old = reference_json.load(old_path)
            if any(
                old[key] != ledger[key]
                for key in ("source_manifest_sha256", "histogram_source_manifest_sha256", "bounds")
            ):
                raise ValueError("earlier numerical source or bound bindings changed")
            if any(ledger["definitions"].get(name) != value for name, value in old["definitions"].items()):
                raise ValueError("earlier numerical declarations changed")
            bindings = {row["id"]: row for row in ledger["cases"]}
            if any(bindings.get(row["id"]) != row for row in old["cases"]):
                raise ValueError("earlier numerical input bindings changed")
        reference_json.store(ledger_to, ledger)
    (task / "sources.json").write_text(json.dumps(manifest, indent=2) + "\n")
    (task / "definitions.json").write_text(json.dumps(definitions, indent=2) + "\n")
    metadata = {"schema_version": 1, "go_version": "go1.27.1", "profile": profile, "counts": counts,
                "source_manifest_sha256": digest(manifest), "definitions_sha256": digest(definitions),
                "bounds_sha256": digest(bounds), "output_sha256": hashlib.sha256(captured).hexdigest(),
                "hook_sha256": hashlib.sha256(hook).hexdigest(),
                "generator_sha256": hashlib.sha256((HERE / "capture/numerical_sources.go").read_bytes()).hexdigest()}
    (task / "metadata.json").write_text(json.dumps(metadata, indent=2) + "\n")
    return task

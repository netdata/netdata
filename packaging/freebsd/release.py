#!/usr/bin/env python3
"""Bind a FreeBSD build to one published, signed Agent source archive."""

import argparse
import hashlib
import json
import os
import re
import subprocess
import sys
import tarfile
import tempfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
from release_info import MAX_BYTES, read_release_info

# Reviewed Netdata package keyring, independent of the release artifact store.
KEY_URL = "https://repository.netdata.cloud/netdatabot.gpg.key"
KEY_SHA256 = "a18bd0303840126254b05a972f20df17c851d1573d28866ff67f55e152762e4f"
VERSION = re.compile(r"v((?:0|[1-9]\d*)\.(?:0|[1-9]\d*)\.(?:0|[1-9]\d*))(?:-([1-9]\d*)-nightly)?", re.ASCII)


def identity(version, source, revision="0"):
    match = VERSION.fullmatch(version)
    if not match or len(version) > 64 or not re.fullmatch(r"[a-f0-9]{40}", source):
        raise ValueError("expected vX.Y.Z or vX.Y.Z-N-nightly and a full lowercase commit SHA")
    if not re.fullmatch(r"0|[1-9]\d{0,5}", revision, re.ASCII):
        raise ValueError("package revision must be a decimal integer from 0 to 999999")
    base, build = match.groups()
    package_version = f"{base}.{build}" if build else base
    if revision != "0":
        package_version += "_" + revision
    return {
        "version": version,
        "channel": "nightly" if build else "stable",
        "source": source,
        "revision": revision,
        "package_version": package_version,
        "source_root": f"netdata-v{base}-{build}-g{source[:10]}" if build else f"netdata-v{base}",
    }


def published_channel(jobs):
    states = {ch: jobs.get(f"Publish {ch.title()} Release Artifacts") for ch in ("stable", "nightly")}
    if set(states.values()) == {"skipped"}:
        return None  # Development and release-candidate dispatches do not publish these artifacts.
    if set(states.values()) != {"success", "skipped"}:
        raise ValueError("unexpected release publisher results in Build")
    return next(ch for ch, state in states.items() if state == "success")


def dist_identity(dist, channel):
    """Read only the bounded stamp. The public signature must authenticate the same bytes before use."""
    archives = list(dist.glob("netdata-*.tar.gz"))
    if len(archives) != 1:
        raise ValueError("expected one distribution archive")
    path = archives[0]
    with tarfile.open(path, "r:gz") as tar, tempfile.TemporaryDirectory() as tmp:
        entries = [item for item in tar if re.fullmatch(r"[^/]+/packaging/release-info", item.name)]
        if len(entries) != 1 or not entries[0].isfile() or not 0 < entries[0].size <= MAX_BYTES:
            raise ValueError("expected one valid release stamp")
        stamp = Path(tmp) / "release-info"
        stamp.write_bytes(tar.extractfile(entries[0]).read())
        release = read_release_info(stamp)
    info = identity(release["version"], release["source"])
    if info["channel"] != channel or info["channel"] != release["channel"]:
        raise ValueError("published channel disagrees with source stamp")
    info["build_sha256"] = checksum(path)
    return info


def eligible(run, repository, enabled):
    return (enabled == "true" and repository == "netdata/netdata"
            and (run.get("head_repository") or {}).get("full_name") == repository
            and run.get("event") == "workflow_dispatch" and run.get("conclusion") == "success"
            and run.get("path") == ".github/workflows/build.yml")


def api(path):
    data = subprocess.check_output([
        "gh", "api", "--paginate", "--slurp", "--", f"repos/netdata/netdata/actions/runs/{path}",
    ], text=True, timeout=90)
    return json.loads(data)


def selection(run, jobs, artifacts):
    def job(name):
        matches = [j for j in jobs if j["name"] == name]
        if len(matches) != 1 or matches[0]["run_attempt"] != run["run_attempt"]:
            raise ValueError(f"missing, ambiguous or stale Build job: {name}")
        return matches[0]

    names = ("Publish Stable Release Artifacts", "Publish Nightly Release Artifacts")
    channel = published_channel({name: job(name)["conclusion"] for name in names})
    if not channel:
        return {}
    # Partial retries can reuse a successful dist job. Match its actual time
    # interval in the selected attempt, not the time the rerun was dispatched.
    dist = job("Build Distribution Tarball")
    archives = [a for a in artifacts if a["name"] == "dist-tarball"]
    if (dist["conclusion"] != "success" or len(archives) != 1 or archives[0]["expired"]
            or not dist["started_at"] <= archives[0]["created_at"] <= dist["completed_at"]
            or not re.fullmatch(r"[1-9]\d*", str(archives[0]["id"]), re.ASCII)):
        raise ValueError("missing, stale or ambiguous distribution artifact")
    return {"channel": channel, "artifact": archives[0]["id"]}


def select_build(run):
    def positive_id(value):
        if not re.fullmatch(r"[1-9]\d*", str(value), re.ASCII):
            raise ValueError("invalid Build identity")
        return int(value)

    run_id = positive_id(run["id"])
    attempt = positive_id(run["run_attempt"])
    current, = api(str(run_id))
    if current["run_attempt"] != run["run_attempt"] or current.get("conclusion") != "success":
        raise ValueError("Build attempt superseded or incomplete")
    jobs = api(f"{run_id}/attempts/{attempt}/jobs?per_page=100")
    artifacts = api(f"{run_id}/artifacts?name=dist-tarball&per_page=100")
    return selection(run, [j for page in jobs for j in page["jobs"]],
                     [a for page in artifacts for a in page["artifacts"]])


def manifest_entry(manifest, filename):
    # prepare-artifacts.sh writes name, byte count and SHA-256, in that order.
    entries = [line.split() for line in manifest.splitlines() if line.split()[:1] == [filename]]
    if len(entries) != 1 or len(entries[0]) != 3:
        raise ValueError(f"expected exactly one manifest entry for {filename}")
    _, size, digest = entries[0]
    if not re.fullmatch(r"[1-9]\d{0,9}", size, re.ASCII) or not re.fullmatch(r"[a-f0-9]{64}", digest):
        raise ValueError("invalid signed archive size or SHA-256")
    return int(size), digest


def checksum(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def fetch(url, path, limit, digest=None):
    print(f"Downloading {url}", file=sys.stderr, flush=True)
    subprocess.run(["curl", "-q", "--proto", "=https", "--proto-redir", "=https",
                    "--fail", "--silent", "--show-error", "--location", "--retry", "3",
                    "--connect-timeout", "30", "--max-time", "360", "--max-filesize", str(limit),
                    "--output", str(path), url], check=True)
    if path.stat().st_size > limit or (digest and checksum(path) != digest):
        raise ValueError(f"unexpected size or checksum for {path.name}")


def verify_manifest(work):
    fetch(KEY_URL, work / "public.asc", 1024 * 1024, KEY_SHA256)
    keyring = work / "trusted.gpg"
    subprocess.run(["gpg", "--batch", "--dearmor", "--output", str(keyring),
                    str(work / "public.asc")], check=True)
    subprocess.run(["gpgv", "--keyring", str(keyring), str(work / "Manifest.sig"),
                    str(work / "Manifest")], check=True)


def check_source(parent, info):
    roots = list(parent.iterdir())
    if len(roots) != 1 or not roots[0].is_dir() or roots[0].is_symlink():
        raise ValueError("expected a single source tree")
    root = roots[0]
    # git describe uses the shortest unambiguous commit abbreviation.
    if info["channel"] == "nightly":
        prefix = info["source_root"].rsplit("-g", 1)[0] + "-g"
        suffix = root.name.removeprefix(prefix)
        if not root.name.startswith(prefix) or len(suffix) < 7 or not info["source"].startswith(suffix):
            raise ValueError("unexpected nightly source root")
    elif root.name != info["source_root"]:
        raise ValueError("unexpected stable source root")
    release = read_release_info(root / "packaging/release-info")
    if release != {key: info[key] for key in ("version", "channel", "source")}:
        raise ValueError("archive release identity differs from requested release")
    if (root / "packaging/version").read_text().strip() != info["version"]:
        raise ValueError("archive packaging/version differs from requested release")
    return root


def prepare(version, source, work, inputs, expected_digest, revision):
    info = identity(version, source, revision)
    url = f"https://artifacts.netdata.cloud/{info['channel']}/{version}"
    filename = f"netdata-{version}.tar.gz"
    for name in ("Manifest", "Manifest.sig"):
        fetch(f"{url}/{name}", work / name, 1024 * 1024)
    verify_manifest(work)
    size, digest = manifest_entry((work / "Manifest").read_text(), filename)
    if expected_digest and digest != expected_digest:
        raise ValueError("signed source archive differs from the triggering Build")
    archive = inputs / "distfiles/netdata" / filename
    fetch(f"{url}/{filename}", archive, size, digest)
    if archive.stat().st_size != size:
        raise ValueError("archive byte count differs from the signed manifest")
    parent = work / "source"
    parent.mkdir()
    with tarfile.open(archive, "r:gz") as tar:
        tar.extractall(parent, filter="data")
    root = check_source(parent, info)
    info.update(source_root=root.name, archive_sha256=digest, manifest_sha256=checksum(work / "Manifest"))
    (inputs / "source.txt").write_text("".join(f"{key}={value}\n" for key, value in info.items()))
    return info


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--version", default="")
    parser.add_argument("--select-build", action="store_true")
    parser.add_argument("--channel", choices=("stable", "nightly"))
    parser.add_argument("--source", default="")
    parser.add_argument("--revision", default="0")
    parser.add_argument("--dist", type=Path)
    parser.add_argument("--expected-digest", default="")
    parser.add_argument("--work", type=Path)
    args = parser.parse_args()
    try:
        if args.select_build:
            run = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())["workflow_run"]
            if eligible(run, os.environ["GITHUB_REPOSITORY"], os.environ.get("FREEBSD_AUTO_BUILD")):
                for key, value in select_build(run).items():
                    print(f"{key}={value}")
        elif args.work:
            prepare(args.version, args.source, args.work.resolve(), Path("input"), args.expected_digest, args.revision)
        else:
            resolved = (dist_identity(args.dist, args.channel) if args.channel
                        else identity(args.version, args.source, args.revision))
            for key, value in resolved.items():
                print(f"{key}={value}")
    except subprocess.CalledProcessError as error:
        print(f"Release validation failed in {Path.cwd()}: {error}", file=sys.stderr)
        sys.exit(error.returncode)

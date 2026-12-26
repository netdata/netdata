#!/usr/bin/env python3
"""Bind a FreeBSD candidate to its release, exact CI attempts and QA evidence."""

import json
import os
import re
from pathlib import Path

from export import verify_qa
from release import checksum, identity, manifest_entry

EVIDENCE = ("source.txt", "qa.txt", "packages.txt", "distinfo", "Manifest", "Manifest.sig")
ABI = "FreeBSD:15:amd64"


def validate_runs(package_run, build):
    if (set(package_run) != {"repository", "id", "attempt"}
            or not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", package_run["repository"])):
        raise ValueError("invalid package run")
    if build is not None and set(build) != {"id", "attempt", "artifact"}:
        raise ValueError("incomplete Build identity")
    for value in (package_run["id"], package_run["attempt"], *(build or {}).values()):
        if not isinstance(value, str) or not re.fullmatch(r"[1-9]\d*", value, re.ASCII):
            raise ValueError("invalid run, attempt or artifact ID")


def evidence_hashes(directory):
    files = {}
    for name in EVIDENCE:
        path = directory / name
        if path.is_symlink() or not path.is_file() or not 0 < path.stat().st_size <= 1 << 20:
            raise ValueError(f"invalid candidate evidence: {name}")
        files[name] = checksum(path)
    return files


def read_source(directory):
    source = {}
    for line in (directory / "source.txt").read_text().splitlines():
        key, value = line.split("=", 1)
        if key in source:
            raise ValueError("duplicate source field")
        source[key] = value
    return source


def record(directory, package_run, build, package=None):
    validate_runs(package_run, build)
    files = evidence_hashes(directory)
    source = read_source(directory)
    info = identity(source["version"], source["source"], source["revision"])
    version = info["package_version"]
    if version != source["package_version"] or info["channel"] != source["channel"]:
        raise ValueError("package differs from source release")
    if not re.fullmatch("[a-f0-9]{40}", source["recipe"]):
        raise ValueError("invalid recipe commit")
    _, archive = manifest_entry((directory / "Manifest").read_text(), f"netdata-{info['version']}.tar.gz")
    if files["Manifest"] != source["manifest_sha256"] or archive != source["archive_sha256"]:
        raise ValueError("source differs from release manifest")
    verify_qa(directory, version, info["version"])
    if package is None:
        package = directory / f"netdata-{version}.pkg"
    if package.is_symlink() or not package.is_file():
        raise ValueError("expected a regular package")
    return {"schema": 1, "abi": ABI, "version": version, "channel": info["channel"],
            "package": checksum(package), "source": info["source"], "recipe": source["recipe"],
            "archive": archive, "package_run": package_run, "build": build, "evidence": files}


def encode(data):
    return (json.dumps(data, sort_keys=True, indent=2) + "\n").encode()


if __name__ == "__main__":
    directory = Path("artifacts")
    run = {"repository": os.environ["GITHUB_REPOSITORY"], "id": os.environ["GITHUB_RUN_ID"],
           "attempt": os.environ["GITHUB_RUN_ATTEMPT"]}
    upstream = None
    if os.environ["GITHUB_EVENT_NAME"] == "workflow_run":
        upstream = {"id": os.environ["BUILD_RUN"], "attempt": os.environ["BUILD_ATTEMPT"],
                    "artifact": os.environ["DIST_ARTIFACT"]}
    (directory / "candidate.json").write_bytes(encode(record(directory, run, upstream)))

#!/usr/bin/env python3
"""Read only the expected files from the guest disk, then verify the candidate."""

import json
import re
import shutil
import subprocess
import sys
import tarfile
from pathlib import Path

from release import checksum


def read_disk(disk, destination):
    limits = {"netdata.pkg": 480 << 20, "SHA256": 65, "packages.txt": 1 << 20, "qa.txt": 1 << 20}
    with tarfile.open(fileobj=disk, mode="r:") as archive:
        for member in archive:
            limit = limits.pop(member.name, 0)
            if not member.isfile() or not 0 < member.size <= limit:
                raise ValueError(f"unexpected, oversized or duplicate guest file: {member.name!r}")
            with archive.extractfile(member) as src, (destination / member.name).open("xb") as dst:
                shutil.copyfileobj(src, dst)
    if limits:
        raise ValueError(f"missing guest outputs: {sorted(limits)}")


def verify_package(package, package_version):
    metadata = json.loads(subprocess.check_output(["tar", "-xOf", str(package), "+COMPACT_MANIFEST"]))
    expected = {"name": "netdata", "origin": "net-mgmt/netdata", "abi": "FreeBSD:15:amd64",
                "prefix": "/usr/local", "version": package_version}
    for key, value in expected.items():
        if metadata.get(key) != value:
            raise ValueError(f"unexpected package {key}, expected {value}")
    if any(dep.startswith(("python", "py3")) for dep in metadata["deps"]):
        raise ValueError("unexpected Python runtime dependency")


def verify_qa(destination, package_version, version):
    qa = (destination / "qa.txt").read_text().splitlines()
    required = ("qa=pass", f"release={version}", f"live_version={version}",
                f"package_version={package_version}", "helper_permissions=pass", "python_d=absent",
                "service_upgrade=pass", "service_removal=pass", "integrity=pass", "dependency_lock=pass")
    for expected in required:
        field = expected.partition("=")[0] + "="
        if [row for row in qa if row.startswith(field)] != [expected]:
            raise ValueError(f"guest QA is missing or inconsistent for {field[:-1]}")


def export(disk, destination, package_version, version):
    if not re.fullmatch(r"\d+(?:\.\d+){2,3}(?:_\d+)?", package_version, re.ASCII):
        raise ValueError("invalid package version")
    destination.mkdir()
    read_disk(disk, destination)
    package = destination / "netdata.pkg"
    digest = checksum(package)
    receipt = destination / "SHA256"
    if receipt.read_bytes() != f"{digest}\n".encode():
        raise ValueError("the exported package differs from the guest checksum")
    verify_qa(destination, package_version, version)
    verify_package(package, package_version)
    target = destination / f"netdata-{package_version}.pkg"
    package.rename(target)
    receipt.write_text(f"{digest}  {target.name}\n")


if __name__ == "__main__":
    export(sys.stdin.buffer, Path("artifacts"), sys.argv[1], sys.argv[2])

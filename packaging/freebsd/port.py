#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Materialize the net-mgmt/netdata port for a verified release archive."""

import argparse
import re
import shutil
from pathlib import Path

OVERLAY = Path(__file__).with_name("overlay")
SQLITE_VERSION = "3530400"
SQLITE_SHA256 = "d18fa15aec74d8c17e1463f861095adc01b5ad190256acb4f91d22f0368d232b"


def build_port(source: Path, output: Path, version: str, package_version: str) -> None:
    # The host verifies the release identity. Only interpolate safe make values.
    if not all(re.fullmatch(r"[a-z0-9._-]+", value) for value in (version, package_version, source.name)):
        raise ValueError("Invalid port version or source directory name")

    # NETDATA_SQLITE_SOURCE_DIR bypasses the project's CMake download and hash check.
    modules = source / "packaging/cmake/Modules"
    sqlite = (modules / "NetdataSQLite.cmake").read_text().splitlines()
    if (f'set(SQLITE_VERSION_NUMBER "{SQLITE_VERSION}")' not in sqlite
            or f'set(SQLITE_TARBALL_SHA256 "{SQLITE_SHA256}")' not in sqlite):
        raise ValueError("Release SQLite version or digest differs from the FreeBSD pin")

    distversion, _, revision = package_version.partition("_")
    release = [
        f"DISTVERSION=\t{distversion}",
        f"PORTREVISION=\t{revision or '0'}",
        f"DISTNAME=\tnetdata-{version}",
        f"WRKSRC=\t\t${{WRKDIR}}/{source.name}",
        f"SQLITE_VERSION_NUMBER=\t{SQLITE_VERSION}",
    ]

    output.mkdir()
    shutil.copytree(OVERLAY / "files", output / "files")
    for name in ("Makefile", "pkg-descr", "pkg-message", "pkg-pre-deinstall"):
        shutil.copyfile(OVERLAY / name, output / name)

    # Select compatibility changes by the actual source layout. Newer releases
    # dropped dlib and moved ioping to go.d independently of the release channel.
    if (modules / "NetdataDlib.cmake").is_file():
        patch = "patch-packaging_cmake_Modules_NetdataDlib.cmake"
        shutil.copyfile(OVERLAY / patch, output / "files" / patch)
        release.append("LIB_DEPENDS+=\tlibdlib.so:science/dlib-cpp")

    plist = (OVERLAY / "pkg-plist").read_text()
    if (source / "src/collectors/ioping.plugin/ioping.plugin.in").is_file():
        plist += "@sample(netdata,netdata,0640) lib/netdata/conf.d/ioping.conf.sample\n"
        plist += "libexec/netdata/plugins.d/ioping.plugin\n"
    if (source / "src/daemon/anonymous-statistics.sh.in").is_file():
        plist += "libexec/netdata/plugins.d/anonymous-statistics.sh\n"

    (output / "release.mk").write_text("\n".join(release) + "\n")
    (output / "pkg-plist").write_text(plist)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path)
    parser.add_argument("output", type=Path)
    parser.add_argument("version")
    parser.add_argument("package_version")
    args = parser.parse_args()
    build_port(args.source, args.output, args.version, args.package_version)
    print(f"sqlite-src-{SQLITE_VERSION}.zip", SQLITE_SHA256)

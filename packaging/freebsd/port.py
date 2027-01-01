#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Materialize the net-mgmt/netdata port for a verified release archive."""

import argparse
import re
import shutil
from pathlib import Path

OVERLAY = Path(__file__).with_name("overlay")


def sqlite_distfile(modules: Path) -> tuple[str, str, str]:
    # The offline port supplies NETDATA_SQLITE_SOURCE_DIR, bypassing CMake's
    # download and hash check. Read only literal pins from the signed source.
    cmake = (modules / "NetdataSQLite.cmake").read_text()

    def literal(name, pattern):
        # Quoted and bracketed CMake arguments can also assign the same name.
        # Allow references, but require a single canonical declaration.
        non_references = cmake.replace("${" + name + "}", "")
        occurrences = re.findall(rf"\b{name}\b", non_references)
        match = re.search(rf'^set\({name} "({pattern})"\)$', cmake, re.ASCII | re.MULTILINE)
        if len(occurrences) != 1 or not match:
            raise ValueError(f"Expected one literal SQLite pin for {name}")
        return match[1]

    version = literal("SQLITE_VERSION", r"3\.\d{1,2}\.\d{1,2}")
    number = literal("SQLITE_VERSION_NUMBER", r"3\d{6}")
    year = literal("SQLITE_VERSION_YEAR", r"20\d{2}")
    digest = literal("SQLITE_TARBALL_SHA256", r"[a-f0-9]{64}")
    _, minor, patch = version.split(".")
    if number != f"3{minor:0>2}{patch:0>2}00" or digest == "0" * 64:
        raise ValueError("Invalid SQLite version number or SHA-256")
    return year, number, digest


def build_port(source: Path, output: Path, version: str, package_version: str) -> tuple[str, str, str]:
    # The host verifies the release identity. Only interpolate safe make values.
    if not all(re.fullmatch(r"[a-z0-9._-]+", value) for value in (version, package_version, source.name)):
        raise ValueError("Invalid port version or source directory name")

    modules = source / "packaging/cmake/Modules"
    year, number, digest = sqlite_distfile(modules)

    distversion, _, revision = package_version.partition("_")
    release = [
        f"DISTVERSION=\t{distversion}",
        f"PORTREVISION=\t{revision or '0'}",
        f"DISTNAME=\tnetdata-{version}",
        f"WRKSRC=\t\t${{WRKDIR}}/{source.name}",
        f"SQLITE_VERSION_NUMBER=\t{number}",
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
    return year, f"sqlite-src-{number}.zip", digest


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("source", type=Path)
    parser.add_argument("version")
    parser.add_argument("package_version")
    args = parser.parse_args()
    output = Path("input/overlay/net-mgmt/netdata")
    print(*build_port(args.source, output, args.version, args.package_version))

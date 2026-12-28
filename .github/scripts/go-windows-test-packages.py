#!/usr/bin/env python3
# SPDX-License-Identifier: GPL-3.0-or-later
"""Print the packages of a Go module with Windows-specific code that the Linux tests never run.

A package is selected when its Windows build has files the Linux build lacks (`_windows.go`, `//go:build windows`,
`!unix` fallbacks and their tests), when a non-test file of its Windows build reads `runtime.GOOS` and names
"windows", which marks a Windows code path picked at run time, when a non-test file imports a package of a module
listed in WINDOWS_PATH_MODULES, or when it lies under a directory listed in WINDOWS_REQUIRED. CI runs these packages'
tests on Windows.

Usage: go-windows-test-packages.py [module-dir]
"""

import json
import os
import re
import subprocess
import sys
from pathlib import Path

# Module-relative directories of Go code that CMake builds only on Linux. Their `!linux` fallbacks keep the
# cross-builds compiling but never ship on Windows. Match each entry to packaging/cmake/Modules/NetdataOptions.cmake.
LINUX_ONLY = [
    'cmd/demplugin',  # ENABLE_PLUGIN_DEM requires OS_LINUX.
    'plugin/dem',
    'cmd/javamonitor',  # ENABLE_PLUGIN_JAVA requires OS_LINUX.
    'cmd/javaplugin',
    'plugin/java',
]

# Modules that pick their Windows code path inside themselves: a package importing one of their packages runs on
# Windows through that path (for netipc, named pipes instead of UNIX sockets) without Windows-specific code of its own.
# Only direct non-test imports count: the importing package's own tests exercise the module's Windows path, and
# packages built on top of it are covered by those tests.
WINDOWS_PATH_MODULES = [
    'github.com/netdata/plugin-ipc/src/go',  # netipc transport.
]

# Module-relative directories whose behavior is required on Windows although their code has no Windows path of its
# own: their tests exercise sockets, files and process lifecycle that differ there. Every package under them is
# selected. Each entry MUST be code that CMake can build for Windows.
WINDOWS_REQUIRED = [
    'cmd/haplugin',  # High availability data collection MUST work on Windows pollers.
    'pkg/executable',  # The plugin name in ownership unit identifiers MUST be equal on Windows pollers.
    'plugin/agent/jobmgr/ownershipgate',  # Shared jobs MUST follow ownership decisions on Windows pollers.
    'plugin/framework/ownershipunit',  # Ownership unit identifiers MUST be equal on Windows pollers.
    'plugin/ha',
]

# A run-time Windows branch is recognized by text, not by parsing Go: the file reads `runtime.GOOS` and names
# "windows" anywhere. Every way to write the check (`==`, `!=`, a `switch` case list across lines or comments, a
# local copy of GOOS) matches; a file that names both for another reason only adds a package to the Windows tests.
GOOS_READ = re.compile(r'\bruntime\.GOOS\b')
WINDOWS_LITERAL = '"windows"'


def list_packages(module_dir, goos, tolerate_errors):
    """Return the go list records of the module's packages for goos/amd64, as the CMake build sees them."""
    args = ['go', 'list', '-json=ImportPath,Dir,GoFiles,TestGoFiles,XTestGoFiles,Imports']
    if tolerate_errors:
        # A package can have no Go files for this platform; -e reports it instead of failing the listing.
        args.append('-e')
    args.append('./...')
    env = dict(os.environ, GOOS=goos, GOARCH='amd64', CGO_ENABLED='0')
    output = subprocess.run(args, cwd=module_dir, env=env, capture_output=True, text=True, check=True).stdout.strip()

    # go list -json prints one JSON object per package, back to back.
    decoder = json.JSONDecoder()
    packages = []
    index = 0
    while index < len(output):
        package, index = decoder.raw_decode(output, index)
        packages.append(package)
        while index < len(output) and output[index].isspace():
            index += 1
    return packages


def go_files(package):
    return {name for key in ('GoFiles', 'TestGoFiles', 'XTestGoFiles') for name in package.get(key) or []}


def under(directory, entries):
    return any(directory == entry or directory.startswith(f'{entry}/') for entry in entries)


def checks_goos_windows(package):
    """Report whether a non-test file of the package's Windows build picks a Windows code path at run time.

    Test files are not read: their GOOS checks skip Unix-only fixtures, and the Linux run covers the other side.
    """
    for name in package.get('GoFiles') or []:
        source = (Path(package['Dir']) / name).read_text(encoding='utf-8')
        if GOOS_READ.search(source) and WINDOWS_LITERAL in source:
            return True
    return False


def imports_windows_path_module(package):
    """Report whether a non-test file of the package's Windows build imports a package of WINDOWS_PATH_MODULES."""
    return any(path == module or path.startswith(f'{module}/')
               for path in package.get('Imports') or [] for module in WINDOWS_PATH_MODULES)


def windows_packages(module_dir):
    root = Path(module_dir).resolve()
    # Windows is listed strictly: a load error there must fail the selection, not shrink it.
    windows = list_packages(module_dir, 'windows', tolerate_errors=False)
    linux = {package['ImportPath']: go_files(package)
             for package in list_packages(module_dir, 'linux', tolerate_errors=True)}

    selected = []
    for package in windows:
        directory = Path(package['Dir']).resolve().relative_to(root).as_posix()
        if under(directory, LINUX_ONLY):
            continue
        if (go_files(package) - linux.get(package['ImportPath'], set()) or checks_goos_windows(package)
                or imports_windows_path_module(package) or under(directory, WINDOWS_REQUIRED)):
            selected.append(package['ImportPath'])
    return sorted(selected)


def main():
    module_dir = sys.argv[1] if len(sys.argv) > 1 else '.'
    try:
        packages = windows_packages(module_dir)
    except subprocess.CalledProcessError as error:
        sys.stderr.write(error.stderr)
        raise SystemExit(f'go list failed with exit status {error.returncode}')

    # An empty selection would let the Windows job pass without testing anything.
    if not packages:
        raise SystemExit(f'{module_dir}: no package has Windows-specific Go code')

    # LF on every platform: Windows text-mode stdout would write CRLF, and bash `mapfile -t` keeps the CR.
    sys.stdout.reconfigure(newline='\n')
    print('\n'.join(packages))


if __name__ == '__main__':
    main()

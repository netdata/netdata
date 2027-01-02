#!/usr/bin/env python

'''Fetch the pinned MSYS2 files bundled in the Windows installer.'''

from __future__ import annotations

import hashlib
import shutil
import sys

from pathlib import Path
from tempfile import TemporaryDirectory
from typing import Final
from urllib.request import Request, urlopen

MSYS_REPO: Final = 'https://repo.msys2.org/msys/x86_64'

# Pinned so an MSYS2 release can not change what we ship without a reviewed change.
#
# The MSYS2 tree the installer ships.
BASE: Final = (
    'https://github.com/msys2/msys2-installer/releases/download/2026-12-16/msys2-base-x86_64-20261216.tar.zst',
    '141780c768fa7eaa8c31a50edd48cbcf3190380248423379694d7c0a445dba43',
)

# Packages package-windows.sh installs over the base, when the base predates fixes netdata needs. Each one must be
# newer than the copy in the base; drop it once the base pin moves to a release that bundles it or later.
#
# One (URL, sha256) pair per package, for example:
#     (f'{MSYS_REPO}/<name>-<version>-x86_64.pkg.tar.zst', '<sha256 of the file>'),
#
# Empty now: the base above bundles every package the previous base needed a pin for, at that version or later.
PACKAGES: Final[tuple[tuple[str, str], ...]] = ()


def sha256sum(path: Path) -> str:
    '''Return the SHA256 checksum of a file.'''
    return hashlib.sha256(path.read_bytes()).hexdigest().casefold()


def fetch(tmpdir: Path, url: str) -> Path:
    '''Fetch a file into a temporary directory.'''
    FILE: Final = url.rsplit('/', 1)[1]
    TARGET: Final = tmpdir / FILE

    print(f'>>> Downloading {FILE}')

    with urlopen(Request(url=url, method='GET'), timeout=15) as response:
        if response.status != 200:
            print(f'!!! Failed to fetch {FILE}, status={response.status}')
            sys.exit(1)

        TARGET.write_bytes(response.read())

    return TARGET


def fetch_pinned(url: str, sha256: str, target: Path) -> None:
    '''Make target hold the pinned file, keeping a cached copy that matches the pin.'''
    tmp_target = target.with_name(f'.{target.name}.tmp')

    if target.is_file() and sha256sum(target) == sha256:
        print(f'>>> {target} already holds {url}')
        return

    with TemporaryDirectory() as tmpdir:
        file = fetch(Path(tmpdir), url)

        print('>>> Verifying SHA256 checksum')
        actual_checksum = sha256sum(file)

        if actual_checksum != sha256:
            print('!!! Checksum mismatch')
            print(f'!!! Expected: {sha256}')
            print(f'!!! Actual:   {actual_checksum}')
            sys.exit(1)

        print(f'>>> Copying to {target}')

        shutil.copy(file, tmp_target)
        tmp_target.replace(target)


def main() -> None:
    '''Core program logic.'''
    if len(sys.argv) != 3 or sys.argv[1] not in ('base', 'packages'):
        print(f'Usage: {__file__} base <target file> | packages <target directory>')
        sys.exit(1)

    target = Path(sys.argv[2])

    if sys.argv[1] == 'base':
        url, sha256 = BASE
        fetch_pinned(url, sha256, target)
        return

    target.mkdir(parents=True, exist_ok=True)
    pinned = {url.rsplit('/', 1)[1] for url, _ in PACKAGES}

    # Leave only the pinned packages: package-windows.sh installs every package in the directory.
    for path in target.glob('*.pkg.tar.zst'):
        if path.name not in pinned:
            print(f'>>> Removing {path}, it is not pinned')
            path.unlink()

    for url, sha256 in PACKAGES:
        fetch_pinned(url, sha256, target / url.rsplit('/', 1)[1])


if __name__ == '__main__':
    main()

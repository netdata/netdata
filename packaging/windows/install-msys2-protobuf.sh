#!/bin/bash
#
# Install protobuf for the MSYS environment.
#
# MSYS2 dropped these packages (msys2/MSYS2-packages 3ed4955483), so pacman -S no longer finds them, but the MSYS build
# of netdata links msys-protobuf-32.dll. Install the last build MSYS2 published, pinned by checksum.

set -euo pipefail

repo="https://repo.msys2.org/msys/x86_64"
tmpdir="$(mktemp -d)"
trap 'rm -rf "${tmpdir}"' EXIT

while read -r sha256 file; do
    curl -fsSL --proto '=https' --retry 3 --connect-timeout 15 --max-time 300 \
        -o "${tmpdir}/${file}" "${repo}/${file}"
    echo "${sha256} *${tmpdir}/${file}" | sha256sum -c -
done << 'PACKAGES'
e2e9408341d6fb2d1ece2aaafa2602fc5569bd5ab1b93c4fd80d6232c574f88f protobuf-21.12-4-x86_64.pkg.tar.zst
76e644197601fd45eecb23f50ed47b4c4476e849b34be96baf3d005b3db814bf protobuf-devel-21.12-4-x86_64.pkg.tar.zst
PACKAGES

pacman -U --noconfirm --needed "${tmpdir}"/*.pkg.tar.zst

#!/bin/sh
#
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Make sure the local container engine can run containers for a target platform.
#
# Usage: ensure-container-platform.sh <platform>    (for example linux/arm/v7)
#
# The check runs a tiny container for the platform. Only when that fails does the script register a QEMU user-mode
# emulator through binfmt_misc, and then it checks again. The decision is based on what the host can execute, not on
# the architecture name: some arm64 hosts run 32-bit ARM code natively and some cannot (GitHub-hosted arm64 runners
# include both), and a registered emulator is used even where native execution would work, which slows the build down.

set -e

PLATFORM="${1}"
PROBE_IMAGE="docker.io/library/hello-world:latest"
BINFMT_IMAGE="docker.io/tonistiigi/binfmt:latest"

if [ -z "${PLATFORM}" ]; then
    echo "Usage: ${0} <platform>" >&2
    exit 1
fi

if command -v docker > /dev/null 2>&1; then
    engine="docker"
elif command -v podman > /dev/null 2>&1; then
    engine="podman"
else
    echo "Could not find a usable OCI runtime, need either Docker or Podman." >&2
    exit 1
fi

pull_probe_image() {
    attempt=1
    until "${engine}" pull --quiet --platform "${PLATFORM}" "${PROBE_IMAGE}" > /dev/null; do
        if [ "${attempt}" -ge 3 ]; then
            echo "Could not pull ${PROBE_IMAGE} for ${PLATFORM}." >&2
            return 1
        fi
        attempt=$((attempt + 1))
        sleep 10
    done
}

can_run_platform() {
    "${engine}" run --rm --platform "${PLATFORM}" "${PROBE_IMAGE}" > /dev/null 2>&1
}

pull_probe_image

if can_run_platform; then
    echo "This $(uname -m) host can already run ${PLATFORM} containers, leaving emulation unchanged."
    exit 0
fi

echo "This $(uname -m) host cannot run ${PLATFORM} containers, registering QEMU emulation."
"${engine}" run --rm --privileged "${BINFMT_IMAGE}" --install "${PLATFORM}"

# binfmt exits 0 even when registration fails, so the probe is the only reliable result.
if ! can_run_platform; then
    echo "Still cannot run ${PLATFORM} containers after registering QEMU emulation:" >&2
    "${engine}" run --rm --platform "${PLATFORM}" "${PROBE_IMAGE}" > /dev/null || true
    exit 1
fi

echo "Registered QEMU emulation for ${PLATFORM}."

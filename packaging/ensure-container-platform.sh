#!/bin/sh
#
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Make sure the local container engine can run containers for a target platform.
#
# Usage: ensure-container-platform.sh <platform>    (for example linux/arm/v7)
#
# The engine's own architecture always runs, so it needs no check (except 32-bit ARM, see below). For any other
# platform the script runs a tiny container for it. When that fails:
#   - With SKIP_EMULATION set, the script fails at once. CI sets it for lanes meant to run natively: some GitHub-hosted
#     arm64 runners cannot run 32-bit ARM code, and re-running the job on another runner is much faster than emulating
#     the build (32-bit builds under qemu-user can also fail outright). Under GitHub Actions the failure is an error
#     annotation titled "Runner cannot run the target platform"; .github/scripts/rerun-unsupported-runners.py looks
#     for that title to re-run the job.
#   - Otherwise the script registers a QEMU user-mode emulator through binfmt_misc and checks again.
# The decision is based on what the host can execute, not on the architecture name. A registered emulator is used even
# where native execution would work, so the script never registers one on a host that does not need it.

set -e

PLATFORM="${1}"
PROBE_IMAGE="docker.io/library/hello-world:latest"
BINFMT_IMAGE="docker.io/tonistiigi/binfmt:latest"
UNSUPPORTED_RUNNER_TITLE="Runner cannot run the target platform"

if [ -z "${PLATFORM}" ]; then
    echo "Usage: ${0} <platform>" >&2
    exit 1
fi

if command -v docker > /dev/null 2>&1; then
    engine="docker"
    engine_arch="$(docker version --format '{{.Server.Arch}}' 2> /dev/null || true)"
elif command -v podman > /dev/null 2>&1; then
    engine="podman"
    engine_arch="$(podman info --format '{{.Host.Arch}}' 2> /dev/null || true)"
else
    echo "Could not find a usable OCI runtime, need either Docker or Podman." >&2
    exit 1
fi

target_arch="$(echo "${PLATFORM}" | cut -d / -f 2)"

# Engines report a 32-bit ARM host as "arm" without its variant, and an ARMv6 host cannot run ARMv7 code, so 32-bit
# ARM targets always get the probe.
if [ -n "${engine_arch}" ] && [ "${target_arch}" = "${engine_arch}" ] && [ "${target_arch}" != "arm" ]; then
    echo "${PLATFORM} is the native platform of this ${engine} engine, no emulation needed."
    exit 0
fi

# Usage: pull_image <image> [<platform>]
pull_image() {
    attempt=1
    until "${engine}" pull --quiet ${2:+--platform "${2}"} "${1}" > /dev/null; do
        if [ "${attempt}" -ge 3 ]; then
            echo "Could not pull ${1}${2:+ for ${2}}." >&2
            return 1
        fi
        attempt=$((attempt + 1))
        sleep 10
    done
}

can_run_platform() {
    "${engine}" run --rm --platform "${PLATFORM}" "${PROBE_IMAGE}" > /dev/null 2>&1
}

# Pull explicitly so the probe never runs a cached image of another platform under the same tag.
pull_image "${PROBE_IMAGE}" "${PLATFORM}"

host_arch="${engine_arch:-$(uname -m)}"

if can_run_platform; then
    echo "This ${host_arch} host can already run ${PLATFORM} containers, leaving emulation unchanged."
    exit 0
fi

if [ -n "${SKIP_EMULATION}" ]; then
    message="This ${host_arch} host cannot run ${PLATFORM} containers, and SKIP_EMULATION is set."
    if [ "${GITHUB_ACTIONS}" = "true" ]; then
        echo "::error title=${UNSUPPORTED_RUNNER_TITLE}::${message} Re-run the job to get another runner."
    else
        echo "${message} Unset it to register QEMU emulation." >&2
    fi
    "${engine}" run --rm --platform "${PLATFORM}" "${PROBE_IMAGE}" > /dev/null || true
    exit 1
fi

echo "This ${host_arch} host cannot run ${PLATFORM} containers, registering QEMU emulation."
pull_image "${BINFMT_IMAGE}"
"${engine}" run --rm --privileged "${BINFMT_IMAGE}" --install "${PLATFORM}"

# binfmt exits 0 even when registration fails, so the probe is the only reliable result.
if ! can_run_platform; then
    echo "Still cannot run ${PLATFORM} containers after registering QEMU emulation:" >&2
    "${engine}" run --rm --platform "${PLATFORM}" "${PROBE_IMAGE}" > /dev/null || true
    exit 1
fi

echo "Registered QEMU emulation for ${PLATFORM}."

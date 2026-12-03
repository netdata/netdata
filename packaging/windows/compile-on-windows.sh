#!/usr/bin/env bash

# UCRT64 terminal entry point. The configure options live in build.ps1 (which CI runs),
# so this script only maps its arguments and environment onto it.

set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)"
# shellcheck source=SCRIPTDIR/win-build-dir.sh
source "${repo_root}/packaging/windows/win-build-dir.sh"

usage() {
    cat <<USAGE
Usage: $0 [--windows-path-prefix <path>] [-- <extra CMake options>]

Configure and build Netdata with the native UCRT64 toolchain from an MSYS2 terminal.
Runs packaging/windows/build.ps1. EXTRA_CMAKE_OPTIONS, CMAKE_BUILD_TYPE, CFLAGS and
BUILD_DIR are honoured; options after -- are appended to EXTRA_CMAKE_OPTIONS.
USAGE
}

windows_path_prefix=""
extra_cmake_options=()
while (($#)); do
    case "$1" in
        --windows-path-prefix)
            if (($# < 2)); then
                echo "Missing value for --windows-path-prefix" >&2
                exit 2
            fi
            windows_path_prefix="$2"
            shift 2
            ;;
        --help|-h)
            usage
            exit 0
            ;;
        --)
            shift
            extra_cmake_options=("$@")
            break
            ;;
        *)
            echo "Unknown argument: $1" >&2
            usage >&2
            exit 2
            ;;
    esac
done

if ! command -v cygpath > /dev/null 2>&1; then
    echo "Run this script from an MSYS2 terminal." >&2
    exit 1
fi

# build.ps1 parses EXTRA_CMAKE_OPTIONS with Windows command-line rules: quote each option.
backslashes() {
    local n="$1" s=""
    while ((n-- > 0)); do
        s+="\\"
    done
    printf '%s' "${s}"
}

windows_quote() {
    local arg="$1" out="" pending=0 i c
    for ((i = 0; i < ${#arg}; i++)); do
        c="${arg:i:1}"
        if [[ "${c}" == "\\" ]]; then
            pending=$((pending + 1))
            continue
        fi
        if [[ "${c}" == '"' ]]; then
            out+="$(backslashes $((pending * 2 + 1)))\""
        else
            out+="$(backslashes "${pending}")${c}"
        fi
        pending=0
    done
    out+="$(backslashes $((pending * 2)))"
    printf '"%s"' "${out}"
}

extra="${EXTRA_CMAKE_OPTIONS:-}"
for option in "${extra_cmake_options[@]}"; do
    extra+="${extra:+ }$(windows_quote "${option}")"
done
export EXTRA_CMAKE_OPTIONS="${extra}"

mkdir -p "${build}"
# Use the physical path so the WiX source prefix matches package-windows.sh's stage.
BUILD_DIR="$(cygpath -aw "$(cd -- "${build}" && pwd -P)")"
export BUILD_DIR

ps_args=(-NoProfile -ExecutionPolicy Bypass -File "$(cygpath -aw "${repo_root}/packaging/windows/build.ps1")")
if [[ -n "${windows_path_prefix}" ]]; then
    ps_args+=(-WindowsPathPrefix "${windows_path_prefix}")
fi

powershell="$(cygpath -u "${SYSTEMROOT:-C:\\Windows}")/System32/WindowsPowerShell/v1.0/powershell.exe"
exec "${powershell}" "${ps_args[@]}"

#!/usr/bin/env bash
#
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Linux checks for ndsudo template binding.
#
# usage: tests/ndsudo-linux.sh [--install-stubs] [--exec] /path/to/ndsudo
#
# The cases run `ndsudo --test`, which prints the argv it would execute without running it, so no
# privileges are needed. The exception is the working directory and umask check: as root with
# `--install-stubs`, it runs one of the stubs this script created. `--test` still resolves the executable
# in ndsudo's fixed PATH, so every listed tool must be installed. `--install-stubs` (root) writes
# argv-printing stubs to /usr/local/bin for the tools that are missing and removes them when the script
# exits; while it runs they are visible host-wide, so do not run two copies at once. `--exec`
# additionally runs the accepted cases for real (requires root or a setuid-root ndsudo, and the stubs)
# and compares the argv the stub received.

set -euo pipefail

RED=$'\033[0;31m'
GREEN=$'\033[0;32m'
YELLOW=$'\033[1;33m'
NC=$'\033[0m'

install_stubs=0
exec_cases=0
usage="usage: $0 [--install-stubs] [--exec] /path/to/ndsudo"
while [[ $# -gt 0 && "$1" == --* ]]; do
    case "$1" in
        --install-stubs) install_stubs=1 ;;
        --exec) exec_cases=1 ;;
        *) echo "unknown option: $1; ${usage}" >&2; exit 1 ;;
    esac
    shift
done
if [[ $# -ne 1 || -z "$1" ]]; then
    echo "${usage}" >&2
    exit 1
fi
ndsudo="$1"

# One entry per command, with the names ndsudo searches, in its order, separated by '|'.
tools=(arcconf chronyc dmsetup ethtool exim fail2ban-client intel_gpu_top lvs 'megacli|MegaCli|MegaCli64' nsd-control
       nvme smartctl smbstatus ssacli storcli varnishadm varnishstat)
ndsudo_path=/bin:/sbin:/usr/bin:/usr/sbin:/usr/local/bin:/usr/local/sbin

# The stub: prints each argument it receives as [arg]. --exec runs only files with exactly this content.
# shellcheck disable=SC2016 # the stub's own "$@" and "$a", expanded when the stub runs
stub_content='#!/bin/sh
# ndsudo-linux.sh argv stub
for a in "$@"; do printf "[%s]" "$a"; done
echo'
is_stub() {
    [[ -f "$1" && "$(cat -- "$1" 2>/dev/null)" == "${stub_content}" ]]
}

# The executable ndsudo would pick for a tools entry, or nothing. Same search as ndsudo: names in order,
# each over the fixed PATH, first entry that passes access(X_OK).
resolve_tool() {
    local names name dir dirs
    IFS='|' read -r -a names <<< "$1"
    IFS=':' read -r -a dirs <<< "${ndsudo_path}"
    for name in "${names[@]}"; do
        for dir in "${dirs[@]}"; do
            if [[ -x "${dir}/${name}" ]]; then
                printf '%s\n' "${dir}/${name}"
                return 0
            fi
        done
    done
    return 1
}

# Remove exactly the stubs and fixture directories this run created, never a file that was there before.
created_stubs=()
created_dirs=()
flagged_dirs=()
remove_stubs() {
    # rm cannot remove an immutable or append-only directory, nor anything in it; rm reports what is left
    if [[ ${#flagged_dirs[@]} -ne 0 ]]; then
        chattr -i -a -- "${flagged_dirs[@]}" 2>/dev/null || true
    fi
    if [[ ${#created_dirs[@]} -ne 0 ]]; then
        rm -rf -- "${created_dirs[@]}" || echo "${RED}[ERROR]${NC} could not remove fixtures: ${created_dirs[*]}" >&2
    fi
    [[ ${#created_stubs[@]} -eq 0 ]] && return
    rm -f -- "${created_stubs[@]}" || echo "${RED}[ERROR]${NC} could not remove stubs: ${created_stubs[*]}" >&2
}
trap remove_stubs EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ "${install_stubs}" -eq 1 ]]; then
    for t in "${tools[@]}"; do
        resolve_tool "${t}" >/dev/null && continue
        stub="/usr/local/bin/${t%%|*}"
        # noclobber: never replace an existing file, including one that appears after resolve_tool
        if ! (set -C; printf '%s\n' "${stub_content}" > "${stub}") 2>/dev/null; then
            echo "${RED}[ERROR]${NC} '${stub}' exists and is not an executable tool; not overwriting it" >&2
            exit 1
        fi
        created_stubs+=("${stub}")
        chmod 0755 "${stub}"
    done
fi

for t in "${tools[@]}"; do
    if ! exe=$(resolve_tool "${t}"); then
        echo "${RED}[ERROR]${NC} '${t}' is not installed; use --install-stubs in a disposable environment" >&2
        exit 1
    fi
    # --exec really runs the commands: never let it reach a real tool
    if [[ "${exec_cases}" -eq 1 ]] && ! is_stub "${exe}"; then
        echo "${RED}[ERROR]${NC} --exec needs every tool to be a stub, but '${exe}' is not" >&2
        exit 1
    fi
done

failures=0
passed=0

fail() {
    echo "${RED}[FAIL]${NC} $*" >&2
    failures=$((failures + 1))
}

ok() {
    passed=$((passed + 1))
}

show() {
    printf '%s> %s' "${YELLOW}" "${NC}" >&2
    printf '%q ' "$@" >&2
    printf '\n' >&2
}

# The arguments ndsudo would pass after the executable path, as "[arg1][arg2]...", from `--test` output.
# ndsudo prints every argument in single quotes; values cannot contain a single quote (character allow-list).
rendered_args() {
    local line rest
    line=$(printf '%s\n' "$1" | sed -n '/^Command to run:/{n;p;}')
    line="${line% }"          # trailing space
    line="${line#\'}"         # opening quote of the executable
    line="${line%\'}"         # closing quote of the last argument
    rest="${line#*\' \'}"     # drop the executable
    [[ "${rest}" == "${line}" ]] && { printf '\n'; return; }
    printf '[%s]\n' "${rest//\' \'/][}"
}

# The tools entry (see `tools`) a command runs, so the executable ndsudo selected can be checked too.
command_tool() {
    case "$1" in
        igt-*) echo intel_gpu_top ;;
        megacli-*) echo 'megacli|MegaCli|MegaCli64' ;;
        nsd-control-*) echo nsd-control ;;
        fail2ban-client-*) echo fail2ban-client ;;
        *) echo "${1%%-*}" ;;
    esac
}

# expect_args "<[arg1][arg2]...>" command --var value ...
expect_args() {
    local expected="$1" output rc got exe want
    shift
    show "$@"
    set +e
    output=$("${ndsudo}" --test "$@" 2>&1)
    rc=$?
    set -e
    if [[ "${rc}" -ne 0 ]]; then
        fail "expected exit 0, got ${rc}: $(printf '%s' "${output}" | head -n 2)"
        return
    fi
    got=$(rendered_args "${output}")
    if [[ "${got}" != "${expected}" ]]; then
        fail "argv mismatch: expected ${expected} got ${got}"
        return
    fi
    exe=$(printf '%s\n' "${output}" | sed -n "/^Command to run:/{n;s/^'\\([^']*\\)'.*/\\1/p;}")
    want=$(resolve_tool "$(command_tool "$1")") || want="(none for '$(command_tool "$1")')"
    if [[ "${exe}" != "${want}" ]]; then
        fail "executable mismatch: expected ${want} got ${exe}"
        return
    fi
    ok

    if [[ "${exec_cases}" -eq 1 ]]; then
        # never run a real tool: the executable ndsudo selected (it searches as root) must be a stub
        if ! is_stub "${exe}"; then
            fail "--exec: ndsudo selected '${exe}', which is not a stub; not running it"
            return
        fi
        set +e
        output=$("${ndsudo}" "$@" 2>&1)
        rc=$?
        set -e
        if [[ "${rc}" -ne 0 || "${output}" != "${expected}" ]]; then
            fail "exec mismatch (exit ${rc}): expected ${expected} got ${output}"
            return
        fi
        ok
    fi
}

# expect_exit <code> [--message <text>] command --var value ...
expect_exit() {
    local expected="$1" message="" output rc
    shift
    if [[ "$1" == "--message" ]]; then
        message="$2"
        shift 2
    fi
    show "$@"
    set +e
    output=$("${ndsudo}" --test "$@" 2>&1)
    rc=$?
    set -e
    if [[ "${rc}" -ne "${expected}" ]]; then
        fail "expected exit ${expected}, got ${rc}: $(printf '%s' "${output}" | head -n 3 | tr '\n' ' ')"
        return
    fi
    if [[ "${output}" == *"Command to run"* ]]; then
        fail "rejected command was rendered: ${output}"
        return
    fi
    if [[ -n "${message}" && "${output}" != *"${message}"* ]]; then
        fail "rejected for another reason: ${output}"
        return
    fi
    ok
}

# --- commands without variables -------------------------------------------------------------------
expect_args '[serverstats]' chronyc-serverstats
expect_args '[backend.list]' varnishadm-backend-list
expect_args '[-P]' smbstatus-profile
expect_args '[-bpc]' exim-bpc
expect_args '[stats_noreset]' nsd-control-stats
expect_args '[status][--target][cache][--noflush]' dmsetup-status-cache
expect_args '[ctrl][all][show][config][detail]' ssacli-controllers-info
expect_args '[--json][--scan]' smartctl-json-scan
expect_args '[--json][--scan-open]' smartctl-json-scan-open
expect_args '[status]' fail2ban-client-status
expect_args '[-s][/host/var/run/fail2ban/fail2ban.sock][status]' fail2ban-client-status-socket
expect_args '[/cALL][show][all][J][nolog]' storcli-controllers-info
expect_args '[/cALL/eALL/sALL][show][all][J][nolog]' storcli-drives-info
expect_args '[-L]' igt-list-gpus
expect_args '[list][--output-format=json]' nvme-list
expect_args '[-LDPDInfo][-aAll][-NoLog]' megacli-disk-info
expect_args '[-AdpBbuCmd][-aAll][-NoLog]' megacli-battery-info
expect_args '[GETCONFIG][1][LD]' arcconf-ld-info
expect_args '[GETCONFIG][1][PD]' arcconf-pd-info

# --- values the in-tree callers send --------------------------------------------------------------
expect_args '[-m][eth0]' ethtool-module-info --devname eth0
expect_args '[-1][-t][off][-n][]' varnishstat-stats --instanceName ''
expect_args '[--json][--all][/dev/sda][--device][sat][--nocheck][standby]' \
    smartctl-json-sat-probe --deviceName /dev/sda --powerMode standby
expect_args '[--json][--all][--log][ssd][/dev/sda][--device][sat][--nocheck][standby]' \
    smartctl-json-device-info --deviceName /dev/sda --deviceType sat --powerMode standby
expect_args '[--json][--all][--log][ssd][/dev/bus/0][--device][megaraid,0][--nocheck][never]' \
    smartctl-json-device-info --deviceName /dev/bus/0 --deviceType megaraid,0 --powerMode never
expect_args '[--json][--all][--log][ssd][/dev/nvme0][--device][nvme][--nocheck][idle]' \
    smartctl-json-device-info --deviceName /dev/nvme0 --deviceType nvme --powerMode idle
expect_args '[--json][--all][--log][ssd][/dev/sdb][--device][auto][--nocheck][sleep]' \
    smartctl-json-device-info --deviceName /dev/sdb --deviceType auto --powerMode sleep
expect_args '[status][sshd]' fail2ban-client-status-jail --jail sshd
expect_args '[-s][/host/var/run/fail2ban/fail2ban.sock][status][nginx-http-auth]' \
    fail2ban-client-status-jail-socket --jail nginx-http-auth
expect_args '[--reportformat][json][--units][b][--nosuffix][-o][vg_name,lv_name,lv_size,data_percent,metadata_percent,lv_attr]' \
    lvs-report-json --options vg_name,lv_name,lv_size,data_percent,metadata_percent,lv_attr
# the collector sends 900, 1500 or 2500 ms (intelgpu/exec.go calcInterval)
expect_args '[-J][-s][900]' igt-json --interval 900
expect_args '[-d][pci:vendor=8086,card=0][-J][-s][1500]' igt-device-json --device pci:vendor=8086,card=0 --interval 1500
expect_args '[-d][drm:/dev/dri/card0][-J][-s][2500]' igt-device-json --device drm:/dev/dri/card0 --interval 2500
expect_args '[smart-log][/dev/nvme0][--output-format=json]' nvme-smart-log --device /dev/nvme0
expect_args '[-1][-t][off][-n][my instance]' varnishstat-stats --instanceName 'my instance'

# --- the first occurrence of a variable is used ---------------------------------------------------
expect_args '[--json][--all][--log][ssd][/dev/sda][--device][sat][--nocheck][standby]' \
    smartctl-json-device-info --deviceName /dev/sda --deviceName /dev/sdb --deviceType sat --powerMode standby

# --- slots the command always consumes as data may start with '-' ---------------------------------
expect_args '[-m][-wan0]' ethtool-module-info --devname -wan0
expect_args '[-1][-t][off][-n][-node1]' varnishstat-stats --instanceName -node1
expect_args '[status][-legacy]' fail2ban-client-status-jail --jail -legacy
expect_args '[-s][/host/var/run/fail2ban/fail2ban.sock][status][-legacy]' fail2ban-client-status-jail-socket --jail -legacy
expect_args '[--reportformat][json][--units][b][--nosuffix][-o][-lv_attr]' lvs-report-json --options -lv_attr

# --- every other slot rejects a value starting with '-' -------------------------------------------
expect_dash_reject() {
    expect_exit 5 --message "must not start with '-'" "$@"
}
expect_dash_reject smartctl-json-sat-probe --deviceName --version --powerMode never
expect_dash_reject smartctl-json-sat-probe --deviceName /dev/sda --powerMode --scan
expect_dash_reject smartctl-json-device-info --deviceName --version --deviceType auto --powerMode never
expect_dash_reject smartctl-json-device-info --deviceName --scan --deviceType auto --powerMode never
expect_dash_reject smartctl-json-device-info --deviceName --drivedb=/tmp/db --deviceType auto --powerMode never
expect_dash_reject smartctl-json-device-info --deviceName -a --deviceType auto --powerMode never
expect_dash_reject smartctl-json-device-info --deviceName - --deviceType auto --powerMode never
expect_dash_reject smartctl-json-device-info --deviceName /dev/sda --deviceType -x --powerMode never
expect_dash_reject smartctl-json-device-info --deviceName /dev/sda --deviceType auto --powerMode --scan
expect_dash_reject smartctl-json-device-info --deviceName --deviceType --deviceType auto --powerMode never
expect_dash_reject nvme-smart-log --device -h
expect_dash_reject nvme-smart-log --device --output-format=binary
expect_dash_reject igt-device-json --device -L --interval 1000
expect_dash_reject igt-device-json --device drm:/dev/dri/card0 --interval -1
expect_dash_reject igt-json --interval --help

# --- unchanged pre-existing rejections ------------------------------------------------------------
expect_exit 2 smartctl-json-device-info --deviceName '/dev/sda;id' --deviceType auto --powerMode never
expect_exit 2 fail2ban-client-status-jail --jail 'name@example'
expect_exit 2 powermetrics-thermal --sampleWindowMs -1
expect_exit 5 smartctl-json-device-info --deviceType auto --powerMode never
expect_exit 3 no-such-command
# powermetrics exists only on macOS, so on Linux this valid command reaches the executable search and fails it
expect_exit 4 --message "not available in PATH" powermetrics-thermal --sampleWindowMs 1000

# --- varnishstat instance: a name without '/', or an absolute path to a directory the caller cannot change ---
fixtures=$(mktemp -d)
created_dirs+=("${fixtures}")
chmod 0755 "${fixtures}"
ln -s /usr "${fixtures}/usr-link"
touch "${fixtures}/file"
expect_args '[-1][-t][off][-n][/usr]' varnishstat-stats --instanceName /usr
expect_args '[-1][-t][off][-n][/usr/share]' varnishstat-stats --instanceName /usr/share/../share
expect_args '[-1][-t][off][-n][/usr]' varnishstat-stats --instanceName "${fixtures}/usr-link"
expect_args '[-1][-t][off][-n][/usr/share]' varnishstat-stats --instanceName /usr/share/../share --instanceName ../x
expect_exit 2 --message "without '/' or an absolute path" varnishstat-stats --instanceName ../x --instanceName /usr
expect_exit 2 --message "without '/' or an absolute path" varnishstat-stats --instanceName ../../tmp/x
expect_exit 2 --message "without '/' or an absolute path" varnishstat-stats --instanceName sub/x
expect_exit 2 --message "must not be '.' or '..'" varnishstat-stats --instanceName ..
expect_exit 2 --message "must not be '.' or '..'" varnishstat-stats --instanceName .
expect_exit 2 --message "cannot be resolved" varnishstat-stats --instanceName "${fixtures}/missing"
# a non-root caller is rejected earlier, at the caller-owned fixtures directory
if [[ "${EUID}" -eq 0 ]]; then
    expect_exit 2 --message "is not a directory" varnishstat-stats --instanceName "${fixtures}/file"
else
    expect_exit 2 varnishstat-stats --instanceName "${fixtures}/file"
fi

# The ownership and write checks apply to the caller's real uid, so they need an unprivileged caller and a
# setuid-root ndsudo (real uid 65534, effective uid 0), as installed. Root only.
if [[ "${EUID}" -eq 0 ]] && command -v setpriv >/dev/null 2>&1; then
    # under /usr/local: a root-owned parent that uid 65534 cannot write, where setuid is not disabled
    root_fixtures=$(mktemp -d /usr/local/ndsudo-test.XXXXXX)
    created_dirs+=("${root_fixtures}")
    tmp_fixtures=$(mktemp -d /tmp/ndsudo-test.XXXXXX)
    created_dirs+=("${tmp_fixtures}")
    chmod 0755 "${root_fixtures}" "${tmp_fixtures}"
    # like the installed 4750 root:netdata, executable only by a group: here a gid that has no group entry,
    # which only the test caller gets, so no other local user can run this setuid copy
    test_gid=23456
    while getent group "${test_gid}" >/dev/null; do test_gid=$((test_gid + 1)); done
    cp -- "${ndsudo}" "${root_fixtures}/ndsudo"
    chown "root:${test_gid}" "${root_fixtures}/ndsudo"
    chmod 4750 "${root_fixtures}/ndsudo"
    mkdir -m 0755 "${root_fixtures}/trusted" "${root_fixtures}/owned" "${root_fixtures}/group" "${root_fixtures}/acl"
    mkdir -m 0777 "${root_fixtures}/writable"
    mkdir -m 0700 "${root_fixtures}/private"
    mkdir -m 0755 "${root_fixtures}/private/instance"
    chown 65534 "${root_fixtures}/owned"
    chgrp 12345 "${root_fixtures}/group" && chmod 0775 "${root_fixtures}/group"
    ln -s "${root_fixtures}/trusted" "${tmp_fixtures}/link"
    printf '#!/bin/sh\nexec setpriv --reuid=65534 --regid=%s --clear-groups %q "$@"\n' \
        "${test_gid}" "${root_fixtures}/ndsudo" > "${root_fixtures}/as-nobody"
    printf '#!/bin/sh\nexec setpriv --reuid=65534 --regid=%s --groups=12345 %q "$@"\n' \
        "${test_gid}" "${root_fixtures}/ndsudo" > "${root_fixtures}/as-nobody-in-group"
    chmod 0755 "${root_fixtures}/as-nobody" "${root_fixtures}/as-nobody-in-group"

    root_ndsudo="${ndsudo}"
    ndsudo="${root_fixtures}/as-nobody"
    expect_args "[-1][-t][off][-n][${root_fixtures}/trusted]" varnishstat-stats --instanceName "${root_fixtures}/trusted"
    expect_args "[-1][-t][off][-n][${root_fixtures}/trusted]" varnishstat-stats --instanceName "${tmp_fixtures}/link"
    expect_args '[-1][-t][off][-n][node1]' varnishstat-stats --instanceName node1
    # a nosuid mount, or a setuid copy that cannot become root, would make --test warn, and the checks above would prove nothing
    set +e
    output=$("${ndsudo}" --test varnishstat-stats --instanceName "${root_fixtures}/trusted" 2>&1)
    rc=$?
    set -e
    if [[ "${rc}" -ne 0 || "${output}" != *"Command to run"* || "${output}" == *WARNING* ]]; then
        fail "the setuid copy of ndsudo did not run with root privileges (exit ${rc}): ${output}"
    else
        ok
    fi
    expect_exit 2 --message "is owned by the calling user" varnishstat-stats --instanceName "${root_fixtures}/owned"
    expect_exit 2 --message "'${root_fixtures}/writable' is writable" varnishstat-stats --instanceName "${root_fixtures}/writable"
    expect_exit 2 --message "'/tmp' is writable" varnishstat-stats --instanceName "${tmp_fixtures}"
    # an argument longer than the error buffer still leaves room for the reason
    long_name="${tmp_fixtures}$(printf '/.%.0s' {1..600})"
    expect_exit 2 --message "'/tmp' is writable" varnishstat-stats --instanceName "${long_name}"
    # and so does a long directory: only its end is shown
    long_dir="${root_fixtures}"
    for _ in 1 2 3 4 5; do long_dir="${long_dir}/$(printf 'd%.0s' {1..250})"; done
    # umask 022: mkdir -p creates the intermediate directories with the umask, not with -m
    (umask 022 && mkdir -p "${long_dir}")
    mkdir -m 0777 "${long_dir}/writable"
    expect_exit 2 --message "/writable' is writable by the calling user" \
        varnishstat-stats --instanceName "${long_dir}/writable"
    expect_exit 2 --message "cannot be resolved: Permission denied" \
        varnishstat-stats --instanceName "${root_fixtures}/private/instance"
    expect_exit 2 --message "cannot be resolved: Permission denied" \
        varnishstat-stats --instanceName "${root_fixtures}/private/missing"
    if command -v setfacl >/dev/null 2>&1 && setfacl -m u:65534:rwx "${root_fixtures}/acl" 2>/dev/null; then
        expect_exit 2 --message "'${root_fixtures}/acl' is writable" varnishstat-stats --instanceName "${root_fixtures}/acl"
    fi
    expect_args "[-1][-t][off][-n][${root_fixtures}/group]" varnishstat-stats --instanceName "${root_fixtures}/group"
    # immutable (chattr +i): access(W_OK) fails with EPERM, even when the mode allows writing, and the caller
    # cannot clear the flag; append-only (chattr +a) still lets the caller create entries
    # (recorded before chattr, so that a signal in between still leaves it to the cleanup)
    flag_fixture() {
        command -v chattr >/dev/null 2>&1 || return 1
        mkdir -m "$2" "${root_fixtures}/$1" && flagged_dirs+=("${root_fixtures}/$1") && chattr "$3" "${root_fixtures}/$1"
    }
    if flag_fixture immutable 0755 +i 2>/dev/null && flag_fixture immutable-writable 0777 +i 2>/dev/null; then
        expect_args "[-1][-t][off][-n][${root_fixtures}/immutable]" \
            varnishstat-stats --instanceName "${root_fixtures}/immutable"
        expect_args "[-1][-t][off][-n][${root_fixtures}/immutable-writable]" \
            varnishstat-stats --instanceName "${root_fixtures}/immutable-writable"
    else
        echo "${YELLOW}[SKIP]${NC} immutable directory checks need chattr, CAP_LINUX_IMMUTABLE and a filesystem that supports +i" >&2
    fi
    if flag_fixture append-only 0777 +a 2>/dev/null; then
        expect_exit 2 --message "'${root_fixtures}/append-only' is writable" \
            varnishstat-stats --instanceName "${root_fixtures}/append-only"
    else
        echo "${YELLOW}[SKIP]${NC} append-only directory check needs chattr, CAP_LINUX_IMMUTABLE and a filesystem that supports +a" >&2
    fi
    ndsudo="${root_fixtures}/as-nobody-in-group"
    expect_exit 2 --message "'${root_fixtures}/group' is writable" varnishstat-stats --instanceName "${root_fixtures}/group"

    # A command starts in '/' with umask 0022, whatever the caller's are. This really runs a command, so it
    # needs a tool that this run stubbed: that stub is replaced with one that prints its own state.
    state_command=""
    for c in nvme-list storcli-controllers-info ssacli-controllers-info arcconf-ld-info megacli-disk-info; do
        state_stub=$(resolve_tool "$(command_tool "${c}")") || continue
        if [[ " ${created_stubs[*]-} " == *" ${state_stub} "* ]]; then
            state_command="${c}"
            break
        fi
    done
    if [[ -n "${state_command}" ]]; then
        # shellcheck disable=SC2016 # expanded when the stub runs
        printf '#!/bin/sh\necho "$(pwd) $(umask)"\n' > "${state_stub}"
        ndsudo="${root_fixtures}/as-nobody"
        for dir in / /usr "${tmp_fixtures}"; do
            for mask in 0000 0007 0077; do
                show cd "${dir}" '&&' umask "${mask}" '&&' "${state_command}"
                set +e
                output=$(cd "${dir}" && umask "${mask}" && "${ndsudo}" "${state_command}" 2>&1)
                rc=$?
                set -e
                if [[ "${rc}" -ne 0 || "${output}" != "/ 0022" ]]; then
                    fail "from ${dir} with umask ${mask}: expected '/ 0022' got '${output}' (exit ${rc})"
                else
                    ok
                fi
            done
        done
        printf '%s\n' "${stub_content}" > "${state_stub}"
    else
        echo "${YELLOW}[SKIP]${NC} working directory and umask checks need --install-stubs and a tool that is not installed" >&2
    fi
    ndsudo="${root_ndsudo}"
else
    echo "${YELLOW}[SKIP]${NC} caller ownership checks need root and setpriv" >&2
fi

# --- help documents the rule ----------------------------------------------------------------------
help=$("${ndsudo}" --help)
if [[ "${help}" == *"must not start with '-'"* && "${help}" == *"May start with '-': {{devname}}"* &&
      "${help}" == *"For varnishstat-stats, --instanceName"* ]]; then
    ok
else
    fail "--help does not document the leading '-' rule"
fi

if [[ "${failures}" -ne 0 ]]; then
    echo "${RED}${failures} failed${NC}, ${passed} passed" >&2
    exit 1
fi
echo "${GREEN}all ${passed} checks passed${NC}" >&2

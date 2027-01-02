#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Checks which recipients alarm-notify.sh sends to. A stub takes the place of curl.

set -euo pipefail

test_dir=$(mktemp -d "${TMPDIR:-/tmp}/netdata-alarm-notify-test.XXXXXX")
trap 'rm -rf "${test_dir}"' EXIT HUP INT TERM

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
notifications_dir="${script_dir}/../src/health/notifications"
# It needs no build: the variables below replace the paths that the build fills in.
notify="${notifications_dir}/alarm-notify.sh.in"

# shellcheck disable=SC2016
printf '#!/bin/sh\necho "$*" >> "${NETDATA_CACHE_DIR}/sent"\nprintf 200\n' > "${test_dir}/curl"
printf '#!/bin/sh\ncat > /dev/null\n' > "${test_dir}/systemd-cat-native"
chmod +x "${test_dir}/curl" "${test_dir}/systemd-cat-native"

export PATH="${test_dir}:${PATH}"
export NETDATA_USER_CONFIG_DIR="${test_dir}" NETDATA_STOCK_CONFIG_DIR="${notifications_dir}" NETDATA_CACHE_DIR="${test_dir}"

write_config() {
    printf '%s\n' "SEND_EMAIL=NO" "curl=curl" "custom_sender() { curl \"\${1}\"; }" "$@" > "${test_dir}/health_alarm_notify.conf"
}

# usage: check <name> <status> <expected recipients> <config line>...
# The alert goes to the role dba. All recipients start with "to-", or with "https://ntfy.test/to-".
check() {
    local name="${1}" status="${2}" expected="${3}" old_status=CLEAR sent
    shift 3
    write_config "$@"
    [ "${status}" = "CRITICAL" ] && old_status=WARNING
    : > "${test_dir}/sent"
    if ! bash "${notify}" dba host 1 1 1 1700000000 alert chart "${status}" "${old_status}" 1 0 src 0 0 "%" info 1 0 "" "" 0 0 "" "" \
        class "cmd=1=host" guid "" summary context component type > "${test_dir}/log" 2>&1; then
        printf '%s: alarm-notify.sh failed\n' "${name}" >&2
        cat "${test_dir}/log" >&2
        exit 1
    fi
    sent=$(grep -oE 'to-[^ "&]*' "${test_dir}/sent" | sort | paste -sd ' ' -) || true
    [ "${sent}" = "${expected}" ] || {
        printf '%s: sent to "%s", expected "%s"\n' "${name}" "${sent}" "${expected}" >&2
        exit 1
    }
}

n='https://ntfy.test'
check 'ntfy, default' WARNING 'to-a to-b' "DEFAULT_RECIPIENT_NTFY='${n}/to-a ${n}/to-b'"
check 'ntfy, comma in the URL' WARNING 'to-a?icon=1,2' "DEFAULT_RECIPIENT_NTFY='${n}/to-a?icon=1,2'"
check 'ntfy, role' WARNING 'to-dba' "DEFAULT_RECIPIENT_NTFY='${n}/to-a'" "role_recipients_ntfy[dba]='${n}/to-dba'"
check 'ntfy, critical only, warning' WARNING '' "DEFAULT_RECIPIENT_NTFY='${n}/to-a|critical'"
check 'ntfy, critical only, critical' CRITICAL 'to-a' "DEFAULT_RECIPIENT_NTFY='${n}/to-a|critical'"
check 'ntfy, role without default' WARNING 'to-dba' "role_recipients_ntfy[dba]='${n}/to-dba'"

for method in pd prowl custom; do
    check "${method}, role without default" WARNING 'to-dba' "role_recipients_${method}[dba]='to-dba'"
    check "${method}, other role without default" WARNING '' "role_recipients_${method}[webmaster]='to-web'"
done

# a method without recipients is not reported as configured
write_config "role_recipients_pd[dba]=''" "role_recipients_pd[webmaster]='disabled'"
methods=$(bash "${notify}" dump_methods) || {
    printf 'alarm-notify.sh dump_methods failed\n' >&2
    exit 1
}
if grep SEND_PD <<< "${methods}" >&2; then
    printf 'PagerDuty is reported as configured without recipients\n' >&2
    exit 1
fi

printf '%s\n' 'alarm-notify recipients tests: OK'

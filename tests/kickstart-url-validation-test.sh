#!/bin/sh
# SPDX-License-Identifier: GPL-3.0-or-later

# Checks kickstart.sh's is_valid_url() with the system grep. Run on Linux and
# macOS: BSD grep rejected a pattern GNU grep accepted (netdata/netdata#24045).

set -eu

test_dir=$(mktemp -d "${TMPDIR:-/tmp}/netdata-kickstart-url-test.XXXXXX")
trap 'rm -rf "${test_dir}"' EXIT HUP INT TERM

script_dir=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
kickstart_script="${script_dir}/../packaging/installer/kickstart.sh"
functions_script="${test_dir}/functions.sh"

sed -n '/^is_valid_url()/,/^}/p' "${kickstart_script}" > "${functions_script}"

grep -q '^is_valid_url()' "${functions_script}" || {
    printf '%s\n' 'is_valid_url() not found in kickstart.sh' >&2
    exit 1
}

# shellcheck disable=SC1090
. "${functions_script}"

claim_schemes='http|https'
proxy_schemes='http|https|socks|socks5'
failures=0
nl='
'

check() {
    expected="${1}"
    schemes="${2}"
    url="${3}"

    if is_valid_url "${url}" "${schemes}"; then
        result=accept
    else
        result=reject
    fi

    if [ "${result}" != "${expected}" ]; then
        printf 'FAIL: expected %s, got %s: [%s] (%s)\n' "${expected}" "${result}" "${url}" "${schemes}" >&2
        failures=$((failures + 1))
    fi
}

# Claim URLs that must be accepted.
check accept "${claim_schemes}" 'https://app.netdata.cloud'
check accept "${claim_schemes}" 'https://app.netdata.cloud/'
check accept "${claim_schemes}" 'http://cloud.example.com:8080'
check accept "${claim_schemes}" 'https://cloud.example.com:443/prefix/path'
check accept "${claim_schemes}" 'https://cloud.example.com/a-b_c.d~e/%20x'
check accept "${claim_schemes}" 'https://10.0.0.1:8443'
check accept "${claim_schemes}" 'https://[::1]:443/'
check accept "${claim_schemes}" 'https://user:pass@cloud.example.com'

# Proxy URLs that must be accepted.
check accept "${proxy_schemes}" 'http://proxy.example.com:3128'
check accept "${proxy_schemes}" 'socks5://proxy.example.com:1080'
check accept "${proxy_schemes}" 'http://user:p%40ss%24word@proxy.example.com:3128'
check accept "${proxy_schemes}" 'http://user@proxy.example.com:3128'
check accept "${proxy_schemes}" 'http://us.er-1:pa~ss_2=,!@proxy:3128'
check accept "${proxy_schemes}" 'socks5://user:pw@proxy.example.com:1080'

# Wrong scheme, malformed authority, or characters outside the allow list.
check reject "${claim_schemes}" 'ftp://app.netdata.cloud'
check reject "${claim_schemes}" 'socks5://app.netdata.cloud'
check reject "${claim_schemes}" 'app.netdata.cloud'
check reject "${claim_schemes}" 'https://'
check reject "${claim_schemes}" 'https://app netdata.cloud'
check reject "${claim_schemes}" 'https://app.netdata.cloud/a b'
check reject "${claim_schemes}" 'https://app.netdata.cloud:123456'
check reject "${claim_schemes}" 'https://app.netdata.cloud/%zz'
check reject "${claim_schemes}" 'https://app.netdata.cloud/$(id)'
check reject "${claim_schemes}" 'https://app.netdata.cloud/`id`'
check reject "${claim_schemes}" 'https://app.netdata.cloud/a;b'
check reject "${claim_schemes}" 'https://app.netdata.cloud/a&b'
check reject "${claim_schemes}" "https://app.netdata.cloud/a'b"
check reject "${claim_schemes}" 'https://app.netdata.cloud/a"b'
check reject "${claim_schemes}" 'https://app.netdata.cloud/a\b'
check reject "${claim_schemes}" 'https://app.netdata.cloud/a*b'
check reject "${claim_schemes}" 'https://app.netdata.cloud/a?b=1'
check reject "${claim_schemes}" 'https://$(id)@app.netdata.cloud'
check reject "${proxy_schemes}" 'http://user:pa$$word@proxy:3128'
check reject "${proxy_schemes}" 'http://user:pa`id`@proxy:3128'
check reject "${proxy_schemes}" 'http://user:pa;ss@proxy:3128'
check reject "${proxy_schemes}" 'http://user:pa+ss@proxy:3128'
check reject "${proxy_schemes}" 'http://user:p@ss@proxy:3128'
check reject "${proxy_schemes}" 'http://user:p%4@proxy:3128'
check reject "${claim_schemes}" ''
check reject "${claim_schemes}" "https://app.netdata.cloud/a$(printf '\t')b"
check reject "${claim_schemes}" "https://app.netdata.cloud$(printf '\r')"

# Embedded newlines must not let one valid line validate the whole value.
check reject "${claim_schemes}" "https://app.netdata.cloud${nl}[global]"
check reject "${claim_schemes}" "${nl}https://app.netdata.cloud"
check reject "${claim_schemes}" "https://app.netdata.cloud${nl}"

if [ "${failures}" -ne 0 ]; then
    printf 'kickstart URL validation tests: %d failure(s)\n' "${failures}" >&2
    exit 1
fi

printf '%s\n' 'kickstart URL validation tests: OK'

#!/bin/sh
# Build and test a native package inside a fresh FreeBSD 15.1 amd64 ZFS guest.
# FreeBSD sh supports local variables in shell functions.
# shellcheck disable=SC3043
set -eu
export LC_ALL=C
export PATH=/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin
umask 022

release=15.1-RELEASE
ports_sha256=34682425014d5c8176d802241f091ab9bb2c725ea581a690b5d22213dd9c69f1
input="$(pwd -P)/input"
work=/var/tmp/netdata-freebsd-build
log_dir="$work/logs"
conf="$work/etc"
hooks="$conf/poudriere.d/hooks"
repo="$work/poudriere/data/packages/freebsd151-quarterly"
results="$work/results"
smoke=netdata-smoke
smoke_root="$work/smoke"

die() {
    printf 'NETDATA_FREEBSD_ERROR %s\n' "$*" >&2
    exit 1
}

source_value() {
    local key="$1"
    awk -F= -v key="$key" '
        $1 == key {
            if (NF != 2 || ++count > 1)
                exit 1
            value = $2
        }
        END {
            if (count != 1 || value == "")
                exit 1
            print value
        }
    ' "$input/source.txt"
}

show_command() {
    # The guest receives only public inputs. Keep URL queries and credentials
    # out of the console even if a future command includes them.
    case "$*" in
        *://*@*|*://*'?'*|*--password*|*--token*|*Authorization:*|*PASSWORD=*|*TOKEN=*|*SECRET=*)
            printf '+ %s [arguments redacted]\n' "${1##*/}" >&2
            return 1
            ;;
        *) : ;;
    esac
    printf '+' >&2
    for argument do
        printf " '%s'" "$(printf '%s' "$argument" | sed "s/'/'\\\\''/g")" >&2
    done
    printf '\n' >&2
}

run() {
    local step started status redacted=no
    step=$1
    shift
    show_command "$@" || redacted=yes
    started=$(date +%s)
    status=0
    "$@" > "$log_dir/$step.log" 2>&1 || status=$?
    if [ "$status" -ne 0 ]; then
        if [ "$redacted" = no ]; then
            tail -n 40 "$log_dir/$step.log" >&2 || :
        fi
        printf '%s failed in %s with exit status %s\n' "$step" "$PWD" "$status" >&2
        exit "$status"
    fi
    printf '%s seconds=%s status=0\n' "$step" "$(( $(date +%s) - started ))" >> "$work/stages.txt"
}

cleanup() {
    local status=$?
    trap - EXIT
    set +e
    if [ "$status" -ne 0 ] && [ -f "$build_log" ]; then
        tail -n 40 "$build_log" >&2
    fi
    if [ -n "${smoke_started:-}" ]; then
        jail -r "$smoke" >&2
    fi
    if [ -n "${repo_mounted:-}" ]; then
        umount "$smoke_root/build-repo" >&2
    fi
    exit "$status"
}

check_sample() {
    local sample="$smoke_root/usr/local/$1"
    local installed="$smoke_root/usr/local/$2"
    if [ ! -s "$sample" ] || ! cmp -s "$sample" "$installed"; then
        die "Missing or mismatched installed sample for $installed."
    fi
}

check_helper() {
    local helper="/usr/local/libexec/netdata/plugins.d/$1"
    local mode permissions="$2"
    # Include the regular file type and special permission bits in st_mode.
    mode=$(printf '%o' "$((0100000 | permissions))")
    [ "$(jexec "$smoke" stat -f '%Su:%Sg:%Op' "$helper")" = "root:netdata:$mode" ] ||
        die "Unexpected owner or mode for $helper."
}

check_integrity() {
    local step="$1"
    # pkg 2.9.2 can list missing dependencies and still return success.
    run "$step" pkg-static -j "$smoke" check -qnds netdata
    if [ -s "$log_dir/$step.log" ]; then
        tail -n 20 "$log_dir/$step.log" >&2
        die "Netdata package integrity diagnostics during $step."
    fi
}

check_stopped() {
    local step="$1"
    local status=0
    jexec "$smoke" service netdata onestatus > "$log_dir/$step.log" 2>&1 || status=$?
    if [ "$status" -ne 1 ] || ! grep -Fq 'netdata is not running' "$log_dir/$step.log"; then
        die "Expected a stopped Netdata service during $step."
    fi
}

# The rc script launches daemon(8) before Netdata writes its PID file.
wait_for_agent() {
    local attempt=0
    show_command curl -fsS --noproxy '*' --max-time 3 "$api/api/v1/info"
    until curl -fsS --noproxy '*' --max-time 3 "$api/api/v1/info" > "$work/info.json" 2> "$log_dir/http.log" &&
        jq -e --arg version "$agent_version" '.version == $version' "$work/info.json" >/dev/null &&
        jexec "$smoke" timeout 3 /usr/local/sbin/netdatacli ping > "$log_dir/ready-cli.log" 2>&1 &&
        grep -Fxq pong "$log_dir/ready-cli.log"; do
        attempt=$((attempt + 1))
        if [ "$attempt" -eq 45 ]; then
            cat "$log_dir/http.log" >&2
            tail -n 40 "$smoke_root/var/log/netdata/daemon.log" >&2 || :
            die "The installed Agent did not return the expected live version and CLI response."
        fi
        sleep 2
    done
}

[ "$(id -u)" -eq 0 ] || die "Run this script as root inside the FreeBSD build guest."
os=$(freebsd-version -k)
case "$os:$(uname -m)" in
    "$release:amd64"|"$release"-p*:amd64) ;;
    *) die "Expected FreeBSD $release amd64. Found $os $(uname -m)." ;;
esac
pool=$(zpool list -H -o name)
case "$pool" in
    ''|*[!a-zA-Z0-9_.-]*) die "Expected one ZFS pool inside the build guest." ;;
    *) : ;;
esac
agent_version=$(source_value version) || die "Expected one release version in input/source.txt."
package_version=$(source_value package_version) || die "Expected one package version in input/source.txt."
printf '%s\n' "$agent_version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9]+-nightly)?$' ||
    die "Invalid release version."
case "$agent_version" in
    *-nightly)
        expected_version=${agent_version#v}
        expected_version=${expected_version%-nightly}
        expected_version=${expected_version%-*}.${expected_version##*-}
        ;;
    *) expected_version=${agent_version#v} ;;
esac
revision=$(source_value revision) || die "Missing package revision."
printf '%s\n' "$revision" | grep -Eq '^(0|[1-9][0-9]{0,5})$' || die "Invalid package revision."
if [ "$revision" != 0 ]; then
    expected_version="${expected_version}_$revision"
fi
[ "$package_version" = "$expected_version" ] || die "Invalid package version."
[ -c /dev/vtbd2 ] || die "The result disk is missing."
build_log="$work/poudriere/data/logs/bulk/freebsd151-quarterly/build/logs/netdata-$package_version.log"
guest_start=$(date +%s)
mkdir "$work"
mkdir -p "$log_dir" "$hooks" "$work/distfiles/netdata" "$work/ports" "$results"
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
{
    printf 'release=%s\npackage_version=%s\nports_sha256=%s\n' "$agent_version" "$package_version" "$ports_sha256"
    printf 'kernel=%s\nuserland=%s\n' "$os" "$(freebsd-version -u)"
} > "$results/qa.txt"
cat "$results/qa.txt" >&2

cd "$work"
overlay="$input/overlay/net-mgmt/netdata"
[ -f "$overlay/Makefile" ] && [ -f "$overlay/distinfo" ] || die "The complete Netdata overlay is required."
[ "$(sha256 -q "$input/ports.tar.gz")" = "$ports_sha256" ] || die "The Ports archive checksum does not match."
run unpack-ports tar -xf "$input/ports.tar.gz" --strip-components 1 -C "$work/ports"
# Move the stock port out of the tree before installing the replacement.
run move-stock-port mv "$work/ports/net-mgmt/netdata" "$work/stock-netdata-port"
run install-overlay cp -R "$overlay" "$work/ports/net-mgmt/netdata"

awk '/^SHA256 \(/ {
    name = $2
    sub(/^\(/, "", name)
    sub(/\)$/, "", name)
    print $4, name
}' "$overlay/distinfo" > "$work/distfile-manifest"
[ -s "$work/distfile-manifest" ] || die "No SHA256 entries in port distinfo."
while read -r digest file; do
    case "$file" in
        netdata/*) file=${file#netdata/} ;;
        *) die "Expected a netdata/ distfile entry in distinfo." ;;
    esac
    case "$file" in
        ''|*[!a-zA-Z0-9_.-]*|.|..) die "Unexpected distfile name in distinfo." ;;
        *) : ;;
    esac
    distfile="$input/distfiles/netdata/$file"
    [ -f "$distfile" ] && [ "$(sha256 -q "$distfile")" = "$digest" ] || die "Distfile checksum mismatch for $file."
    if ! ln "$distfile" "$work/distfiles/netdata/$file" 2>/dev/null; then
        cp "$distfile" "$work/distfiles/netdata/$file"
    fi
done < "$work/distfile-manifest"

mkdir "$work/pkg-repos"
cat > "$work/pkg-repos/quarterly.conf" <<'REPO'
FreeBSDQuarterly: {
    url: "pkg+https://pkg.FreeBSD.org/${ABI}/quarterly",
    mirror_type: "srv",
    signature_type: "fingerprints",
    fingerprints: "/usr/share/keys/pkg"
}
REPO
run pkg-bootstrap env ASSUME_ALWAYS_YES=yes "REPOS_DIR=$work/pkg-repos" /usr/sbin/pkg bootstrap -y
run install-guest-tools pkg-static -R "$work/pkg-repos" install -y -r FreeBSDQuarterly poudriere curl jq
run guest-tools pkg-static query '%n-%v %o' pkg poudriere curl jq
cat "$log_dir/guest-tools.log" >> "$results/qa.txt"

cat > "$conf/poudriere.conf" <<CONFIG
ZPOOL=$pool
ZROOTFS=/netdata-freebsd-build
BASEFS=$work/poudriere
FREEBSD_HOST=https://download.freebsd.org
DISTFILES_CACHE=$work/distfiles
RESOLV_CONF=/etc/resolv.conf
USE_TMPFS=no
RESTRICT_NETWORKING=yes
BUILD_AS_NON_ROOT=yes
ALLOW_MAKE_JOBS_PACKAGES="netdata"
PACKAGE_FETCH_URL='pkg+https://pkg.FreeBSD.org/\${ABI}'
PACKAGE_FETCH_BLACKLIST="netdata"
COMMIT_PACKAGES_ON_FAILURE=no
CONFIG

# Poudriere supplies the repository URL. Add a trust policy in the later
# pkg repository directory so the quarterly fetch verifies signed metadata.
cat > "$hooks/jail.sh" <<'HOOK'
set -eu
[ "$1" = start ] || exit 0
mkdir -p "$MASTERMNT/usr/local/etc/pkg/repos"
cat > "$MASTERMNT/usr/local/etc/pkg/repos/freebsd-signatures.conf" <<'REPO'
Poudriere: {
    signature_type: "fingerprints",
    fingerprints: "/usr/share/keys/pkg"
}
REPO
HOOK

cp "$input/check-dependencies.sh" "$hooks/build_queue.sh"
cp "$input/expected.txt" "$hooks/"

run create-build-jail poudriere -N -e "$conf" jail -c -j freebsd151 -v "$release" -a amd64 -m http
run build-jail-version poudriere -N -e "$conf" jail -l
cat "$log_dir/build-jail-version.log" >> "$results/qa.txt"
jail_version=$(awk '$1 == "freebsd151" { print $2 }' "$log_dir/build-jail-version.log")
[ "$jail_version" = 15.1-RELEASE-p8 ] || die "Review the changed build jail baseline: $jail_version."
run register-ports poudriere -N -e "$conf" ports -c -p quarterly -m null -M "$work/ports"

# Seed pkg from the signed repository. Poudriere needs this local bootstrap
# for its binary dependency checks.
mkdir "$work/bootstrap"
run fetch-bootstrap pkg-static -R "$work/pkg-repos" -o "PKG_CACHEDIR=$work/bootstrap" fetch -y -r FreeBSDQuarterly pkg
run bootstrap-version pkg-static -R "$work/pkg-repos" rquery -U -r FreeBSDQuarterly '%n-%v' pkg
bootstrap=$(cat "$log_dir/bootstrap-version.log")
[ -f "$work/bootstrap/$bootstrap.pkg" ] || die "Quarterly pkg archive is missing."
mkdir -p "$repo/.initial/All" "$repo/.initial/Latest" "$repo/.pkg-cache"
cp "$work/bootstrap/$bootstrap.pkg" "$repo/.initial/All/"
ln -s "../All/$bootstrap.pkg" "$repo/.initial/Latest/pkg.pkg"
ln -s .initial "$repo/.latest"

run build poudriere -N -e "$conf" bulk -B build -j freebsd151 -p quarterly -b quarterly -J 1:4 -t -C -v net-mgmt/netdata
package="$repo/All/netdata-$package_version.pkg"
[ -s "$package" ] && [ -s "$build_log" ] || die "Poudriere did not produce the expected Netdata package and build log."
run package-metadata pkg-static query -F "$package" '%n-%v %o %q'
metadata="netdata-$package_version net-mgmt/netdata FreeBSD:15:amd64"
[ "$(cat "$log_dir/package-metadata.log")" = "$metadata" ] || die "Unexpected native package metadata."
printf 'package=%s\n' "$metadata" >> "$results/qa.txt"

# Clone the untouched base of the build jail, with an empty package database.
run create-smoke-root zfs clone -o "mountpoint=$smoke_root" "$pool/netdata-freebsd-build/jails/freebsd151@clean" \
    "$pool/netdata-freebsd-build/smoke"
[ ! -e "$smoke_root/var/db/pkg/local.sqlite" ] || die "The runtime jail is not clean."
mkdir -p "$smoke_root/build-repo" "$smoke_root/etc/build-repos"
cat > "$smoke_root/etc/build-repos/build.conf" <<'REPO'
NetdataBuild: {
    url: "file:///build-repo"
}
REPO
run mount-test-repo mount -t nullfs -o ro "$repo" "$smoke_root/build-repo"
repo_mounted=yes
run start-smoke-jail jail -c name="$smoke" path="$smoke_root" host.hostname=netdata-build \
    ip4.addr=127.0.0.1 ip6=disable mount.devfs persist
smoke_started=yes
# The mounted repository is the only source for the transaction.
run install-runtime pkg-static -j "$smoke" -R /etc/build-repos install -y -r NetdataBuild pkg "netdata-$package_version"
run runtime-ldconfig jexec "$smoke" service ldconfig start
run installed-packages pkg-static -j "$smoke" query -a '%n'
if grep -Eq '^(cmake.*|go[0-9]*|ninja|gmake|poudriere|python[0-9]*|py[0-9]+-.*)$' "$log_dir/installed-packages.log"; then
    die "Unexpected build tools or Python in the runtime jail."
fi
run runtime-metadata pkg-static -j "$smoke" query '%n-%v %o %q' netdata
[ "$(cat "$log_dir/runtime-metadata.log")" = "$metadata" ] || die "Unexpected installed package metadata."
check_integrity check-installed
run check-metadata pkg-static -j "$smoke" check -m netdata

check_sample etc/netdata/netdata.conf.sample etc/netdata/netdata.conf
check_sample etc/netdata/netdata.newsyslog.conf.sample etc/newsyslog.conf.d/netdata.conf
check_sample etc/rc.d/netdata_required.sample etc/rc.d/netdata_required
check_sample lib/netdata/conf.d/go.d/snmp.conf.sample lib/netdata/conf.d/go.d/snmp.conf
check_sample lib/netdata/conf.d/health.d/cpu.conf.sample lib/netdata/conf.d/health.d/cpu.conf
check_helper apps.plugin 04750
check_helper ndsudo 04750
check_helper go.d.plugin 0750
check_helper scripts.d.plugin 0750
[ ! -e "$smoke_root/usr/local/libexec/netdata/plugins.d/python.d.plugin" ] || die "Unexpected python.d plugin."
printf '%s\n' 'installed_samples=pass' 'helper_permissions=pass' 'python_d=absent' >> "$results/qa.txt"

run agent-version jexec "$smoke" /usr/local/sbin/netdata -v
run go-version jexec "$smoke" /usr/local/libexec/netdata/plugins.d/go.d.plugin -v
run scripts-version jexec "$smoke" /usr/local/libexec/netdata/plugins.d/scripts.d.plugin -v
grep -Fxq "netdata $agent_version" "$log_dir/agent-version.log" || die "Unexpected version from Netdata."
grep -Fxq "go.d.plugin, version: $agent_version" "$log_dir/go-version.log" || die "Unexpected version from go.d.plugin."
grep -Fxq "scripts.d.plugin, version: $agent_version" "$log_dir/scripts-version.log" ||
    die "Unexpected version from scripts.d.plugin."

check_stopped fresh-install
if jexec "$smoke" service netdata enabled; then
    die "The package enabled Netdata on a fresh install."
fi
run start-agent jexec "$smoke" service netdata onestart
api=http://127.0.0.1:19999
wait_for_agent
printf 'live_version=%s\n' "$agent_version" >> "$results/qa.txt"
run service-status jexec "$smoke" service netdata onestatus
run cli-ping jexec "$smoke" /usr/local/sbin/netdatacli ping
grep -Fxq pong "$log_dir/cli-ping.log" || die "The Agent CLI did not return pong."
run dashboard curl -fsSL --noproxy '*' --max-time 10 -o /dev/null -w '%{http_code}\n' "$api/"
[ "$(cat "$log_dir/dashboard.log")" = 200 ] || die "The dashboard did not return HTTP 200."
sleep 4
for chart in system.cpu system.ram system.uptime; do
    run "data-$chart" curl -fsS --noproxy '*' --max-time 10 -o "$work/chart.json" \
        "$api/api/v1/data?chart=$chart&after=-15&points=10"
    jq -er --arg chart "$chart" '
        [.data[] | select(any(.[1:][]; type == "number"))] | length |
        select(. > 0) | "\($chart) numeric_rows=\(.)"
    ' "$work/chart.json" >> "$results/qa.txt" || die "No numeric samples for $chart."
done
# Replacing the same archive exercises pkg's upgrade path even for the first
# build of a release. Require a new process, even when the version is unchanged.
helper=/usr/local/libexec/netdata/pkg-upgrade
# Older pkg versions call per-package triggers even on opt-out.
run triggers-disabled jexec "$smoke" env PKG_TRIGGERS_ENABLE=no "$helper"
run rc-opt-in jexec "$smoke" env HANDLE_RC_SCRIPTS=yes "$helper"
run unchanged-status jexec "$smoke" service netdata onestatus
cmp -s "$log_dir/service-status.log" "$log_dir/unchanged-status.log" ||
    die "The helper restarted Netdata despite the administrator's pkg settings."
run replace-running pkg-static -j "$smoke" -R /etc/build-repos install -Ufy -r NetdataBuild "/build-repo/All/netdata-$package_version.pkg"
run restarted-status jexec "$smoke" service netdata onestatus
if cmp -s "$log_dir/service-status.log" "$log_dir/restarted-status.log" ||
    jexec "$smoke" service netdata enabled; then
    die "Replacement must restart a manually started Agent and leave it disabled at boot."
fi
run restarted-version jexec "$smoke" /usr/local/sbin/netdatacli version
grep -Fxq "netdata $agent_version" "$log_dir/restarted-version.log" || die "Unexpected version after replacement."
run restarted-api curl -fsS --noproxy '*' --retry 5 --retry-connrefused --max-time 5 "$api/api/v1/info"
jq -e --arg version "$agent_version" '.version == $version' "$log_dir/restarted-api.log" >/dev/null ||
    die "The restarted Agent did not serve the expected API version."
run stop-agent jexec "$smoke" service netdata onestop
mkdir -p "$smoke_root/etc/rc.conf.d"
echo 'exit 1' > "$smoke_root/etc/rc.conf.d/netdata"
if jexec "$smoke" "$helper" > "$log_dir/broken-rc.log" 2>&1 ||
    ! grep -Fq 'Cannot determine Netdata service state' "$log_dir/broken-rc.log"; then
    die "The helper did not distinguish an rc failure from a stopped service."
fi
echo 'netdata_enable="YES"' > "$smoke_root/etc/rc.conf.d/netdata"
run replace-stopped pkg-static -j "$smoke" -R /etc/build-repos install -Ufy -r NetdataBuild "/build-repo/All/netdata-$package_version.pkg"
run still-enabled jexec "$smoke" service netdata enabled
check_stopped stopped-upgrade
check_integrity check-replaced
printf '%s\n' 'service_upgrade=pass' 'integrity=pass' >> "$results/qa.txt"

run start-before-removal jexec "$smoke" service netdata start
wait_for_agent
run before-removal-status jexec "$smoke" service netdata onestatus
run direct-removal pkg-static -j "$smoke" -R /etc/build-repos delete -y netdata
run after-removal pkg-static -j "$smoke" query -a '%n'
if grep -Fxq netdata "$log_dir/after-removal.log"; then
    die "Netdata is still installed after deletion."
fi
run remaining-processes jexec "$smoke" ps -ax -o comm=
if grep -Eq '^(netdata|go\.d\.plugin|scripts\.d\.plugin|apps\.plugin)$' "$log_dir/remaining-processes.log"; then
    die "Netdata processes survived package deletion."
fi
printf 'service_removal=pass\n' >> "$results/qa.txt"
run remove-smoke-jail jail -r "$smoke"
unset smoke_started
run unmount-test-repo umount "$smoke_root/build-repo"
unset repo_mounted

# LC_ALL=C sorts the glob by archive name. The package under test has its
# own digest and the remaining archives describe the build dependencies.
for archive in "$repo"/All/*.pkg; do
    [ "$archive" != "$package" ] || continue
    digest=$(sha256 -q "$archive")
    printf '%s %s\n' "${archive##*/}" "$digest"
done > "$results/packages.txt"
cmp -s "$results/packages.txt" "$hooks/selected.txt" || die "Dependency set changed after the build queue check."
cmp -s "$results/packages.txt" "$input/expected.txt" || die "Dependency set differs from quarterly.lock."
printf 'dependency_lock=pass\n' >> "$results/qa.txt"
run stage-package cp "$package" "$results/netdata.pkg"
sha256 -q "$results/netdata.pkg" > "$results/SHA256"
cat "$work/stages.txt" >> "$results/qa.txt"
printf 'total seconds=%s\nqa=pass\n' "$(( $(date +%s) - guest_start ))" >> "$results/qa.txt"
cat "$results/qa.txt" >&2
run export tar --format=ustar -b 20 -cf /dev/vtbd2 -C "$results" netdata.pkg SHA256 packages.txt qa.txt

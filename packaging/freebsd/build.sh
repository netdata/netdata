#!/usr/bin/env bash
# Run from the checkout on a fresh Ubuntu amd64 runner. Only public inputs enter the VM.
set -Eeuo pipefail
build_failed() {
    printf 'FreeBSD build failed in %s at line %s (status %s)\n' "$PWD" "$2" "$1" >&2
    exit "$1"
}
trap 'build_failed "$?" "$LINENO"' ERR
export LC_ALL=C
export GOENV=off GOWORK=off GOTOOLCHAIN=local GOFLAGS=
export GOPROXY=https://proxy.golang.org GOSUMDB=sum.golang.org
export GOPRIVATE='' GONOPROXY=none GONOSUMDB=none GOINSECURE=''

builder=packaging/freebsd
tmp=$(mktemp -d "$RUNNER_TEMP/netdata-freebsd.XXXXXX")
image=FreeBSD-15.1-RELEASE-amd64-BASIC-CLOUDINIT-zfs.qcow2
release=https://download.freebsd.org/releases/VM-IMAGES/15.1-RELEASE/amd64/Latest
ports=55f1a4e580a762f9c68eaa6fd6ad8dccf708e9a5
ports_sha=34682425014d5c8176d802241f091ab9bb2c725ea581a690b5d22213dd9c69f1
image_sha=4159e137d4a78f46b62d3523edd9a4dc79fd0cdcf17e34e531342f52333f4131
dashboard=agent_20260115.tar.gz
distfiles="$PWD/input/distfiles/netdata"
port="$PWD/input/overlay/net-mgmt/netdata"

fetch() {
    local url=$1 file=$2 digest=$3
    printf 'Fetching %s\n' "$url" >&2
    curl -q --proto '=https' --proto-redir '=https' --fail --location --silent --show-error \
        --retry 3 --connect-timeout 30 --max-time 360 -o "$file" "$url"
    printf '%s  %s\n' "$digest" "$file" | sha256sum --check --strict
}

test "$(uname -sm)" = 'Linux x86_64'
test -w /dev/kvm
test "$(go env GOVERSION)" = go1.27.5
test ! -e artifacts
mkdir input
mkdir -p "$distfiles" "$(dirname "$port")"
printf 'Verifying the signed source manifest and release identity\n' >&2
python3 "$builder/release.py" --work "$tmp" --version "$VERSION" --source "$SOURCE_SHA" \
    --revision "${REVISION:-0}" --expected-digest "${BUILD_SHA256:-}"
cat input/source.txt
root=$(sed -n 's/^source_root=//p' input/source.txt)
pkg_version=$(sed -n 's/^package_version=//p' input/source.txt)
vendor="netdata-go-vendor-${pkg_version%_*}.tar.gz"
src="$tmp/source/$root"

printf 'Preparing the FreeBSD overlay and checking patches\n' >&2
sqlite_pin=$(python3 "$builder/port.py" "$src" "$VERSION" "$pkg_version")
read -r sqlite_year sqlite sqlite_sha <<< "$sqlite_pin"
cp "$builder/check-dependencies.sh" input/
profile=common
if [[ -f "$port/files/patch-packaging_cmake_Modules_NetdataDlib.cmake" ]]; then profile=dlib; fi
awk -v profile="$profile" '$1 == "common" || $1 == profile { print $2, $3 }' \
    "$builder/quarterly.lock" > input/expected.txt
test -s input/expected.txt
for patch_file in "$port"/files/patch-*; do
    patch --directory="$src" --strip=0 --fuzz=0 --batch --forward --dry-run < "$patch_file"
done

fetch "https://www.sqlite.org/$sqlite_year/$sqlite" "$distfiles/$sqlite" "$sqlite_sha"
fetch "https://dl.nkeor.me/freebsd/netdata/$dashboard" "$distfiles/$dashboard" \
    1465fc8a0d28ab841a90d838c8720c162eb912fccbea2f2daab93af5a2538c58

# The ports build runs without network access. Vendor the two independent Go modules.
paths=()
for module in src/go src/web/mcp/bridges/stdio-golang; do
    printf 'Running go mod vendor and go mod verify in %s\n' "$module" >&2
    (
        cd "$src/$module"
        cp go.mod go.sum "$tmp/"
        go mod vendor
        go mod verify
        cmp go.mod "$tmp/go.mod"
        cmp go.sum "$tmp/go.sum"
        test -s vendor/modules.txt
    )
    paths+=("$root/$module/vendor")
done
tar --sort=name --format=gnu --mtime='@0' --owner=0 --group=0 --numeric-owner \
    -C "$tmp/source" -cf - "${paths[@]}" | gzip -n > "$distfiles/$vendor"

{
    printf 'TIMESTAMP = %s\n' "$(stat -c %Y "$src/packaging/version")"
    for file in "netdata-$VERSION.tar.gz" "$sqlite" "$dashboard" "$vendor"; do
        digest=$(sha256sum "$distfiles/$file")
        printf 'SHA256 (netdata/%s) = %s\n' "$file" "${digest%% *}"
        printf 'SIZE (netdata/%s) = %s\n' "$file" "$(stat -c %s "$distfiles/$file")"
    done
} > "$port/distinfo"

fetch "https://codeload.github.com/freebsd/freebsd-ports/tar.gz/$ports" input/ports.tar.gz "$ports_sha"
fetch "$release/$image.xz" "$tmp/$image.xz" "$image_sha"
{
    printf 'recipe=%s\ngo=%s\nports=%s\nports_sha256=%s\n' "$(git rev-parse HEAD)" "$(go env GOVERSION)" "$ports" "$ports_sha"
    printf 'image=%s\nimage_sha256=%s\n' "$image.xz" "$image_sha"
    printf 'dependency_profile=%s\n' "$profile"
} >> input/source.txt

printf 'Creating the VM boot, read-only input and empty result disks\n' >&2
xz -d "$tmp/$image.xz"
qemu-img resize "$tmp/$image" 24G
mkdir "$tmp/seed"
cp "$builder/user-data" "$tmp/seed/"
printf 'instance-id: freebsd-build\nlocal-hostname: freebsd-build\n' > "$tmp/seed/meta-data"
genisoimage -quiet -rock -joliet -V cidata -o "$tmp/seed.iso" "$tmp/seed"
tar -cf "$tmp/input.tar" input "$builder/guest.sh" "$builder/user-data"
truncate -s 512M "$tmp/output.tar"
vm=(qemu-system-x86_64 -accel kvm -cpu host -smp 4 -m 10240
    -display none -serial stdio -monitor none
    -drive "if=virtio,file=$tmp/$image,format=qcow2,discard=unmap"
    -drive "if=virtio,file=$tmp/input.tar,format=raw,readonly=on"
    -drive "if=virtio,file=$tmp/output.tar,format=raw"
    -cdrom "$tmp/seed.iso" -nic 'user,model=virtio-net-pci' -device virtio-rng-pci)
printf '%q ' "${vm[@]}" >&2
printf '\n' >&2
start=$SECONDS
timeout -k 30s 65m "${vm[@]}" > "$tmp/console.log" 2>&1 &
vm_pid=$!
while kill -0 "$vm_pid" 2>/dev/null; do
    printf 'Guest elapsed %ss, available disk %s KiB\n' "$((SECONDS - start))" "$(df -Pk . | awk 'NR == 2 { print $4 }')"
    if grep -aq NETDATA_FREEBSD_START "$tmp/console.log"; then
        grep -aE '^\+ |^NETDATA_FREEBSD_' "$tmp/console.log" | tail -1 | cut -c1-160 || :
    elif (( SECONDS - start > 420 )) && [[ $(ps -p "$vm_pid" -o comm=) == timeout ]]; then
        echo 'No first-boot signal in seven minutes.' >&2
        kill -TERM "$vm_pid"
        break
    fi
    sleep 15
done
status=0
wait "$vm_pid" || status=$?
tr -d '\r' < "$tmp/console.log" > "$tmp/serial"
if (( status != 0 )) || ! grep -qx 'NETDATA_FREEBSD_EXIT=0' "$tmp/serial"; then
    # Keep boot diagnostics, generated keys and workflow commands out of Actions logs.
    grep -aE '^\+ |^NETDATA_FREEBSD_|failed in |^qemu-system|^===>|^Stop in |^Error|^CMake Error|^pkg(-static)?:|^ld:|^make:|^Error:|^Unexpected |^Missing |^No numeric' \
        "$tmp/serial" | tail -80 | cut -c1-240 >&2 || :
    if (( status == 0 )); then status=1; fi
    printf 'FreeBSD guest failed in %s (status %s)\n' "$PWD" "$status" >&2
    exit "$status"
fi

printf 'Verifying the tested package and exporting the build evidence\n' >&2
python3 "$builder/export.py" "$pkg_version" "$VERSION" < "$tmp/output.tar"
cp input/source.txt "$port/distinfo" "$tmp/Manifest" "$tmp/Manifest.sig" artifacts/
cat artifacts/qa.txt
(cd artifacts && sha256sum --check --strict SHA256)
printf 'Recording the package, release attempts and QA evidence\n' >&2
python3 "$builder/candidate.py"

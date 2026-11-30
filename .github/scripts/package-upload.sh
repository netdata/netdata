#!/usr/bin/env bash
# Submit a directory of packages, or a publisher-selected list of files.
set -euo pipefail

host=$1
distro=$2
arch=$3
format=$4
repo=$5
shift 5

case "$format" in
    deb) destination=$distro ;;
    rpm) destination=$distro/$arch ;;
    *) printf >&2 'Unrecognized package format %s\n' "$format"; exit 1 ;;
esac

options=(-vrptOL)
case "${1:-}" in
    --new-files|--files)
        if [[ $1 == --new-files ]]; then options+=(--ignore-existing); fi
        shift
        files=("$@")
        ;;
    *)
        source_dir=${1:-./artifacts}
        shopt -s globstar nullglob dotglob
        files=("$source_dir"/**/*."$format")
        ;;
esac

if (( ${#files[@]} == 0 )); then
    printf >&2 'No %s files for %s in %s\n' "$format" "$destination" "$PWD"
    exit 1
fi

temp=$(mktemp -d)
trap 'rm -rf -- "$temp"' EXIT
# rsync -p propagates the source root mode. Keep the private temp directory out of the transfer.
staging=$temp/packages
mkdir -p "$staging/$destination"
for file in "${files[@]}"; do
    [[ $file = /* ]] || file=$PWD/$file
    if [[ ! -f $file || $file != *."$format" ]]; then
        printf >&2 'Invalid %s package %s\n' "$format" "$file"
        exit 1
    fi
    ln -s "$file" "$staging/$destination/${file##*/}"
done

# -L sends the contents of the selected files without copying large release artifacts locally.
cmd=(rsync "${options[@]}" "$staging/" "netdatabot@$host:/home/netdatabot/incoming/$repo/")
printf >&2 '%q ' "${cmd[@]}"
printf >&2 '\n'
if "${cmd[@]}"; then
    exit 0
else
    status=$?
    printf >&2 'Package upload from %s to %s (%s/%s) failed with status %s\n' "$PWD" "$host" "$repo" "$destination" "$status"
    exit "$status"
fi

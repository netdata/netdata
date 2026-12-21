#!/bin/sh
# Poudriere build_queue hook. Inspect the selected archives before the first build.
set -eu
[ "$1" = start ] || exit 0
export LC_ALL=C
queue=$(cat "$LOG/.poudriere.ports.tobuild")
if [ "$queue" != net-mgmt/netdata ]; then
    printf 'NETDATA_FREEBSD_ERROR unexpected source queue: %s\n' "$queue" >&2
    exit 1
fi

hooks="$POUDRIERED/hooks"
for archive in "$PACKAGES"/All/*.pkg; do
    digest=$(sha256 -q "$archive")
    printf '%s %s\n' "${archive##*/}" "$digest"
done > "$hooks/selected.txt"
if ! cmp -s "$hooks/expected.txt" "$hooks/selected.txt"; then
    printf 'NETDATA_FREEBSD_ERROR quarterly package set differs from quarterly.lock\n' >&2
    diff -u "$hooks/expected.txt" "$hooks/selected.txt" | sed -n '/^[-+][[:alnum:]]/s/^/NETDATA_FREEBSD_DEP /p' >&2
    exit 1
fi

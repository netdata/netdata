#!/bin/sh
# Run on the package host under the upload account. Arguments follow the receipt directory in SHA-256/filename pairs.
set -eu
umask 077

directory=$1
shift
[ "$#" -gt 0 ] && [ "$(( $# % 2 ))" -eq 0 ] || exit 2
mkdir -p -- "$directory"
temp=
trap 'rm -f -- "$temp"' EXIT

while [ "$#" -gt 0 ]; do
    digest=$1
    filename=$2
    shift 2
    [ "${#digest}" -eq 64 ] || exit 2
    case "$digest" in *[!0-9a-f]*) exit 2 ;; esac
    case "$filename" in
        */*|'') exit 2 ;;
    esac
    receipt=$directory/$filename.sha256
    temp=$(mktemp "$directory/.receipt.XXXXXXXX")
    printf '%s\n' "$digest" > "$temp"
    # link(2) makes a fully written receipt visible exactly once, even to concurrent submitters.
    if ln -T -- "$temp" "$receipt" 2>/dev/null; then
        printf >&2 'Reserved %s at SHA-256 %s\n' "$filename" "$digest"
    elif ! cmp -s -- "$temp" "$receipt"; then
        printf >&2 'Cannot reserve %s at SHA-256 %s. Check %s and retry the original tested artifacts.\n' "$filename" "$digest" "$receipt"
        if [ -f "$receipt" ]; then
            printf >&2 'Previously reserved SHA-256: '
            cat -- "$receipt" >&2
        fi
        exit 1
    fi
    rm -f -- "$temp"
done

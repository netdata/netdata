#!/bin/sh
# Run on the package host as the upload account: DIRECTORY [--verify] SHA256 FILENAME ...
set -eu
umask 077

directory=$1
shift
verify_only=false
if [ "${1:-}" = --verify ]; then
    verify_only=true
    shift
fi
[ "$#" -gt 0 ] && [ "$(( $# % 2 ))" -eq 0 ] || exit 2
if [ "$verify_only" = false ]; then
    mkdir -p -- "$directory"
    temp=
    trap '[ -z "$temp" ] || rm -f -- "$temp"' EXIT
fi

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
    if [ "$verify_only" = true ]; then
        if printf '%s\n' "$digest" | cmp -s -- - "$receipt"; then
            continue
        fi
        printf >&2 'Missing or conflicting local receipt for %s at SHA-256 %s. Retry when the authority is available.\n' "$filename" "$digest"
        exit 1
    fi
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

#!/usr/bin/env bash
# SPDX-License-Identifier: GPL-3.0-or-later
#
# Runs the DB-backed tests of the go.d postgres collector against throwaway Docker containers: each PostgreSQL major
# version from the official image, beside a Percona Server for PostgreSQL 17 with pg_stat_monitor, once per
# pg_stat_statements.max setting. See README.md in this directory.

set -euo pipefail

usage() {
	cat <<'EOF'
Usage: run.sh [-m MAX]... [-r REGEX] [-o DIR] [-R] [VERSION]...

Runs the DB-backed postgres collector tests against throwaway Docker containers.

  VERSION   PostgreSQL major versions to test (default: 12 13 14 15 16 17 18 19)
  -m MAX    pg_stat_statements.max of every server; repeat for several passes (default: 500 and 5000)
  -r REGEX  run only the tests that match REGEX (go test -run)
  -o DIR    directory for the test binary and logs (default: a new temporary directory)
  -R        build the tests with the race detector
  -h        show this help
EOF
}

readonly PGSM_IMAGE="percona/percona-distribution-postgresql:17"
readonly TEST_TIMEOUT="15m"
readonly READY_TIMEOUT=90

# Command displays go to the original stderr, also while a command's own output goes to a log.
exec 3>&2

secret=""
containers=()

# run shows a command with the password redacted, runs it, and on failure reports the command, the working directory
# and its exit status, which it returns.
run() {
	local shown rc=0
	shown="$(printf '%q ' "$@")"
	shown="${shown% }"
	if [ -n "$secret" ]; then
		shown="${shown//"$secret"/[REDACTED]}"
	fi
	printf '%s > %s\n' "$PWD" "$shown" >&3
	"$@" || rc=$?
	if [ "$rc" -ne 0 ]; then
		printf 'FAILED (exit %d) in %s: %s\n' "$rc" "$PWD" "$shown" >&3
	fi
	return "$rc"
}

log() {
	printf '%s %s\n' "$(date +%H:%M:%S)" "$*" >&3
}

cleanup() {
	local rc=$? name
	set +e
	for name in "${containers[@]+"${containers[@]}"}"; do
		run docker rm -f -v "$name" >/dev/null 2>&1
	done
	if [ -n "${out:-}" ]; then
		log "logs: $out"
	fi
	exit "$rc"
}

maxes=()
regex=""
out=""
race=()
while getopts ":m:r:o:Rh" opt; do
	case "$opt" in
	m) maxes+=("$OPTARG") ;;
	r) regex="$OPTARG" ;;
	o) out="$OPTARG" ;;
	R) race=(-race) ;;
	h)
		usage
		exit 0
		;;
	:)
		printf 'option -%s needs a value\n' "$OPTARG" >&2
		usage >&2
		exit 2
		;;
	*)
		printf 'unknown option -%s\n' "$OPTARG" >&2
		usage >&2
		exit 2
		;;
	esac
done
shift $((OPTIND - 1))
versions=("$@")
[ "${#versions[@]}" -gt 0 ] || versions=(12 13 14 15 16 17 18 19)
[ "${#maxes[@]}" -gt 0 ] || maxes=(500 5000)
for v in "${versions[@]}" "${maxes[@]}"; do
	case "$v" in
	'' | *[!0-9]*)
		printf 'not a number: %s\n' "$v" >&2
		exit 2
		;;
	esac
done

pkg_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
module_dir="$(cd "$pkg_dir/../../../.." && pwd)" # src/go, the Go module root

images=("$PGSM_IMAGE")
for v in "${versions[@]}"; do
	images+=("postgres:$v")
done
missing=()
for image in "${images[@]}"; do
	docker image inspect "$image" >/dev/null 2>&1 || missing+=("$image")
done
if [ "${#missing[@]}" -gt 0 ]; then
	printf 'missing Docker images (this script does not pull them):\n' >&2
	printf '  docker pull %s\n' "${missing[@]}" >&2
	exit 2
fi

if [ -z "$out" ]; then
	out="$(mktemp -d "${TMPDIR:-/tmp}/netdata-postgres-dbtest.XXXXXX")"
fi
mkdir -p "$out"
out="$(cd "$out" && pwd)"
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

bin="$out/postgres.test"
(cd "$module_dir" && run go test -c "${race[@]+"${race[@]}"}" -o "$bin" ./plugin/go.d/collector/postgres)

# One throwaway password for every server of this run. Docker reads POSTGRES_PASSWORD from this environment.
secret="$(od -An -tx1 -N16 /dev/urandom | tr -d ' \n')"
export POSTGRES_PASSWORD="$secret"
prefix="netdata-pg-dbtest-$$"

# start_server NAME INITDB_ARGS IMAGE ARGS... starts a container and waits until its final server accepts TCP
# connections. The images' init server listens only on the Unix socket, so a TCP answer means initialization finished.
start_server() {
	local name="$1" initdb="$2" image="$3" i
	shift 3
	containers+=("$name")
	run docker run -d --pull never --name "$name" -p 127.0.0.1::5432 -e POSTGRES_PASSWORD \
		-e POSTGRES_INITDB_ARGS="$initdb" "$image" "$@" >/dev/null || return
	for ((i = 0; i < READY_TIMEOUT; i++)); do
		if docker exec "$name" pg_isready -q -U postgres -h 127.0.0.1 2>/dev/null; then
			return 0
		fi
		sleep 1
	done
	log "$name did not accept connections in ${READY_TIMEOUT}s; last log lines:"
	docker logs --tail 20 "$name" >&3 2>&1 || true
	return 1
}

# stop_server NAME removes a container this run started, with the data volume its image declares; a name already
# removed is skipped. A container that could not be removed stays listed, so the EXIT cleanup tries again.
stop_server() {
	local kept=() name found=""
	for name in "${containers[@]+"${containers[@]}"}"; do
		if [ "$name" = "$1" ]; then
			found=1
		else
			kept+=("$name")
		fi
	done
	[ -n "$found" ] || return 0
	run docker rm -f -v "$1" >/dev/null || return
	containers=("${kept[@]+"${kept[@]}"}")
}

# host_port NAME prints the host port Docker published for the container's 5432.
host_port() {
	local address
	address="$(docker port "$1" 5432/tcp | head -n 1)" || return
	printf '%s\n' "${address##*:}"
}

# psql_in NAME runs the SQL read from stdin as the superuser over the container's Unix socket.
psql_in() {
	run docker exec -i "$1" psql -X -q -v ON_ERROR_STOP=1 -U postgres -d postgres
}

# run_tests VERSION MAX PGSM_PORT runs the test binary against a new server of VERSION; the status is the binary's,
# or 1 when the tests passed but the server could not be removed.
run_tests() {
	local version="$1" max="$2" pgsm_port="$3" name port rc=0
	local logfile="$out/pg$version-max$max.log"
	name="$prefix-pg$version"
	log "postgres:$version, pg_stat_statements.max=$max"
	start_server "$name" "" "postgres:$version" \
		-c shared_preload_libraries=pg_stat_statements -c "pg_stat_statements.max=$max" || return
	port="$(host_port "$name")" || return
	# The passfile test logs in with the superuser password over TCP to the metrics and shop databases.
	psql_in "$name" <<'SQL' || return
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
CREATE DATABASE metrics;
CREATE DATABASE shop;
SQL
	psql_in "$prefix-pgsm" <<'SQL' >/dev/null || return
SELECT pg_stat_monitor_reset();
SELECT pg_stat_statements_reset();
SQL
	(
		cd "$pkg_dir"
		run env \
			NETDATA_POSTGRES_TEST_DSN="postgres://postgres:$secret@127.0.0.1:$port/postgres?sslmode=disable" \
			NETDATA_POSTGRES_PGSM_TEST_DSN="postgres://postgres:$secret@127.0.0.1:$pgsm_port/postgres?sslmode=disable" \
			NETDATA_POSTGRES_PASSFILE_TEST_PASSWORD="$secret" PGHOST=127.0.0.1 PGPORT="$port" PGUSER=postgres \
			"$bin" -test.count=1 -test.v -test.timeout="$TEST_TIMEOUT" ${regex:+"-test.run=$regex"}
	) >"$logfile" 2>&1 || rc=$?
	log "postgres:$version max=$max exit=$rc pass=$(grep -c -e '--- PASS' "$logfile") fail=$(grep -c -e '--- FAIL' "$logfile") skip=$(grep -c -e '--- SKIP' "$logfile")"
	if ! stop_server "$name" && [ "$rc" -eq 0 ]; then
		rc=1
	fi
	return "$rc"
}

status=0
summary=()
for max in "${maxes[@]}"; do
	pgsm="$prefix-pgsm"
	log "$PGSM_IMAGE (pg_stat_monitor), pg_stat_statements.max=$max"
	# The Percona image initializes SQL_ASCII by default; Query Plan needs a declared encoding.
	if ! start_server "$pgsm" "--encoding=UTF8 --locale=C.UTF-8" "$PGSM_IMAGE" \
		-c shared_preload_libraries=pg_stat_monitor,pg_stat_statements \
		-c pg_stat_monitor.pgsm_enable_query_plan=on -c pg_stat_monitor.pgsm_bucket_time=1 \
		-c "pg_stat_statements.max=$max"; then
		summary+=("pg_stat_monitor server max=$max: did not start")
		status=1
		stop_server "$pgsm" || true
		continue
	fi
	psql_in "$pgsm" <<'SQL'
CREATE EXTENSION IF NOT EXISTS pg_stat_monitor;
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
SQL
	pgsm_port="$(host_port "$pgsm")"
	for version in "${versions[@]}"; do
		rc=0
		run_tests "$version" "$max" "$pgsm_port" || rc=$?
		summary+=("postgres:$version max=$max exit=$rc")
		if [ "$rc" -ne 0 ]; then
			status=1
			# A server that failed to start or to be set up is still running.
			stop_server "$prefix-pg$version" || true
		fi
	done
	if ! stop_server "$pgsm"; then
		summary+=("pg_stat_monitor server max=$max: not removed")
		status=1
	fi
done

printf '%s\n' "${summary[@]}" | tee "$out/summary.txt" >&3
if [ "$status" -eq 0 ]; then
	log "all runs passed"
else
	log "some runs failed; see the logs"
fi
exit "$status"

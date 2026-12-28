#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
. "$SCRIPT_DIR/lib.sh"

init_workspace "proxysql"
trap cleanup EXIT

MYSQL_PORT="$(reserve_port)"
PROXYSQL_ADMIN_PORT="$(reserve_port)"
PROXYSQL_MYSQL_PORT="$(reserve_port)"
write_env "MYSQL_PORT" "$MYSQL_PORT"
write_env "PROXYSQL_ADMIN_PORT" "$PROXYSQL_ADMIN_PORT"
write_env "PROXYSQL_MYSQL_PORT" "$PROXYSQL_MYSQL_PORT"

compose_up mysql proxysql
wait_healthy mysql 90
compose_run proxysql-init

# The plugin runs in the network of the ProxySQL container, because the account for statistics is local only.
build_plugin GOOS=linux "GOARCH=$(docker version --format '{{.Server.Arch}}')" CGO_ENABLED=0

PROXYSQL_CID="$("${COMPOSE[@]}" ps -q proxysql)"
if [ -z "$PROXYSQL_CID" ]; then
  echo "Unable to resolve proxysql container ID" >&2
  exit 1
fi

# call_function in lib.sh uses PLUGIN.
# shellcheck disable=SC2034
PLUGIN=(
  docker run --rm -i
  --network "container:${PROXYSQL_CID}"
  -v "$WORKDIR:/work"
  debian:bookworm-slim
  /work/go.d.plugin --config-dir /work/config
)

run_info proxysql
run_top_queries proxysql

echo "E2E checks passed for proxysql." >&2

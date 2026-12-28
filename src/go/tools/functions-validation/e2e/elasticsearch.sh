#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
. "$SCRIPT_DIR/lib.sh"

# The Function lists the searches that run at that moment.
run_top_queries_retry() {
  local output
  local attempts=20

  for _ in $(seq 1 "$attempts"); do
    output="$(run_function elasticsearch top-queries '__job:local' 'false')"
    if has_min_rows "$output" 1; then
      return 0
    fi
    sleep 0.5
  done

  echo "top-queries returned 0 rows after ${attempts} attempts" >&2
  return 1
}

init_workspace "elasticsearch"
trap cleanup EXIT

ELASTICSEARCH_PORT="$(reserve_port)"
write_env "ELASTICSEARCH_PORT" "$ELASTICSEARCH_PORT"
replace_in_file "$WORKDIR/config/go.d/elasticsearch.conf" "127.0.0.1:9200" "127.0.0.1:${ELASTICSEARCH_PORT}"

compose_up elasticsearch
wait_healthy elasticsearch 120
compose_run elasticsearch-init
compose_up elasticsearch-searcher

build_plugin
run_info elasticsearch
run_top_queries_retry

echo "E2E checks passed for elasticsearch." >&2

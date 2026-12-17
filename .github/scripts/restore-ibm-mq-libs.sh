#!/bin/bash

# Restore the same IBM MQ pin from master push runs of packaging.yml in this repository.
# Restore requires download-failed. A missing status file is allowed for older checkouts.
# Only real IBM downloads qualify. The candidate run must never have used the restore step.
# Search newest first across up to five pages of 100 artifacts, roughly three weeks at recent volumes.
# If no matching IBM download remains in that window, report an error and fail.
# Run from the workspace root with GH_TOKEN, REPO_ID, GITHUB_REPOSITORY, and GITHUB_STEP_SUMMARY set.

set -euo pipefail

# Match the path and statuses written by .github/scripts/prep-ibm-mq-libs.sh.
fetch_status_path=tmp/ibm-mq-fetch-status
if [[ ! -e "$fetch_status_path" ]]; then
  echo 'IBM MQ fetch status is missing. The checked-out prep script predates the status file. Continuing with restore.'
else
  fetch_status="$(< "$fetch_status_path")"
  if [[ "$fetch_status" != download-failed ]]; then
    printf '::error::IBM MQ fetch ended with status %q. Restore runs only after download retries are exhausted, for example after repeated connection, timeout, or network errors. HTTP 403/404, unknown curl errors, checksum failures, and extraction failures stop the build.\n' "$fetch_status"
    exit 1
  fi
fi

: "${GH_TOKEN:?required for GitHub API requests}"
: "${REPO_ID:?required to filter artifacts by repository ID}"
: "${GITHUB_REPOSITORY:?required to locate the repository}"
: "${GITHUB_STEP_SUMMARY:?required to record the restored artifact}"

retry_api() {
  local description="$1" output_file="$2" attempt
  shift 2
  for attempt in 1 2 3; do
    # Truncate any partial response from a previous try.
    if gh api "$@" < /dev/null > "$output_file"; then
      return 0
    fi
    printf '::warning::Failed to %s (attempt %s of 3).\n' "$description" "$attempt"
    case "$attempt" in
      1) sleep 10 ;;
      2) sleep 30 ;;
      *) ;;
    esac
  done
  return 1
}

pinned_sha256="$(tr -d '[:space:]' < packaging/vendor/ibm_mq.sha256)"
pinned_sha256="${pinned_sha256,,}"
if [[ ! "$pinned_sha256" =~ ^[[:xdigit:]]{64}$ ]]; then
  echo '::error::Invalid IBM MQ SHA256 in packaging/vendor/ibm_mq.sha256.'
  exit 1
fi

mkdir -p tmp
staging_dir="$(mktemp -d tmp/ibm-mq-fallback.XXXXXX)"
trap 'rm -rf -- "$staging_dir"' EXIT

repo_api="repos/$GITHUB_REPOSITORY"
page_limit=5
page_size=100
for ((page = 1; page <= page_limit; page++)); do
  page_file="$staging_dir/artifacts-page-$page.json"
  if ! retry_api "list IBM MQ artifacts on page $page" "$page_file" \
    "$repo_api/actions/artifacts?name=ibm-mq-libs&per_page=$page_size&page=$page"; then
    printf '::error::Could not list IBM MQ artifacts on page %s.\n' "$page"
    exit 1
  fi
  if (( page == 1 )); then
    total_count="$(jq -er '.total_count | numbers' "$page_file")"
    printf 'GitHub reports %s artifacts named ibm-mq-libs.\n' "$total_count"
  fi
  count="$(jq -er '.artifacts | arrays | length' "$page_file")"
  if (( count < page_size )); then
    break
  fi
done

candidate_list="$staging_dir/candidates.tsv"
jq -rs --argjson repo_id "$REPO_ID" '
  [.[].artifacts[]
   | select(.name == "ibm-mq-libs" and .expired == false)
   | select(.workflow_run.repository_id == $repo_id
            and .workflow_run.head_repository_id == $repo_id
            and .workflow_run.head_branch == "master")]
  | sort_by(.created_at, .id) | reverse[]
  | [.id, .workflow_run.id, .workflow_run.head_sha, .created_at] | @tsv
' "$staging_dir"/artifacts-page-*.json > "$candidate_list"
candidate_count="$(wc -l < "$candidate_list")"
printf 'Found %s same-repository master candidates in the scanned pages.\n' "$candidate_count"

examined=0
declare -A rejected=(
  ['pin mismatch']=0
  ['not a push run of packaging.yml']=0
  ['could not read pin']=0
  ['could not read run']=0
  ['could not read jobs']=0
  ['restored copy']=0
)

# Match the job and step names in .github/workflows/packaging.yml.
prepare_job_name='Prepare IBM MQ client libraries for build'
restore_step_name='Restore IBM MQ libs from a previous package run'
response_file="$staging_dir/candidate-response"
zip_file="$staging_dir/ibm-mq-libs.zip"
while IFS=$'\t' read -r artifact_id run_id head_sha created_at && [[ -n "$artifact_id" ]]; do
  examined=$((examined + 1))
  reason=''
  if ! retry_api "read the pin for artifact $artifact_id" "$response_file" \
    -H 'Accept: application/vnd.github.raw+json' "$repo_api/contents/packaging/vendor/ibm_mq.sha256?ref=$head_sha" \
    || ! candidate_sha256="$(tr -d '[:space:]' < "$response_file")"; then
    reason='could not read pin'
  elif [[ "${candidate_sha256,,}" != "$pinned_sha256" ]]; then
    reason='pin mismatch'
  elif ! retry_api "read run $run_id" "$response_file" "$repo_api/actions/runs/$run_id" \
    --jq '.event == "push" and .path == ".github/workflows/packaging.yml"'; then
    reason='could not read run'
  elif [[ "$(< "$response_file")" != true ]]; then
    reason='not a push run of packaging.yml'
  elif ! retry_api "read jobs for run $run_id" "$response_file" \
    "$repo_api/actions/runs/$run_id/jobs?filter=all&per_page=100" --paginate \
    || ! reason="$(jq -rs --arg job "$prepare_job_name" --arg step "$restore_step_name" '
      [.[].jobs[] | select(.name == $job)] as $prepare_jobs
      | if ($prepare_jobs | length) == 0 then "could not read jobs"
        elif any($prepare_jobs[].steps[]?; .name == $step and .conclusion != "skipped") then "restored copy"
        else ""
        end
    ' "$response_file")"; then
    reason='could not read jobs'
  fi
  if [[ -n "$reason" ]]; then
    rejected["$reason"]=$((rejected[$reason] + 1))
    printf 'Skipping IBM MQ artifact %s from run %s (%s).\n' "$artifact_id" "$run_id" "$reason"
    continue
  fi

  if ! retry_api "download artifact $artifact_id" "$zip_file" "$repo_api/actions/artifacts/$artifact_id/zip"; then
    printf '::error::Could not download IBM MQ artifact %s.\n' "$artifact_id"
    exit 1
  fi
  unzip -q "$zip_file" -d "$staging_dir/ibm_mq" < /dev/null

  for marker in inc/cmqc.h lib64/libmqic_r.so MANIFEST.Redist; do
    if [[ ! -f "$staging_dir/ibm_mq/$marker" || ! -s "$staging_dir/ibm_mq/$marker" ]]; then
      printf '::error::IBM MQ artifact %s is missing a non-empty %s.\n' "$artifact_id" "$marker"
      exit 1
    fi
  done

  rm -rf -- tmp/ibm_mq
  mv -- "$staging_dir/ibm_mq" tmp/ibm_mq

  artifact_origin="run $run_id, artifact $artifact_id, head SHA $head_sha, created $created_at"
  printf '::warning::Restored IBM MQ libs from %s.\n' "$artifact_origin"
  printf 'Restored IBM MQ libs from %s.\n' "$artifact_origin" >> "$GITHUB_STEP_SUMMARY"
  exit 0
done < "$candidate_list"

printf '::error::No eligible ibm-mq-libs artifact matched pinned IBM MQ SHA256 %s within the first %s pages. Examined %s candidates (pin mismatch=%s, not a push run of packaging.yml=%s, could not read pin=%s, could not read run=%s, could not read jobs=%s, restored copy=%s).\n' \
  "$pinned_sha256" "$page_limit" "$examined" "${rejected['pin mismatch']}" \
  "${rejected['not a push run of packaging.yml']}" "${rejected['could not read pin']}" "${rejected['could not read run']}" \
  "${rejected['could not read jobs']}" "${rejected['restored copy']}"
exit 1

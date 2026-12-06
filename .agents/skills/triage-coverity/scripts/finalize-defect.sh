#!/usr/bin/env bash
# Apply a verdict to one Coverity defect (high-level wrapper around update-triage.sh).
#
# Usage:
#   finalize-defect.sh <cid> <verdict> <scope> <comment-file> [commit-sha]
#
# Verdicts:
#   TRUE_BUG_MEMORY_CORRUPTION, TRUE_BUG_CRASH, TRUE_BUG_RESOURCE_LEAK,
#   TRUE_BUG_LOGIC, TRUE_BUG_UB              -> Bug + Fix Required (Fix Submitted with submitted-fix SHA)
#   FALSE_POSITIVE_GUARD_EXISTS, FALSE_POSITIVE_UNREACHABLE,
#   FALSE_POSITIVE_TRUSTED_INPUT,
#   FALSE_POSITIVE_TOOL_MODEL,
#   IMPOSSIBLE_CONDITIONS                    -> False Positive + Ignore
#   COSMETIC                                 -> Intentional + Ignore
#   NEEDS_HUMAN, CODE_GONE                   -> NO-OP (skipped, exit 0)
#
# Scope: the local scope name, as given to prepare-defect.sh.
#   "outstanding"  no disagreement warning
#   anything else  ("dismissed", "fixed", "unclassified", ...) -- caller
#                  asserts the new verdict disagrees with the existing
#                  Coverity classification; the script will warn but proceed.
#
# Severity is mapped from the CID's displayImpact, read from the first of
# .local/audits/coverity/raw/<scope>-all.json, raw/outstanding-all.json and
# raw/all-in-project-all.json that has one. High/Medium/Low -> 11/12/13, any
# other value -> Unspecified (10). If none has it, the script fails without
# posting: pass the scope of the fetch holding the CID, or call
# update-triage.sh with an explicit severity.
#
# Supply a commit SHA only when it identifies a submitted fix for this defect.
# For true bugs it selects Fix Submitted; otherwise action remains unchanged.
# The script trusts the caller and appends "Fix commit: <sha>" to the comment.

set -euo pipefail

# shellcheck source=./_lib.sh
# shellcheck disable=SC1091
source "$(dirname "$0")/_lib.sh"

CID="${1:?usage: $0 <cid> <verdict> <scope> <comment-file> [commit-sha]}"
VERDICT="${2:?usage}"
SCOPE="${3:?usage}"
COMMENT_FILE="${4:?usage}"
COMMIT_SHA="${5:-}"

cov_require_numeric_cid "${CID}"

# Verdicts that never touch the UI.
# Anything other than NEEDS_HUMAN / CODE_GONE falls through to the next
# case statement which decides classification/action; the *) here just
# documents that explicitly.
case "${VERDICT}" in
    NEEDS_HUMAN|CODE_GONE)
        echo -e "${COV_YELLOW}Skipping Coverity update for CID ${CID} -- verdict=${VERDICT}.${COV_NC}" >&2
        exit 0
        ;;
    *)
        ;;
esac

# The scope forms a table path below; same rule as prepare-defect.sh.
if [[ ! "${SCOPE}" =~ ^[a-z][a-z0-9_-]*$ ]]; then
    echo -e "${COV_RED}[ERROR]${COV_NC} scope must match ^[a-z][a-z0-9_-]*\$ (got: '${SCOPE}')" >&2
    exit 1
fi

# Verdict -> (classification, action).
case "${VERDICT}" in
    TRUE_BUG_MEMORY_CORRUPTION|TRUE_BUG_CRASH|TRUE_BUG_RESOURCE_LEAK|TRUE_BUG_LOGIC|TRUE_BUG_UB)
        CLASS_ID=24; ACT_ID=2
        if [[ -n "${COMMIT_SHA}" ]]; then
            ACT_ID=3
        fi
        ;;
    FALSE_POSITIVE_GUARD_EXISTS|FALSE_POSITIVE_UNREACHABLE|FALSE_POSITIVE_TRUSTED_INPUT|FALSE_POSITIVE_TOOL_MODEL|IMPOSSIBLE_CONDITIONS)
        CLASS_ID=22; ACT_ID=5 ;;
    COSMETIC)
        CLASS_ID=23; ACT_ID=5 ;;
    *)
        echo -e "${COV_RED}Unknown verdict: ${VERDICT}${COV_NC}" >&2; exit 1 ;;
esac

# Severity from displayImpact. CID is validated numeric above, so embedding
# it in the jq filter is safe (cov_require_numeric_cid rejects anything else).
audit="$(cov_audit_dir)"
impact=""
tables=("raw/${SCOPE}-all.json" "raw/outstanding-all.json" "raw/all-in-project-all.json")
for t in "${tables[@]}"; do
    f="${audit}/${t}"
    if [[ -f "${f}" && -r "${f}" ]]; then
        # Use the result only if the whole table parses.
        if ! impact="$(jq -r --argjson cid "${CID}" \
            'first(.[] | select(.cid==$cid) | .displayImpact | select(. != null and . != "")) // empty' \
            "${f}" 2>/dev/null)"; then
            echo -e "${COV_YELLOW}[WARN]${COV_NC} ignoring unparsable table ${f}" >&2
            impact=""
        fi
        [[ -n "${impact}" ]] && break
    fi
done

if [[ -z "${impact}" ]]; then
    echo -e "${COV_RED}[ERROR]${COV_NC} no displayImpact for CID ${CID} in ${tables[*]} (under ${audit})." >&2
    echo "Pass the scope of the fetch that holds this CID, or call update-triage.sh with an explicit severity." >&2
    exit 1
fi

case "${impact}" in
    High)        SEV_ID=11 ;;
    Medium)      SEV_ID=12 ;;
    Low)         SEV_ID=13 ;;
    *)           SEV_ID=10 ;;
esac

echo -e "${COV_GRAY}CID ${CID}: verdict=${VERDICT} -> class=${CLASS_ID} sev=${SEV_ID} (impact=${impact}) act=${ACT_ID}${COV_NC}" >&2

# If a commit SHA is given, append it to the comment before posting.
if [[ -n "${COMMIT_SHA}" ]]; then
    # BSD/macOS mktemp randomizes only trailing X's, so the template must end in them.
    tmp_comment="$(mktemp "${TMPDIR:-/tmp}/cov-comment.XXXXXX")"
    trap 'rm -f "${tmp_comment}"' EXIT
    {
        cat "${COMMENT_FILE}"
        printf '\nFix commit: %s\n' "${COMMIT_SHA}"
    } > "${tmp_comment}"
    effective="${tmp_comment}"
else
    effective="${COMMENT_FILE}"
fi

if [[ "${SCOPE}" != "outstanding" ]]; then
    echo -e "${COV_YELLOW}Scope=${SCOPE}: applying ONLY because caller asserts verdict disagrees with the existing classification.${COV_NC}" >&2
fi

"$(dirname "$0")/update-triage.sh" "${CID}" "${CLASS_ID}" "${SEV_ID}" "${ACT_ID}" "${effective}"

# Diagnose Cloud Function timeouts

## Question

How can an operator distinguish a slow Windows Function from an ACLK/Cloud transport timeout?

## Inputs

- A reachable agent address (`AGENT_URL`, or `AGENT_HOST` with an optional port).
- The agent node UUID (`NODE_UUID`) and machine GUID (`MACHINE_GUID`) must be set in the shell before running this guide. The token-safe wrapper loads Cloud credentials, but does not populate these host identifiers.
- The Function that timed out (`FUNCTION`, URL-encoded, for example `processes`) and its request body (`BODY`). Without them the probes call the cheap `netdata-metrics-cardinality info` request, which only shows whether the transport works.
- The direct probe is HTTP-only: the wrapper always builds `http://` URLs, so an `https://` `AGENT_URL` is refused rather than sending the bearer token in cleartext.

## Steps

1. Derive the direct target without adding a second port when `AGENT_HOST` already
   contains one. Use the same node UUID for both probes, and record only status and
   elapsed time for the direct call:

   ```bash
   REPO_ROOT="$(git rev-parse --show-toplevel)"
   source "$REPO_ROOT/docs/netdata-ai/skills/query-netdata-agents/scripts/_lib.sh"
   agents_load_env
   AUDIT_DIR="$REPO_ROOT/.local/audits/query-netdata-agents"
   mkdir -p "$AUDIT_DIR"
   if [[ -z "${AGENT_URL:-}" ]]; then
       AGENT_TARGET="${AGENT_HOST:-127.0.0.1}"
       case "$AGENT_TARGET" in
           \[*\]) AGENT_TARGET="${AGENT_TARGET}:${AGENT_PORT:-19999}" ;;
           \[*\]:*) : ;; # Bracketed IPv6 with a port.
           *:*:*) AGENT_TARGET="[${AGENT_TARGET}]:${AGENT_PORT:-19999}" ;; # Bare IPv6.
           *:*) : ;; # Preserve an already supplied port.
           *) AGENT_TARGET="${AGENT_TARGET}:${AGENT_PORT:-19999}" ;;
       esac
       AGENT_URL="http://${AGENT_TARGET}"
   fi
   if [[ "$AGENT_URL" == https://* ]]; then
       echo "the direct probe is HTTP-only; use an http:// AGENT_URL" >&2
   else
       AGENT_TARGET="${AGENT_URL#http://}"
       AGENT_TARGET="${AGENT_TARGET%%/*}"
       FUNCTION="${FUNCTION:-netdata-metrics-cardinality%20info}"
       if [[ -z "${BODY:-}" ]]; then BODY='{"info":true}'; fi

       # Resolve/cache Cloud credentials outside the measured interval.
       agents_call_function --via agent --node "$NODE_UUID" --host "$AGENT_TARGET" \
         --machine-guid "$MACHINE_GUID" --function "$FUNCTION" \
         --body "$BODY" >/dev/null 2>&1 || true
       direct_start="$(date +%s)"
       direct_rc=0
       agents_call_function --via agent --node "$NODE_UUID" --host "$AGENT_TARGET" \
         --machine-guid "$MACHINE_GUID" --function "$FUNCTION" \
         --body "$BODY" \
         > "$AUDIT_DIR/function-timeout-direct.json" || direct_rc=$?
       direct_elapsed="$(awk -v s="$direct_start" -v e="$(date +%s)" 'BEGIN { printf "%.0f", e-s }')"
       if [[ "$direct_rc" -eq 0 ]] && jq -e . "$AUDIT_DIR/function-timeout-direct.json" >/dev/null 2>&1; then
           jq --arg elapsed "${direct_elapsed}s" '{status: (.status // null), total: $elapsed}' \
             "$AUDIT_DIR/function-timeout-direct.json"
       elif [[ "$direct_rc" -ne 0 ]]; then
           jq -n --arg elapsed "${direct_elapsed}s" --arg rc "$direct_rc" \
             '{status: null, total: $elapsed, request_error: $rc, http_error: ($rc == "22")}'
       else
           jq -n --arg elapsed "${direct_elapsed}s" \
             '{status: null, total: $elapsed, response_parse_error: true}'
       fi
   fi
   ```

2. In the same shell session as Step 1, reuse the loaded token-safe wrapper, target, and credentials to run the same Function request. The wrapper emits only the response body. Keep `NODE_UUID` and `MACHINE_GUID` set in this shell:

   ```bash
   # Run this block in the same shell session as Step 1 to reuse the target and credentials.
   cloud_rc=0
   agents_call_function --via cloud --node "$NODE_UUID" \
     --function "$FUNCTION" --body "$BODY" \
     > "$AUDIT_DIR/function-timeout-cloud.json" || cloud_rc=$?
   if [[ "$cloud_rc" -eq 0 ]] && jq -e . "$AUDIT_DIR/function-timeout-cloud.json" >/dev/null 2>&1; then
       jq '{status, type, errorMessage, errorMsgKey, errorCode}' \
         "$AUDIT_DIR/function-timeout-cloud.json"
   elif [[ "$cloud_rc" -ne 0 ]]; then
       jq -n --arg rc "$cloud_rc" '{status: null, request_error: $rc, http_error: ($rc == "22")}'
   else
       jq -n '{status: null, response_parse_error: true}'
   fi
   ```

## Output

Conclusions apply to the Function that was probed (`FUNCTION`); the default info request says nothing about another Function.

- A fast successful direct response with a Cloud timeout indicates an ACLK/Cloud transport problem.
- A slow successful direct response indicates the Function or its plugin may be the bottleneck.
- `request_error: "28"` with `total` near 120s means the direct call itself did not finish within the wrapper's `--max-time`: treat it as a slow Function or plugin, not an ACLK problem.
- `http_error: true` (curl exit 22 from `--fail`) is an HTTP error status, for example the agent's own Function timeout or an authentication failure; check the agent log for which.
- Other request errors (for example 6, 7, 35, 60) are resolution, connection or TLS failures and say nothing about the Function: diagnose them separately.
- Keep raw Cloud responses under `.local/audits/` and report only sanitized status and error fields.

## Notes / gotchas

- Cloud Function calls use the agent's ACLK HTTP tunnel and may use a different timeout than direct HTTP.
- Do not copy bearer tokens, Cloud tokens, node UUIDs, claim IDs, hostnames, or raw Function rows into durable artifacts.

## Source guides

- [Generic Cloud Function invocation](../query-functions.md)
- [Direct-agent query workflow](../../query-netdata-agents/SKILL.md)

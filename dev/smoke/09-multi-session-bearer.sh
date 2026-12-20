#!/usr/bin/env bash
# Smoke: multi-session daemon end-to-end (#162 α.1 + α.2 + β + γ).
#
# Builds core-agent, starts it with multi_session.enabled against a
# locally-staged users.json table (alice + bob + ops), then exercises
# every isolation invariant the substrate promises:
#
#   - Unauthenticated request → 401
#   - Bad token → 401
#   - Valid token → 200 + Caller resolved
#   - Stranger (alice) can't see the admin-owned legacy session → 404 (not 403)
#   - Admin (ops) sees everything
#   - Audit log carries caller= per event when admin injects
#   - Proxy: bot identity asserts another user via X-Asserted-Caller → 200
#   - Non-proxy caller using X-Asserted-Caller → 401
#
# All temp state defaults under /tmp/multi-session-smoke/ per the
# UAT-files-in-/tmp convention. Override SMOKE_DIR to relocate.
#
# Provider: echo (no API keys needed). The smoketest exercises the
# substrate, not model quality.

set -euo pipefail
source "$(dirname "$0")/_common.sh"

SMOKE_DIR="${SMOKE_DIR:-/tmp/multi-session-smoke}"
PORT="${SMOKE_PORT:-37777}"
BASE="http://127.0.0.1:${PORT}"
USERS_FILE="${SMOKE_DIR}/users.json"
SESSION_DB="${SMOKE_DIR}/session.db"
LOG_FILE="${SMOKE_DIR}/core-agent.log"
WORK_DIR="${SMOKE_DIR}/work"
ALICE_TOKEN="tok_alice_$(openssl rand -hex 16)"
BOB_TOKEN="tok_bob_$(openssl rand -hex 16)"
OPS_TOKEN="tok_ops_$(openssl rand -hex 16)"
BOT_TOKEN="tok_bot_$(openssl rand -hex 16)"

build_core_agent

stop_pid() {
    local pid="$1"
    if [[ -z "${pid}" ]] || ! kill -0 "${pid}" 2>/dev/null; then
        return 0
    fi
    kill "${pid}" 2>/dev/null || true
    # DAEMON_PID was spawned from a subshell, so bash `wait` cannot reap it;
    # poll kill -0 until it actually exits (bounded to 5s, then SIGKILL).
    for _ in $(seq 1 50); do
        if ! kill -0 "${pid}" 2>/dev/null; then
            return 0
        fi
        sleep 0.1
    done
    kill -9 "${pid}" 2>/dev/null || true
}

cleanup() {
    stop_pid "${TI_PID:-}"
    stop_pid "${DAEMON_PID:-}"
}
trap cleanup EXIT

log_step "stage smoke directory + users.json (mode 0600)"
rm -rf "${SMOKE_DIR}"
mkdir -p "${SMOKE_DIR}" "${WORK_DIR}/.agents"
# A mixed table (#1213): alice and ops store only a digest, bob and the
# bot keep the legacy plaintext "token". Both shapes must authenticate,
# and startup must warn about exactly the plaintext rows.
ALICE_SHA256=$(printf '%s' "${ALICE_TOKEN}" | "${CORE_AGENT}" auth hash-token)
OPS_SHA256=$(printf '%s' "${OPS_TOKEN}" | "${CORE_AGENT}" auth hash-token)
cat > "${USERS_FILE}" <<EOF
{
  "version": 1,
  "users": [
    { "identity": "alice@example.com", "token_sha256": "${ALICE_SHA256}" },
    { "identity": "bob@example.com",   "token": "${BOB_TOKEN}"   },
    { "identity": "ops@example.com",   "token_sha256": "${OPS_SHA256}" },
    { "identity": "sa:slack-bot",      "token": "${BOT_TOKEN}"   }
  ]
}
EOF
chmod 0600 "${USERS_FILE}"

cat > "${WORK_DIR}/.agents/config.json" <<EOF
{
  "version": 1,
  "model": { "name": "echo" },
  "permissions": { "mode": "yolo" },
  "attach": {
    "listen": "127.0.0.1:${PORT}",
    "multi_session": {
      "enabled": true,
      "auth": {
        "kind": "bearer_table",
        "table_file": "${USERS_FILE}"
      },
      "admin_identities": ["ops@example.com"],
      "proxy_identities": ["sa:slack-bot"],
      "default_identity": "anon",
      "allow_anonymous": false
    }
  }
}
EOF

log_step "start core-agent daemon (multi_session.enabled, provider=echo)"
(
    cd "${WORK_DIR}"
    # -c names the config written above rather than letting discovery
    # pick it up from the cwd. Discovery takes the FIRST .agents/ walking
    # up, so an unpinned run is one `cd` away from testing a different
    # agent entirely (#1116/D3).
    "${CORE_AGENT}" -c "${WORK_DIR}/.agents/config.json" --provider=echo --no-repl \
        --session-db --session-db-path="${SESSION_DB}" \
        < /dev/null > "${LOG_FILE}" 2>&1 &
    echo $! > "${SMOKE_DIR}/daemon.pid"
)
DAEMON_PID=$(cat "${SMOKE_DIR}/daemon.pid")

# Wait for the listener to bind. 5s should be plenty.
deadline=$(( $(date +%s) + 5 ))
while ! curl -s -o /dev/null --max-time 1 "${BASE}/sessions" 2>/dev/null; do
    sleep 0.2
    if (( $(date +%s) > deadline )); then
        cat "${LOG_FILE}" >&2
        fail "daemon did not bind ${PORT} within 5s"
    fi
done

# -----------------------------------------------------------------
# Auth boundary tests
# -----------------------------------------------------------------

log_step "no Authorization → 401"
code=$(curl -s -o /dev/null -w '%{http_code}' "${BASE}/sessions")
if [[ "${code}" != "401" ]]; then
    fail "expected 401 on unauthenticated request, got ${code}"
fi
pass "unauthenticated request rejected (401)"

log_step "invalid bearer token → 401"
code=$(curl -s -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer not-a-real-token" "${BASE}/sessions")
if [[ "${code}" != "401" ]]; then
    fail "expected 401 on invalid token, got ${code}"
fi
pass "invalid token rejected (401)"

log_step "valid alice token → 200"
code=$(curl -s -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer ${ALICE_TOKEN}" "${BASE}/sessions")
if [[ "${code}" != "200" ]]; then
    fail "expected 200 with valid alice token, got ${code}"
fi
pass "valid token accepted (200)"

log_step "hashed row: the stored digest is not a credential → 401"
code=$(curl -s -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer ${ALICE_SHA256}" "${BASE}/sessions")
if [[ "${code}" != "401" ]]; then
    fail "expected 401 presenting alice's token_sha256 as a token, got ${code}"
fi
pass "digest from users.json rejected (401)"

log_step "plaintext row (legacy) still authenticates → 200"
code=$(curl -s -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer ${BOB_TOKEN}" "${BASE}/sessions")
if [[ "${code}" != "200" ]]; then
    fail "expected 200 with bob's plaintext-row token, got ${code}"
fi
pass "plaintext row accepted (200)"

log_step "startup warns about the plaintext rows, by identity, never by token"
if ! grep -q 'stores a plaintext bearer token for: bob@example.com, sa:slack-bot\.' "${LOG_FILE}"; then
    cat "${LOG_FILE}" >&2
    fail "missing the plaintext-token warning naming bob and the bot"
fi
for tok in "${ALICE_TOKEN}" "${BOB_TOKEN}" "${OPS_TOKEN}" "${BOT_TOKEN}"; do
    if grep -qF -- "${tok}" "${LOG_FILE}"; then
        fail "daemon log contains a bearer token"
    fi
done
pass "plaintext rows warned by identity; no token in the log"

# -----------------------------------------------------------------
# Session list filtering (the hidden-existence invariant)
# -----------------------------------------------------------------

log_step "alice sees no sessions (the legacy startup session is unowned → admin-only)"
alice_sessions=$(curl -s -H "Authorization: Bearer ${ALICE_TOKEN}" "${BASE}/sessions")
if ! grep -q '"sessions":\[\]' <<<"${alice_sessions}"; then
    fail "alice should see empty sessions list; got: ${alice_sessions}"
fi
pass "alice sees zero sessions (unauthorized hidden)"

log_step "bob also sees no sessions"
bob_sessions=$(curl -s -H "Authorization: Bearer ${BOB_TOKEN}" "${BASE}/sessions")
if ! grep -q '"sessions":\[\]' <<<"${bob_sessions}"; then
    fail "bob should see empty sessions list; got: ${bob_sessions}"
fi
pass "bob sees zero sessions"

log_step "ops (admin) sees every session"
ops_sessions=$(curl -s -H "Authorization: Bearer ${OPS_TOKEN}" "${BASE}/sessions")
if ! grep -q '"sessionID"' <<<"${ops_sessions}"; then
    fail "ops should see the legacy session; got: ${ops_sessions}"
fi
pass "ops sees the legacy session via admin bypass"

# Extract the session ID for later assertions.
SID=$(printf '%s' "${ops_sessions}" \
    | grep -o '"sessionID":"[^"]*"' \
    | head -1 \
    | cut -d'"' -f4)
if [[ -z "${SID}" ]]; then
    fail "could not extract sessionID from ops list output"
fi

# -----------------------------------------------------------------
# Per-session ACL: alice can't see / inject into ops's session
# -----------------------------------------------------------------

log_step "alice tries to GET ops's session events → 404 (NOT 403)"
code=$(curl -s -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer ${ALICE_TOKEN}" \
    "${BASE}/sessions/${SID}/status")
if [[ "${code}" != "404" ]]; then
    fail "expected 404 (hide existence) on alice → ops session; got ${code}"
fi
pass "alice → ops session returns 404 (not 403 — the no-leak invariant)"

log_step "alice tries to inject into ops's session → 404"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
    -H "Authorization: Bearer ${ALICE_TOKEN}" \
    -H "Content-Type: application/json" \
    -d '{"message":"alice injecting"}' \
    "${BASE}/sessions/${SID}/inject")
if [[ "${code}" != "404" ]]; then
    fail "expected 404 on alice → ops inject; got ${code}"
fi
pass "alice inject into ops session returns 404"

# -----------------------------------------------------------------
# Admin can inject; audit log carries caller=ops
# -----------------------------------------------------------------

log_step "ops injects into own session"
inject_response=$(curl -s -X POST \
    -H "Authorization: Bearer ${OPS_TOKEN}" \
    -H "Content-Type: application/json" \
    -d '{"message":"hello from ops"}' \
    "${BASE}/sessions/${SID}/inject")
if ! grep -q '"injected"' <<<"${inject_response}"; then
    fail "ops inject failed; got: ${inject_response}"
fi
pass "ops inject succeeded"

# Give the agent a moment to drain the inbox and write eventlog rows.
sleep 1.5

log_step "audit log row for the ops inject carries caller=ops in Metadata"
if ! command -v sqlite3 >/dev/null 2>&1; then
    pass "skipping audit-log assertion: sqlite3 not installed"
else
    rows=$(sqlite3 "${SESSION_DB}" \
        "SELECT metadata FROM agent_eventlog WHERE session_id = '${SID}' AND metadata != '' ORDER BY seq;")
    if [[ -z "${rows}" ]]; then
        cat "${LOG_FILE}" >&2
        fail "no eventlog rows with metadata for session ${SID}"
    fi
    if ! grep -q "ops@example.com" <<<"${rows}"; then
        fail "expected caller=ops@example.com in metadata; got:\n${rows}"
    fi
    pass "audit log threads caller=ops through Metadata sidecar"
fi

# -----------------------------------------------------------------
# Proxy / X-Asserted-Caller
# -----------------------------------------------------------------

log_step "proxy: bot asserts alice@ → bot authenticates, effective Caller becomes alice"
# Since alice doesn't own the legacy session, the proxy succeeds at
# the auth layer but the session-level ACL still denies (effective
# caller is alice). 404 is the expected response.
code=$(curl -s -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer ${BOT_TOKEN}" \
    -H "X-Asserted-Caller: alice@example.com" \
    "${BASE}/sessions/${SID}/status")
if [[ "${code}" != "404" ]]; then
    fail "expected 404 (alice not authorized on ops session); got ${code}"
fi
pass "proxy header accepted at auth layer; ACL still denies (404 — the right composition)"

log_step "proxy: bot asserts unknown identity → 401"
code=$(curl -s -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer ${BOT_TOKEN}" \
    -H "X-Asserted-Caller: ghost@example.com" \
    "${BASE}/sessions")
if [[ "${code}" != "401" ]]; then
    fail "expected 401 when bot asserts unknown identity; got ${code}"
fi
pass "proxy assertion of unprovisioned identity → 401"

log_step "non-proxy user (alice) tries to use X-Asserted-Caller → 401"
code=$(curl -s -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer ${ALICE_TOKEN}" \
    -H "X-Asserted-Caller: bob@example.com" \
    "${BASE}/sessions")
if [[ "${code}" != "401" ]]; then
    fail "expected 401 when non-proxy caller asserts identity; got ${code}"
fi
pass "non-proxy caller asserting → 401 (security trail recorded)"

# -----------------------------------------------------------------
# users.json file-mode enforcement (offline test — restart with
# world-readable file should fail to start)
# -----------------------------------------------------------------

# -----------------------------------------------------------------
# POST /sessions — on-demand session creation (the headline use case
# that v2.4 deferred and the spike PR lit up). Each authenticated
# caller can now own their own session, and the cross-session
# isolation invariants finally become observable end-to-end.
# -----------------------------------------------------------------

log_step "alice creates her own session via POST /sessions"
alice_create=$(curl -s -X POST \
    -H "Authorization: Bearer ${ALICE_TOKEN}" \
    -H "Content-Type: application/json" \
    "${BASE}/sessions")
ALICE_SID=$(printf '%s' "${alice_create}" | grep -o '"sessionID":"[^"]*"' | head -1 | cut -d'"' -f4)
if [[ -z "${ALICE_SID}" ]]; then
    fail "alice POST /sessions did not return a sessionID; got: ${alice_create}"
fi
pass "alice owns session ${ALICE_SID}"

log_step "bob creates his own session via POST /sessions"
bob_create=$(curl -s -X POST \
    -H "Authorization: Bearer ${BOB_TOKEN}" \
    -H "Content-Type: application/json" \
    "${BASE}/sessions")
BOB_SID=$(printf '%s' "${bob_create}" | grep -o '"sessionID":"[^"]*"' | head -1 | cut -d'"' -f4)
if [[ -z "${BOB_SID}" ]]; then
    fail "bob POST /sessions did not return a sessionID; got: ${bob_create}"
fi
if [[ "${BOB_SID}" == "${ALICE_SID}" ]]; then
    fail "alice + bob got the same sessionID ${ALICE_SID}; factory must generate unique IDs"
fi
pass "bob owns session ${BOB_SID} (distinct from alice)"

log_step "alice's GET /sessions shows ONLY alice's session"
alice_list=$(curl -s -H "Authorization: Bearer ${ALICE_TOKEN}" "${BASE}/sessions")
if ! grep -q "${ALICE_SID}" <<<"${alice_list}"; then
    fail "alice can't see her own session; got: ${alice_list}"
fi
if grep -q "${BOB_SID}" <<<"${alice_list}"; then
    fail "alice CAN see bob's session — the no-leak invariant is broken; got: ${alice_list}"
fi
pass "alice sees alice-only session list (bob's session hidden)"

log_step "bob's GET /sessions shows ONLY bob's session"
bob_list=$(curl -s -H "Authorization: Bearer ${BOB_TOKEN}" "${BASE}/sessions")
if ! grep -q "${BOB_SID}" <<<"${bob_list}"; then
    fail "bob can't see his own session; got: ${bob_list}"
fi
if grep -q "${ALICE_SID}" <<<"${bob_list}"; then
    fail "bob CAN see alice's session — the no-leak invariant is broken; got: ${bob_list}"
fi
pass "bob sees bob-only session list (alice's session hidden)"

log_step "alice tries to inject into bob's session → 404"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
    -H "Authorization: Bearer ${ALICE_TOKEN}" \
    -H "Content-Type: application/json" \
    -d '{"message":"alice nosing into bob"}' \
    "${BASE}/sessions/${BOB_SID}/inject")
if [[ "${code}" != "404" ]]; then
    fail "alice → bob's session inject returned ${code}; expected 404 (the no-leak invariant)"
fi
pass "alice → bob's session inject blocked (404)"

log_step "alice's session actually drives a turn when she injects (factory wake loop fires)"
# Pre-fix regression guard: without the per-session driver, the
# factory-created session is INERT — POST /inject queues the message
# but nothing calls agent.Run, so no events ever land in the
# eventlog. The fix spawns a goroutine per factory call that selects
# on WakeRequested. This step proves the loop is alive.
inject_resp=$(curl -s -X POST \
    -H "Authorization: Bearer ${ALICE_TOKEN}" \
    -H "Content-Type: application/json" \
    -d '{"message":"hello from alice"}' \
    "${BASE}/sessions/${ALICE_SID}/inject")
if ! grep -q '"injected"' <<<"${inject_resp}"; then
    fail "alice inject failed: ${inject_resp}"
fi
# Give the wake loop a moment to drain + the echo provider's turn to
# complete + the eventlog metadata extractor to run.
sleep 2
if command -v sqlite3 >/dev/null 2>&1; then
    rows=$(sqlite3 "${SESSION_DB}" \
        "SELECT count(*) FROM agent_eventlog WHERE session_id = '${ALICE_SID}';")
    if [[ "${rows}" -eq 0 ]]; then
        cat "${LOG_FILE}" >&2
        fail "factory-session driver did NOT fire: alice's session ${ALICE_SID} has zero eventlog rows after inject"
    fi
    pass "factory session drove a turn (${rows} eventlog rows for alice)"

    # Bonus: the events should carry caller=alice in Metadata.
    alice_meta=$(sqlite3 "${SESSION_DB}" \
        "SELECT metadata FROM agent_eventlog WHERE session_id = '${ALICE_SID}' AND metadata != '' LIMIT 1;")
    if [[ -n "${alice_meta}" ]] && ! grep -q "alice@example.com" <<<"${alice_meta}"; then
        fail "alice's session events missing caller=alice metadata; got: ${alice_meta}"
    fi
    pass "alice's session events carry caller=alice in audit metadata"
else
    pass "skipping driver-fires-turn assertion: sqlite3 not installed"
fi

log_step "ops (admin) sees all three sessions (legacy + alice + bob)"
ops_list_after=$(curl -s -H "Authorization: Bearer ${OPS_TOKEN}" "${BASE}/sessions")
for needed in "${SID}" "${ALICE_SID}" "${BOB_SID}"; do
    if ! grep -q "${needed}" <<<"${ops_list_after}"; then
        fail "ops missing session ${needed}; got: ${ops_list_after}"
    fi
done
pass "ops (admin) sees all three sessions via bypass"

log_step "POST /sessions without auth → 401"
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST \
    -H "Content-Type: application/json" "${BASE}/sessions")
if [[ "${code}" != "401" ]]; then
    fail "expected 401 on unauthenticated POST /sessions; got ${code}"
fi
pass "unauthenticated POST /sessions rejected (401)"

log_step "loader rejects world-readable users.json with plaintext rows at startup"
chmod 0644 "${USERS_FILE}"
loose_log="${SMOKE_DIR}/loose-mode-startup.log"
if (cd "${WORK_DIR}" && "${CORE_AGENT}" -c "${WORK_DIR}/.agents/config.json" --provider=echo \
        --session-db --session-db-path="${SMOKE_DIR}/loose.db" > "${loose_log}" 2>&1) ; then
    fail "daemon should have refused to start with mode 0644 users.json containing plaintext rows"
fi
if ! grep -q "world-accessible bits must be unset" "${loose_log}"; then
    fail "expected file-mode error message; got:\n$(cat "${loose_log}")"
fi
pass "world-readable users.json with plaintext rows rejected at startup (file-mode invariant)"
chmod 0600 "${USERS_FILE}"

log_step "token_identity + proxy_identities allows X-Asserted-Caller session creation (#1485)"
TI_DIR="${SMOKE_DIR}/token-identity"
mkdir -p "${TI_DIR}/.agents"
TI_PORT=$((PORT + 1))
TI_TOKEN="tok-switchboard-secret-value-0000"
cat > "${TI_DIR}/.agents/config.json" <<EOF
{
  "version": 1,
  "model": { "provider": "echo", "name": "echo" },
  "permissions": { "mode": "allow" },
  "attach": {
    "listen": "127.0.0.1:${TI_PORT}",
    "multi_session": {
      "enabled": true,
      "auth": {
        "kind": "bearer_table",
        "token_identity": "switchboard"
      },
      "proxy_identities": ["switchboard"],
      "proxy_unprovisioned": true
    }
  }
}
EOF
TI_TOKEN_ENV="${TI_TOKEN}" "${CORE_AGENT}" -c "${TI_DIR}/.agents/config.json" \
    --provider=echo --no-repl \
    --attach-listen="127.0.0.1:${TI_PORT}" \
    --attach-token=TI_TOKEN_ENV \
    --session-db --session-db-path="${SMOKE_DIR}/ti.db" \
    > "${SMOKE_DIR}/ti.log" 2>&1 &
TI_PID=$!
for _ in $(seq 1 50); do
    if curl -sf "http://127.0.0.1:${TI_PORT}/healthz" >/dev/null 2>&1; then
        break
    fi
    sleep 0.1
done
ti_create=$(curl -s -w '\n%{http_code}' -X POST \
    -H "Authorization: Bearer ${TI_TOKEN}" \
    -H "X-Asserted-Caller: U12345" \
    -H "Content-Type: application/json" \
    -d '{}' "http://127.0.0.1:${TI_PORT}/sessions")
ti_code=$(tail -n1 <<<"${ti_create}")
ti_body=$(sed '$d' <<<"${ti_create}")
kill "${TI_PID}" 2>/dev/null || true
wait "${TI_PID}" 2>/dev/null || true
if [[ "${ti_code}" != "201" ]] || ! grep -q '"user":"U12345"' <<<"${ti_body}"; then
    cat "${SMOKE_DIR}/ti.log" >&2
    fail "token_identity + X-Asserted-Caller POST /sessions got ${ti_code}: ${ti_body}"
fi
pass "token_identity + proxy_identities creates session owned by X-Asserted-Caller (${ti_code})"

printf '\n%sALL CHECKS PASSED%s — multi-session substrate + POST /sessions wired correctly.\n' "${GREEN}${BOLD}" "${RESET}"

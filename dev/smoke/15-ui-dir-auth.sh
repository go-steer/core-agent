#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Smoke: --ui-dir static SPA auth boundary and deprecated --ui rejection (#1711).
#
# Hermetic (provider=echo, zero network/API keys). Verifies:
#   - Deprecated --ui without --ui-dir exits non-zero with migration guidance
#   - --ui-dir on a bearer-token-authenticated attach listener serves:
#       GET /ui       → 301 → /ui/
#       GET /ui/      → 200 (index.html, unauthenticated)
#       POST /ui/     → 405 (read-only bypass)
#       GET /sessions → 401 unauthenticated, 200 with bearer token
#       GET /ui/../sessions (--path-as-is) → 401 (no traversal bypass)

set -euo pipefail
source "$(dirname "$0")/_common.sh"

SMOKE_DIR=$(mktemp -d /tmp/core-agent-smoke-15.XXXXXX)
PORT="${SMOKE_PORT:-37785}"
BASE="http://127.0.0.1:${PORT}"
UI_DIR="${SMOKE_DIR}/ui"
TOKEN_FILE="${SMOKE_DIR}/attach.token"
SESSION_DB="${SMOKE_DIR}/session.db"
LOG_FILE="${SMOKE_DIR}/core-agent.log"

cleanup() {
    if [[ -n "${DAEMON_PID:-}" ]] && kill -0 "${DAEMON_PID}" 2>/dev/null; then
        kill "${DAEMON_PID}" 2>/dev/null || true
        wait "${DAEMON_PID}" 2>/dev/null || true
    fi
    rm -rf "${SMOKE_DIR}"
}
trap cleanup EXIT

build_core_agent --force
pristine_config

log_step "15-ui-dir-auth: deprecated --ui without --ui-dir fails fast with migration guidance"
set +e
ui_out=$("${CORE_AGENT}" -c "${SMOKE_CONFIG}" --provider=echo --ui 2>&1)
ui_rc=$?
set -e
if [[ "${ui_rc}" -eq 0 ]]; then
    fail "expected non-zero exit for deprecated --ui, got 0"
fi
assert_contains "ghcr.io/go-steer/mast-web" "${ui_out}"
assert_contains "--ui-dir" "${ui_out}"
pass "deprecated --ui exited ${ui_rc} with migration guidance"

log_step "15-ui-dir-auth: start token-authenticated daemon with --ui-dir"
mkdir -p "${UI_DIR}"
cat > "${UI_DIR}/index.html" <<'EOF'
<!doctype html><html><body>smoke-15-ui-ok</body></html>
EOF
TOKEN="tok_smoke15_$(openssl rand -hex 16)"
printf '%s\n' "${TOKEN}" > "${TOKEN_FILE}"
chmod 0600 "${TOKEN_FILE}"

"${CORE_AGENT}" -c "${SMOKE_CONFIG}" --provider=echo --no-repl \
    --session-db --session-db-path="${SESSION_DB}" \
    --attach-listen="127.0.0.1:${PORT}" \
    --attach-token-file="${TOKEN_FILE}" \
    --ui-dir="${UI_DIR}" \
    < /dev/null > "${LOG_FILE}" 2>&1 &
DAEMON_PID=$!

deadline=$(( $(date +%s) + 10 ))
while ! curl -s -o /dev/null --max-time 1 "${BASE}/healthz" 2>/dev/null; do
    if ! kill -0 "${DAEMON_PID}" 2>/dev/null; then
        cat "${LOG_FILE}" >&2
        fail "daemon exited unexpectedly"
    fi
    sleep 0.2
    if (( $(date +%s) > deadline )); then
        cat "${LOG_FILE}" >&2
        fail "daemon did not bind ${PORT} within 10s"
    fi
done

log_step "15-ui-dir-auth: verify /ui/ serves 200 unauthenticated and /ui redirects 301"
code=$(curl -s -o /dev/null -w '%{http_code}' "${BASE}/ui")
[[ "${code}" == "301" ]] || fail "GET /ui: expected 301, got ${code}"

body_file="${SMOKE_DIR}/ui-index.html"
code=$(curl -s -o "${body_file}" -w '%{http_code}' "${BASE}/ui/")
[[ "${code}" == "200" ]] || fail "GET /ui/: expected 200, got ${code}"
assert_contains "smoke-15-ui-ok" "$(cat "${body_file}")"
pass "GET /ui (301) and GET /ui/ (200) served without bearer token"

log_step "15-ui-dir-auth: verify POST /ui/ returns 405"
code=$(curl -s -X POST -o /dev/null -w '%{http_code}' "${BASE}/ui/")
[[ "${code}" == "405" ]] || fail "POST /ui/: expected 405, got ${code}"
pass "POST /ui/ rejected with 405"

log_step "15-ui-dir-auth: verify /sessions and /ui/../sessions require bearer auth"
code=$(curl -s -o /dev/null -w '%{http_code}' "${BASE}/sessions")
[[ "${code}" == "401" ]] || fail "unauthenticated GET /sessions: expected 401, got ${code}"

code=$(curl -s --path-as-is -o /dev/null -w '%{http_code}' "${BASE}/ui/../sessions")
[[ "${code}" == "401" ]] || fail "unauthenticated GET /ui/../sessions: expected 401, got ${code}"

code=$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer ${TOKEN}" "${BASE}/sessions")
[[ "${code}" == "200" ]] || fail "authenticated GET /sessions: expected 200, got ${code}"
pass "API routes and traversal paths stay gated by bearer auth"

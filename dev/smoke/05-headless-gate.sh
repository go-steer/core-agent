#!/usr/bin/env bash
# Smoke: headless (no TTY on stdin) without --yolo gets the
# ErrNoPrompter error message that points at --yolo and the
# config option, rather than silently hanging or producing a
# vague failure.
#
# Verifies v1.1.0's wiring:
#   - permissions.FromConfig + the TTY-aware resolveGatePrompter
#     in cmd/core-agent return nil prompter when stdin isn't a TTY
#   - permissions/gate.go's ErrNoPrompter wrap message still
#     names --yolo as a bypass option
#
# Required env: GOOGLE_CLOUD_PROJECT + ADC
# (any provider works; using Vertex to share creds with 02–04)

set -euo pipefail
source "$(dirname "$0")/_common.sh"
require_env GOOGLE_CLOUD_PROJECT
build_core_agent
pristine_config
unset GEMINI_API_KEY GOOGLE_API_KEY

log_step "headless-gate: bash call without --yolo surfaces helpful error"
# Pipe stdin so the process runs without a TTY (runner.IsTerminal uses
# term.IsTerminal and returns false for pipes and /dev/null alike), giving
# the headless behavior CI and daemon callers see.
#
# We accept any of the headless gating signals since all prove the call
# never ran without operator approval:
#   (a) "awaiting_operator_approval" / "parked pending operator approval" — durable write gate
#   (b) "interactive approval required" — the legacy ErrNoPrompter path
#   (c) "stdin prompter: EOF"           — wired-prompter-with-no-input fallback
#
# The probe must be a command the gate would ASK about. `echo` used to
# be the probe, but the default read_only bundle (use_builtin_allow)
# auto-allows `bash:echo *`, so the call simply ran and this smoke
# failed on a gate that was working. `touch` is in no bundle, and the
# marker it would create doubles as proof the call never ran.
marker="${TMPDIR:-/tmp}/core-agent-smoke-05-${RANDOM}${RANDOM}"
rm -f "${marker}"
output=$(
    echo "" | (
        GOOGLE_GENAI_USE_VERTEXAI=true \
        GOOGLE_CLOUD_LOCATION="${GOOGLE_CLOUD_LOCATION:-global}" \
        timeout 60 "${CORE_AGENT}" -c "${SMOKE_CONFIG}" --provider=vertex \
            -p "Use the bash tool to run exactly: touch ${marker}   If bash refuses, tell me exactly what error it returned." 2>&1
    )
)
echo "${output}"

if [[ -e "${marker}" ]]; then
    rm -f "${marker}"
    fail "headless bash ran touch without approval (${marker} was created)"
fi

# Any of the headless refusal signals proves the headless path is gated:
#   - durable write gate park ("awaiting_operator_approval" / "parked pending operator approval")
#   - legacy ErrNoPrompter path ("interactive approval required" + --yolo hint)
#   - stdin prompter EOF fallback
if grep -q -E -- "awaiting_operator_approval|parked pending operator approval" <<<"${output}"; then
    pass "headless gate durably parked mutating bash call without approval"
elif grep -q -F -- "interactive approval required" <<<"${output}"; then
    assert_contains "--yolo" "${output}"
    pass "headless gate error mentions --yolo bypass (ErrNoPrompter path)"
elif grep -q -F -- "stdin prompter: EOF" <<<"${output}"; then
    pass "headless gate refused with EOF (wired prompter could not read)"
else
    fail "expected durable write-gate park, ErrNoPrompter, or EOF signal; none found"
fi

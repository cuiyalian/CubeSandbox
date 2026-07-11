#!/usr/bin/env bash
set -euo pipefail

: "${CUBE_API_BINARY:?set CUBE_API_BINARY to the test cube-api binary}"
: "${CUBE_RUNTIME_ENV:?set CUBE_RUNTIME_ENV to the one-click environment file}"
: "${WEBHOOK_RECEIVER:?set WEBHOOK_RECEIVER to receiver.py}"

TEST_DIR="${WEBHOOK_TEST_DIR:-/tmp/cube-webhook-test}"
TEMPLATE_ID="${WEBHOOK_TEST_TEMPLATE_ID:-wecom-ds-openclaw}"
API_PID=""
RECEIVER_PID=""

cleanup() {
  [[ -n "${API_PID}" ]] && kill "${API_PID}" 2>/dev/null || true
  [[ -n "${RECEIVER_PID}" ]] && kill "${RECEIVER_PID}" 2>/dev/null || true
}
trap cleanup EXIT

rm -rf "${TEST_DIR}"
mkdir -p "${TEST_DIR}"

export CUBE_WEBHOOK_SECRET="cube-webhook-integration-test"
export PORT=9010
PYTHONUNBUFFERED=1 python3 "${WEBHOOK_RECEIVER}" >"${TEST_DIR}/receiver.log" 2>&1 &
RECEIVER_PID=$!

set -a
source "${CUBE_RUNTIME_ENV}"
set +a
export CUBE_API_BIND="127.0.0.1:3001"
export CUBE_API_WEBHOOK_ENDPOINTS='[{"url":"http://127.0.0.1:9010/webhooks/cube","events":["sandbox.created","sandbox.deleted","sandbox.paused","sandbox.resumed"],"secret":"cube-webhook-integration-test"}]'
"${CUBE_API_BINARY}" >"${TEST_DIR}/cube-api.log" 2>&1 &
API_PID=$!

for _ in $(seq 1 30); do
  curl -fsS http://127.0.0.1:3001/health >/dev/null && break
  sleep 1
done
curl -fsS http://127.0.0.1:3001/health >/dev/null

create_body=$(printf '{"templateID":"%s","timeout":300,"allow_internet_access":true}' "${TEMPLATE_ID}")
create_response=$(curl -fsS -X POST http://127.0.0.1:3001/sandboxes -H 'content-type: application/json' --data "${create_body}")
printf '%s\n' "${create_response}" >"${TEST_DIR}/create-response.json"
sandbox_id=$(printf '%s' "${create_response}" | python3 -c 'import json,sys; print(json.load(sys.stdin)["sandboxID"])')

curl -fsS -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:3001/sandboxes/${sandbox_id}/pause" | grep -qx '204'
curl -fsS -o /dev/null -w '%{http_code}' -X POST "http://127.0.0.1:3001/sandboxes/${sandbox_id}/resume" -H 'content-type: application/json' --data '{}' | grep -qx '201'
curl -fsS -o /dev/null -w '%{http_code}' -X DELETE "http://127.0.0.1:3001/sandboxes/${sandbox_id}" | grep -qx '204'

for _ in $(seq 1 30); do
  if python3 - "${TEST_DIR}/receiver.log" "${sandbox_id}" <<'PY'
import json
import sys

path, sandbox_id = sys.argv[1:]
expected = {"sandbox.created", "sandbox.paused", "sandbox.resumed", "sandbox.deleted"}
seen = set()
for line in open(path, encoding="utf-8"):
    try:
        event = json.loads(line)
    except json.JSONDecodeError:
        continue
    if event.get("sandbox_id") == sandbox_id:
        seen.add(event.get("event"))
missing = expected - seen
if missing:
    raise SystemExit("missing events: " + ", ".join(sorted(missing)))
PY
  then
    echo "Webhook lifecycle verification passed for ${sandbox_id}"
    exit 0
  fi
  sleep 1
done

echo "Webhook event verification timed out; inspect ${TEST_DIR}" >&2
exit 1

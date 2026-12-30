#!/usr/bin/env bash
# Runs the langchain-sandrpod tests, langchain's sandbox conformance suite
# included, against a real server and a real agent on this machine.
#
# Needs Go and a Python environment with the package and its test group:
#   pip install -e pkg/sdk/python/langchain_sandrpod
#   pip install --group pkg/sdk/python/langchain_sandrpod/pyproject.toml:test
#
# PYTHON=...            interpreter to use (default: python3)
# SERVER_BIN, AGENT_BIN prebuilt binaries to use instead of building
# Extra arguments go to pytest.
set -euo pipefail
cd "$(dirname "$0")/.."

PYTHON=${PYTHON:-python3}
work=$(mktemp -d)
pids=()
cleanup() {
  for pid in ${pids[@]+"${pids[@]}"}; do kill "$pid" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT

if [ -z "${SERVER_BIN:-}" ]; then
  SERVER_BIN=$work/server
  CGO_ENABLED=0 go build -o "$SERVER_BIN" ./cmd/server
fi
if [ -z "${AGENT_BIN:-}" ]; then
  AGENT_BIN=$work/agent
  CGO_ENABLED=0 go build -o "$AGENT_BIN" ./cmd/agent
fi

port=$("$PYTHON" -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])')
export SANDRPOD_API_URL=http://127.0.0.1:$port SANDRPOD_TEST_SANDBOX=conformance
token=$("$PYTHON" -c 'import secrets; print(secrets.token_hex(16))')
mkdir -p "$work/ws" "$work/home"

# HOME is redirected so the agent cannot touch the real ~/.sandrpod.
HOME=$work/home SANDRPOD_TOKEN=$token "$SERVER_BIN" -port "$port" >"$work/server.log" 2>&1 &
pids+=($!)
HOME=$work/home SANDRPOD_TOKEN=$token "$AGENT_BIN" -api-url "$SANDRPOD_API_URL" \
  -name "$SANDRPOD_TEST_SANDBOX" -work-dir "$work/ws" -state-dir "$work/state" \
  >"$work/agent.log" 2>&1 &
pids+=($!)

export SANDRPOD_API_TOKEN=$token
ready=
for _ in $(seq 60); do
  if curl -fsS -H "Authorization: Bearer $token" \
      "$SANDRPOD_API_URL/api/v1/sandboxes/$SANDRPOD_TEST_SANDBOX/toolbox/files" >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 0.5
done
if [ -z "$ready" ]; then
  echo "the sandbox never came up" >&2
  tail -n 30 "$work/server.log" "$work/agent.log" >&2
  exit 1
fi

cd pkg/sdk/python/langchain_sandrpod
"$PYTHON" -m pytest "$@"

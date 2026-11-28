#!/usr/bin/env bash
# Starts the Managed Agents Layer locally:
#   docker compose (profile "platform"): Postgres, Jaeger, egress :8300,
#   vault :8320, fakeapi :8310; on the host: scripted-model :8090 and
#   agentd :8200 (restarted if it dies, like a supervisor would).
# Usage: ./scripts/up.sh [--real-model]     Ctrl-C stops the host processes.
#   --real-model  use the Messages API Layer (start ../api/scripts/up.sh
#                 --real-model first) for the model and for API-key auth.
set -euo pipefail
cd "$(dirname "$0")/.."
export GOTOOLCHAIN=local
REAL=0; [[ "${1:-}" == "--real-model" ]] && REAL=1

if [[ ! -s .dev.env ]]; then
  rnd() { openssl rand -hex 24; }
  cat > .dev.env <<ENV
AGENTS_TOKEN_KEY=$(openssl rand -hex 32)
VAULT_MASTER_KEY=$(openssl rand -base64 32)
VAULT_AGENTD_TOKEN=$(rnd)
VAULT_EGRESS_TOKEN=$(rnd)
FAKEAPI_TOKENS=demo-$(rnd)
AGENTS_DEV_KEY=sk-dev-$(rnd)
ENV
  chmod 600 .dev.env
  echo "wrote .dev.env"
fi
set -a; source .dev.env; set +a
./scripts/gen-ca.sh

docker build -q -t agents-sandbox sandbox >/dev/null
docker compose --profile platform up -d --build --wait
mkdir -p bin
go build -o bin/agentd ./agentd
go build -o bin/scripted-model ./scriptedmodel

pids=()
cleanup() {
  kill "${pids[@]}" 2>/dev/null || true
  [[ -s bin/agentd.pid ]] && kill "$(cat bin/agentd.pid)" 2>/dev/null || true
  wait 2>/dev/null || true
  rm -f bin/agentd.pid
  # Session sandboxes outlive agentd restarts by design; not the whole stack.
  docker ps -aq --filter label=agents.sandbox=1 | xargs -r docker rm -f >/dev/null
}
trap cleanup EXIT INT TERM
wait_port() { for _ in $(seq 1 120); do (echo >"/dev/tcp/127.0.0.1/$1") 2>/dev/null && return; sleep 0.5; done; echo "port $1 never opened" >&2; exit 1; }

AGENTD_ARGS=(--sandbox-network platform_sandbox-net --ca-file "$PWD/ca/ca.pem")
if (( REAL )); then
  source ../api/target/dev-keys.env   # PLATFORM_API_KEY from ../api/scripts/up.sh
  export MODEL_API_KEY=$PLATFORM_API_KEY
  AGENTD_ARGS+=(--model-url http://127.0.0.1:8080 --model smollm2-135m-instruct --auth-addr 127.0.0.1:8101)
  API_KEY=$PLATFORM_API_KEY
else
  bin/scripted-model --script scriptedmodel/demo.json & pids+=($!)
  wait_port 8090
  AGENTD_ARGS+=(--dev-keys "$AGENTS_DEV_KEY=demo")
  API_KEY=$AGENTS_DEV_KEY
fi
export VAULT_URL=http://127.0.0.1:8320 OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4317

# Supervisor loop: crash-demo.sh kills agentd (bin/agentd.pid); it comes back.
(
  trap 'exit 0' TERM
  while true; do
    bin/agentd serve "${AGENTD_ARGS[@]}" & echo $! > bin/agentd.pid
    wait $! || true
    sleep 1
  done
) & pids+=($!)
wait_port 8200

curl -fsS -X PUT http://127.0.0.1:8200/v1/integrations/fakeapi -H "x-api-key: $API_KEY" \
  -H 'content-type: application/json' -d "{\"token\":\"${FAKEAPI_TOKENS%%,*}\"}"
echo "export AGENTS_API_KEY=$API_KEY" > bin/dev-keys.env

echo
echo "agents up: agentd http://127.0.0.1:8200   Jaeger UI http://127.0.0.1:16686   (Ctrl-C to stop)"
echo "API key in agents/bin/dev-keys.env;  try ./scripts/demo.sh"
wait

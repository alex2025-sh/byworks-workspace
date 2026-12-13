#!/usr/bin/env bash
# The same test environment without Docker: builds both binaries, starts the
# mock and the plugin on 19090 / 18080, runs e2e.sh, then stops both.
# Set MYSQL_DSN (e.g. 'gift:gift@tcp(127.0.0.1:3306)/giftrequest?parseTime=true')
# to use MySQL; without it the plugin keeps data in memory.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
server=$(cd "$here/../.." && pwd)
bin=$(mktemp -d)
logs=${LOG_DIR:-$bin}

export GATEWAY_TOKEN=test-gateway ITSM_API_TOKEN=test-itsm-api VIPOPS_API_TOKEN=test-vipops-api \
  ITSM_CALLBACK_TOKEN=test-itsm-callback VIPOPS_CALLBACK_TOKEN=test-vipops-callback JOB_TOKEN=test-job

(cd "$server" && go build -o "$bin/request-gift" ./cmd/request-gift && go build -o "$bin/mock-external" ./cmd/mock-external)

MOCK_LISTEN_ADDR=127.0.0.1:19090 PLUGIN_BASE_URL=http://127.0.0.1:18080 MOCK_VIPOPS_PENDING_QUERIES=1 \
  "$bin/mock-external" >"$logs/mock-external.log" 2>&1 &
mock=$!
LISTEN_ADDR=127.0.0.1:18080 PLATFORM_ADAPTERS=http \
  ITSM_BASE_URL=http://127.0.0.1:19090/itsm VIPOPS_BASE_URL=http://127.0.0.1:19090/vipops \
  MYSQL_DSN="${MYSQL_DSN:-}" MYSQL_AUTO_MIGRATE=true SERVICE_VERSION=local-test \
  "$bin/request-gift" >"$logs/request-gift.log" 2>&1 &
plugin=$!
trap 'kill $plugin $mock 2>/dev/null || true; wait 2>/dev/null || true' EXIT

for _ in $(seq 1 50); do
  curl -fsS http://127.0.0.1:18080/readyz >/dev/null 2>&1 && curl -fsS http://127.0.0.1:19090/healthz >/dev/null 2>&1 && break
  sleep 0.2
done

"$here/e2e.sh"
echo "logs: $logs"

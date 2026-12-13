#!/usr/bin/env bash
# Drives the request-gift test environment through three flows:
#   A. task-dev-1: direct dispatch -> heartbeat -> SUCCESS
#   B. task-dev-2: ITSM ticket -> approved in mock ITSM -> dispatch -> SUCCESS
#   C. task-dev-2: ITSM ticket -> rejected in mock ITSM -> REJECTED
# Needs only bash and curl. Defaults match docker-compose.yml and run-local.sh.
set -euo pipefail

PLUGIN=${PLUGIN:-http://127.0.0.1:18080}
MOCK=${MOCK:-http://127.0.0.1:19090}
GATEWAY_TOKEN=${GATEWAY_TOKEN:-test-gateway}
JOB_TOKEN=${JOB_TOKEN:-test-job}
RUN=$(date +%s)-$$

RM=(-H "X-Bywork-Gateway-Token: $GATEWAY_TOKEN" -H "X-Bywork-Actor-Id: rm-dev" -H "X-Bywork-Actor-Kind: rm"
    -H "X-Bywork-Actor-Permissions: vip.gift.request" -H "X-Bywork-Gesture: click" -H "Content-Type: application/json")

jget() { sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p" | head -1; }
die() { echo "FAIL: $*" >&2; exit 1; }
step() { printf '\n== %s\n' "$*"; }

fields() {
  printf '{"uid":"%s","gift_type":"BIRTHDAY","gift_item":"Tea set","amount_usd":120,"recipient_name":"Demo VIP","delivery_contact":"on file","reason":"Birthday"}' "$1"
}

submit() { # task uid -> response body
  curl -fsS "${RM[@]}" -X POST "$PLUGIN/v1/tasks/$1/gift-request/submit" \
    -d "{\"idempotency_key\":\"e2e-$RUN-$1-$3\",\"fields\":$(fields "$2")}"
}
state_of() { curl -fsS "${RM[@]}" "$PLUGIN/v1/gift-requests/$1" | jget state; }
poll() { curl -fsS -X POST -H "Authorization: Bearer $JOB_TOKEN" "$PLUGIN/v1/jobs/poll-dispatch" >/dev/null; }

wait_for() { # id state
  local s
  for _ in $(seq 1 10); do
    s=$(state_of "$1")
    [ "$s" = "$2" ] && { echo "   $1 -> $s"; return 0; }
    poll; sleep 1
  done
  die "$1 stuck in $s, wanted $2"
}

decide() { # ticket decision
  local out
  out=$(curl -fsS -X POST "$MOCK/itsm/mock/tickets/$1/decision" -H "Content-Type: application/json" \
    -d "{\"decision\":\"$2\",\"level\":\"COE\",\"reason\":\"e2e\"}")
  echo "$out" | grep -q '"plugin_status":200' || die "plugin did not accept the ITSM callback: $out"
}

step "health"
curl -fsS "$PLUGIN/readyz" >/dev/null || die "plugin not ready at $PLUGIN"
curl -fsS "$MOCK/healthz" >/dev/null || die "mock not up at $MOCK"
echo "   ok"

step "A. direct dispatch (task-dev-1)"
r=$(submit task-dev-1 U-DEV-1 a); id=$(echo "$r" | jget id); s=$(echo "$r" | jget state)
echo "   submitted $id -> $s"
[ "$s" = DISPATCH_PENDING ] || [ "$s" = SUCCESS ] || die "unexpected state: $r"
wait_for "$id" SUCCESS

step "B. ITSM approval (task-dev-2)"
r=$(submit task-dev-2 U-DEV-2 b); id=$(echo "$r" | jget id); t=$(echo "$r" | jget itsm_ticket_id)
[ "$(echo "$r" | jget state)" = PENDING_APPROVAL ] || die "expected PENDING_APPROVAL: $r"
echo "   submitted $id -> PENDING_APPROVAL, ticket $t"
decide "$t" APPROVED
wait_for "$id" SUCCESS

step "C. ITSM rejection (task-dev-2)"
r=$(submit task-dev-2 U-DEV-2 c); id=$(echo "$r" | jget id); t=$(echo "$r" | jget itsm_ticket_id)
[ "$(echo "$r" | jget state)" = PENDING_APPROVAL ] || die "expected PENDING_APPROVAL: $r"
decide "$t" REJECTED
wait_for "$id" REJECTED

printf '\nall flows passed\n'

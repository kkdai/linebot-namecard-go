#!/usr/bin/env bash
# Local smoke test for linebot-namecard-go.
#
# Starts the server locally with FAKE credentials, sends LINE webhook requests
# signed with the fake ChannelSecret (X-Line-Signature = base64(HMAC-SHA256)),
# and verifies:
#   - GET / health check returns 200
#   - correctly signed text / postback(add_backside) / imageSet events return 200
#   - bad / missing signature and malformed body are rejected (400)
#   - the server process is still alive afterwards
#   - the server log has no panic / fatal error / data race
#
# External calls (LINE API, Gemini/Vertex AI, Firestore) are EXPECTED to fail:
# a throwaway service-account JSON with a random key and a token_uri pointing to
# 127.0.0.1:9 is generated, so no real Google credentials (ADC / gcloud) are used
# and no real data can be touched. No real secrets are stored in this script.
#
# Usage:
#   scripts/local_test.sh                    # go build (-race) + run binary
#   WEBHOOK_ASYNC=true scripts/local_test.sh # run with async webhook processing (or ASYNC=1)
#   MODE=docker scripts/local_test.sh        # docker build + docker run
#   DOCKER_BUILD=1 scripts/local_test.sh     # go mode, plus verify `docker build`
#   PORT=18080 RACE=0 KEEP_LOGS=1 scripts/local_test.sh
#
# Exit code: 0 = all checks passed, 1 = at least one check failed.

set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
MODE="${MODE:-go}"
PORT="${PORT:-18080}"
RACE="${RACE:-1}"
DOCKER_BUILD="${DOCKER_BUILD:-0}"
KEEP_LOGS="${KEEP_LOGS:-0}"
IMAGE_TAG="${IMAGE_TAG:-linebot-namecard-go:localtest}"
REQ_TIMEOUT="${REQ_TIMEOUT:-60}"
WEBHOOK_ASYNC="${WEBHOOK_ASYNC:-}"
if [[ "${ASYNC:-0}" == "1" && -z "$WEBHOOK_ASYNC" ]]; then
  WEBHOOK_ASYNC="true"
fi

# Fake values only. Never put real secrets here.
FAKE_SECRET="local-test-fake-channel-secret"
FAKE_TOKEN="local-test-fake-channel-access-token"
FAKE_PROJECT="local-test-fake-project"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/namecard-localtest.XXXXXX")"
LOG="$WORK/server.log"
BIN="$WORK/server"
CONTAINER=""
SERVER_PID=""
PASS=0
FAIL=0

c_green=$'\033[32m'; c_red=$'\033[31m'; c_yellow=$'\033[33m'; c_reset=$'\033[0m'
pass() { PASS=$((PASS + 1)); echo "${c_green}PASS${c_reset} $*"; }
fail() { FAIL=$((FAIL + 1)); echo "${c_red}FAIL${c_reset} $*"; }
warn() { echo "${c_yellow}WARN${c_reset} $*"; }
info() { echo "---- $*"; }

cleanup() {
  if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill -TERM "$SERVER_PID" 2>/dev/null
    for _ in $(seq 1 20); do kill -0 "$SERVER_PID" 2>/dev/null || break; sleep 0.25; done
    kill -KILL "$SERVER_PID" 2>/dev/null || true
  fi
  if [[ -n "$CONTAINER" ]]; then
    docker logs "$CONTAINER" >"$LOG" 2>&1 || true
    docker rm -f "$CONTAINER" >/dev/null 2>&1 || true
  fi
  if [[ "$KEEP_LOGS" == "1" ]]; then
    echo "Logs kept in $WORK"
  else
    rm -rf "$WORK"
  fi
}
trap cleanup EXIT

need() { command -v "$1" >/dev/null 2>&1 || { echo "missing required tool: $1"; exit 1; }; }
need curl; need openssl; need base64

sign() { printf '%s' "$1" | openssl dgst -sha256 -hmac "$FAKE_SECRET" -binary | base64 | tr -d '\n'; }

# Throwaway service account so no real ADC is ever picked up.
make_fake_credentials() {
  openssl genrsa -out "$WORK/fake.pem" 2048 >/dev/null 2>&1
  local key
  key="$(awk '{printf "%s\\n", $0}' "$WORK/fake.pem")"
  cat >"$WORK/fake-sa.json" <<EOF
{
  "type": "service_account",
  "project_id": "$FAKE_PROJECT",
  "private_key_id": "0000000000000000000000000000000000000000",
  "private_key": "$key",
  "client_email": "local-test@$FAKE_PROJECT.iam.gserviceaccount.com",
  "client_id": "000000000000000000000",
  "auth_uri": "http://127.0.0.1:9/auth",
  "token_uri": "http://127.0.0.1:9/token"
}
EOF
}

# ---------- webhook payloads ----------
now_ms() { echo "$(( $(date +%s) * 1000 ))"; }
event_common() { # $1 = event id suffix
  printf '"mode":"active","timestamp":%s,"source":{"type":"user","userId":"Ulocaltest0000000000000000000001"},"webhookEventId":"01LOCALTEST%s","deliveryContext":{"isRedelivery":false}' "$(now_ms)" "$1"
}
body_text() {
  printf '{"destination":"Ulocaltestbot","events":[{"type":"message","replyToken":"local-test-reply-text",%s,"message":{"type":"text","id":"100000000001","quoteToken":"q1","text":"幫我查一下王大明"}}]}' "$(event_common TEXT)"
}
body_postback() {
  printf '{"destination":"Ulocaltestbot","events":[{"type":"postback","replyToken":"local-test-reply-postback",%s,"postback":{"data":"action=add_backside&card_id=local-test-card-id"}}]}' "$(event_common POSTBACK)"
}
body_imageset() { # two images of one imageSet in a single request (exercises goroutine path)
  local c1 c2
  c1="$(event_common IMG1)"; c2="$(event_common IMG2)"
  printf '{"destination":"Ulocaltestbot","events":[{"type":"message","replyToken":"local-test-reply-img1",%s,"message":{"type":"image","id":"100000000011","quoteToken":"q2","contentProvider":{"type":"line"},"imageSet":{"id":"local-test-set","index":1,"total":2}}},{"type":"message","replyToken":"local-test-reply-img2",%s,"message":{"type":"image","id":"100000000012","quoteToken":"q3","contentProvider":{"type":"line"},"imageSet":{"id":"local-test-set","index":2,"total":2}}}]}' "$c1" "$c2"
}
body_empty() { printf '{"destination":"Ulocaltestbot","events":[]}'; }

# post <name> <body> <signature|""> <expected status>
post() {
  local name="$1" body="$2" sig="$3" want="$4" code
  local -a hdr=(-H "Content-Type: application/json")
  [[ -n "$sig" ]] && hdr+=(-H "X-Line-Signature: $sig")
  code="$(curl -s -o "$WORK/resp.txt" -w '%{http_code}' --max-time "$REQ_TIMEOUT" \
    -X POST "${hdr[@]}" --data-binary "$body" "http://127.0.0.1:$PORT/")"
  if [[ "$code" == "$want" ]]; then
    pass "$name -> HTTP $code"
  else
    fail "$name -> HTTP $code (want $want) body: $(head -c 200 "$WORK/resp.txt")"
  fi
}

server_alive() {
  if [[ -n "$CONTAINER" ]]; then
    [[ "$(docker inspect -f '{{.State.Running}}' "$CONTAINER" 2>/dev/null)" == "true" ]]
  else
    kill -0 "$SERVER_PID" 2>/dev/null
  fi
}

current_log() {
  if [[ -n "$CONTAINER" ]]; then docker logs "$CONTAINER" 2>&1; else cat "$LOG"; fi
}

wait_ready() {
  for _ in $(seq 1 120); do
    if curl -s -o /dev/null --max-time 2 "http://127.0.0.1:$PORT/"; then return 0; fi
    server_alive || return 1
    sleep 0.5
  done
  return 1
}

docker_build() {
  if ! command -v docker >/dev/null 2>&1; then
    warn "docker not installed: skipping docker build"
    return 2
  fi
  info "docker build -t $IMAGE_TAG"
  if docker build -t "$IMAGE_TAG" "$ROOT" >"$WORK/docker-build.log" 2>&1; then
    pass "docker build"
    return 0
  fi
  tail -30 "$WORK/docker-build.log"
  fail "docker build"
  return 1
}

# ---------- start server ----------
cd "$ROOT" || exit 1
make_fake_credentials

if lsof -iTCP:"$PORT" -sTCP:LISTEN >/dev/null 2>&1; then
  echo "port $PORT already in use; set PORT=<free port>"; exit 1
fi

if [[ "$MODE" == "docker" ]]; then
  docker_build || { echo "docker mode requires a working docker build"; exit 1; }
  info "docker run on :$PORT"
  CONTAINER="namecard-localtest-$$"
  docker run -d --name "$CONTAINER" -p "127.0.0.1:$PORT:8080" \
    -e ChannelSecret="$FAKE_SECRET" -e ChannelAccessToken="$FAKE_TOKEN" \
    -e PROJECT_ID="$FAKE_PROJECT" -e PORT=8080 \
    -e WEBHOOK_ASYNC="$WEBHOOK_ASYNC" \
    -e GOOGLE_APPLICATION_CREDENTIALS_JSON="$(cat "$WORK/fake-sa.json")" \
    -e GOOGLE_APPLICATION_CREDENTIALS=/fake-sa.json \
    -v "$WORK/fake-sa.json:/fake-sa.json:ro" \
    "$IMAGE_TAG" >/dev/null || { fail "docker run"; exit 1; }
else
  if [[ "$DOCKER_BUILD" == "1" ]]; then docker_build; fi
  info "go build ./cmd/server (race=$RACE)"
  build_flags=()
  [[ "$RACE" == "1" ]] && build_flags+=(-race)
  if ! go build "${build_flags[@]}" -o "$BIN" ./cmd/server 2>"$WORK/build.log"; then
    cat "$WORK/build.log"; fail "go build ./cmd/server"; exit 1
  fi
  pass "go build ./cmd/server"
  info "starting server on :$PORT (webhook_async=${WEBHOOK_ASYNC:-false}, log: $LOG)"
  env -i PATH="$PATH" HOME="$WORK" TMPDIR="$WORK" \
    CLOUDSDK_CONFIG="$WORK/gcloud" \
    ChannelSecret="$FAKE_SECRET" ChannelAccessToken="$FAKE_TOKEN" \
    PROJECT_ID="$FAKE_PROJECT" PORT="$PORT" \
    WEBHOOK_ASYNC="$WEBHOOK_ASYNC" \
    GOOGLE_APPLICATION_CREDENTIALS="$WORK/fake-sa.json" \
    GOOGLE_APPLICATION_CREDENTIALS_JSON="$(cat "$WORK/fake-sa.json")" \
    GORACE="halt_on_error=0" \
    "$BIN" >"$LOG" 2>&1 &
  SERVER_PID=$!
fi

if wait_ready; then
  pass "server started and listening on :$PORT"
else
  fail "server did not become ready"
  echo "----- server log -----"; current_log | tail -50
  exit 1
fi

# ---------- requests ----------
code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 "http://127.0.0.1:$PORT/")"
[[ "$code" == "200" ]] && pass "GET / health -> HTTP 200" || fail "GET / health -> HTTP $code"

b="$(body_text)";      post "text event (valid signature)"              "$b" "$(sign "$b")" 200
b="$(body_postback)";  post "postback add_backside (valid signature)"   "$b" "$(sign "$b")" 200
b="$(body_imageset)";  post "imageSet 2 images (valid signature)"       "$b" "$(sign "$b")" 200
b="$(body_empty)";     post "empty events / verify (valid signature)"   "$b" "$(sign "$b")" 200
b="$(body_text)";      post "text event (WRONG signature)"              "$b" "$(printf 'x%.0s' {1..10} | base64)" 400
b="$(body_text)";      post "text event (signature for other body)"     "$b" "$(sign "${b}tampered")" 400
b="$(body_text)";      post "text event (MISSING signature)"            "$b" "" 400
b='{not-json';         post "malformed JSON (valid signature)"          "$b" "$(sign "$b")" 400

code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 5 -X PUT "http://127.0.0.1:$PORT/")"
[[ "$code" == "405" ]] && pass "PUT / -> HTTP 405" || fail "PUT / -> HTTP $code (want 405)"

sleep 1
if server_alive; then pass "server still running after all requests"; else fail "server process exited"; fi

# ---------- log checks ----------
LOG_TEXT="$(current_log)"
if grep -E -q 'panic:|fatal error:|goroutine [0-9]+ \[running\]' <<<"$LOG_TEXT"; then
  fail "server log contains panic"; grep -n -E -A5 'panic:|fatal error:' <<<"$LOG_TEXT" | head -40
else
  pass "no panic in server log"
fi
if grep -q 'WARNING: DATA RACE' <<<"$LOG_TEXT"; then
  fail "race detector reported a DATA RACE"; grep -n -A20 'WARNING: DATA RACE' <<<"$LOG_TEXT" | head -60
else
  pass "no data race reported"
fi
for pat in 'Error handling text event' 'Error handling postback event' 'Error handling image event'; do
  if grep -E -q "$pat" <<<"$LOG_TEXT"; then
    pass "expected external-failure log present: /$pat/"
  else
    warn "no log matching /$pat/ (external failure may have been swallowed silently)"
  fi
done

echo
echo "----- server log (last 40 lines) -----"
tail -40 <<<"$LOG_TEXT"
echo "--------------------------------------"
echo "Result: ${PASS} passed, ${FAIL} failed"
[[ "$FAIL" -eq 0 ]]

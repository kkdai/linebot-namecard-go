#!/usr/bin/env bash
# Driver for the namecard LINE bot: real server binary + local fakes for LINE, Gemini and OAuth,
# data in process memory (NAMECARD_MEMORY_ONLY=1). No real credentials, no network beyond 127.0.0.1.
#
#   verify.sh launch                     build, start fakes + server, wait until usable
#   verify.sh doctor                     read-only health check of the running instance
#   verify.sh text <label> <text>        send a signed text webhook, print the bot's replies
#   verify.sh postback <label> <data>    send a signed postback (data like "action=show_help")
#   verify.sh image <label> [a|b]        send a signed single-image webhook; fake OCR returns card a (王大明,
#                                        default) or b (李小華)
#   verify.sh card-id <name>             print the card_id of the newest flex card whose altText contains <name>
#   verify.sh cleanup                    stop what launch started; evidence is kept
#
# Env: VERIFY_USER (default Uverifyuser00000000000000000001), PORT (default 18090),
#      RACE=0 to build without -race, REPLY_WAIT seconds (default 15).
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ROOT="$(cd "$HERE/../../.." && pwd)"
RUN="$HERE/.run"           # scratch: removed by cleanup
EVID_ROOT="$HERE/evidence" # proof: never removed by cleanup
STATE="$RUN/state.env"
SECRET="verify-fake-channel-secret"
TOKEN="verify-fake-channel-access-token"
PROJECT="verify-fake-project"
USER_ID="${VERIFY_USER:-Uverifyuser00000000000000000001}"
REPLY_WAIT="${REPLY_WAIT:-15}"

die() { echo "verify: $*" >&2; exit 1; }
load_state() { [[ -f "$STATE" ]] || die "no running instance (run: verify.sh launch)"; . "$STATE"; }
alive() { [[ -n "${1:-}" ]] && kill -0 "$1" 2>/dev/null; }
sign() { printf '%s' "$1" | openssl dgst -sha256 -hmac "$SECRET" -binary | base64 | tr -d '\n'; }
captured_count() { curl -s --max-time 3 "http://127.0.0.1:$FAKE_PORT/__captured" | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))'; }

cmd_launch() {
  if [[ -f "$STATE" ]]; then
    . "$STATE"
    if alive "${SERVER_PID:-}" || alive "${FAKE_PID:-}"; then
      die "an instance from this worktree is already running (pid ${SERVER_PID:-?}); run cleanup first. Not double-driving."
    fi
    rm -rf "$RUN"
  fi
  local port="${PORT:-18090}"
  if lsof -iTCP:"$port" -sTCP:LISTEN >/dev/null 2>&1; then die "port $port is in use; set PORT=<free port>"; fi
  mkdir -p "$RUN/home" "$EVID_ROOT"
  local run_id; run_id="$(date +%Y%m%d-%H%M%S)"
  local evid="$EVID_ROOT/$run_id"
  mkdir -p "$evid/steps"

  ( cd "$ROOT" && go build -o "$RUN/fakes" ./.claude/skills/verify/fakes ) || die "build fakes failed"
  local flags=(); [[ "${RACE:-1}" == "1" ]] && flags+=(-race)
  ( cd "$ROOT" && go build ${flags[@]+"${flags[@]}"} -o "$RUN/server" ./cmd/server ) || die "build server failed"

  "$RUN/fakes" -out "$evid/captured.jsonl" -port-file "$RUN/fake.port" >"$RUN/fakes.log" 2>&1 &
  local fake_pid=$!
  for _ in $(seq 1 40); do [[ -s "$RUN/fake.port" ]] && break; sleep 0.25; done
  [[ -s "$RUN/fake.port" ]] || { kill "$fake_pid" 2>/dev/null; die "fakes did not start: $(cat "$RUN/fakes.log")"; }
  local fport; fport="$(cat "$RUN/fake.port")"

  # Throwaway service account whose token_uri is the local fake: no real ADC is ever used.
  openssl genrsa -out "$RUN/fake.pem" 2048 >/dev/null 2>&1
  local key; key="$(awk '{printf "%s\\n", $0}' "$RUN/fake.pem")"
  cat >"$RUN/fake-sa.json" <<JSON
{"type":"service_account","project_id":"$PROJECT","private_key_id":"0000000000000000000000000000000000000000",
 "private_key":"$key","client_email":"verify@$PROJECT.iam.gserviceaccount.com","client_id":"0",
 "auth_uri":"http://127.0.0.1:$fport/auth","token_uri":"http://127.0.0.1:$fport/token"}
JSON

  env -i PATH="$PATH" HOME="$RUN/home" TMPDIR="$RUN/home" CLOUDSDK_CONFIG="$RUN/home/gcloud" \
    ChannelSecret="$SECRET" ChannelAccessToken="$TOKEN" PROJECT_ID="$PROJECT" PORT="$port" \
    NAMECARD_MEMORY_ONLY=1 WEBHOOK_ASYNC=false \
    LINE_API_ENDPOINT="http://127.0.0.1:$fport" LINE_API_DATA_ENDPOINT="http://127.0.0.1:$fport" \
    GOOGLE_VERTEX_BASE_URL="http://127.0.0.1:$fport" \
    GOOGLE_APPLICATION_CREDENTIALS="$RUN/fake-sa.json" \
    "$RUN/server" >"$evid/server.log" 2>&1 &
  local server_pid=$!
  cat >"$STATE" <<EOF
SERVER_PID=$server_pid
FAKE_PID=$fake_pid
PORT=$port
FAKE_PORT=$fport
EVID=$evid
STEP=0
EOF
  for _ in $(seq 1 120); do
    if curl -s -o /dev/null --max-time 2 "http://127.0.0.1:$port/"; then
      echo "ready: server pid $server_pid on :$port, fakes pid $fake_pid on :$fport"
      echo "evidence dir: $evid"
      return 0
    fi
    alive "$server_pid" || { tail -20 "$evid/server.log"; cmd_cleanup >/dev/null; die "server exited during startup"; }
    sleep 0.5
  done
  cmd_cleanup >/dev/null; die "server not ready within 60s"
}

cmd_doctor() {
  load_state
  local bad=0
  ok() { echo "ok    $*"; }; no() { echo "FAIL  $*"; bad=1; }
  alive "$SERVER_PID" && ok "server pid $SERVER_PID alive" || no "server pid $SERVER_PID not running"
  alive "$FAKE_PID" && ok "fakes pid $FAKE_PID alive" || no "fakes pid $FAKE_PID not running"
  local owner; owner="$(lsof -tiTCP:"$PORT" -sTCP:LISTEN 2>/dev/null | head -1)"
  [[ "$owner" == "$SERVER_PID" ]] && ok "port $PORT owned by our server" || no "port $PORT owned by pid '${owner:-none}', not ours"
  [[ "$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "http://127.0.0.1:$PORT/")" == "200" ]] && ok "GET / -> 200" || no "GET / not 200"
  curl -s --max-time 3 "http://127.0.0.1:$FAKE_PORT/__health" | grep -q namecard-verify-fakes && ok "fakes answer /__health" || no "fakes health"
  grep -q "NAMECARD_MEMORY_ONLY set" "$EVID/server.log" && ok "server log confirms memory-only storage" || no "server not in memory-only mode (could touch real Firestore!)"
  local unk; unk="$(curl -s --max-time 3 "http://127.0.0.1:$FAKE_PORT/__captured" | python3 -c 'import json,sys; print(sum(1 for c in json.load(sys.stdin) if c["kind"]=="unknown"))')"
  [[ "$unk" == "0" ]] && ok "no unmodelled outbound requests so far" || no "$unk unmodelled outbound request(s): see $EVID/captured.jsonl"
  grep -q "WARNING: DATA RACE\|panic:" "$EVID/server.log" && no "panic/data race in server log" || ok "no panic/data race in server log"
  return $bad
}

# send <label> <json body>
send() {
  load_state
  local label="$1" body="$2" before code
  STEP=$((STEP + 1)); sed -i.bak "s/^STEP=.*/STEP=$STEP/" "$STATE" && rm -f "$STATE.bak"
  before="$(captured_count)"
  code="$(curl -s -o "$RUN/resp.txt" -w '%{http_code}' --max-time 90 -X POST -H 'Content-Type: application/json' \
    -H "X-Line-Signature: $(sign "$body")" --data-binary "$body" "http://127.0.0.1:$PORT/")"
  local out; out="$(printf '%s/steps/%02d-%s.json' "$EVID" "$STEP" "$label")"
  # The server runs sync (WEBHOOK_ASYNC=false), so replies are already captured when curl returns;
  # still poll briefly in case the handler replied from a goroutine (imageSet).
  for _ in $(seq 1 $((REPLY_WAIT * 4))); do
    [[ "$(captured_count)" -gt "$before" ]] && break; sleep 0.25
  done
  curl -s --max-time 3 "http://127.0.0.1:$FAKE_PORT/__captured" | python3 "$HERE/scripts/summarize.py" "$before" "$code" "$label" "$body" "$out"
  [[ "$code" == "200" ]] || die "webhook returned HTTP $code"
}

now_ms() { echo "$(( $(date +%s) * 1000 ))"; }
common() { printf '"mode":"active","timestamp":%s,"source":{"type":"user","userId":"%s"},"webhookEventId":"01VERIFY%s%s","deliveryContext":{"isRedelivery":false}' "$(now_ms)" "$USER_ID" "$RANDOM" "$RANDOM"; }

cmd_text() {
  local esc; esc="$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1], ensure_ascii=False))' "$2")"
  send "$1" "$(printf '{"destination":"Uverifybot","events":[{"type":"message","replyToken":"verify-reply-%s",%s,"message":{"type":"text","id":"%s","quoteToken":"q","text":%s}}]}' "$RANDOM" "$(common)" "$RANDOM$RANDOM" "$esc")"
}
cmd_postback() {
  local esc; esc="$(python3 -c 'import json,sys; print(json.dumps(sys.argv[1]))' "$2")"
  send "$1" "$(printf '{"destination":"Uverifybot","events":[{"type":"postback","replyToken":"verify-reply-%s",%s,"postback":{"data":%s}}]}' "$RANDOM" "$(common)" "$esc")"
}
cmd_image() {
  curl -s --max-time 3 -X POST "http://127.0.0.1:$FAKE_PORT/__profile?name=${2:-a}" | grep -q '"profile"' || die "unknown OCR profile '${2:-a}'"
  send "$1" "$(printf '{"destination":"Uverifybot","events":[{"type":"message","replyToken":"verify-reply-%s",%s,"message":{"type":"image","id":"%s","quoteToken":"q","contentProvider":{"type":"line"}}}]}' "$RANDOM" "$(common)" "$RANDOM$RANDOM")"
}

cmd_card_id() {
  curl -s --max-time 3 "http://127.0.0.1:$FAKE_PORT/__captured" | python3 -c '
import json, re, sys
name = sys.argv[1]
for c in reversed(json.load(sys.stdin)):
    if c["kind"] != "line.reply":
        continue
    for m in c["body"].get("messages", []):
        if m.get("type") == "flex" and name in m.get("altText", ""):
            ids = re.findall(r"card_id=([A-Za-z0-9_-]+)", json.dumps(m))
            if ids:
                print(ids[0]); sys.exit(0)
sys.exit("no flex card with altText containing " + repr(name))
' "$1"
}

cmd_cleanup() {
  [[ -f "$STATE" ]] || { echo "nothing to clean up"; return 0; }
  . "$STATE"
  for pid in "${SERVER_PID:-}" "${FAKE_PID:-}"; do
    if alive "$pid"; then
      kill -TERM "$pid" 2>/dev/null
      for _ in $(seq 1 20); do alive "$pid" || break; sleep 0.25; done
      alive "$pid" && kill -KILL "$pid" 2>/dev/null
    fi
  done
  cp "$RUN/fakes.log" "$EVID/fakes.log" 2>/dev/null
  rm -rf "$RUN"
  echo "stopped pids ${SERVER_PID:-?} ${FAKE_PID:-?}; scratch removed; evidence kept in $EVID"
}

sub="${1:-}"; shift || true
case "$sub" in
  launch) cmd_launch ;;
  doctor) cmd_doctor ;;
  text) [[ $# -ge 2 ]] || die "usage: text <label> <text>"; load_state; cmd_text "$@" ;;
  postback) [[ $# -ge 2 ]] || die "usage: postback <label> <data>"; load_state; cmd_postback "$@" ;;
  card-id) [[ $# -ge 1 ]] || die "usage: card-id <name>"; load_state; cmd_card_id "$@" ;;
  image) [[ $# -ge 1 ]] || die "usage: image <label>"; load_state; cmd_image "$@" ;;
  cleanup) cmd_cleanup ;;
  *) sed -n 2,13p "${BASH_SOURCE[0]}"; exit 2 ;;
esac

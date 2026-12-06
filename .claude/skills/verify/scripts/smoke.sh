#!/usr/bin/env bash
# Minimal end-to-end journey for CI: launch -> image a -> text query hit -> postback -> doctor -> cleanup.
# Fails (non-zero) if any step fails, a expected bot reply is missing, or doctor reports a problem.
# Evidence stays in .claude/skills/verify/evidence/.
set -uo pipefail
V="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/verify.sh"
rc=0
trap '"$V" cleanup >/dev/null 2>&1' EXIT

expect() { # <needle> <output>
  if grep -qF -- "$1" <<<"$2"; then echo "PASS expected reply: $1"; else echo "FAIL missing reply: $1"; rc=1; fi
}

"$V" launch || exit 1
out="$("$V" image card-a)" || { echo "$out"; exit 1; }; echo "$out"
expect "名片資料已經成功加入資料庫。" "$out"
out="$("$V" text query "幫我查一下王大明")" || { echo "$out"; exit 1; }; echo "$out"
expect "已為您找到名片" "$out"
expect "altText='王大明 的名片'" "$out"
out="$("$V" postback help "action=show_help")" || { echo "$out"; exit 1; }; echo "$out"
expect "名片管理機器人使用說明" "$out"
"$V" doctor || { echo "FAIL doctor"; rc=1; }
exit $rc

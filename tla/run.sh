#!/usr/bin/env bash
# Run the TLC model checks for the ADK session lifecycle (see
# .claude/skills/adk-session/SKILL.md).  One command: ./tla/run.sh
#
# For every (model, variant, invariant) it checks that TLC gives the EXPECTED
# result.  "current" = the model of today's code; the other variants are
# deliberately broken mutants of "current" (and "previous", the pre-#21 code)
# that prove each invariant
# can fail.  Exit 0 only when every result matches the table below.
set -euo pipefail

TLA_VERSION=v1.7.4
TLA_SHA256=936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88
HERE="$(cd "$(dirname "$0")" && pwd)"
TOOLS="$HERE/.tools"          # git-ignored (tla/.gitignore)
JAR="$TOOLS/tla2tools-$TLA_VERSION.jar"

find_java() {
  local c
  for c in "${JAVA:-}" java /opt/homebrew/opt/openjdk/bin/java /usr/local/opt/openjdk/bin/java; do
    [ -n "$c" ] || continue
    if "$c" -version >/dev/null 2>&1; then echo "$c"; return 0; fi
  done
  echo "No working Java. Install one: brew install openjdk (or set JAVA=/path/to/java)" >&2
  return 1
}
JAVA_BIN="$(find_java)"

sha256() { if command -v sha256sum >/dev/null; then sha256sum "$1" | cut -d' ' -f1; else shasum -a 256 "$1" | cut -d' ' -f1; fi; }

mkdir -p "$TOOLS"
if [ ! -f "$JAR" ] || [ "$(sha256 "$JAR")" != "$TLA_SHA256" ]; then
  echo "Downloading tla2tools.jar $TLA_VERSION ..." >&2
  curl -fsSL -o "$JAR.tmp" "https://github.com/tlaplus/tlaplus/releases/download/$TLA_VERSION/tla2tools.jar"
  [ "$(sha256 "$JAR.tmp")" = "$TLA_SHA256" ] || { echo "tla2tools.jar checksum mismatch" >&2; rm -f "$JAR.tmp"; exit 1; }
  mv "$JAR.tmp" "$JAR"
fi

# model | variant | invariant | expected   (expected: pass | fail)
CASES='
SessionLifecycle|current|NoAlreadyExists|pass
SessionLifecycle|current|NoDeleteInUse|pass
SessionLifecycle|current|NoOrphanSession|pass
SessionLifecycle|previous|NoAlreadyExists|pass
SessionLifecycle|previous|NoDeleteInUse|fail
SessionLifecycle|previous|NoOrphanSession|fail
SessionLifecycle|no_ensure|NoAlreadyExists|fail
SessionLifecycle|ensure_strict|NoAlreadyExists|fail
SessionLifecycle|no_pin|NoDeleteInUse|fail
SessionLifecycle|stale_keep|NoOrphanSession|fail
SessionLocks|current|MutualExclusion|pass
SessionLocks|current|LockMapEmptyAtRest|pass
SessionLocks|no_cleanup|LockMapEmptyAtRest|fail
SessionLocks|no_refcount|MutualExclusion|fail
'

WORK="$(mktemp -d)"; trap 'rm -rf "$WORK"' EXIT
only_model="${1:-}"   # optional: ./tla/run.sh SessionLocks
bad=0
while IFS='|' read -r model variant inv expected; do
  [ -n "$model" ] || continue
  [ -z "$only_model" ] || [ "$only_model" = "$model" ] || continue
  case_dir="$WORK/$model-$variant-$inv"; mkdir -p "$case_dir"
  cp "$HERE/$model.tla" "$case_dir/"
  sed -e "s/^\\(  *Variant = \\).*/\\1\"$variant\"/" \
      -e "s/^INVARIANTS .*/INVARIANTS $inv/" "$HERE/$model.cfg" > "$case_dir/$model.cfg"
  out="$case_dir/out.txt"
  (cd "$case_dir" && "$JAVA_BIN" -XX:+UseParallelGC -cp "$JAR" tlc2.TLC -workers auto \
      -metadir "$case_dir/states" -config "$model.cfg" "$model.tla" > "$out" 2>&1) || true
  if grep -q "Model checking completed. No error has been found." "$out"; then got=pass
  elif grep -q "Invariant $inv is violated" "$out"; then got=fail
  else got=error; fi
  if [ "$got" = "$expected" ]; then status=ok; else status=MISMATCH; bad=1; fi
  printf '%-9s %-17s %-14s %-20s expected=%-4s got=%-5s\n' "$status" "$model" "$variant" "$inv" "$expected" "$got"
  if [ "$got" = error ] || { [ "$status" = MISMATCH ] && [ "$got" != error ]; }; then
    if [ -n "${VERBOSE:-}" ] || [ "$got" = error ]; then sed 's/^/    | /' "$out" | head -60; fi
  fi
  if [ -n "${SHOW_TRACE:-}" ] && [ "$got" = fail ]; then cp "$out" "$HERE/.tools/last-$model-$variant-$inv.out"; fi
done <<< "$CASES"

if [ "$bad" = 0 ]; then echo "ALL MODEL CHECKS AS EXPECTED"; else echo "SOME CHECKS DID NOT MATCH — see above (VERBOSE=1 for TLC output)"; fi
exit "$bad"

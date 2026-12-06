#!/usr/bin/env bash
# Tells you whether the code covered by the TLA+ models changed after the commit
# at which the models were last confirmed to describe it.
# Exit 0: unchanged.  Exit 1: changed -> re-read the models (see SKILL.md).
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SKILL="$ROOT/.claude/skills/adk-session/SKILL.md"
SYNC="$(sed -n 's/^\*\*Sync commit:\*\* `\([0-9a-f]*\)`.*/\1/p' "$SKILL" | head -1)"
[ -n "$SYNC" ] || { echo "no 'Sync commit' line in $SKILL" >&2; exit 2; }
FILES="internal/agent/agent.go internal/memory/memory.go internal/config/config.go"
cd "$ROOT"
ADK_NOW="$(sed -n 's/^[[:space:]]*google.golang.org\/adk \(v[^ ]*\).*/\1/p' go.mod | head -1)"
ADK_MODEL="$(sed -n 's/^\*\*ADK version modelled:\*\* `\(v[^`]*\)`.*/\1/p' "$SKILL" | head -1)"
rc=0
if [ "$ADK_NOW" != "$ADK_MODEL" ]; then
  echo "sync-check: go.mod has google.golang.org/adk $ADK_NOW but the models assume $ADK_MODEL (inMemoryService.Create/Delete/AppendEvent, runner AutoCreateSession) — re-read those in the new version"
  rc=1
fi
if git diff --quiet "$SYNC" -- $FILES; then
  echo "sync-check: covered code unchanged since $SYNC"
else
  echo "sync-check: covered code CHANGED since $SYNC — re-check tla/*.tla against it:"
  git diff --stat "$SYNC" -- $FILES
  echo "(see .claude/skills/adk-session/SKILL.md, 'When the code changes')"
  rc=1
fi
exit $rc

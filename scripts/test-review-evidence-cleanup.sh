#!/usr/bin/env bash
# Disposable-fixture verification of review-evidence-cleanup.sh.
set -euo pipefail
here="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"; trap 'chmod -R u+w "$tmp" 2>/dev/null; rm -rf "$tmp"' EXIT
data="$tmp/data"; legacy="$data/review-evidence/sha256"
mk() { local id="$1"; mkdir -p "$legacy/$id/snapshot"; head -c 4096 /dev/zero >"$legacy/$id/snapshot.tar"; echo x >"$legacy/$id/snapshot/f"; chmod -R a-w "$legacy/$id"; }
a=$(printf 'a%.0s' $(seq 64)); b=$(printf 'b%.0s' $(seq 64)); c=$(printf 'c%.0s' $(seq 64))
mk "$a"; mk "$b"; mk "$c"
mkdir -p "$legacy/impact-scopes/$(printf 'd%.0s' $(seq 64))"; mkdir -p "$legacy/.capture-leftover"
ln -s "$tmp" "$legacy/not-followed"; mkdir -p "$tmp/outside"; touch "$tmp/outside/keep-me"
echo "$a" >"$tmp/active"

out="$("$here/review-evidence-cleanup.sh" --data-dir "$data" --active-ids "$tmp/active")"
echo "$out" | grep -q "mode:            dry-run"
[ -d "$legacy/$b" ] && [ -d "$legacy/$c" ] || { echo "dry-run deleted data" >&2; exit 1; }
if "$here/review-evidence-cleanup.sh" --data-dir "$data" --active-ids "$tmp/active" --apply >/dev/null 2>&1; then
  echo "apply must require --daemon-stopped" >&2; exit 1; fi
out="$("$here/review-evidence-cleanup.sh" --data-dir "$data" --active-ids "$tmp/active" --apply --daemon-stopped)"
echo "$out" | grep -q "mode:            applied"
echo "$out" | grep -q "bytes reclaimed:"
[ -d "$legacy/$a" ] || { echo "protected entry removed" >&2; exit 1; }
[ ! -e "$legacy/$b" ] && [ ! -e "$legacy/$c" ] && [ ! -e "$legacy/.capture-leftover" ] || { echo "reclaimable entry kept" >&2; exit 1; }
[ -e "$tmp/outside/keep-me" ] && [ -L "$legacy/not-followed" ] || { echo "symlink followed" >&2; exit 1; }
# --db protection: a running run's evidence (full envelope) is kept.
mk "$b"
sqlite3 "$tmp/ao.db" "CREATE TABLE review_run (id TEXT, status TEXT, review_evidence_json TEXT);
  INSERT INTO review_run VALUES ('r1','running','{\"fullEvidence\":{\"evidenceId\":\"$b\"}}'),
  ('r2','complete','{\"fullEvidence\":{\"evidenceId\":\"$a\"}}');"
"$here/review-evidence-cleanup.sh" --data-dir "$data" --db "$tmp/ao.db" --apply --daemon-stopped >/dev/null
[ -d "$legacy/$b" ] && [ ! -e "$legacy/$a" ] || { echo "--db protection wrong" >&2; exit 1; }
echo "review-evidence-cleanup fixture test: OK"

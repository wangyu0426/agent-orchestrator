#!/usr/bin/env bash
# Inventory and (optionally) reclaim the legacy persistent review-evidence store
# at $AO_DATA_DIR/review-evidence/sha256. See docs/review-evidence-migration.md.
#
# Dry-run is the default and changes nothing. --apply deletes only direct
# children of the legacy root that are not protected by --active-ids/--db.
set -euo pipefail

data_dir="${AO_DATA_DIR:-$HOME/.ao}"
db=""
active_file=""
apply=0
daemon_stopped=0

usage() {
  cat <<USAGE
Usage: $0 [--data-dir DIR] [--db FILE | --active-ids FILE] [--apply --daemon-stopped]
  --data-dir DIR       AO data dir (default: \$AO_DATA_DIR or ~/.ao)
  --db FILE            AO sqlite database; evidence of running review runs is protected (read-only query)
  --active-ids FILE    file with one evidence id per line to protect (alternative to --db)
  --apply              delete reclaimable entries (requires --daemon-stopped and a protection source)
  --daemon-stopped     assert the old daemon is stopped and the new build is deployed
USAGE
}

while [ $# -gt 0 ]; do
  case "$1" in
    --data-dir) data_dir="$2"; shift 2 ;;
    --db) db="$2"; shift 2 ;;
    --active-ids) active_file="$2"; shift 2 ;;
    --apply) apply=1; shift ;;
    --daemon-stopped) daemon_stopped=1; shift ;;
    -h|--help) usage; exit 0 ;;
    *) usage >&2; exit 2 ;;
  esac
done

root="$data_dir/review-evidence/sha256"
if [ ! -d "$root" ] || [ -L "$root" ]; then
  echo "no legacy evidence store at $root (nothing to do)"; exit 0
fi
root="$(cd "$root" && pwd -P)"

if [ "$apply" = 1 ]; then
  [ "$daemon_stopped" = 1 ] || { echo "refusing --apply without --daemon-stopped" >&2; exit 2; }
  [ -n "$db$active_file" ] || { echo "refusing --apply without --db or --active-ids" >&2; exit 2; }
fi

protect="$(mktemp)"
trap 'rm -f "$protect"' EXIT
if [ -n "$active_file" ]; then
  cat "$active_file" >>"$protect"
fi
if [ -n "$db" ]; then
  sqlite3 -readonly "$db" "SELECT COALESCE(json_extract(review_evidence_json,'\$.fullEvidence.evidenceId'), json_extract(review_evidence_json,'\$.evidenceId'), '')
    FROM review_run WHERE status='running' AND review_evidence_json != '' AND json_valid(review_evidence_json)=1;" >>"$protect"
  sqlite3 -readonly "$db" "SELECT replace(COALESCE(json_extract(review_evidence_json,'\$.reviewPlan.impact.digest'),''),'sha256:','')
    FROM review_run WHERE status='running' AND review_evidence_json != '' AND json_valid(review_evidence_json)=1;" >>"$protect"
fi

root_dev="$(stat -c %d "$root")"
total_entries=0; total_bytes=0; keep_entries=0; keep_bytes=0; rec_entries=0; rec_bytes=0; skipped=0

size_of() { du -sb --apparent-size "$1" 2>/dev/null | cut -f1; }

classify() { # $1 path -> echoes "keep" | "reclaim" | "skip"
  local name; name="$(basename "$1")"
  [ -L "$1" ] && { echo skip; return; }
  [ -d "$1" ] || { echo skip; return; }
  [ "$(stat -c %d "$1")" = "$root_dev" ] || { echo skip; return; } # never cross a mount
  case "$name" in
    impact-scopes) echo recurse ;;
    .capture-*|.scope-*) echo reclaim ;;
    *) if [[ "$name" =~ ^[0-9a-f]{64}$ ]]; then
         if grep -qx "$name" "$protect"; then echo keep; else echo reclaim; fi
       else echo skip; fi ;;
  esac
}

handle() {
  local path="$1" verdict bytes
  verdict="$(classify "$path")"
  if [ "$verdict" = recurse ]; then
    while IFS= read -r -d '' child; do handle "$child"; done < <(find "$path" -mindepth 1 -maxdepth 1 -print0)
    return
  fi
  if [ "$verdict" = skip ]; then skipped=$((skipped+1)); echo "skip     $path"; return; fi
  bytes="$(size_of "$path")"; bytes="${bytes:-0}"
  total_entries=$((total_entries+1)); total_bytes=$((total_bytes+bytes))
  if [ "$verdict" = keep ]; then
    keep_entries=$((keep_entries+1)); keep_bytes=$((keep_bytes+bytes)); echo "keep     $path ($bytes bytes, running run)"
  else
    rec_entries=$((rec_entries+1)); rec_bytes=$((rec_bytes+bytes))
    if [ "$apply" = 1 ]; then
      chmod -R u+w -- "$path" 2>/dev/null || true # evidence dirs are 0555
      rm -rf --one-file-system -- "$path"
      echo "removed  $path ($bytes bytes)"
    else
      echo "reclaim  $path ($bytes bytes)"
    fi
  fi
}

while IFS= read -r -d '' entry; do handle "$entry"; done < <(find "$root" -mindepth 1 -maxdepth 1 -print0)

mode="dry-run"; [ "$apply" = 1 ] && mode="applied"
echo "---"
echo "mode:            $mode"
echo "legacy root:     $root"
echo "entries:         $total_entries ($total_bytes bytes)"
echo "protected:       $keep_entries ($keep_bytes bytes)"
echo "reclaimable:     $rec_entries ($rec_bytes bytes)"
echo "skipped:         $skipped"
if [ "$apply" = 1 ]; then echo "bytes reclaimed: $rec_bytes"; fi

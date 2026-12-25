#!/usr/bin/env bash
# Fails if production code depends on backend/internal/lab/.
#
# internal/lab holds Execution OS V2 packages that are frozen: built and tested
# but not wired into the daemon or CLI (docs/execution-os-v2/README.md). To wire
# one, move it out of lab/ in its own change; do not import it from here.
#
# 1. No non-test Go file outside internal/lab may import internal/lab/.
#    Test files may (observe/scm -> scmjobs, persistenthost/conpty ->
#    compatwire, sqlite/store -> reviewfeedback). Lab-to-lab imports are fine.
# 2. The dependency closure of cmd/ao and the backend root package must contain
#    no internal/lab package on linux, darwin or windows.
# 3. Every `//ao:lifecycle` marker must be `//ao:lifecycle dormant`.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)/backend"

lab='github.com/aoagents/agent-orchestrator/backend/internal/lab'
status=0
hint='internal/lab is frozen Execution OS V2 code (docs/execution-os-v2/README.md). Production code must not depend on it. Wiring a lab package means moving it out of internal/lab in a separate, owner-approved change.'

# grep_ok runs git grep, accepting only exit 0 (match) and 1 (no match).
grep_ok() {
	local rc=0
	git grep "$@" || rc=$?
	if ((rc > 1)); then
		echo "lab isolation: git grep failed (exit $rc); cannot verify" >&2
		exit 2
	fi
}

matches="$(grep_ok -lE "[\"\`]$lab/" -- '*.go' ':!*_test.go' ':!internal/lab/')"
if [[ -n "$matches" ]]; then
	echo "lab isolation: non-test files import internal/lab:" >&2
	echo "$matches" >&2
	echo "$hint" >&2
	status=1
fi

for goos in linux darwin windows; do
	for target in . ./cmd/ao; do
		# Fail on go list errors; only grep's no-match is an empty result.
		if ! all="$(GOOS=$goos go list -deps -f '{{.ImportPath}}' "$target")"; then
			echo "lab isolation: go list failed for $target ($goos); cannot verify its dependency closure" >&2
			status=1
			continue
		fi
		rc=0
		deps="$(grep -F "$lab/" <<<"$all")" || rc=$?
		if ((rc > 1)); then
			echo "lab isolation: grep failed (exit $rc) filtering $target ($goos); cannot verify" >&2
			exit 2
		fi
		if [[ -n "$deps" ]]; then
			echo "lab isolation: $target ($goos) depends on:" >&2
			echo "$deps" >&2
			echo "$hint" >&2
			status=1
		fi
	done
done

markers="$(grep_ok -nE '^//ao:lifecycle' -- '*.go')"
rc=0
bad="$(grep -vE '//ao:lifecycle dormant$' <<<"$markers")" || rc=$?
if ((rc > 1)); then
	echo "lab isolation: grep failed (exit $rc) validating lifecycle markers; cannot verify" >&2
	exit 2
fi
if [[ -n "$bad" ]]; then
	echo "lab isolation: malformed lifecycle marker (want '//ao:lifecycle dormant'):" >&2
	echo "$bad" >&2
	status=1
fi

exit "$status"

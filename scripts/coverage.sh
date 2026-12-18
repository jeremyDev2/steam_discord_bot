#!/bin/sh
# Coverage gate (SPEC.md §5.1, ticket 06): run the full hermetic test
# suite and fail unless total statement coverage is at least 80%.
#
# Usage: ./scripts/coverage.sh
# Running from the repo root is expected; the script cd's there itself
# so it also works when invoked by absolute path.
set -eu

cd "$(dirname "$0")/.."

MIN_COVERAGE=80

COVERPROFILE="$(mktemp)"
trap 'rm -f "$COVERPROFILE"' EXIT HUP INT TERM

# -count=1 disables test caching so the profile always reflects a
# real run. If any test fails, set -e stops the script here.
go test -count=1 -coverprofile="$COVERPROFILE" ./...

PCT="$(go tool cover -func="$COVERPROFILE" | awk '/^total:/ {p = $NF; sub(/%$/, "", p); print p}')"

if [ -z "$PCT" ]; then
	echo "coverage gate: could not parse total coverage from profile" >&2
	exit 1
fi

echo "coverage gate: total coverage ${PCT}% (minimum ${MIN_COVERAGE}%)"

if awk -v p="$PCT" -v min="$MIN_COVERAGE" 'BEGIN { exit !(p + 0 >= min) }'; then
	echo "coverage gate: PASS"
else
	echo "coverage gate: FAIL — total coverage ${PCT}% is below ${MIN_COVERAGE}%" >&2
	exit 1
fi

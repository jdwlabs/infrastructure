#!/usr/bin/env bash
# Checks the committed ruleset exports. No pull request exercises them, so a
# mistake would surface only when a human applies them.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
DIR="${ROOT}/.github/rulesets"

PASS=0
FAIL=0

ok() { PASS=$((PASS + 1)); printf 'ok   %s\n' "$1"; }
no() { FAIL=$((FAIL + 1)); printf 'FAIL %s\n     %s\n' "$1" "$2"; }

assert_eq() {
  if [ "$2" = "$3" ]; then ok "$1"; else no "$1" "expected '$3', got '$2'"; fi
}

for f in "$DIR"/*.json; do
  if jq empty "$f" 2>/dev/null; then ok "$(basename "$f") is valid JSON"; else no "$(basename "$f") is valid JSON" "jq could not parse it"; fi
done

# apply.sh matches on id: a file without one is created as a new ruleset.
for f in "$DIR"/*.json; do
  if jq -e '.id | type == "number"' "$f" >/dev/null 2>&1; then ok "$(basename "$f") has an id"; else no "$(basename "$f") has an id" "no numeric .id"; fi
done

# Two files with one id would overwrite each other's ruleset.
assert_eq "every id is used by one file only" "$(jq -s '[.[].id] | group_by(.) | map(select(length > 1) | .[0]) | @json' -r "$DIR"/*.json)" "[]"

printf '\n%d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]

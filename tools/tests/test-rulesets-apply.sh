#!/usr/bin/env bash
# Tests apply.sh against a stand-in for gh; nothing here reaches GitHub. The
# point of most cases is that a failed read must never end in a write.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
APPLY="${APPLY:-${ROOT}/.github/rulesets/apply.sh}"

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
mkdir "$TMP/bin" "$TMP/rulesets"
cp "$APPLY" "$TMP/rulesets/apply.sh"

cat >"$TMP/bin/gh" <<'STUB'
#!/usr/bin/env bash
# READ and WRITE choose how the ruleset with id 2 behaves, LIST how the list of
# all rulesets does (its value is a name to list, or "fail"). All others succeed.
if [ "$2" = "--paginate" ]; then
  echo "GET list" >>"$CALLS"
  [ "${LIST:-}" != fail ] || { echo 'gh: Server Error (HTTP 502)' >&2; exit 1; }
  printf 'First\n%s\n' "${LIST:-}"
  exit 0
fi
if [ "$2" = "-X" ]; then
  method=$3 endpoint=$4 mode=${WRITE:-ok}
  cat >/dev/null
else
  method=GET endpoint=$2 mode=${READ:-ok}
fi
echo "$method $endpoint" >>"$CALLS"
id=${endpoint##*/}
[ "$id" = 2 ] || mode=ok
fail() { echo "gh: $1" >&2; exit 1; }
declare -A live=([1]=First [2]=Second [3]=Third)
case "$mode" in
  ok) printf '{"id":%s,"name":"%s"}\n' "${id/rulesets/9}" "${live[$id]:-}" ;;
  hang) kill -TERM "$PPID"; sleep 1; exit 1 ;;
  timeout) fail 'Get "https://api.github.com/": net/http: TLS handshake timeout' ;;
  forbidden) echo '{"message":"Forbidden"}'; fail 'Forbidden (HTTP 403)' ;;
  server) fail 'Server Error (HTTP 502)' ;;
  notfound) echo '{"message":"Not Found"}'; fail 'Not Found (HTTP 404)' ;;
  empty) ;;
  garbage) echo '<html>unavailable</html>' ;;
esac
STUB
chmod +x "$TMP/bin/gh"

PASS=0
FAIL=0
ok() { PASS=$((PASS + 1)); printf 'ok   %s\n' "$1"; }
no() { FAIL=$((FAIL + 1)); printf 'FAIL %s\n     %s\n' "$1" "$2"; }

fixtures() {
  rm -f "$TMP"/rulesets/*.json
  echo '{"id":1,"name":"First"}' >"$TMP/rulesets/a.json"
  echo '{"id":2,"name":"Second"}' >"$TMP/rulesets/b.json"
  echo '{"id":3,"name":"Third"}' >"$TMP/rulesets/c.json"
}

# run [VAR=value ...] -- [apply.sh argument ...]
run() {
  local env_args=()
  while [ "$1" != "--" ]; do env_args+=("$1"); shift; done
  shift
  : >"$TMP/calls"
  OUT=$(env PATH="$TMP/bin:$PATH" CALLS="$TMP/calls" "${env_args[@]}" bash "$TMP/rulesets/apply.sh" "$@" 2>&1)
  RC=$?
  WRITES=$(grep -v '^GET ' "$TMP/calls" | tr '\n' ';')
}

# check <label> <zero|nonzero> <expected writes> <text the output must contain>
check() {
  local status=zero
  [ "$RC" -eq 0 ] || status=nonzero
  if [ "$status" = "$2" ] && [ "$WRITES" = "$3" ] && printf '%s' "$OUT" | grep -qF -- "$4"; then
    ok "$1"
  else
    no "$1" "rc=$RC writes=[$WRITES] output: $OUT"
  fi
}

R=repos/jdwlabs/infrastructure/rulesets
ALL_PUTS="PUT $R/1;PUT $R/2;PUT $R/3;"

fixtures
run -- ; check "normal run updates every ruleset in place" zero "$ALL_PUTS" "done: 3"
run -- --dry-run; check "dry run writes nothing" zero "" "would PUT $R/2"

run READ=timeout -- ; check "timeout: stops, nothing written" nonzero "" "TLS handshake timeout"
run READ=forbidden -- ; check "403: stops, nothing written" nonzero "" "HTTP 403"
run READ=server -- ; check "server error: stops, nothing written" nonzero "" "HTTP 502"
run READ=empty -- ; check "empty answer: stops, nothing written" nonzero "" "nothing was changed"
run READ=garbage -- ; check "unreadable answer: stops, nothing written" nonzero "" "nothing was changed"
run READ=notfound -- ; check "not found: stops and names the option" nonzero "" "--recreate-missing"
run READ=timeout -- --dry-run; check "dry run fails on a failed read" nonzero "" "nothing was changed"
run READ=notfound -- --recreate-missing
check "not found with --recreate-missing: creates that one" zero "PUT $R/1;POST $R;PUT $R/3;" "done: 3"
run READ=notfound -- --recreate-missing --dry-run
check "not found with --recreate-missing, dry run: writes nothing" zero "" "would POST $R"
run READ=server -- --recreate-missing; check "--recreate-missing does not excuse other errors" nonzero "" "HTTP 502"

run -- --dryrun; check "mistyped option: nothing written" nonzero "" "unknown argument"

run WRITE=server -- ; check "failed write: stops and lists what was applied" nonzero "PUT $R/1;PUT $R/2;" "Applied before it: a.json"

echo '{"name":"Third"}' >"$TMP/rulesets/c.json"
run -- ; check "file without an id is created" zero "PUT $R/1;PUT $R/2;POST $R;" "done: 3"

for bad in '' '{"id":3,' '{"id":3}' '{"id":"x","name":"Third"}'; do
  fixtures
  printf '%s' "$bad" >"$TMP/rulesets/c.json"
  run -- ; check "broken file '${bad}': nothing written" nonzero "" "c.json"
done

fixtures
echo '{"id":1,"name":"Copy"}' >"$TMP/rulesets/c.json"
run -- ; check "two files with one id: nothing written" nonzero "" "both have the id 1"

fixtures
run READ=notfound LIST=Second -- --recreate-missing
check "second --recreate-missing: the live name stops it" nonzero "" "exists already"
run READ=notfound LIST=fail -- --recreate-missing
check "list of live rulesets unreadable: nothing created" nonzero "" "could not list"
run READ=notfound -- --recreate-missing
check "after a creation: says to export it" zero "PUT $R/1;POST $R;PUT $R/3;" "export this ruleset now"
echo '{"name":"Third"}' >"$TMP/rulesets/c.json"
run LIST=Third -- ; check "file without an id, second run: nothing written" nonzero "" "exists already"

fixtures
echo '{"name":"Twin"}' >"$TMP/rulesets/b.json"
echo '{"name":"Twin"}' >"$TMP/rulesets/c.json"
run -- ; check "two files without an id, one name: nothing written" nonzero "" "would end with two rulesets"
run -- --dry-run; check "two files without an id, one name: dry run fails too" nonzero "" "would end with two rulesets"
echo '{"name":"Second"}' >"$TMP/rulesets/c.json"
echo '{"id":2,"name":"Second"}' >"$TMP/rulesets/b.json"
run READ=notfound -- --recreate-missing
check "recreated file and file without an id, one name: nothing written" nonzero "" "would end with two rulesets"

# lacks <label> <text the output must not contain>
lacks() {
  if printf '%s' "$OUT" | grep -qF -- "$2"; then no "$1" "output: $OUT"; else ok "$1"; fi
}

fixtures
run READ=timeout LIST=Second -- ; check "failed read of a listed name: nothing written" nonzero "" "TLS handshake timeout"
lacks "failed read: no claim that the name exists" "exists already"

fixtures
echo '{"id":2,"name":"third"}' >"$TMP/rulesets/b.json"
run -- ; check "rename to a name another file keeps: nothing written" nonzero "" "would end with two rulesets"
echo '{"name":"Fourth"}' >"$TMP/rulesets/c.json"
echo '{"id":2,"name":"FOURTH"}' >"$TMP/rulesets/b.json"
run -- ; check "rename to a name another file creates: nothing written" nonzero "" "would end with two rulesets"
echo '{"id":2,"name":"Same"}' >"$TMP/rulesets/b.json"
echo '{"id":3,"name":"same"}' >"$TMP/rulesets/c.json"
run -- --dry-run; check "two renames to one name: dry run fails" nonzero "" "would end with two rulesets"
echo '{"id":2,"name":"Third"}' >"$TMP/rulesets/b.json"
echo '{"id":3,"name":"Second"}' >"$TMP/rulesets/c.json"
run -- ; check "two files that swap names are applied" zero "$ALL_PUTS" "done: 3"

fixtures
echo '{"name":"Twin"}' >"$TMP/rulesets/b.json"
echo '{"name":"TWIN"}' >"$TMP/rulesets/c.json"
run -- ; check "names to create differ only in case: nothing written" nonzero "" "would end with two rulesets"
fixtures
echo '{"name":"Third"}' >"$TMP/rulesets/c.json"
run LIST=THIRD -- ; check "live name differs only in case: nothing created" nonzero "" "exists already"

# A jq that ends every line with CRLF, as some Windows builds do.
mkdir "$TMP/crlf"
# shellcheck disable=SC2016  # the stand-in expands these, not this script
printf '#!/usr/bin/env bash\n"%s" "$@" | sed "s/\$/\\r/"\nexit "${PIPESTATUS[0]}"\n' "$(command -v jq)" >"$TMP/crlf/jq"
chmod +x "$TMP/crlf/jq"
crlf_path="$TMP/crlf:$TMP/bin:$PATH"
fixtures
run PATH="$crlf_path" -- ; check "CRLF from jq: updates by id" zero "$ALL_PUTS" "done: 3"
lacks "CRLF from jq: no false rename" "RENAMES"
echo '{"name":"Third"}' >"$TMP/rulesets/c.json"
run PATH="$crlf_path" LIST=Third -- ; check "CRLF from jq: a live name is still found" nonzero "" "exists already"

fixtures
echo '{"id":2,"name":"Other"}' >"$TMP/rulesets/b.json"
run -- --dry-run; check "another live name is shown" zero "" 'RENAMES the live ruleset "Second"'

fixtures
run WRITE=hang -- ; check "interrupted: says what was applied" nonzero "PUT $R/1;PUT $R/2;" "Applied before it: a.json"

printf '\n%d passed, %d failed\n' "$PASS" "$FAIL"
[ "$FAIL" -eq 0 ]

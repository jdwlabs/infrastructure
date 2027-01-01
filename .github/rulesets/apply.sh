#!/usr/bin/env bash
# Applies the ruleset exports in this directory to GitHub.
#
# Rulesets are managed as code here: edit the JSON, merge via PR, then run
# this script. Requires gh (authenticated with admin on the repo) and jq.
#
#   ./apply.sh                     # apply every *.json in this directory
#   ./apply.sh --dry-run           # print what would change without writing
#   ./apply.sh --recreate-missing  # also create anew any ruleset GitHub no
#                                  # longer has (combines with --dry-run)
#
# Re-export after any out-of-band UI change with:
#   gh api repos/jdwlabs/infrastructure/rulesets/<id> | jq . > <name>.json
#
# Matching is by the "id" field embedded in each export: the ruleset with that
# id is updated in place (PUT). A file with no id is created (POST), unless a live
# ruleset already has its name: then an earlier run made it, and the file only
# lacks the new id. Two files with the same id are refused. So are two files that
# end with one name where either creates or renames. Names are compared without
# regard to case, so that a near twin is refused too. So is a rename onto a live
# ruleset that no file manages, and a new file that takes the name another file
# is renaming away from: do that in two runs.
#
# An id must be a positive whole number, and every file needs a "target".
#
# Every file is checked and every id is read before the first write, and any
# problem stops the run with nothing changed. An id that GitHub answers with
# "404 not found" stops it too: either someone deleted that ruleset, or this gh
# login cannot see it. Find out which. Only if it really is gone, re-run with
# --recreate-missing, then re-export so the file carries the new id. No other
# failed read (timeout, refusal, server error, unusable answer) is ever taken
# to mean the ruleset is missing. The list of live rulesets, read before one is
# created or renamed, must hold every ruleset that was read by id.
#
# A write that fails stops the run, and so do Ctrl-C and a closed output (a pipe
# into head, say). The files written before it stay applied. The message lists
# them.
#
# --- Renaming or removing a required-check context (read this first) ---
#
# baseline.json's required_status_checks names CI job contexts by string.
# GitHub Rulesets is the *live* source of truth for what a PR needs to pass,
# and this directory is only applied to it manually, after merge. That gap
# means a workflow change that renames/merges/removes a required job cannot
# land together with the matching JSON update:
#   - merge both in one PR: the live ruleset still demands the old context,
#     which no longer exists once the workflow change is live, so that PR
#     (and every later one) can never satisfy required checks again.
#   - apply the JSON first: the live ruleset demands the new context before
#     any workflow run has produced it, blocking every open PR until the
#     workflow change lands.
#
# Do it in three steps instead:
#   1. Edit baseline.json to DROP the doomed context(s) from
#      required_status_checks (don't add the new one(s) yet), merge that
#      change alone, then run `./apply.sh` — this un-blocks PRs without
#      requiring either the old or the new context.
#   2. Merge the workflow PR that actually renames/merges/removes the job(s).
#   3. Edit baseline.json again to ADD the new context(s), merge, then run
#      `./apply.sh` a second time to re-require them.
#
# Related: deployments/.github/workflows/promote-prd.yml hardcodes
# required-check job names into a generated PR body and needs updating in
# the same lockstep if the renamed/removed job is one of those names.

set -euo pipefail

REPO="jdwlabs/infrastructure"
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

die() {
  echo "apply.sh: $*" >&2
  exit 1
}

DRY_RUN=no
RECREATE_MISSING=no
for arg in "$@"; do
  case "$arg" in
    --dry-run) DRY_RUN=yes ;;
    --recreate-missing) RECREATE_MISSING=yes ;;
    # A mistyped --dry-run must not turn into a real run.
    *) die "unknown argument: $arg (nothing was changed)" ;;
  esac
done

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

names=() files=() payloads=() methods=() endpoints=() notes=() kinds=() ids=()
problems=()
declare -A file_of_id=()
for file in "$DIR"/*.json; do
  # An empty or truncated file would otherwise read as "has no id" and be created.
  jq -es 'length == 1 and (.[0] | type == "object"
      and (.name | type == "string" and . != "")
      and (.target | type == "string" and . != "")
      and (.id == null or (.id | type == "number" and . > 0 and . == floor
                           and . <= 9007199254740991)))' "$file" >/dev/null 2>&1 \
    || die "${file##*/}: not a ruleset export (one JSON object with a name, a target and, if present, a positive whole number as id). Nothing was changed."

  # A jq that ends lines with CRLF would leave the CR on the value, and no name
  # or id would then match what GitHub holds.
  name=$(jq -r '.name' "$file"); name=${name%$'\r'}
  # floor: 1 and 1.0 are one ruleset.
  id=$(jq -r '.id // empty | floor' "$file"); id=${id%$'\r'}
  # Strip read-only fields the API rejects or ignores on write.
  payload=$(jq 'del(.id, .node_id, .source, .source_type, .created_at, .updated_at, .current_user_can_bypass, ._links)' "$file")

  method="POST"; endpoint="repos/$REPO/rulesets"; note=""; kind=""
  [ -n "$id" ] || kind=create
  if [ -n "$id" ]; then
    if [ -n "${file_of_id[$id]:-}" ]; then
      die "${file##*/} and ${file_of_id[$id]} both have the id $id, so one would overwrite the other. Nothing was changed."
    fi
    file_of_id[$id]=${file##*/}
    if live=$(gh api "repos/$REPO/rulesets/$id" 2>"$work/err"); then
      if printf '%s' "$live" | jq -es --argjson id "$id" 'length == 1 and .[0].id == $id' >/dev/null 2>&1; then
        method="PUT"; endpoint="repos/$REPO/rulesets/$id"
        live_name=$(printf '%s' "$live" | jq -r '.name // ""'); live_name=${live_name%$'\r'}
        # Legitimate, but also what a wrong id in the file looks like.
        kind=keep
        [ "$live_name" = "$name" ] || { kind=rename; note=", RENAMES the live ruleset \"$live_name\""; }
      else
        problems+=("${file##*/}: reading ruleset $id succeeded but the answer is empty or is not that ruleset")
      fi
    elif grep -q '(HTTP 404)' "$work/err"; then
      if [ "$RECREATE_MISSING" = no ]; then
        problems+=("${file##*/}: ruleset $id ($name) was not found (HTTP 404). It was deleted, or this gh login cannot see it. If it is really gone, --recreate-missing creates it anew under a new id")
      else
        kind=create
      fi
    else
      problems+=("${file##*/}: could not read ruleset $id: $(cat "$work/err")")
    fi
  fi

  names+=("$name"); files+=("${file##*/}"); payloads+=("$payload")
  methods+=("$method"); endpoints+=("$endpoint"); notes+=("$note"); kinds+=("$kind"); ids+=("$id")
done

# The live list cannot show this: the names in question do not exist yet.
declare -A first_with_name=()
for i in "${!files[@]}"; do
  [ -n "${kinds[$i]}" ] || continue
  key=${names[$i],,}
  j=${first_with_name[$key]:-}
  if [ -z "$j" ]; then
    first_with_name[$key]=$i
  elif [ "${kinds[$i]}" != keep ] || [ "${kinds[$j]}" != keep ]; then
    problems+=("${files[$j]} and ${files[$i]} would end with two rulesets named \"${names[$i]}\"")
  fi
done

# The rulesets that were read by id: the file that manages each, and for a
# rename the name it is leaving.
declare -A managed=() leaving=()
for i in "${!files[@]}"; do
  [ "${methods[$i]}" = PUT ] || continue
  managed[${ids[$i]}]=$i
  [ "${kinds[$i]}" != rename ] || leaving[${ids[$i]}]=yes
done

# Only when a file is known to create or rename: after a failed read nothing is
# known about its name.
if [[ " ${kinds[*]} " == *" create "* || " ${kinds[*]} " == *" rename "* ]]; then
  if ! gh api --paginate "repos/$REPO/rulesets?includes_parents=false&per_page=100" >"$work/list" 2>"$work/err"; then
    problems+=("could not list the live rulesets, which is needed before one is created or renamed: $(cat "$work/err")")
  elif ! jq -es 'length > 0 and all(.[]; type == "array"
      and all(.[]; (.id | type) == "number" and (.name | type) == "string"))' "$work/list" >/dev/null 2>&1; then
    problems+=("could not list the live rulesets: the answer is empty or is not a list of rulesets")
  else
    live_ids=() live_names=()
    while IFS=$'\t' read -r live_id live_name; do
      live_ids+=("$live_id"); live_names+=("${live_name%$'\r'}")
    done < <(jq -rs 'add[] | "\(.id | floor)\t\(.name)"' "$work/list")

    # A list that lacks a ruleset just read is short, and so says nothing about
    # which names are free.
    listed=" ${live_ids[*]} "
    for id in "${!managed[@]}"; do
      [[ $listed == *" $id "* ]] \
        || problems+=("${files[${managed[$id]}]}: ruleset $id was read, but the list of live rulesets does not have it, so the list is incomplete")
    done

    for i in "${!files[@]}"; do
      kind=${kinds[$i]}
      [ "$kind" = create ] || [ "$kind" = rename ] || continue
      for j in "${!live_ids[@]}"; do
        live_id=${live_ids[$j]}
        [ "${live_names[$j],,}" = "${names[$i],,}" ] || continue
        other=${managed[$live_id]:-}
        if [ -z "$other" ]; then
          if [ "$kind" = create ]; then
            problems+=("${files[$i]}: a live ruleset named \"${names[$i]}\" exists already. Export it, so that the file carries its id")
          else
            problems+=("${files[$i]}: renaming to \"${names[$i]}\" would leave two rulesets of that name: ruleset $live_id has it and no file manages it")
          fi
        # A name that only changes case is the same name: reported above.
        elif [ "$kind" = create ] && [ -n "${leaving[$live_id]:-}" ] && [ "${names[$other],,}" != "${names[$i],,}" ]; then
          problems+=("${files[$i]}: \"${names[$i]}\" is still the name of the ruleset that ${files[$other]} renames to \"${names[$other]}\". Do it in two runs: first with ${files[$i]} moved out of this directory, then with it back")
        fi
      done
    done
  fi
fi

if [ ${#problems[@]} -gt 0 ]; then
  printf 'apply.sh: %s\n' "${problems[@]}" >&2
  die "stopped before writing; nothing was changed"
fi

applied=()
writing=""
# Left to kill the script, a closed output would end it after a write without a
# word about what was applied.
trap '' PIPE
say() {
  echo "$1" 2>/dev/null || die "the output was closed, so the run stopped. Applied: ${applied[*]:-none}"
}
trap 'die "interrupted${writing:+ during $writing; check that one on GitHub}. Applied before it: ${applied[*]:-none}"' INT TERM HUP
for i in "${!files[@]}"; do
  summary="${methods[$i]} ${endpoints[$i]}  (${names[$i]} from ${files[$i]}${notes[$i]})"
  if [ "$DRY_RUN" = yes ]; then
    say "would $summary"
    continue
  fi
  writing=$summary
  if ! printf '%s' "${payloads[$i]}" | gh api -X "${methods[$i]}" "${endpoints[$i]}" --input - >/dev/null; then
    # A timed-out write may still have reached GitHub, so this one is unknown.
    die "write failed: $summary. Check it on GitHub before re-running. Applied before it: ${applied[*]:-none}"
  fi
  applied+=("${files[$i]}")
  writing=""
  say "$summary"
  [ "${methods[$i]}" = PUT ] || say "  ${files[$i]} has no id or an old one: export this ruleset now, before the next run"
done

say "done: ${#files[@]} ruleset file(s) processed for $REPO"

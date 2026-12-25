#!/bin/bash
# Run the cases that stop a script before each command (the carry's, the matrix's and a slim VM's
# boot's) in shards, as CI's carry jobs do, and check that the shards ran each case once.
#   scripts/carry-shards.sh shard I N FILE  run shard I of N, each case's line in FILE
#   scripts/carry-shards.sh check DIR       check the shards' files in DIR, shard-I.txt for each
#                                           shard, and check.txt, from a run of every package's
#                                           tests with none of these cases, if it's there
#   scripts/carry-shards.sh all N           run every shard here, one after another, and a run of
#                                           assets's tests with none of them, then check them
#   scripts/carry-shards.sh run             print go test's -run for the tests that have them
# A case's shard is the hash of its full name (DEVVM_CARRY_SHARD in assets/carrycases_test.go), and
# each case adds a line to its run's file (DEVVM_CARRY_SHARD_NAMES): ran or skip, and its name. So
# every shard's file has every case, and the check is that every shard has the same cases, that
# each of them ran in exactly one shard, and that the tests that the run with none of them skipped
# are the shards' tests, so none is left out of the list below.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# The tests that have cases that shard, and no others, as each shard would run those again. The
# check below fails when the run with none of the cases skipped one of another test, naming it.
stopping=(
  TestCarryBesideEditedWhileStopped TestCarryBesideIsNobodys TestCarryClosesAfterAStop
  TestCarryEditAfterTheInstallsStop TestCarryEditBeforeSettle TestCarryEditBeforeTheFirstRecord
  TestCarryEditBeforeTheScripts TestCarryEditDuringThePlan TestCarryEditOfThePlannedWhileStopped
  TestCarryEditOfThePlannedWithoutARecord TestCarryEditWhileStopped TestCarryEditWhileStoppedNamed
  TestCarryGivesUpAfterAStop TestCarryInstallsStopped TestCarryKeptAgainInALaterRun
  TestCarryKeptThenAStopAfterInstalls TestCarryLateIsNotTheUsersAfterAStop
  TestCarryLaterEditBeforeTheScripts TestCarryLaterKeepStop TestCarryLaterRunsOwnLinks
  TestCarryLinkAfterAStoppedLaterRun TestCarryLinkKeptOverRuns TestCarryLinksOutSinceStopped
  TestCarryLinksOutStopped TestCarryMatrix TestCarryMixedEditedBeforeSettle
  TestCarryPlacedDeletedWhileStopped TestCarryPlacedNamedOnce TestCarryPlannedLikeShipped
  TestCarryPlannedWithoutARecordAfterTheScripts TestCarrySecondSettleFileLater
  TestCarryStacksFileWithoutARecord TestCarryStacksLinkWithoutARecord TestCarryStopped
  TestCarryStoppedByNewFiles TestCarryStoppedCopiesNamed TestCarryStoppedOverTheUsers
  TestCarryStoppedRunsOwnWrites TestCarryUsersLinkReplaced TestShimHandoverStops
)
run="^($(IFS='|'; echo "${stopping[*]}"))\$"

usage() { echo "usage: scripts/carry-shards.sh shard I N FILE | check DIR | all N | run" >&2; exit 2; }
die() { echo "carry-shards: $*" >&2; exit 1; }

# tests runs go test for assets with ARGS (sandboxed).
tests() { sandboxed go test -count=1 "$@" ./assets; }

# timed is tests through gotestsum, which prints what go test would, and writes each test's end,
# with its time, to the file $1.
timed() {
  local json=$1
  shift
  sandboxed gotestsum --format standard-quiet --hide-summary=skipped --jsonfile-timing-events "$json" -- -count=1 "$@" ./assets
}

# sandboxed runs the command ARGS in the repository's root with a throwaway HOME and XDG folders,
# as scripts/test.sh does, and no SSH agent.
sandboxed() {
  local home rc=0
  home="$(mktemp -d "${TMPDIR:-/tmp}/devvm-carry.XXXXXX")"
  GOCACHE="$(go env GOCACHE)" GOMODCACHE="$(go env GOMODCACHE)" GOPATH="$(go env GOPATH)"
  export GOCACHE GOMODCACHE GOPATH
  (unset SSH_AUTH_SOCK
    cd "$root"
    HOME="$home" XDG_DATA_HOME="$home/.local/share" XDG_CONFIG_HOME="$home/.config" XDG_CACHE_HOME="$home/.cache" \
      "$@") || rc=$?
  rm -rf "$home"
  return "$rc"
}

# shard runs shard $1 of $2 into the file $3, then lists the tests that took a minute or more,
# slowest first, also when one failed, so a run's log says how long its parts take. go test's
# timeout comes before a CI job's 30 minutes, so a case that hangs prints where.
shard() {
  local i=$1 n=$2 file=$3 json rc=0
  [[ $i =~ ^[1-9][0-9]*$ && $n =~ ^[1-9][0-9]*$ ]] || usage
  (( i <= n )) || usage
  printf 'shard %s/%s\n' "$i" "$n" > "$file"
  json="$(mktemp "${TMPDIR:-/tmp}/devvm-carry-times.XXXXXX")"
  DEVVM_CARRY_SHARD="$i/$n" DEVVM_CARRY_SHARD_NAMES="$file" timed "$json" -timeout 25m -run "$run" || rc=$?
  echo "carry-shards: shard $i/$n's tests that took a minute or more:"
  gotestsum tool slowest --jsonfile "$json" --threshold 1m || true
  rm -f "$json"
  return "$rc"
}

# names prints the names of the file $1's lines that begin with $2 (ran, skip, or either for ''),
# one each, sorted.
names() {
  awk -v want="$2" 'NR > 1 && (want == "" || $1 == want) { sub(/^[^ ]* /, ""); print }' "$1" | LC_ALL=C sort
}

# tops prints the sorted names of the tests that the names on standard input are cases of.
tops() { cut -d/ -f1 | LC_ALL=C sort -u; }

check() {
  local dir=$1 f n='' all='' header i got
  shopt -s nullglob
  local files=("$dir"/shard-*.txt)
  (( ${#files[@]} > 0 )) || die "no shard's file in $dir"
  local seen=()
  for f in "${files[@]}"; do
    header=$(head -n 1 "$f")
    [[ $header =~ ^shard\ ([1-9][0-9]*)/([1-9][0-9]*)$ ]] || die "$f begins with \"$header\", not shard I/N"
    i=${BASH_REMATCH[1]}
    [[ -z $n || $n == "${BASH_REMATCH[2]}" ]] || die "$f is a shard of ${BASH_REMATCH[2]}, and another file's of $n"
    n=${BASH_REMATCH[2]}
    [[ $(basename "$f") == "shard-$i.txt" ]] || die "$f holds shard $i"
    seen+=("$i")
    if awk 'NR > 1 && !/^(ran|skip) [^ ]+$/ { exit 1 }' "$f"; then :; else die "$f has a line that isn't ran or skip and a name"; fi
    got=$(names "$f" '' | uniq -d)
    [[ -z $got ]] || die "$f has these cases twice: $got"
    if [[ -z $all ]]; then
      all=$(names "$f" '')
      [[ -n $all ]] || die "$f has no cases"
    elif [[ $(names "$f" '') != "$all" ]]; then
      die "$f has other cases than ${files[0]}: $(diff <(echo "$all") <(names "$f" '') | head -20)"
    fi
  done
  (( ${#seen[@]} == n )) || die "$dir has ${#seen[@]} shards' files, not $n"
  got=$(for f in "${files[@]}"; do names "$f" ran; done | LC_ALL=C sort)
  [[ -z $(uniq -d <<< "$got") ]] || die "these cases ran in more than one shard: $(uniq -d <<< "$got" | head -20)"
  [[ $got == "$all" ]] || die "these cases ran in no shard: $(LC_ALL=C comm -13 <(echo "$got") <(echo "$all") | head -20)"
  if [[ -f $dir/check.txt ]]; then
    if awk '!/^skip [^ ]+$/ { exit 1 }' "$dir/check.txt"; then :; else die "the run with none of them ran a case, or has a line that isn't skip and a name"; fi
    got=$(awk '{ print $2 }' "$dir/check.txt" | tops)
    [[ -n $got ]] || die "the run with none of them skipped no case"
    [[ $got == "$(tops <<< "$all")" ]] || die "the run with none of them skipped the cases of other tests than the shards ran, so scripts/carry-shards.sh's list of them misses some: $(diff <(echo "$got") <(tops <<< "$all"))"
  else
    echo "carry-shards: $dir has no check.txt, so the list of tests with these cases isn't checked" >&2
  fi
  echo "carry-shards: $n shards ran each of $(wc -l <<< "$all" | tr -d ' ') cases once"
}

case ${1:-} in
  shard) [[ $# -eq 4 ]] || usage; shard "$2" "$3" "$4" ;;
  check) [[ $# -eq 2 ]] || usage; check "$2" ;;
  run) [[ $# -eq 1 ]] || usage; echo "$run" ;;
  all)
    [[ $# -eq 2 && $2 =~ ^[1-9][0-9]*$ ]] || usage
    dir="$(mktemp -d "${TMPDIR:-/tmp}/devvm-carry-shards.XXXXXX")"
    trap 'rm -rf "$dir"' EXIT
    for (( i = 1; i <= $2; i++ )); do
      shard "$i" "$2" "$dir/shard-$i.txt"
    done
    DEVVM_CARRY_SHARD=none DEVVM_CARRY_SHARD_NAMES="$dir/check.txt" tests -timeout 30m
    check "$dir"
    ;;
  *) usage ;;
esac

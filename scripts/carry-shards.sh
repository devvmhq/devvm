#!/bin/bash
# Run the stop units, the cases that stop the carry, its matrix or a slim VM's boot before each command and then go
# on from each stop, in the shards that assets/testdata/carry-units.txt plans, and check that a set of runs ran each
# unit once (contributing/tests.md, The stop cases' shards).
#   scripts/carry-shards.sh plan                       print shards=[1,…,N], N the units file's count, for
#                                                      $GITHUB_OUTPUT
#   scripts/carry-shards.sh shard I N NAMES JSON       run shard I of N here, each unit's line in NAMES and go
#                                                      test's JSON in JSON
#   scripts/carry-shards.sh check DIR UNITS [JSONDIR]  check the shards' files in DIR, shard-I.txt for each shard,
#                                                      against the units file UNITS, and check.txt, from a run of
#                                                      every package's tests with none of the units, if it's there;
#                                                      with JSONDIR, which has each shard's shard-I.json, list each
#                                                      shard's planned cost beside its time, and each unit that took
#                                                      more than twice its own, in the job's summary
#   scripts/carry-shards.sh gate NAMES UNITS           check the names file of an unsharded run, as the gate's on a
#                                                      Linux host: every unit of UNITS ran, once, and none other
#   scripts/carry-shards.sh all                        run every shard of the units file's count in ubuntu:26.04,
#                                                      as CI does (scripts/guest-real.sh), one after another, then a
#                                                      run of assets's tests with none of them, then check them;
#                                                      in TZ, or America/Los_Angeles, a zone with DST, as CI's;
#                                                      DEVVM_GUEST_CPUS holds the containers to those CPUs
#   scripts/carry-shards.sh weigh [JSON]               on a Linux host, run the stop units unsharded on 4 cores and
#                                                      write the units file from their times; with JSON, a run's
#                                                      go test JSON that weigh kept, from its times alone
# Each unit adds a line to its run's names file (DEVVM_CARRY_SHARD_NAMES), and its name: skip, as its test decides,
# for a unit of another shard, and ran, when it ends, for one of this run's that didn't skip; and a shard's
# run adds its planned cost and each of its units'. A shard runs the tests that the units file names, and skips
# each of their units that's in another shard before any work, so a shard's file lacks only a unit that skipped
# after its shard chose it, which check fails on.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
units_file="$root/assets/testdata/carry-units.txt"

usage() { awk 'NR > 1 && !/^#/ { exit } NR > 1' "$0" >&2; exit 2; }
die() { echo "carry-shards: $*" >&2; exit 1; }

# shards_of prints the units file $1's count of shards.
shards_of() {
  local n
  n=$(awk '$1 == "shards" { print $2 }' "$1")
  [[ $n =~ ^[1-9][0-9]*$ ]] || die "$1 has no shards line"
  echo "$n"
}

# units_of prints the names of the units file $1's units, one each, sorted.
units_of() {
  [[ ! -f $1 ]] || awk 'NF && $1 !~ /^#/ && $1 != "shards" && $1 != "group" { print $1 }' "$1" | LC_ALL=C sort
}

# tops prints the sorted names of the tests that the names on standard input are units of.
tops() { cut -d/ -f1 | LC_ALL=C sort -u; }

# run_of prints go test's -run for the tests that the units file $1 names, and the names on standard input.
run_of() {
  local t
  t=$( { units_of "$1" | tops; cat; } | LC_ALL=C sort -u | paste -sd '|' -)
  echo "^($t)\$"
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

# shard runs shard $1 of $2, its names in the file $3 and go test's JSON in $4, then lists the tests that took a
# minute or more, slowest first, also when one failed, so a run's log says how long its units take. go test's
# timeout comes before a CI job's 30 minutes, so a unit that hangs prints where.
shard() {
  local i=$1 n=$2 names=$3 json=$4 rc=0
  [[ $i =~ ^[1-9][0-9]*$ && $n =~ ^[1-9][0-9]*$ ]] || usage
  (( i <= n )) || usage
  printf 'shard %s/%s\n' "$i" "$n" > "$names"
  unset DEVVM_CARRY_MATRIX DEVVM_CARRY_WEIGH
  DEVVM_CARRY_SHARD="$i/$n" DEVVM_CARRY_SHARD_NAMES="$names" sandboxed gotestsum --format standard-quiet \
    --hide-summary=skipped --jsonfile "$json" -- -count=1 -timeout 25m -run "$(run_of "$units_file" < /dev/null)" ./assets || rc=$?
  echo "carry-shards: shard $i/$n's tests that took a minute or more:"
  gotestsum tool slowest --jsonfile "$json" --threshold 1m || true
  return "$rc"
}

# names prints the names of the file $1's lines that begin with $2 (ran, skip, or either for ''), one each, sorted.
names() {
  awk -v want="$2" '($1 == "ran" || $1 == "skip") && (want == "" || $1 == want) { print $2 }' "$1" | LC_ALL=C sort
}

# lines checks that the names file $1 has only its header, the lines of units and their plan's.
lines() {
  awk 'NR > 1 && !/^(ran|skip) [^ ]+$/ && !/^planned [0-9.]+$/ && !/^unit [^ ]+ [0-9.]+$/ { exit 1 }' "$1" ||
    die "$1 has a line that isn't ran or skip and a name, or its plan's"
}

# differs prints the first lines that are in $1 alone, then in $2 alone.
differs() {
  echo "these are in the first alone: $(LC_ALL=C comm -23 <(echo "$1") <(echo "$2") | head -20 | paste -sd ' ' -)," \
    "and these in the second alone: $(LC_ALL=C comm -13 <(echo "$1") <(echo "$2") | head -20 | paste -sd ' ' -)"
}

check() {
  local dir=$1 units=$2 jsons=${3:-} n all f header i got
  [[ -f $units ]] || die "no units file $units"
  n=$(shards_of "$units")
  all=$(units_of "$units")
  [[ -n $all ]] || die "$units has no units"
  shopt -s nullglob
  local files=("$dir"/shard-*.txt)
  (( ${#files[@]} > 0 )) || die "no shard's file in $dir"
  local seen=()
  for f in "${files[@]}"; do
    header=$(head -n 1 "$f")
    [[ $header =~ ^shard\ ([1-9][0-9]*)/([1-9][0-9]*)$ ]] || die "$f begins with \"$header\", not shard I/N"
    i=${BASH_REMATCH[1]}
    [[ ${BASH_REMATCH[2]} == "$n" ]] || die "$f is a shard of ${BASH_REMATCH[2]}, and $units has $n"
    [[ $(basename "$f") == "shard-$i.txt" ]] || die "$f holds shard $i"
    seen+=("$i")
    lines "$f"
    got=$(names "$f" '' | uniq -d)
    [[ -z $got ]] || die "$f has these units twice: $got"
    got=$(names "$f" '')
    # A unit that the shard chose adds its ran line when it ends, and none when it skipped.
    [[ -n $(LC_ALL=C comm -23 <(echo "$got") <(echo "$all")) || $got == "$all" ]] ||
      die "$f has no line for these units, which skipped after the shard chose them or never ran, so they checked nothing: $(LC_ALL=C comm -13 <(echo "$got") <(echo "$all") | head -20 | paste -sd ' ' -)"
    [[ $got == "$all" ]] || die "$f's units aren't $units's: $(differs "$got" "$all")"
  done
  (( ${#seen[@]} == n )) || die "$dir has ${#seen[@]} shards' files, not $n"
  got=$(for f in "${files[@]}"; do names "$f" ran; done | LC_ALL=C sort)
  [[ -z $(uniq -d <<< "$got") ]] || die "these units ran in more than one shard: $(uniq -d <<< "$got" | head -20 | paste -sd ' ' -)"
  [[ $got == "$all" ]] || die "these units ran in no shard: $(LC_ALL=C comm -13 <(echo "$got") <(echo "$all") | head -20 | paste -sd ' ' -)"
  if [[ -f $dir/check.txt ]]; then
    awk '!/^skip [^ ]+$/ { exit 1 }' "$dir/check.txt" || die "the run with none of them ran a unit, or has a line that isn't skip and a name"
    got=$(awk '{ print $2 }' "$dir/check.txt" | tops)
    [[ -n $got ]] || die "the run with none of them skipped no unit"
    [[ $got == "$(tops <<< "$all")" ]] ||
      die "the run with none of them skipped the units of other tests than $units names, so it misses some: $(differs "$got" "$(tops <<< "$all")")"
  else
    echo "carry-shards: $dir has no check.txt, so the tests with stop units aren't checked against the units file" >&2
  fi
  echo "carry-shards: $n shards ran each of $(wc -l <<< "$all" | tr -d ' ') units once"
  [[ -z $jsons ]] || summary "$dir" "$jsons" "$n"
}

# elapsed prints each test's time in go test's JSON $1, as NAME SECONDS, and the package's as - SECONDS.
elapsed() {
  awk '/"Action":"(pass|fail)"/ {
    t = "-"
    if (match($0, /"Test":"[^"]*"/)) t = substr($0, RSTART + 8, RLENGTH - 9)
    if (match($0, /"Elapsed":[0-9.]+/)) print t, substr($0, RSTART + 10, RLENGTH - 10)
  }' "$1"
}

# summary writes, to the job's summary, each shard's planned cost on GitHub beside its time, and each unit whose
# time was more than twice its planned cost: what says to run weigh, which nothing here fails on.
summary() {
  local dir=$1 jsons=$2 n=$3 i out=${GITHUB_STEP_SUMMARY:-/dev/stdout} slow=''
  {
    echo "## The carry's shards: planned cost on GitHub and time"
    echo
    echo "| Shard | Planned (s) | Took (s) |"
    echo "| --- | --- | --- |"
    for (( i = 1; i <= n; i++ )); do
      local planned took=-
      planned=$(awk '$1 == "planned" { print $2 }' "$dir/shard-$i.txt")
      if [[ -f $jsons/shard-$i.json ]]; then
        took=$(elapsed "$jsons/shard-$i.json" | awk '$1 == "-" { print $2 }' | tail -n 1)
        slow+=$(elapsed "$jsons/shard-$i.json" | awk 'NR == FNR { if ($1 == "unit") cost[$2] = $3; next }
          ($1 in cost) && $2 > 2 * cost[$1] { printf "| %s | %s | %s |\n", $1, cost[$1], $2 }' "$dir/shard-$i.txt" -)
        slow+=$'\n'
      fi
      echo "| $i | ${planned:--} | ${took:--} |"
    done
    if [[ -n ${slow//$'\n'/} ]]; then
      echo
      echo "Units that took more than twice their planned cost, so the units file wants scripts/carry-shards.sh weigh:"
      echo
      echo "| Unit | Planned (s) | Took (s) |"
      echo "| --- | --- | --- |"
      grep -v '^$' <<< "$slow"
    fi
  } >> "$out"
}

# gate checks the names file $1 of an unsharded run against the units file $2: every unit ran, once, and no other.
gate() {
  local names=$1 units=$2 got all
  [[ -f $names ]] || die "no names file $names: the gate's run of assets ran no stop unit"
  all=$(units_of "$units")
  ! grep -q '^skip ' "$names" || die "the gate's run skipped stop units: $(awk '$1 == "skip" { print $2 }' "$names" | head -20 | paste -sd ' ' -)"
  awk '!/^ran [^ ]+$/ { exit 1 }' "$names" || die "$names has a line that isn't ran and a name"
  got=$(names "$names" ran)
  [[ -z $(uniq -d <<< "$got") ]] || die "these units ran twice: $(uniq -d <<< "$got" | head -20 | paste -sd ' ' -)"
  [[ $got == "$all" ]] || die "the stop units that ran aren't the units file's: a unit that skips after its decision has no ran line, so find why one of the second skipped, and run scripts/carry-shards.sh weigh for a unit that's new or gone: $(differs "$got" "$all")"
  echo "carry-shards: the gate ran each of $(wc -l <<< "$all" | tr -d ' ') stop units once, as $units has them"
}

# stop_tests prints the tests in assets whose first lines decide their stop units (stopCase), which a new one that
# the units file doesn't name yet has too.
stop_tests() {
  awk '/^func / { name = "" } /^func Test[A-Za-z0-9_]*\(t \*testing\.T\)/ { name = $2; sub(/\(.*/, "", name) }
    name != "" && /stopCase(Of)?\(t/ { print name }' "$root"/assets/*_test.go | LC_ALL=C sort -u
}

weigh() {
  [[ $(uname -s) == Linux ]] || die "weigh runs on a Linux host, as the stop units do"
  local json=${1:-} rc=0 pin=()
  if [[ -z $json ]]; then
    json="$(mktemp "${TMPDIR:-/tmp}/devvm-carry-weigh.XXXXXX")"
    # The file's seconds are on 4 cores: pinned to the first four where taskset is, as a CI runner has.
    if command -v taskset > /dev/null && (( $(nproc) >= 4 )); then pin=(taskset -c 0-3); fi
    unset DEVVM_CARRY_SHARD DEVVM_CARRY_SHARD_NAMES DEVVM_CARRY_MATRIX DEVVM_CARRY_REAL
    DEVVM_CARRY_WEIGH=1 sandboxed ${pin[@]+"${pin[@]}"} gotestsum --format standard-quiet --hide-summary=skipped \
      --jsonfile "$json" -- -count=1 -parallel 4 -timeout 90m -run "$(stop_tests | run_of "$units_file")" ./assets || rc=$?
    if (( rc != 0 )); then
      rm -f "$json"
      die "the stop units' run failed, so the units file is as it was"
    fi
  fi
  [[ -f $json ]] || die "no run's JSON $json"
  # A run that weighs, but whose units no shard count fits, stays for weigh JSON once they're split.
  DEVVM_CARRY_WEIGH_FROM="$json" sandboxed go test -count=1 -run '^TestCarryWeigh$' -v ./assets ||
    die "the units file is as it was; the run's JSON is $json, for scripts/carry-shards.sh weigh $json"
  [[ -n ${1:-} ]] || rm -f "$json"
  echo "carry-shards: wrote $units_file: $(units_of "$units_file" | wc -l | tr -d ' ') units, shards $(shards_of "$units_file")"
}

case ${1:-} in
  plan) [[ $# -eq 1 ]] || usage; echo "shards=[$(seq -s, 1 "$(shards_of "$units_file")")]" ;;
  shard) [[ $# -eq 5 ]] || usage; shard "$2" "$3" "$4" "$5" ;;
  check) [[ $# -eq 3 || $# -eq 4 ]] || usage; check "$2" "$3" "${4:-}" ;;
  gate) [[ $# -eq 3 ]] || usage; gate "$2" "$3" ;;
  weigh) [[ $# -le 2 ]] || usage; weigh "${2:-}" ;;
  all)
    [[ $# -eq 1 ]] || usage
    dir="$(mktemp -d "${TMPDIR:-/tmp}/devvm-carry-shards.XXXXXX")"
    trap 'rm -rf "$dir"' EXIT
    n=$(shards_of "$units_file") rc=0
    # In a zone with DST, as CI's carry jobs and its Linux check run, unless TZ names one.
    export TZ="${TZ:-America/Los_Angeles}"
    for (( i = 1; i <= n; i++ )); do
      "$root/scripts/guest-real.sh" ubuntu:26.04 --carry-shard "$i/$n" "$dir/shard-$i.txt" "$dir/shard-$i.json" || rc=1
    done
    DEVVM_CARRY_SHARD=none DEVVM_CARRY_SHARD_NAMES="$dir/check.txt" sandboxed go test -count=1 -timeout 30m ./assets || rc=1
    check "$dir" "$units_file" "$dir"
    exit "$rc"
    ;;
  *) usage ;;
esac

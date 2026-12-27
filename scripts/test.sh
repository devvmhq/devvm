#!/bin/bash
# Run the unit and CLI tests, shuffled, with the race detector (but assets's, below), then check the run: that every
# test ran and every skip is a listed one, that each test, script, end-to-end check and subtest that's gone is named
# in a commit, that the changed tests pass when they run again (contributing/tests.md), and that each package's
# coverage holds to its baseline (scripts/coverage.sh).
#   scripts/test.sh          fail when a package's coverage drops below its baseline (mise run test)
#   scripts/test.sh --raise  raise the baselines instead (mise run coverage)
# Tests get a throwaway HOME and XDG folders, so none can reach the real ones, no SSH agent, and
# no color settings of your own. Each package gets 30 minutes, not go test's 10, so the CLI tests
# finish on a busy machine instead of timing out. Coverage comes from each package's own tests and
# from the CLI tests' devvm, built with -cover for every package (CLI_GOCOVERDIR, a folder for each script), merged with
# go tool covdata. The baselines are in testdata/coverage/.
# DEVVM_TEST_REPORT names a folder that keeps each run's go test -json file, which the checks read.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
mode=check
case ${1:-} in
  '') ;;
  --raise) mode=raise ;;
  *) echo "usage: scripts/test.sh [--raise]" >&2; exit 2 ;;
esac

GOCACHE="$(go env GOCACHE)" GOMODCACHE="$(go env GOMODCACHE)" GOPATH="$(go env GOPATH)"
export GOCACHE GOMODCACHE GOPATH
home="$(mktemp -d "${TMPDIR:-/tmp}/devvm-test.XXXXXX")"
trap 'rm -rf "$home"' EXIT
# gotestsum ends on a signal as on a failure, which the script goes on after, so the script ends itself.
trap 'exit 130' INT
trap 'exit 143' TERM
cov="$home/coverage"
mkdir -p "$cov/unit" "$cov/cli" "$cov/merged"
unset SSH_AUTH_SOCK NO_COLOR FORCE_COLOR CLICOLOR_FORCE
cd "$root"
tc="$home/testcheck"
go build -o "$tc" ./internal/testcheck
export HOME="$home" XDG_DATA_HOME="$home/.local/share" XDG_CONFIG_HOME="$home/.config" XDG_CACHE_HOME="$home/.cache"
export CLI_GOCOVERDIR="$cov/cli"
# The commit that the checks of a range of commits compare with. It fails here, before the tests, in a checkout
# without the history it needs.
base="$("$tc" base --since testdata/range-checks-since)"
report="${DEVVM_TEST_REPORT:-$home/report}"
mkdir -p "$report"

# run_tests NAME ARG...: go test ARG..., with the flags of every run, keeping its events in NAME.json. A failure is
# kept for the end, so that every check still reports.
common=(-shuffle=on -timeout 30m)
rc=0
files=()
run_tests() {
  local name=$1
  shift
  files+=("$report/$name.json")
  gotestsum --jsonfile "$report/$name.json" -- "${common[@]}" "$@" </dev/null
}

# flags_of DIR: set flags to go test's flags for the package in DIR, and covers to what follows it. assets runs
# without the race detector. It holds no Go code but its embedded files, and its tests
# run the guest scripts, which start the test binary again for each fake command they run, over and
# over in the cases that stop the carry before each command. The race detector makes each of those
# starts several times slower, in a process with one goroutine, and in the test's own process it
# would watch only the harness, where each case works in a folder of its own. It gets an hour, as those
# cases take more than 30 minutes on a Linux host with 8 slow cores.
flags_of() {
  covers=(-args -test.gocoverdir="$cov/unit")
  case $1 in
    assets) flags=(-cover -timeout 60m) ;;
    tests/e2e) flags=(-race -tags e2e) covers=() ;;
    *) flags=(-race -cover) ;;
  esac
}

# The quarantined tests (testdata/quarantine.txt), a line for each package that has any: its folder, a pattern of
# all of them, which its run skips, and a pattern of each, which run on their own after the others.
"$tc" quarantine plan >"$home/quarantine"
assets_skip=() e2e_skip=() apart=()
while IFS=$'\t' read -r dir skip _; do
  case $dir in
    assets) assets_skip=(-skip "$skip") ;;
    tests/e2e) e2e_skip=(-skip "$skip") ;;
    *) apart+=("$dir" "$skip") ;;
  esac
done <"$home/quarantine"

module=$(go list -m)
pkgs=()
while IFS= read -r p; do
  dir=${p#"$module/"}
  [ "$dir" != assets ] || continue
  if grep -qxF "$dir" < <(cut -f 1 "$home/quarantine"); then continue; fi
  pkgs+=("$p")
done < <(go list ./...)
flags_of others
run_tests packages "${flags[@]}" "${pkgs[@]}" "${covers[@]}" || rc=1
for ((i = 0; i < ${#apart[@]}; i += 2)); do
  run_tests "package-$i" "${flags[@]}" -skip "${apart[i + 1]}" "./${apart[i]}" "${covers[@]}" || rc=1
done

# On Linux, where the stop units run, the gate proves the units file current: each unit adds its line to a names
# file of the run's own, which scripts/carry-shards.sh gate holds to the file. A run that shards them, keeps its own
# names, runs the matrix's full set or the real tools is left as it is: CI's check and those runs check their own.
carry_names=
if [ "$(uname -s)" = Linux ] && [ -z "${DEVVM_CARRY_SHARD-}${DEVVM_CARRY_SHARD_NAMES-}${DEVVM_CARRY_MATRIX-}${DEVVM_CARRY_REAL-}" ]; then
  carry_names="$home/carry-names"
  export DEVVM_CARRY_SHARD_NAMES="$carry_names"
fi
flags_of assets
run_tests assets "${flags[@]}" ${assets_skip[@]+"${assets_skip[@]}"} ./assets "${covers[@]}" || rc=1
unset DEVVM_CARRY_SHARD_NAMES
if [ -n "$carry_names" ]; then
  scripts/carry-shards.sh gate "$carry_names" assets/testdata/carry-units.txt || rc=1
fi
# The end-to-end runner's own tests, which need no VM: tests/e2e builds only with the e2e tag, and
# its TestE2E, the run itself, is left out.
flags_of tests/e2e
run_tests e2e-harness "${flags[@]}" ${e2e_skip[@]+"${e2e_skip[@]}"} -run '^TestHarness' ./tests/e2e || rc=1
main=("${files[@]}")

# Each quarantined test on its own, whose failure is only reported.
files=()
while IFS=$'\t' read -r dir _ patterns; do
  while IFS= read -r pattern; do
    flags_of "$dir"
    run_tests "quarantined-${#files[@]}" "${flags[@]}" -run "$pattern" "./$dir" ${covers[@]+"${covers[@]}"} || true
  done < <(tr '\t' '\n' <<<"$patterns")
done <"$home/quarantine"

"$tc" seeds "${main[@]}" || rc=1
"$tc" skips "${main[@]}" ${files[@]+"${files[@]}"} || rc=1
"$tc" removed "$base" || rc=1
[ ${#files[@]} -eq 0 ] || "$tc" quarantine report "${files[@]}" || rc=1
if [ "$rc" -ne 0 ]; then
  echo "scripts/test.sh: the run failed, so the subtests, the stress run and the coverage aren't checked" >&2
  exit "$rc"
fi

# The checks that run tests again, each where it's due.
for check in subtests stress; do
  why="$("$tc" due "$check")"
  if [ -n "$why" ]; then
    echo "scripts/test.sh: the $check check doesn't run here: $why"
  else
    "$tc" "$check" "$base" "${main[@]}" || rc=1
  fi
done

# Each CLI test script writes its devvm's coverage to a folder of its own under $cov/cli, so
# devvm runs in parallel scripts don't race on one meta-data file. A script that never ran
# devvm leaves its folder empty, and it's left out.
inputs="$cov/unit"
for dir in "$cov/cli"/*/; do
  dir="${dir%/}"
  if [ -d "$dir" ] && [ -n "$(ls -A "$dir")" ]; then inputs="$inputs,$dir"; fi
done
go tool covdata merge -i="$inputs" -o="$cov/merged"
go tool covdata percent -i="$cov/merged" >"$cov/percents"
scripts/coverage.sh "$mode" "$cov/percents" || rc=1
exit "$rc"

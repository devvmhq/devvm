#!/bin/bash
# Run assets's test binary in a throwaway container of a guest's image, so the cases run on the
# userland of the guest that runs the scripts they test: its bash, awk, sed and sort.
#   scripts/guest-real.sh IMAGE --carry-shard I/N NAMES JSON
#       shard I of N of the carry's stop units (assets/testdata/carry-units.txt): NAMES gets the
#       header shard I/N, then each unit's ran or skip line, and JSON go test's events
# IMAGE is a name of the table below, each pinned by the digest of its tag's index, which lists an
# image for each architecture (scripts/bump.sh guest-images moves them). The binary is built on this
# host, and runs with no network, the checkout read-only, a HOME and TMPDIR of its own that are
# removed however the run ends, and TZ passed on.
# The container tool is docker when its daemon answers, else podman, which keeps the invoking user's
# uid inside (--userns=keep-id); with SELinux enforcing, the container's files aren't relabelled.
# The run is the invoking uid's, never root's: root writes through modes that refuse anyone else, so
# a case that checks a read-only file can't fail as it must (TestShimFullDiskStops' does), and the
# script refuses uid 0, run as root or named. On GitHub that's the runner's 1001, which the image has
# no account for. DEVVM_GUEST_USER=UID:GID runs as another uid instead, for a probe of that: as on
# GitHub, from a host whose uid is one the image has an account for. Its folders are then open to
# every user (mode 1777).
# DEVVM_GUEST_CPUS=LIST holds the container to those CPUs (--cpuset-cpus), such as 4-7 on a host that
# other jobs share; the build on this host takes the CPUs that the script was started on.
# The image has no zone files, where TZ alone would give UTC unsaid, so the host's are lent,
# read-only, and the run says the zone's offsets in January and July.
set -euo pipefail
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# The images, by IMAGE with : and . as _, and _image after.
# shellcheck disable=SC2034  # read by its name, ${!var}
ubuntu_26_04_image=docker.io/library/ubuntu:26.04@sha256:a8417def3fc37c2d8cf513fe69ef871d415a45a27847779fae461c5047710edd

usage() { echo "usage: scripts/guest-real.sh IMAGE --carry-shard I/N NAMES JSON" >&2; exit 2; }
die() { echo "guest-real: $*" >&2; exit 1; }

[[ $# -eq 5 && $2 == --carry-shard ]] || usage
spec=$3 names=$4 json=$5
[[ $spec =~ ^([1-9][0-9]*)/([1-9][0-9]*)$ ]] || usage
(( BASH_REMATCH[1] <= BASH_REMATCH[2] )) || usage
var=${1//[:.]/_}_image
[[ $var =~ ^[a-z][a-z0-9_]*$ ]] || usage
image=${!var-}
[[ -n $image ]] || die "no image $1 in scripts/guest-real.sh's table"
case $names in /*) ;; *) names=$PWD/$names ;; esac
case $json in /*) ;; *) json=$PWD/$json ;; esac

# The tests that have the units, as -test.run's pattern: each unit's name up to its first /.
units=$root/assets/testdata/carry-units.txt
[[ -f $units ]] || die "no $units"
tests=$(awk '!/^#/ && NF && $1 != "shards" && $1 != "group" { sub(/\/.*/, "", $1); print $1 }' "$units" | LC_ALL=C sort -u)
[[ -n $tests ]] || die "$units lists no unit"
while IFS= read -r t; do
  [[ $t =~ ^Test[A-Za-z0-9_]+$ ]] || die "$units has a unit of $t, which isn't a test's name"
done <<<"$tests"
run="^($(paste -sd '|' - <<<"$tests"))\$"

[[ -d /usr/share/zoneinfo ]] ||
  die "this host has no /usr/share/zoneinfo to lend the container, which has none, so every zone would be UTC"

user=${DEVVM_GUEST_USER:-$(id -u):$(id -g)}
[[ $user =~ ^[0-9]+:[0-9]+$ ]] || die "DEVVM_GUEST_USER is $user, not UID:GID"
[[ $user =~ ^0*[1-9] ]] ||
  die "the run would be root's, as uid ${user%%:*}, which writes through modes that refuse anyone else: run it as another user, or set DEVVM_GUEST_USER=UID:GID to one"
opts=(--rm --network none --user "$user")
if [[ -n ${DEVVM_GUEST_CPUS-} ]]; then
  [[ $DEVVM_GUEST_CPUS =~ ^[0-9]+(-[0-9]+)?(,[0-9]+(-[0-9]+)?)*$ ]] ||
    die "DEVVM_GUEST_CPUS is $DEVVM_GUEST_CPUS, not a list of CPUs such as 4-7 or 0,2"
  opts+=(--cpuset-cpus "$DEVVM_GUEST_CPUS")
fi
if docker info >/dev/null 2>&1; then
  tool=docker
elif command -v podman >/dev/null; then
  tool=podman
  opts+=(--userns=keep-id)
else
  die "neither docker, whose daemon didn't answer, nor podman is here"
fi
if [[ $(cat /sys/fs/selinux/enforce 2>/dev/null || true) == 1 ]]; then opts+=(--security-opt label=disable); fi
opts+=(-v /usr/share/zoneinfo:/usr/share/zoneinfo:ro -e TZ)

work=$(mktemp -d "${TMPDIR:-/tmp}/devvm-guest-real.XXXXXX")
name=devvm-guest-real-$$-$RANDOM
started=false
# cleanup removes the run's container, if a kill left it, and WORK. Another uid's files are removed
# in a container as that uid first, as this one may not remove them.
# shellcheck disable=SC2329  # the EXIT trap's
cleanup() {
  if $started; then
    "$tool" rm -f "$name" >/dev/null 2>&1 || true
    if [[ -n ${DEVVM_GUEST_USER-} ]]; then
      "$tool" run "${opts[@]}" -v "$work/run:/w/run" "$image" \
        sh -c 'chmod -R u+w /w/run; find /w/run -mindepth 1 -delete' >/dev/null 2>&1 || true
    fi
  fi
  chmod -R u+w "$work" 2>/dev/null || true
  rm -rf "$work" || echo "guest-real: couldn't remove $work" >&2
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
mkdir -p "$work/bin" "$work/run/home" "$work/run/tmp"
printf 'shard %s\n' "$spec" >"$work/run/names"
if [[ -n ${DEVVM_GUEST_USER-} ]]; then
  chmod 1777 "$work/run" "$work/run/home" "$work/run/tmp"
  chmod 666 "$work/run/names"
fi

(cd "$root" && CGO_ENABLED=0 go test -c -o "$work/bin/assets.test" ./assets)

# Pulled by digest, when it isn't here, with two retries: GitHub's runners pull from Docker Hub
# without its rate limit, but a pull can still be refused.
if ! "$tool" image inspect "$image" >/dev/null 2>&1; then
  for wait in 30 60 ''; do
    if "$tool" pull -q "$image"; then break; fi
    [[ -n $wait ]] || die "couldn't pull $image"
    echo "guest-real: couldn't pull $image; trying again in ${wait}s" >&2
    sleep "$wait"
  done
fi

started=true
# The zone's offsets on 2026-01-15 and 2026-07-15, at noon UTC, as the container sees them.
jan=$("$tool" run "${opts[@]}" "$image" date -d @1768478400 +%z)
jul=$("$tool" run "${opts[@]}" "$image" date -d @1784116800 +%z)
echo "guest-real: shard $spec in $image, by $tool, as $user; TZ=${TZ-} there is $jan in January and $jul in July"

rc=0
(cd "$root" && gotestsum --jsonfile "$json" --format standard-quiet --hide-summary=skipped --raw-command -- \
  go tool test2json -t -p github.com/devvmhq/devvm/assets \
  "$tool" run "${opts[@]}" --name "$name" -v "$root:/src:ro" -v "$work/bin:/w/bin:ro" -v "$work/run:/w/run" \
  -e HOME=/w/run/home -e TMPDIR=/w/run/tmp -e DEVVM_CARRY_SHARD="$spec" -e DEVVM_CARRY_SHARD_NAMES=/w/run/names \
  -w /src/assets "$image" /w/bin/assets.test -test.v=test2json -test.timeout 25m -test.run "$run") || rc=$?
# The tests that took a minute or more, slowest first, also when one failed, so a run's log says
# how long its parts take.
echo "guest-real: shard $spec's tests that took a minute or more:"
gotestsum tool slowest --jsonfile "$json" --threshold 1m || true
cp "$work/run/names" "$names"
exit "$rc"

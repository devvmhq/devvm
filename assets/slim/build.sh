#!/bin/bash
# build.sh STEP [ARG], as root in a slim base's build VM, a VM of Ubuntu's pinned cloud image: each of
# the build's steps but the ones that run in the root it builds (base.sh and the features, in a
# chroot of it) and apt.sh's. In the recipe's order:
#   sources URL  the pin's one source, whose InRelease files and lists are devvm's (SNAP), never a
#                server's, so they alone decide every version, and whose packages come from the
#                first place that has each, in order (devvm-fetch --mirror-list): devvm's cache
#                (apt.sh's share, which sorts first), ubuntu-mirror, your [mirrors], Ubuntu's
#                archive pool, and for a snapshot at URL the snapshot service; nothing when replaying
#   tools        the build's own tools, from the same sources, each with every package it needs held
#                at the snapshot's version, so a build VM of any cloud image, or a container, runs the
#                same programs and libraries for every step that writes a byte
#   root TIME    mmdebstrap's minbase of Ubuntu with packages.txt, in root/, from those sources and
#                devvm's copy of the archive key alone, at the snapshot's TIME
#   enter        root/ made ready for a chroot: /proc, /sys and /dev, this VM's apt sources, lists and
#                package cache, so what installs there is recorded with the rest, devvm's caches'
#                shares when the build has them, and no services
#   bundle TIME [full]  the kernel's packages for linux-image-generic's release, from the same
#                sources, and bundle.sh's kernel bundle of them in out/, with its full set of modules
#                too when full is given
#   finish       the guest (install.sh), the root's own settings, and the check that apt can't put a
#                kernel in it
#   leave        root/ out of the chroot: its own apt sources, devvm's file of Ubuntu's archive for
#                its architecture (never the pin's), no lists or packages; and this VM's lists down
#                to the pin's (lists)
#   lists        this VM's lists down to the pin's, which apt.sh end then gives back: a kernel
#                bundle's build alone, which makes no root, runs sources, tools, bundle and this
#   seal         the checks that the root holds nothing of the build or of anyone
#   pack-layer NAME TIME  as root in a slim layer's build VM: what the layer changed, as its
#                read-only image on standard output
#   image GIB    the root as an lz4hc EROFS image labelled devvm-root, with devvm/base-key, and the
#                template, an ext4 file system of GIB GiB labelled devvm-disk, in out/
#   out          a tar stream of out/ on standard output, the template sparse
#   pack         what a published base holds of out/, in publish/: devvm-basebuild's, after the
#                recipe, and no step of it
# Every time in what it makes is the snapshot's (TIME), or for the bundle its kernel package's, so the
# same recipe makes the same bytes on any builder. DEVVM_ROOT_KEY, which the builder exports, is the
# root's key, which the root's devvm/base-key holds and the initrd checks against the kernel's
# command line.
# A layer's image is the exception: its files keep their own times (pack-layer).
# DEVVM_SLIM_TEST is the tests' harness: a folder that stands for /var/lib/devvm-build, its vm/ for
# the build VM's own / where a step reads or writes the VM's apt, CAs, units or Nix (V), and its root/
# for base's root, which pack-layer's unit runs from.
set -euo pipefail
export DEBIAN_FRONTEND=noninteractive LC_ALL=C
umask 022
S=${DEVVM_SLIM_TEST:-/var/lib/devvm-build}
V=${DEVVM_SLIM_TEST:+$DEVVM_SLIM_TEST/vm}
F=$S/files ROOT=$S/root OUT=$S/out
P=$V/var/cache/devvm/packages
DOWNLOADS=/mnt/devvm-downloads
# devvm's cache of packages, read-only, when the build has it (apt.sh begin).
PACKAGES=/mnt/devvm-packages
# The pin's InRelease files and package lists, which devvm gives the build with its packages'
# input, laid out as the snapshot serves them (dists/<suite>/InRelease, dists/<suite>/main/
# binary-arm64/Packages), so apt in the build VM reads none from a server (sources).
SNAP=$P/snapshot
suites="resolute resolute-updates resolute-security"
# The pin's one apt source, a mirror+file: list of places: SNAP first, where apt reads every list
# from, then each place a package may come from, tried in order, a missing file moving apt on to
# the next (apt-transport-mirror(1)). It's in the folder that enter binds into the root, so the
# root's apt reads the same. apt reads sources.list.d's files in C order, and of the instances of
# one version it takes the one listed first (apt_preferences(5)), so apt.sh's share of devvm's
# cache, which sorts before it, gives every package it has, and the pin's lists still choose
# every version: devvm checks each file against them wherever it came from.
pinsrc=devvm-pin.sources cachesrc=00devvm-cache.list
pinlist=$P/pin.mirrors
# What sources found of the pin, which unfetched and snapaddr read: the snapshot service's address
# (empty for a pin of ubuntu-mirror's own lists), and each place the mirror list left out as it
# didn't answer, a line each.
PIN=$P/pin

die() {
  echo "devvm: build.sh: $*" >&2
  exit 1
}

# epoch TIME: SOURCE_DATE_EPOCH, the snapshot's TIME (20261128T000000Z) in seconds.
epoch() {
  [[ $1 =~ ^([0-9]{4})([0-9]{2})([0-9]{2})T([0-9]{2})([0-9]{2})([0-9]{2})Z$ ]] || die "not a snapshot's time: $1"
  SOURCE_DATE_EPOCH=$(date -u -d "${BASH_REMATCH[1]}-${BASH_REMATCH[2]}-${BASH_REMATCH[3]} ${BASH_REMATCH[4]}:${BASH_REMATCH[5]}:${BASH_REMATCH[6]}" +%s)
  export SOURCE_DATE_EPOCH
}

# replaying: whether apt.sh begin gave apt only the packages this key recorded.
replaying() { [[ -f $P/in/Packages ]]; }

# listprefix URL: the start of the names apt gives the lists it fetches from URL, of any scheme:
# mirror+file:/var/cache/devvm/packages/pin.mirrors gives _var_cache_devvm_packages_pin.mirrors_.
# apt also %-escapes some characters ("_", "~", "%" and more), which the pin's list's path
# doesn't have.
listprefix() {
  local u=${1#*:}
  u=${u#//}
  u=${u%/}
  printf '%s_' "${u//\//_}"
}

# pinned: the pin's source as devvm gave it (apt.sh's in/pinned): snapshot, or mirror for one of
# ubuntu-mirror's own lists.
pinned() {
  local s
  s=$(cat "$P/in/pinned" 2>/dev/null || true)
  case $s in
    snapshot | mirror) printf '%s' "$s" ;;
    *) die "devvm gave the build no pin it knows: ${s:-none}" ;;
  esac
}

# sources [URL]: the pin's one source (pinsrc), its mirror list written by devvm-fetch, which knows
# your mirrors, and apt's lists read from SNAP alone, so the update asks no server. URL is the
# snapshot service at the pin, which a snapshot's pin needs. What else apt reads would come before
# the pin's lists or beside them, so the step fails naming it: apt reads nothing but the share of
# devvm's cache, which apt.sh begin wrote, and this.
sources() {
  local url=${1-} f s names='' want src
  replaying && return 0
  src=$(pinned) || exit 1
  case $src in
    snapshot) [[ $url == https://* || $url == http://* ]] || die "not a snapshot's address: $url" ;;
    mirror) url='' ;;
  esac
  for s in $suites; do
    [[ -f $SNAP/dists/$s/InRelease ]] || die "devvm gave the build no InRelease of the pin's $s"
  done
  : "${devvm_fetch_sh:?}"
  mkdir -p "$PIN"
  sh -c "$devvm_fetch_sh" devvm-fetch --mirror-list "$pinlist" "$PIN/left-out" "$(dpkg --print-architecture)" "$SNAP" ${url:+"$url"} ||
    die "the pin's list of where packages come from couldn't be written (above)"
  printf '%s\n' "$url" > "$PIN/snapshot"
  printf 'Types: deb\nURIs: mirror+file:%s\nSuites: %s\nComponents: main restricted universe multiverse\nSigned-By: %s\n' \
    "$pinlist" "$suites" "$F/ubuntu-archive.gpg" > "$V/etc/apt/sources.list.d/$pinsrc"
  [[ ! -e $V/etc/apt/sources.list ]] || die "apt reads /etc/apt/sources.list beside the pin's source"
  # Only the files apt reads, *.list and *.sources, in the C order apt reads them in.
  for f in "$V"/etc/apt/sources.list.d/*; do
    case $f in *.list | *.sources) names="$names ${f##*/}" ;; esac
  done
  want=" $pinsrc"
  [[ ! -f $V/etc/apt/sources.list.d/$cachesrc ]] || want=" $cachesrc$want"
  [[ $names == "$want" ]] || die "apt reads more sources than the pin's and devvm's cache, or in another order:$names"
  if ! apt-get update --error-on=any; then
    die "apt couldn't read the pin's lists that devvm gave the build (above)"
  fi
}

# The builder's tools that write the bytes of what the build makes, or read them: each is held, with
# every package it needs, at the snapshot's version (tools).
toolset=(mmdebstrap apt dpkg perl-base tar gzip coreutils findutils sed grep mawk cpio zstd kmod e2fsprogs erofs-utils)

# The tools' pin. apt takes the first pin in preferences.d's files, in C order, that matches a source,
# so this one sorts before any of the cloud image's.
toolspin=00devvm-tools

# tools_source: where the build's tools come from: the pin's source, as sources wrote it, or,
# replaying, the recorded packages' local source, as apt.sh begin wrote it. Without the snapshot's
# source the build fails, as nothing would hold the tools at its versions.
tools_source() {
  local u
  if replaying; then
    printf 'file:%s/in' "$P"
    return 0
  fi
  u=$(sed -n 's/^URIs: *//p' "$V/etc/apt/sources.list.d/$pinsrc" 2>/dev/null || true)
  [[ -n $u ]] || die "the build's tools have no pin to come from: $V/etc/apt/sources.list.d/$pinsrc names none"
  printf '%s' "$u"
}

# candidate PKG SRC: the version apt installs of PKG, "(none)" or nothing when it has none, and fails
# unless that version is SRC's at priority 1001: under tools' pin, the snapshot's, or what a replay
# recorded, even when what's installed is newer. A pin that didn't take leaves apt a newer version
# installed, which no source of the snapshot lists, so the check doesn't rest on apt's candidate. A
# replay has only the packages its recording downloaded, so a package of the closure that the
# recording's builder had already, at the snapshot's version, isn't there: it passes when it's
# installed and apt's candidate, as the recording left it.
candidate() {
  local replay=
  replaying && replay=1
  apt-cache policy "$1" | awk -v src="$2" -v replay="$replay" '
    # A phased update is a version of the snapshot like any other: apt marks it after its priority.
    { sub(/ \(phased [0-9]+%\)$/, "") }
    /^  Candidate: / { want = $2; next }
    /^ \*\*\* / || /^     [^ ]/ {
      cur = $(NF - 1) == want && $NF == 1001
      if ($1 == "***" && $2 == want) installed = 1
      next
    }
    $2 == src || $2 == src "/" { listed = 1; if (cur && $1 == 1001) ok = 1 }
    END { print want; exit !(ok || (replay && !listed && installed)) }'
}

# not_snapshot PKG VERSION SRC: the build fails, as apt has no VERSION of PKG, or one that isn't SRC's.
not_snapshot() {
  [[ -n $2 && $2 != "(none)" ]] || die "apt has no version of $1, which the build's tools need"
  die "apt would install $1 $2, which isn't the pin's ($3), so the build's tools wouldn't be the pin's"
}

# pin_tools: every package of the pin's lists at priority 1001, which apt needs before it goes down
# to an older version than the one installed. apt gives a mirror+file: source's lists no origin,
# nor the share's copy: list or a replay's file: one, so origin "" names them all, and not what
# dpkg says is installed. tools takes it out again, so nothing else in the build VM gets it.
pin_tools() {
  printf 'Package: *\nPin: origin ""\nPin-Priority: 1001\n' > "$V/etc/apt/preferences.d/$toolspin"
}

# closure: each package installed that the toolset needs, itself included, one a line.
closure() {
  apt-cache depends --recurse --installed --no-recommends --no-suggests --no-conflicts --no-breaks \
    --no-replaces --no-enhances "${toolset[@]}" | sed -n 's/:.*//; /^[a-z0-9]/p' | sort -u
}

# tools: the toolset installed, then each package of its closure moved to its candidate, the
# snapshot's version (candidate), up or down, until every one is there, checked with dpkg-query: a
# cloud image or a container newer or older than the snapshot then runs the same tools. A package
# that won't get there, or whose candidate isn't the snapshot's, fails the build, naming it.
# needrestart, which a cloud image has, restarts nothing meanwhile, as its ssh and network carry the
# build.
# tools_install PKG=VERSION...: apt installs them, its output kept, so a download that failed says
# which source didn't give it (unfetched), as the root's and the kernel's do: a pin older than
# Ubuntu's archive's packages needs the snapshot service for those.
tools_install() {
  mkdir -p "$S"
  if ! apt-get install -y --no-install-recommends --allow-downgrades "$@" 2>&1 | tee "$S/tools.log"; then
    unfetched "$S/tools.log" "the build's tools" "apt didn't install the build's tools (above)"
  fi
  camefrom "$S/tools.log"
}

tools() {
  local p have want round src
  local moves=()
  export NEEDRESTART_SUSPEND=1
  src=$(tools_source)
  pin_tools
  for p in "${toolset[@]}"; do
    want=$(candidate "$p" "$src") || not_snapshot "$p" "$want" "$src"
    moves+=("$p=$want")
  done
  tools_install "${moves[@]}"
  for round in 1 2 3 4; do
    moves=()
    for p in $(closure); do
      want=$(candidate "$p" "$src") || not_snapshot "$p" "$want" "$src"
      have=$(dpkg-query -W -f='${Version}' "$p" 2>/dev/null || true)
      [[ $have == "$want" ]] || moves+=("$p=$want")
    done
    if [[ ${#moves[@]} == 0 ]]; then
      rm -f "$V/etc/apt/preferences.d/$toolspin"
      return 0
    fi
    [[ $round -lt 4 ]] || die "the build's tools aren't the pin's: ${moves[*]}"
    tools_install "${moves[@]}"
  done
}

root() {
  local at=$1 f list
  local srcs=() opts=()
  epoch "$at"
  list=$(sed 's/#.*//' "$F/packages.txt" | xargs | tr ' ' ',')
  rm -rf "$ROOT" "$S/mm"
  mkdir -p "$S/mm"
  # This VM's sources as they are now, each checked with devvm's copy of the archive key.
  for f in "$V"/etc/apt/sources.list.d/*; do
    [[ -f $f ]] || continue
    sed "s|^Signed-By: .*|Signed-By: $F/ubuntu-archive.gpg|" "$f" > "$S/mm/${f##*/}"
    srcs+=("$S/mm/${f##*/}")
  done
  [[ ${#srcs[@]} -gt 0 ]] || die "apt has no sources"
  for f in "$V"/etc/apt/apt.conf.d/50devvm-*; do
    [[ -f $f ]] && opts+=("--aptopt=$f")
  done
  if replaying; then
    # The recorded packages' flat folder names no suite, which mmdebstrap picks minbase's
    # Priority: required packages by: a Release for it says it's resolute's.
    printf 'Origin: Ubuntu\nLabel: Ubuntu\nSuite: resolute\nCodename: resolute\nArchitectures: %s all\n' \
      "$(dpkg --print-architecture)" > "$P/in/Release"
    apt-get update
    # mmdebstrap's own hook binds the file: folder into the root while it installs.
    opts+=(--hook-dir=/usr/share/mmdebstrap/hooks/file-mirror-automount)
  fi
  # essential/unlink kept: the essential packages' .deb files stay, so they're recorded too.
  # The man pages' folders stay, empty: the exclusions, which stay in the root's dpkg settings,
  # leave them out, and update-alternatives fails a package whose alternative names a man page
  # there, such as OpenJDK's java.1.gz.
  # mmdebstrap runs no apt-get update of its own (--skip=update): its first setup hook gives its apt
  # this VM's lists of the same sources, the pin's that sources' update read from SNAP and the
  # share's, or a replay's. mmdebstrap exits 25 whatever failed, so apt's lines it passes on say
  # whether a fetch did (unfetched), and where each package came from (camefrom): it prints them
  # only with --verbose, which also writes dpkg's and apt's output in place of progress bars.
  if ! mmdebstrap --mode=root --variant=minbase --verbose --architectures="$(dpkg --print-architecture)" \
    --keyring="$F/ubuntu-archive.gpg" ${opts[@]+"${opts[@]}"} --skip=essential/unlink --skip=update \
    --setup-hook="mkdir -p \"\$1/var/lib/apt/lists\" && for f in $(printf '%q' "$V")/var/lib/apt/lists/*_*; do [ ! -f \"\$f\" ] || cp \"\$f\" \"\$1/var/lib/apt/lists/\" || exit 1; done" \
    --dpkgopt='path-exclude=/usr/share/doc/*' --dpkgopt='path-include=/usr/share/doc/*/copyright' \
    --dpkgopt='path-exclude=/usr/share/man/*' --dpkgopt='path-exclude=/usr/share/info/*' \
    --dpkgopt='path-exclude=/usr/share/locale/*' --dpkgopt='path-include=/usr/share/locale/locale.alias' \
    --dpkgopt='path-exclude=/usr/share/lintian/*' \
    --include="$list" \
    --customize-hook='for s in 1 2 3 4 5 6 7 8; do mkdir -p "$1/usr/share/man/man$s"; done' \
    --customize-hook='for d in "$1"/var/cache/apt/archives/*.deb; do [ ! -e "$d" ] || cp "$d" /var/cache/apt/archives/; done' \
    resolute "$ROOT" "${srcs[@]}" 2>&1 | tee "$S/mm/mmdebstrap.log" >&2; then
    unfetched "$S/mm/mmdebstrap.log" "the root's packages" "mmdebstrap didn't make the root (above)"
  fi
  camefrom "$S/mm/mmdebstrap.log"
}

# bind FROM TO: FROM bound at TO in the root.
bind() {
  mkdir -p "$ROOT$2"
  mount --bind "$1" "$ROOT$2"
}

enter() {
  mount -t proc proc "$ROOT/proc"
  mount -t sysfs sysfs "$ROOT/sys"
  bind /dev /dev
  bind /dev/pts /dev/pts
  bind /var/cache/apt/archives /var/cache/apt/archives
  bind /var/lib/apt/lists /var/lib/apt/lists
  bind /var/cache/devvm /var/cache/devvm
  # devvm's caches, when the build has them, for the steps in the root: its downloads (devvm-fetch)
  # and its packages (apt, through the sources copied in below), each at its own path there, as
  # the /var/cache/devvm bind holds the pin's mirror list and lists at theirs.
  local m
  for m in "$DOWNLOADS" "$PACKAGES"; do
    if mountpoint -q "$m"; then
      mkdir -p "$ROOT$m"
      mount --bind -o ro "$m" "$ROOT$m"
    fi
  done
  bind "$F" "$F"
  rm -rf "$ROOT/etc/apt/sources.list.d" "$ROOT/etc/apt/sources.list"
  cp -a /etc/apt/sources.list.d "$ROOT/etc/apt/"
  cp /etc/apt/apt.conf.d/50devvm-* "$ROOT/etc/apt/apt.conf.d/"
  rm -f "$ROOT/etc/resolv.conf"
  cp -L /etc/resolv.conf "$ROOT/etc/resolv.conf"
  printf '#!/bin/sh\nexit 101\n' > "$ROOT/usr/sbin/policy-rc.d"
  chmod 755 "$ROOT/usr/sbin/policy-rc.d"
}

# bare ADDRESS: ADDRESS as apt's lines are compared with it: no scheme, as a redirect from http to
# https is still the same place, and no / at its end.
bare() {
  local u=${1#*://}
  while [[ $u == */ ]]; do u=${u%/}; done
  printf '%s' "$u"
}

# snapaddr: the snapshot service's address at the pin, as sources wrote it (bare); nothing for a pin
# of ubuntu-mirror's own lists, or a replay.
snapaddr() {
  local u
  u=$(cat "$PIN/snapshot" 2>/dev/null || true)
  [[ -z $u ]] || bare "$u"
}

# leftout: each place the pin's mirror list left out, as it didn't answer (bare), a line each.
leftout() {
  local u
  [[ -f $PIN/left-out ]] || return 0
  while IFS= read -r u; do
    [[ -z $u ]] || printf '%s\n' "$(bare "$u")"
  done < "$PIN/left-out"
}

# listed: how many places the pin's mirror list gives packages from.
listed() { awk -F'\t' '$NF == "type:deb" { n++ } END { print n + 0 }' "$pinlist" 2>/dev/null || echo 0; }

# unfetched LOG WHAT FAILED: apt, or mmdebstrap's apt, failed with its output in LOG; it exits with
# what failed. Only apt's own summary, an E: line that it failed to fetch, says a fetch failed as a
# whole: without one, as when mmdebstrap fails in dpkg or a hook after its fetches, it fails as the
# script, saying FAILED, whatever Err: lines there are. Through the pin's mirror list, apt prints
# an Ign:<n> line naming each place as it tries it for item n, then one Err:<n> line, which names
# the list itself, or sometimes a place, then each place's reason, an indented line each, and an E:
# line with the last one's. So the place an item ended at is the one its last Ign:<n> line names,
# or with none, its Err:<n> line's, when that's a place. Of every item that failed, the first of
# these that holds of any is the exit:
#   1. the script's failure (FAILED), for an Err:<n> line naming the list with no Ign:<n> before
#      it, the mirror method's own failure on this machine, while the list has a place to try
#   2. 76, an item that ended at the snapshot service
#   3. 76, the snapshot service left out of the list though another place answered: the file is
#      one no place that answered gives, and the place that keeps every pinned file was out of reach
#   4. 75, no place answered: the list holds none, or an item's every reason is a failure to
#      resolve or connect, as on a machine that's offline
#   5. 80, a place that answered hasn't the file (404 or 410), and no place after it gave it
#   6. 75, anything else, such as a place that answered and wouldn't give it (401, 403, 5xx)
unfetched() {
  local snap rule
  awk '/^E: (Failed to fetch|Unable to fetch some archives)/ { f = 1 } END { exit !f }' "$1" || die "$3"
  # A replay's one source is its folder of recorded packages, so no server failed it.
  ! replaying || die "$3"
  snap=$(snapaddr)
  rule=$(awk -v snap="$snap" -v left="$(leftout | tr '\n' ' ')" -v listed="$(listed)" '
    function bare(u) { sub(/^[a-z+]+:\/\//, "", u); sub(/\/+$/, "", u); return u }
    function islist(u) { return u ~ /^mirror\+/ }
    BEGIN { n = split(left, l, " "); for (i = 1; i <= n; i++) { gone[l[i]] = 1; if (l[i] == snap) snapgone = 1 } }
    # A line after Err:<n> that is indented is a reason of item n.
    item != "" && /^ / {
      r = $0; sub(/^ +/, "", r); reasons[item] = reasons[item] "\n" r
      if (r !~ /[Rr]esolv|[Cc]onnect|[Tt]imed out/) answered[item] = 1
      if (r ~ /^(404|410)( |$)/) missing[item] = 1
      next
    }
    { item = "" }
    $1 ~ /^Ign:[0-9]+$/ { n = substr($1, 5); if (!islist($2)) last[n] = bare($2); next }
    $1 ~ /^Err:[0-9]+$/ {
      n = substr($1, 5); item = n; failed[n] = 1
      if (!(n in last)) { if (islist($2)) own = 1; else last[n] = bare($2) }
    }
    END {
      if (own && listed > 0) { print 1; exit }
      for (n in failed) if (snap != "" && last[n] == snap) { print 2; exit }
      for (n in failed) if (snapgone && listed > 0) { print 3; exit }
      for (n in failed) if (listed == 0 || !answered[n]) { print 4; exit }
      for (n in failed) if (missing[n]) { print 5; exit }
      print 6
    }' "$1")
  case $rule in
    1) die "$3" ;;
    2 | 3)
      echo "devvm: Ubuntu's snapshot service didn't give $2 (above)" >&2
      exit 76
      ;;
    5)
      echo "devvm: no source of packages that answered had a file of $2 that the pin names (above)" >&2
      exit 80
      ;;
    *)
      echo "devvm: no source of packages gave $2 (above)" >&2
      exit 75
      ;;
  esac
}

# camefrom LOG: a line for each package that apt's lines in LOG say came from anywhere but devvm's
# cache or a replay's folder, naming the place, without a login it may hold.
camefrom() {
  awk '$1 ~ /^Get:[0-9]+$/ && $2 !~ /^(copy|file):/ && NF >= 7 {
    u = $2; sub(/:\/\/[^\/@]*@/, "://", u)
    print "devvm: " $5 " " $7 " came from " u }' "$1" >&2
}

# download W PKG...: apt's download of each package into W/debs, from the first place that has it
# (sources), naming each that didn't come from devvm's cache (camefrom). When apt gets one from no
# place, unfetched says which failed.
download() {
  local w=$1
  shift
  if ! (cd "$w/debs" && apt-get download "$@") 2>&1 | tee "$w/download.log"; then
    unfetched "$w/download.log" "the kernel's packages" "apt didn't download the kernel's packages (above)"
  fi
  camefrom "$w/download.log"
}

bundle() {
  local at=$1 set=${2:-} abi w=$S/bundle
  [[ -z $set || $set == full ]] || die "not a set of modules: $set"
  rm -rf "$w"
  mkdir -p "$w/debs" "$OUT"
  chmod 755 "$w" "$w/debs"
  # apt downloads as its own user where it can write.
  ! id _apt >/dev/null 2>&1 || chown _apt "$w/debs"
  download "$w" linux-image-generic
  abi=$(dpkg-deb -f "$w"/debs/linux-image-generic_*.deb Depends | tr ',' '\n' |
    sed -n 's/^ *linux-image-\([0-9][0-9.]*-[0-9][0-9]*\)-generic\( .*\)\{0,1\}$/\1/p' | head -n 1)
  [[ -n $abi ]] || die "linux-image-generic names no kernel release"
  download "$w" "linux-image-unsigned-$abi-generic" "linux-modules-$abi-generic" \
    "linux-headers-$abi-generic" "linux-headers-$abi" busybox-static
  # Recorded with the rest by apt.sh end.
  cp "$w"/debs/*.deb /var/cache/apt/archives/
  # It unpacks the packages in its temporary folder: on the disk, as the build VM's /tmp is in memory,
  # half of it at most, which on a machine with little memory is less than they take.
  TMPDIR=$w bash "$F/bundle.sh" "$w/debs" "$SNAP" "$OUT" "$at" ${set:+"$set"}
  rm -rf "$w"
}

# release: the kernel's release, as the bundle's record has it.
release() { sed -n 's/^release \([0-9][0-9.]*-[0-9][0-9]*-generic\)$/\1/p' "$OUT/bundle.txt"; }

finish() {
  local rel p u
  rel=$(release)
  [[ -n $rel ]] || die "the bundle has no release"
  bash "$F/install.sh" "$F" "$ROOT"
  chroot "$ROOT" systemctl enable systemd-networkd.service systemd-resolved.service
  for u in systemd-networkd-wait-online.service systemd-binfmt.service e2scrub_all.timer e2scrub_reap.service \
    dpkg-db-backup.timer apt-daily.timer apt-daily-upgrade.timer systemd-timesyncd.service; do
    [[ ! -e $ROOT/usr/lib/systemd/system/$u ]] || chroot "$ROOT" systemctl mask "$u"
  done
  # apt can't put a kernel in the root. (Nor, then, the running kernel's linux-modules package,
  # which needs one: the full set of modules is devvm's own image, not apt's.)
  # Each version apt has of each, a line of its version and its priority, must be at -1. A replay's
  # lists hold only what was recorded, which the first two always are.
  for p in linux-image-generic "linux-image-unsigned-$rel" "linux-image-$rel" linux-generic; do
    chroot "$ROOT" apt-cache policy "$p" | awk -v p="$p" -v need="$([[ $p == linux-image-generic || $p == linux-image-unsigned-* ]] && echo 1)" '
      { sub(/ \(phased [0-9]+%\)$/, "") }
      /^ +(\*\*\* )?[0-9][^ ]* -?[0-9]+$/ { n++; if ($NF != "-1") { print "devvm: " p " " $(NF-1) " has priority " $NF " in the root, not -1" > "/dev/stderr"; bad = 1 } }
      END { if (need && !n) print "devvm: apt has no version of " p > "/dev/stderr"; exit bad || (need && !n) }'
    ! chroot "$ROOT" apt-get install -s -q "$p" >/dev/null 2>&1 || die "apt could install $p in the root"
  done
  # Nothing of oh-my-bash's install (the omb feature) that differs from one build to the next: its
  # clone's .git, whose index and logs hold the builder's times and host name. It's pinned, so
  # nothing updates it in a VM. (omb.sh puts its installer's backup of ~/.bashrc, named by the time,
  # back in place itself.)
  rm -rf "$ROOT/etc/skel/.oh-my-bash/.git"
  echo localhost > "$ROOT/etc/hostname"
  printf '127.0.0.1 localhost\n::1 localhost ip6-localhost ip6-loopback\n' > "$ROOT/etc/hosts"
  printf '# devvm: the root is an overlay that the shim mounts, and devvm-init adds Lima'"'"'s mounts below\n' > "$ROOT/etc/fstab"
  rm -f "$ROOT/usr/sbin/policy-rc.d"
  # What the build's installs leave that's the build's own: openssh-server's host keys, which every
  # VM would share (devvm-init makes each VM's), the machine ID, logs, backups and caches.
  rm -f "$ROOT"/etc/ssh/ssh_host_* "$ROOT/var/lib/dbus/machine-id" "$ROOT/var/lib/systemd/random-seed" \
    "$ROOT"/var/lib/dpkg/*-old "$ROOT"/var/cache/debconf/*-old "$ROOT"/etc/*- "$ROOT/etc/.resolv.conf.systemd-resolved.bak" \
    "$ROOT"/var/cache/apt/*.bin "$ROOT/var/cache/ldconfig/aux-cache" "$ROOT/root/.bash_history"
  : > "$ROOT/etc/machine-id"
  rm -rf "${ROOT:?}"/var/log/journal/* "${ROOT:?}"/tmp/* "${ROOT:?}"/var/tmp/*
  find "$ROOT/var/log" -type f -delete
}

leave() {
  local m f
  for m in "$F" "$DOWNLOADS" "$PACKAGES" /var/cache/devvm /var/lib/apt/lists /var/cache/apt/archives /dev/pts /dev /sys /proc; do
    ! mountpoint -q "$ROOT$m" || umount "$ROOT$m"
  done
  # Only an empty folder goes, so what's still mounted there fails the build and loses nothing.
  for m in "$DOWNLOADS" "$PACKAGES"; do
    [[ ! -d $ROOT$m ]] || rmdir "$ROOT$m"
  done
  # An empty /dev, where the initrd moves devtmpfs at boot: mmdebstrap makes device nodes there
  # where the builder may (a VM, rootful Docker) and not where it can't (rootless podman).
  ! mountpoint -q "$ROOT/dev" || die "the root's /dev is still mounted"
  find "$ROOT/dev" -mindepth 1 -delete
  rm -rf "$ROOT/etc/apt/sources.list.d" "$ROOT/etc/apt/sources.list" "$ROOT$S" "$ROOT/var/cache/devvm"
  mkdir -p "$ROOT/etc/apt/sources.list.d"
  # Ubuntu's archive for the root's architecture, from devvm's own file: never the builder's, which
  # differs from one cloud image or container to the next.
  f=$F/ubuntu-$(dpkg --print-architecture).sources
  [[ -f $f ]] || die "devvm has no apt sources for $(dpkg --print-architecture)"
  cp "$f" "$ROOT/etc/apt/sources.list.d/ubuntu.sources"
  # mmdebstrap keeps its --aptopt settings, the build's, in 99mmdebstrap.
  rm -f "$ROOT"/etc/apt/apt.conf.d/50devvm-* "$ROOT/etc/apt/apt.conf.d/99mmdebstrap"
  rm -rf "${ROOT:?}"/var/lib/apt/lists/* "${ROOT:?}"/var/cache/apt/archives/*.deb "${ROOT:?}"/var/cache/apt/*.bin
  rm -f "$ROOT/etc/resolv.conf"
  ln -s ../run/systemd/resolve/stub-resolv.conf "$ROOT/etc/resolv.conf"
  lists
}

# lists: this VM's lists down to the pin's, by the names apt gives its source's (tools_source), which
# apt.sh end then gives back: not the share's, which no InRelease signs; nothing when replaying.
lists() {
  local keep f src
  replaying && return 0
  src=$(tools_source) || exit 1
  keep=$(listprefix "$src")
  for f in "$V"/var/lib/apt/lists/*; do
    case ${f##*/} in lock | partial | "$keep"*) ;; *) rm -rf "$f" ;; esac
  done
}

# certlines [FILE...]: each PEM certificate in the files (or standard input), its base64 on a line
# of its own, however it was wrapped.
certlines() {
  awk '/-----BEGIN CERTIFICATE-----/ { c = ""; on = 1; next }
    /-----END CERTIFICATE-----/ { if (on) print c; on = 0; next }
    on { gsub(/[ \t\r]/, ""); c = c $0 }' "$@"
}

# whole LINK: whether LINK, in the root, ends at a file of the root's (an absolute link read as the
# root's), within 8 links, none named as devvm's CAs are (devvm-*).
whole() {
  local p=$1 t i=0
  while ((i++ < 8)); do
    if [[ ! -L $p ]]; then
      [[ -f $p ]]
      return
    fi
    t=$(readlink "$p")
    case $t in
      /*) p=$ROOT$t ;;
      *) p=${p%/*}/$t ;;
    esac
    case ${p##*/} in devvm-*) return 1 ;; esac
  done
  return 1
}

# all_shipped: whether every CA in the system's bundle of the root is one that a file of the root's
# own ships, in /usr/share/ca-certificates or, but devvm's, /usr/local/share/ca-certificates: a slim
# layer's, whose build took your CAs out again, with nothing left to compare the bundle with.
all_shipped() {
  local ours c have
  [[ -f $ROOT/etc/ssl/certs/ca-certificates.crt ]] || return 0
  have=$(find "$ROOT/usr/share/ca-certificates" "$ROOT/usr/local/share/ca-certificates" -type f -name '*.crt' ! -name 'devvm-*' \
    -exec cat {} + 2>/dev/null | certlines || true)
  ours=$(certlines "$ROOT/etc/ssl/certs/ca-certificates.crt")
  while IFS= read -r c; do
    [[ -z $c ]] || grep -qxF -- "$c" <<<"$have" || return 1
  done <<<"$ours"
}

# seal: the checks that the root holds nothing of the build or of anyone.
seal() {
  seal_checks "the root"
}

# seal_checks WHAT [layer]: seal's, of ROOT, which a failure calls WHAT: the root, or with layer, the
# layer over its parent stack as pack-layer shows it, which keeps the build's user and home folder.
seal_checks() {
  local what=$1 layer=${2:-} r=$ROOT bad=0 u f c ours shipped
  no() {
    echo "devvm: $what holds $*" >&2
    bad=1
  }
  if [[ -z $layer ]]; then
    [[ -z $(ls -A "$r/home" 2>/dev/null) ]] || no "something in /home"
    [[ -z $(ls -A "$r/dev" 2>/dev/null) ]] || no "something in /dev"
    while IFS= read -r u; do no "the user $u"; done < <(awk -F: '$3 >= 1000 && $3 != 65534 { print $1 }' "$r/etc/passwd")
  fi
  [[ -z $(ls -A "$r/root/.ssh" 2>/dev/null) ]] || no "something in /root/.ssh"
  [[ -z $(ls -A "$r/etc/ssh/devvm" 2>/dev/null) ]] || no "something in /etc/ssh/devvm"
  [[ ! -e $r/var/lib/devvm/vm-id && ! -L $r/var/lib/devvm/vm-id ]] || no "devvm-init's record of a VM's ID"
  [[ -z $(ls -A "$r/etc/skel/.ssh" 2>/dev/null) ]] || no "something in /etc/skel/.ssh"
  ! compgen -G "$r/etc/ssh/ssh_host_*" >/dev/null || no "ssh host keys"
  [[ ! -s $r/etc/machine-id && ! -s $r/var/lib/dbus/machine-id ]] || no "a machine ID"
  [[ ! -s $r/var/lib/systemd/random-seed && ! -e $r/var/lib/systemd/credential.secret ]] || no "systemd's random seed or credentials key"
  [[ -z $(find "$r/var/log/journal" -mindepth 1 2>/dev/null) ]] || no "a journal"
  ! grep -qiE '^[[:space:]]*(export[[:space:]]+)?(https?|ftp|all|no)_proxy=' "$r/etc/environment" 2>/dev/null || no "a proxy in /etc/environment"
  ! grep -rqiE '::proxy' "$r/etc/apt/apt.conf" "$r/etc/apt/apt.conf.d" 2>/dev/null || no "a proxy in apt's settings"
  for f in "$r/etc/apt/apt.conf.d/99mmdebstrap" "$r/etc/apt/preferences.d/00devvm-tools" "$r/etc/ssl/devvm.pem" "$r/var/lib/devvm-ca" "$r/usr/sbin/policy-rc.d" \
    "$r/etc/sudoers.d/devvm-build-proxy" "$r/etc/sudoers.d/devvm-build-exports" "$r/etc/apt/sources.list.d/00devvm-cache.list" \
    "$r/etc/apt/sources.list.d/devvm-pin.sources" "$r/mnt/devvm-downloads" "$r/mnt/devvm-packages"; do
    [[ ! -e $f && ! -L $f ]] || no "${f#"$r"}"
  done
  ! compgen -G "$r/etc/apt/apt.conf.d/50devvm-*" >/dev/null || no "the build's apt settings"
  ! compgen -G "$r/usr/local/share/ca-certificates/devvm-*" >/dev/null || no "a CA of the build's"
  ! compgen -G "$r/etc/ssl/certs/devvm-*" >/dev/null || no "a CA of the build's in /etc/ssl/certs"
  # Your CAs, which this VM trusts while it builds: none left in the root's bundle, but one the
  # root's own ca-certificates ships too; and every link in its /etc/ssl/certs whole in the root.
  # A layer's bundle holds only CAs its root ships.
  if [[ -n $layer ]]; then
    all_shipped || no "a CA in /etc/ssl/certs/ca-certificates.crt that none of its files ships"
  elif [[ -f $r/etc/ssl/certs/ca-certificates.crt ]] && compgen -G "$V/usr/local/share/ca-certificates/devvm-*.crt" >/dev/null; then
    ours=$(certlines "$r/etc/ssl/certs/ca-certificates.crt")
    shipped=$(find "$r/usr/share/ca-certificates" -type f -name '*.crt' -exec cat {} + 2>/dev/null | certlines || true)
    while IFS= read -r c; do
      if [[ -n $c ]] && grep -qxF -- "$c" <<<"$ours" && ! grep -qxF -- "$c" <<<"$shipped"; then
        no "a CA of yours in /etc/ssl/certs/ca-certificates.crt"
      fi
    done < <(certlines "$V"/usr/local/share/ca-certificates/devvm-*.crt)
  fi
  for f in "$r"/etc/ssl/certs/*; do
    [[ ! -L $f ]] || whole "$f" || no "$(printf %q "${f#"$r"}"), a link to no CA of its own"
  done
  ! grep -rqs snapshot.ubuntu.com "$r/etc/apt/sources.list" "$r/etc/apt/sources.list.d" || no "the snapshot in its apt sources"
  [[ $bad == 0 ]] || exit 1
}

# uuid SEED: a UUID made from SEED, the same for the same SEED.
uuid() {
  local h
  h=$(printf '%s' "$1" | sha256sum | cut -c1-32)
  printf '%s-%s-4%s-8%s-%s\n' "${h:0:8}" "${h:8:4}" "${h:13:3}" "${h:17:3}" "${h:20:12}"
}

# rootkey: DEVVM_ROOT_KEY, the root's key, which the builder exports.
rootkey() {
  [[ ${DEVVM_ROOT_KEY:-} =~ ^[0-9a-f]{12}$ ]] || die "no root key"
  printf '%s\n' "$DEVVM_ROOT_KEY"
}

image() {
  local gib=$1 key at
  key=$(rootkey)
  [[ $gib =~ ^[0-9]+$ ]] || die "not a size in GiB: $gib"
  at=$(sed -n 's/^snapshot //p' "$OUT/bundle.txt")
  epoch "$at"
  mkdir -p "$ROOT/devvm"
  # The root's key, where every kernel bundle's initrd looks for it (initrd-init), under the name it
  # has had since before the root had a key of its own, so a bundle's key stays as it was.
  echo "$key" > "$ROOT/devvm/base-key"
  # The root as a tar of its own order and times, so mkfs.erofs gets the same input from the same
  # recipe, whatever order the file system lists it in. Every xattr but SELinux's labels, which a
  # builder on an SELinux host, such as a container on Fedora, puts on each file it writes.
  tar -C "$ROOT" --sort=name --numeric-owner --mtime="@$SOURCE_DATE_EPOCH" --clamp-mtime \
    --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime \
    --xattrs --xattrs-include='*' --xattrs-exclude='security.selinux' --format=posix -cf "$S/root.tar" .
  rm -f "$OUT/root.erofs" "$OUT/template.raw"
  mkfs.erofs --quiet --tar=f -T"$SOURCE_DATE_EPOCH" -U"$(uuid "devvm-root $key")" -L devvm-root \
    -zlz4hc,12 -C65536 "$OUT/root.erofs" "$S/root.tar"
  rm -f "$S/root.tar"
  truncate -s "${gib}G" "$OUT/template.raw"
  E2FSPROGS_FAKE_TIME=$SOURCE_DATE_EPOCH mkfs.ext4 -q -F -L devvm-disk -U "$(uuid "devvm-disk $key")" \
    -O metadata_csum_seed \
    -E "lazy_itable_init=1,lazy_journal_init=1,nodiscard,assume_storage_prezeroed=1,hash_seed=$(uuid "devvm-disk-hash $key")" \
    "$OUT/template.raw"
}

out() {
  tar -C "$OUT" --sparse --format=gnu --numeric-owner -cf - .
}

# pack: what's published of out/, in publish/, the same bytes from the same files on any builder: the
# root and the template as base-ROOTKEY-ARCH.tar.gz, when out/ has them; the kernel bundle as
# kernel-BUNDLEKEY-ARCH.tar.gz; and its full set of modules, when out/ has it, as
# modules-full-BUNDLEKEY-ARCH.erofs.gz. Each tar's files are in a fixed order, root's with mode 0444
# and the snapshot's time, their holes found by reading them (raw), as file systems report holes
# their own way, then gzip, with no name or time.
pack() {
  local p=$S/publish arch bundle at key
  arch=$(dpkg --print-architecture)
  bundle=$(sed -n 's/^key //p' "$OUT/bundle.txt")
  at=$(sed -n 's/^snapshot //p' "$OUT/bundle.txt")
  [[ $bundle =~ ^[0-9a-f]{12}$ ]] || die "the bundle has no key"
  epoch "$at"
  rm -rf "$p"
  mkdir -p "$p"
  if [[ -f $OUT/root.erofs ]]; then
    key=$(rootkey)
    packed root.erofs template.raw > "$p/base-$key-$arch.tar.gz"
  fi
  packed kernel initrd modules.erofs config modules.map bundle.txt > "$p/kernel-$bundle-$arch.tar.gz"
  [[ ! -f $OUT/modules-full.erofs ]] || gzip -9 -n < "$OUT/modules-full.erofs" > "$p/modules-full-$bundle-$arch.erofs.gz"
}

# packed FILE...: the files of out/, in that order, as pack's tar in gzip on standard output.
packed() {
  tar -C "$OUT" --format=gnu --sparse --hole-detection=raw --numeric-owner --owner=0 --group=0 --mode=0444 \
    --mtime="@$SOURCE_DATE_EPOCH" -cf - "$@" | gzip -9 -n
}

# pack_layer NAME TIME: what a layer's script changed in this VM, as the layer's read-only image on
# standard output, right after a line with its key, its size and what its Docker data takes on a VM's
# disk, both in bytes, devvm-layer KEY SIZE SEED, and everything else on standard error. design.md's
# "Packing a layer" says what the image holds and what it leaves out. This step stops what isn't base's,
# so nothing writes as the files are copied, reads Nix's database with the stack's own Nix, and hands
# the rest to a unit that runs from base's root alone (pack_main), so nothing the script installed,
# replaced or put on the PATH takes part in it. It exits 78 for a layer with immutable or append-only
# files, which the backend tells apart, and 1 for any other failure.
pack_flags=78
pack_dump_max=$((64 * 1024 * 1024)) # of Nix's database, in bytes: tens of thousands of store paths
# Units left running beside those in base's root: Lima's, and the sockets that systemd makes for sshd.
pack_kept='lima-guestagent.service sshd-unix-local.socket sshd-vsock.socket'

# What the pack leaves out of the system layer, as find's -path patterns from its top: the folders
# that something is mounted on, each VM's own identity and what devvm-init writes at every boot, what
# Lima's boot writes, what systemd keeps of a boot, apt's lists and cache, and the account files'
# backups, which name the build's user. The kernel's modules aren't a layer's (layer-check.sh).
pack_skip=(
  ./nix ./home ./run ./dev ./proc ./sys ./tmp ./var/tmp ./var/lib/docker ./var/lib/containerd
  ./mnt/lima-cidata ./usr/lib/modules
  ./etc/hostname ./etc/fstab ./etc/timezone ./etc/localtime ./etc/machine-id ./var/lib/dbus/machine-id
  './etc/ssh/ssh_host_*' './etc/ssh/devvm/*' ./etc/sudoers.d/90-devvm-users './var/lib/devvm/*'
  './usr/local/share/ca-certificates/devvm-lima-*' './etc/ssl/certs/devvm-lima-*'
  ./var/lib/systemd/random-seed ./var/lib/systemd/credential.secret
  ./usr/local/bin/lima-guestagent ./etc/systemd/system/lima-guestagent.service
  ./etc/systemd/system/multi-user.target.wants/lima-guestagent.service
  ./etc/systemd/system/user@.service.d/lima.conf ./etc/sysctl.d/99-lima.conf
  ./etc/systemd/resolved.conf.d/00-lima-enable-mdns.conf ./etc/ssh/sshd_config.d/10-acceptenv-colorterm.conf
  ./etc/.updated ./var/.updated ./etc/.pwd.lock ./var/cache/ldconfig/aux-cache
  ./var/lib/systemd/catalog/database './var/lib/systemd/timers/stamp-*'
  ./var/lib/apt/lists ./var/cache/apt ./root/.bash_history
  ./etc/passwd- ./etc/shadow- ./etc/group- ./etc/gshadow- ./etc/subuid- ./etc/subgid-
)
# And out of the build user's home: devvm's own files, what a login leaves, and the agents' folders,
# which can hold logins and which devvm gives each VM itself (TestPackLeavesAgents holds the list to
# the agents' registry).
pack_home_skip=(
  .ssh .config/devvm .local/state/devvm .cache/motd.legal-displayed
  .claude .claude.json .codex .config/opencode .local/share/opencode .local/state/opencode .pi .cursor
  .config/cursor
)

# base_unit NAME ROOT: whether the unit NAME, or the template it's an instance of, is one of ROOT's.
base_unit() {
  local d u=$1
  [[ $u != *@*.* ]] || u=${u%%@*}@.${u##*.}
  for d in usr/lib/systemd/system etc/systemd/system; do
    [[ ! -e $2/$d/$1 && ! -e $2/$d/$u ]] || return 0
  done
  return 1
}

# pack_units: the running services, sockets, timers and paths that aren't base's, one a line, and the
# users' own managers, which are. A unit that has one of base's names among its own is base's, such as
# dbus-broker.service, which is dbus.service too. pack_units aliased: those that are only by such a name.
pack_units() {
  local u sub n names
  systemctl list-units --type=service,socket,timer,path --state=active,activating,reloading,deactivating \
    --plain --no-legend --full | while read -r u _ _ sub _; do
    [[ $sub != exited && " $pack_kept " != *" $u "* ]] || continue
    if [[ $u != user@* ]]; then
      names=$(systemctl show -p Names --value -- "$u") || exit 1
      for n in $names; do
        base_unit "$n" "$V/run/devvm/root" || continue
        [[ -z ${1:-} || $n == "$u" ]] || printf '%s\n' "$u"
        continue 2
      done
    fi
    [[ -n ${1:-} ]] || printf '%s\n' "$u"
  done
}

# pack_stop stops them, and again what stopping some started. A stopped unit stays enabled, so it
# starts in the layer's VMs.
pack_stop() {
  local round u left units
  for round in 1 2 3 4; do
    left=$(pack_units) || die "can't list the running units"
    [[ -n $left ]] || return 0
    [[ $round -lt 4 ]] || break
    units=()
    while IFS= read -r u; do units+=("$u"); done <<<"$left"
    echo "devvm: stopping ${units[*]}, so no file changes as it's copied"
    systemctl stop -- "${units[@]}" || true # what still runs is found, and named, next
  done
  die "these units won't stop, so the layer's files could change as they're copied: ${left//$'\n'/ }"
}

# pack_said passes standard input, which is the unit's log and systemd-run's, on to standard error, and
# ends with the exit code that the unit's last line names, on standard output, or nothing when the unit
# never said it. No name of the layer's can stand for that line, as the log escapes their newlines.
pack_said() {
  local line said=''
  while IFS= read -r line || [[ -n $line ]]; do
    if [[ $line == "$pack_ended "* ]]; then
      said=${line#"$pack_ended "}
    else
      printf '%s\n' "$line" >&2
    fi
  done
  printf '%s' "$said"
}

pack_layer() {
  local pack_ended='devvm: the pack ended with' said aliased
  local pack_name=$1 pack_time=$2 pack_key=${DEVVM_LAYER_KEY:-} pack_user=${SUDO_USER:-} pack_dump='' pack_step=$$
  local pack_mirrors=${DEVVM_LAYER_MIRRORS:-} pack_root=${DEVVM_SLIM_TEST:+$DEVVM_SLIM_TEST/root} rc=0
  local nix=$V/nix/var/nix
  [[ $pack_name =~ ^[a-z0-9][a-z0-9-]*$ ]] || die "not a layer's name: $pack_name"
  [[ $pack_key =~ ^[0-9a-f]{12}$ ]] || die "no layer key"
  [[ $pack_user =~ ^[a-z_][a-z0-9_-]*$ && $pack_user != root ]] || die "no build user"
  pack_stop >&2
  aliased=$(pack_units aliased) || die "can't list the running units"
  local pack_kept="$pack_kept ${aliased//$'\n'/ }"
  # The whole database: only the unit, which reads the disk, can tell the layer's paths from its
  # parents'. It goes to the unit on the pipe, never through a file that a script could have planted.
  if [[ -e $nix/db/db.sqlite && -x $nix/profiles/default/bin/nix-store ]]; then
    pack_dump=$("$nix/profiles/default/bin/nix-store" --dump-db | head -c $((pack_dump_max + 1))) || rc=$?
    ((${#pack_dump} <= pack_dump_max)) || die "nix-store dumped more than $pack_dump_max bytes of Nix's database"
    [[ $rc == 0 ]] || die "nix-store couldn't dump Nix's database (above)"
  fi
  # The unit says itself how it ended, as systemd-run says 0 of any unit once it has lost the system's
  # bus. Its log ends only when it has, so the image is whole by then.
  exec 4>&1
  said=$({ pack_unit || true; } 2>&1 >&4 | pack_said) || die "can't read the pack's log"
  exec 4>&-
  case $said in
    0) ;;
    "$pack_flags") exit "$pack_flags" ;;
    '') die "the layer wasn't packed, as the unit that packs it never started or was killed: journalctl in the build VM says which" ;;
    *) die "the layer wasn't packed (above)" ;;
  esac
}

# pack_unit runs pack_main in a unit of its own, from pack_layer's variables.
pack_unit() {
  {
    declare -p pack_name pack_time pack_key pack_user pack_dump pack_step pack_mirrors pack_root pack_kept \
      pack_flags pack_skip pack_home_skip pack_ended
    declare -f die epoch certlines whole all_shipped seal_checks base_unit pack_main pack_cleanup \
      pack_mount pack_parent pack_others pack_signal pack_quiet pack_copy pack_stamp pack_folder pack_attrs \
      pack_hidden pack_same pack_rewrite pack_unlima pack_system_list pack_shown pack_plain pack_system \
      pack_accounts pack_in pack_home_below pack_home_file pack_home_same pack_home_trim pack_home_changed pack_home_list pack_sorted pack_home pack_flagged \
      pack_nix pack_registrations pack_seed_items pack_seed pack_list pack_marks pack_marked pack_batch \
      pack_strip pack_view pack_redirects pack_zeros pack_empty_origin pack_walk pack_check pack_linked \
      pack_mirrored pack_owned pack_image
    printf 'pack_main\n'
  } | systemd-run --pipe --wait --collect --quiet -p RootDirectory=/run/devvm/root -p MountAPIVFS=yes \
    -p BindReadOnlyPaths=/run/devvm/lowers:/usr/lib/devvm/mnt/pack-lowers \
    -p BindReadOnlyPaths=-/run/devvm/layers:/run/devvm/layers \
    -- /usr/bin/env -i PATH=/usr/sbin:/usr/bin LC_ALL=C.UTF-8 /usr/bin/bash -s
}

# pack_main is the unit. It reads the VM's disk, base's root and the parent stack, and writes nothing
# but the image to standard output. Every file the script left may be hostile, so none is followed, no
# name is read by line, and nothing is written through a folder that isn't the stage's own. Its
# variables are the unit's, as bash may run the trap once the function's are gone.
pack_main() {
  set -euo pipefail
  umask 022
  m=$pack_root/usr/lib/devvm/mnt
  disk=$m/pack-disk work=$m/pack-work lowers=$m/pack-lowers image=$m/pack-image
  pack=$work/pack tmp=$work/pack/tmp stage=$work/pack/stage view=$work/pack/view
  loop='' flagged='' uid='' home='' packed=''
  exec 3>&1 1>&2
  trap pack_cleanup EXIT
  epoch "$pack_time"
  pack_quiet
  pack_mount
  pack_system
  pack_accounts
  pack_home
  pack_nix
  pack_seed
  printf '%s\n' "$pack_key" > "$stage/meta/key"
  printf '%s\n' "$pack_name" > "$stage/meta/name"
  pack_check "$stage" stage
  # The layer over its parent stack, as a VM has it.
  pack_view "$stage/root:$lowers"
  pack_linked
  ROOT=$view
  seal_checks "the layer" layer
  pack_mirrored
  pack_owned
  umount "$view"
  pack_stamp "$stage"/meta/* "$stage/meta" "$stage"
  # What the seed takes on a VM's disk, which is ext4 as this one is.
  seed=0
  if [[ -d $stage/meta/seed ]]; then
    seed=$(du -s -B1 -- "$stage/meta/seed") || die "du failed on Docker's data"
    seed=${seed%%[!0-9]*}
  fi
  pack_image
  size=$(stat -c %s -- "$pack/layer.erofs") || die "stat failed on the layer's image"
  [[ $seed =~ ^[0-9]+$ && $size =~ ^[0-9]+$ ]] || die "the layer's sizes aren't numbers: $size and $seed"
  printf 'devvm-layer %s %s %s\n' "$pack_key" "$size" "$seed" >&3
  cat "$pack/layer.erofs" >&3
  packed=1
}

# pack_cleanup, as the unit ends: its mounts, loop device and files gone, then how it ended, for pack_said.
# A unit that a signal stops, as one out of memory is, has the status of the last command that ended, so
# only one that sent its whole image (packed) ended with 0.
pack_cleanup() {
  local rc=$?
  [[ $rc != 0 || -n $packed ]] || rc=1
  ! mountpoint -q "$image" || umount "$image" || true
  [[ -z $loop ]] || losetup -d "$loop" || true
  ! mountpoint -q "$view" || umount "$view" || true
  ! mountpoint -q "$work" || rm -rf "${pack:?}" || true
  echo "$pack_ended $rc" >&2
}

# pack_mount: the VM's disk, at pack-work to work on and read-only at pack-disk to read. The second is
# a bind, as the kernel won't make the file system read-only while the shim's mount of it isn't.
pack_mount() {
  local d dev=''
  for d in "$pack_root"/dev/vd[a-z]; do
    [[ -e $d && $(blkid -p -s TYPE -o value "$d") == ext4 && $(blkid -p -s LABEL -o value "$d") == devvm-disk ]] || continue
    [[ -z $dev ]] || die "two disks labelled devvm-disk, $dev and $d"
    dev=$d
  done
  [[ -n $dev ]] || die "no disk labelled devvm-disk"
  mount -t ext4 "$dev" "$work"
  mountpoint -q "$work" || die "the VM's disk isn't mounted at $work"
  rm -rf "${pack:?}"
  mkdir "$pack" "$tmp" "$stage" "$stage/root" "$stage/meta" "$view"
  chmod 1777 "$tmp"
  mount --bind -o ro "$work" "$disk"
  mountpoint -q "$disk" || die "the VM's disk isn't mounted at $disk"
  # The root is read-only, so its /tmp is: what the tools write there goes on the disk.
  mount --bind "$tmp" "$pack_root/tmp"
  export TMPDIR=$pack_root/tmp
}

# pack_parent PID: its parent's, or nothing when it has ended.
pack_parent() {
  local k v
  while read -r k v; do
    [[ $k != PPid: ]] || printf '%s' "$v"
  done 2>/dev/null < "$pack_root/proc/$1/status" || true
}

# pack_others: each process, "PID NAME", that could still write to the disk: every one but the
# kernel's, PID 1, base's units', ssh's, this unit's and those that carry this step, which are its
# parents and its children. One that ends as it's read, or that has ended, writes nothing. systemd says
# which unit a process is in, and the VM's systemd is trusted, so a script that set out to could hide
# one in a unit of base's. tar's own check is then what's left.
pack_others() {
  local d p q cg own name unit up=' 1 '
  q=$pack_step
  while [[ $q =~ ^[0-9]+$ && $q != 0 ]]; do
    up+="$q "
    q=$(pack_parent "$q")
  done
  IFS= read -r own < "$pack_root/proc/self/cgroup"
  for d in "$pack_root"/proc/[0-9]*; do
    p=${d##*/}
    [[ $up != *" $p "* ]] || continue
    { IFS= read -r cg < "$d/cgroup" && IFS= read -r name < "$d/comm"; } 2>/dev/null || continue
    [[ $cg != "$own" ]] || continue
    ! grep -q '^State:[[:space:]]*Z' "$d/status" 2>/dev/null || continue
    q=$(pack_parent "$p")
    [[ $cg != 0::/ || ( $p != 2 && $q != 2 ) ]] || continue
    case $(readlink "$d/exe" 2>/dev/null || true) in
      /usr/lib/openssh/sshd-session | /usr/lib/openssh/sshd-auth | /usr/sbin/sshd) continue ;;
    esac
    if [[ $cg == 0::/system.slice/* ]]; then
      unit=${cg#0::/system.slice/}
      while [[ ${unit%%/*} == *.slice && $unit == */* ]]; do unit=${unit#*/}; done
      unit=${unit%%/*}
      [[ " $pack_kept " != *" $unit "* ]] || continue
      [[ $unit != *.service ]] || ! base_unit "$unit" "$pack_root" || continue
    fi
    while [[ $q =~ ^[0-9]+$ && $q != 0 && $q != "$pack_step" ]]; do q=$(pack_parent "$q"); done
    [[ $q != "$pack_step" ]] || continue
    printf '%s %s\n' "$p" "$name"
  done
}

# pack_signal SIGNAL TIMES: SIGNAL to each of pack_others, then TIMES looks, half a second apart, for
# one that's left, which fails it.
pack_signal() {
  local i p others
  others=$(pack_others)
  [[ -n $others ]] || return 0
  echo "devvm: stopping what the layer's build left running ($1): $(printf %q "$others")"
  while read -r p _; do
    env kill "-$1" "$p" 2>/dev/null || true # it may have ended, and the next look says
  done <<<"$others"
  for ((i = 0; i < $2; i++)); do
    [[ -n $(pack_others) ]] || return 0
    sleep 0.5
  done
  return 1
}

# pack_quiet: nothing but base's own processes runs as the files are copied. What the script left
# running outside a unit is stopped, and what can't be fails the pack. tar's own word that a file
# changed as it was read is the last guard.
pack_quiet() {
  local d
  pack_signal TERM 20 || pack_signal KILL 10 ||
    die "these processes won't stop, so the layer's files could change as they're copied: $(printf %q "$(pack_others)")"
  for d in dockerd containerd nix-daemon; do
    ! pgrep -x "$d" >/dev/null || die "$d still runs, so its files could change as they're copied"
  done
}

# pack_copy FROM TO LIST [OPTION...]: the paths of LIST, NUL-ended and relative to the folder FROM,
# copied into TO with every attribute, ACL, owner and time, and with tar's OPTIONs as it reads them.
# GNU tar only warns of an attribute it can't set, so any line of tar's is a failure, but for a time
# ahead of this VM's clock, which it keeps and is told not to mention. A copy from an overlay takes
# --hard-dereference, as two files of two layers can have the same inode number there, depending on the
# kernel's settings, and tar would make the second a hard link to the first.
pack_copy() {
  local from=$1 to=$2 list=$3 p out
  shift 3
  out=$({
    tar -c -C "$from" --xattrs --acls --sparse --numeric-owner "$@" --null --no-recursion -T "$list" |
      tar -x -C "$to" --xattrs --xattrs-include='*' --acls --numeric-owner --warning=no-timestamp
  } 2>&1) && [[ -z $out ]] || die "copying ${from#"$pack_root"} failed: ${out:0:4000}"
  # A folder made in one that sets its group ID gets that bit too, which tar leaves.
  while IFS= read -r -d '' p; do
    [[ ! -g $to/$p || ! -d $to/$p || -L $to/$p || -g $from/$p ]] || chmod g-s "$to/$p"
  done < "$list"
}

# pack_stamp PATH...: the snapshot's time on what the pack itself wrote, links not followed, so the
# same tree packs to the same bytes. Every other file keeps its own.
pack_stamp() { printf '%s\0' "$@" | xargs -0 touch -h -d "@$SOURCE_DATE_EPOCH" --; }

# pack_folder BASE PATH BELOW: the folder PATH in the stage's folder BASE, each folder on the way made
# when it's missing, as the folder BELOW has it, with its owner, mode, ACL and attributes. A link or a
# file on the way, which the layer's script put there, fails the pack: nothing is written through it.
pack_folder() {
  local at='' rest=$2/
  while [[ -n $rest ]]; do
    at+=/${rest%%/*} rest=${rest#*/}
    [[ ! -d $1$at || -L $1$at ]] || continue
    [[ ! -e $1$at && ! -L $1$at ]] || die "the layer has something else where the folder ${1#"$stage"}$at goes"
    if [[ -d $3$at && ! -L $3$at ]]; then
      printf '.%s\0' "$at" > "$tmp/folder"
      pack_copy "$3" "$1" "$tmp/folder" --hard-dereference
    else
      mkdir -m 755 "$1$at"
      chmod g-s "$1$at"
    fi
    pack_stamp "$1$at" "$1${at%/*}"
  done
}

# pack_attrs PATH: PATH's attributes and ACLs with their values, but for overlayfs's own marks.
pack_attrs() {
  local out
  out=$(getfattr -h --absolute-names -d -e hex -m - -- "$1") || die "getfattr failed on $(printf %q "$1")"
  grep -v -e '^# file: ' -e '^trusted\.overlay\.' <<<"$out" || true
}

# pack_hidden PATH: whether PATH, /PATH of the stage's root/, is in a folder that's opaque there, or
# below one, so that the parent stack's doesn't show through when the layer has none.
pack_hidden() {
  local d=${1%/*} names
  while [[ -n $d ]]; do
    names=$(pack_marks "$stage/root$d") || exit 1
    [[ $names != *trusted.overlay.opaque* ]] || return 0
    d=${d%/*}
  done
  return 1
}

# pack_same PATH: the file /PATH taken out of the stage's root/ when it's what the parent stack's is, its
# contents, mode, owner, attributes and ACL, and the parent stack's shows through in its place. One with
# a flag stays, for pack_check to name.
pack_same() {
  local at=$stage/root$1 below=$lowers$1 was attrs marks
  [[ -f $at && ! -L $at && -f $below && ! -L $below ]] || return 0
  [[ $(stat -c '%f %u:%g' -- "$at") == "$(stat -c '%f %u:%g' -- "$below")" ]] || return 0
  cmp -s "$at" "$below" || return 0
  was=$(pack_attrs "$below") || exit 1
  attrs=$(pack_attrs "$at") || exit 1
  [[ $attrs == "$was" ]] || return 0
  marks=$(pack_marks "$at") || exit 1
  [[ $marks != *trusted.overlay.protattr* ]] || return 0
  ! pack_hidden "$1" || return 0
  rm "${at:?}"
  pack_stamp "${at%/*}"
}

# pack_rewrite NEW FILE: NEW's contents in FILE, when they differ, its owner, mode and attributes kept.
pack_rewrite() {
  ! cmp -s "$1" "$2" || return 0
  cat "$1" > "$2"
  pack_stamp "$2"
}

# pack_unlima BEGIN END: standard input without the lines from BEGIN to END that Lima's boot adds.
# Without both marks, whole lines as Lima writes them today, every line stays.
pack_unlima() {
  awk -v b="$1" -v e="$2" '
    $0 == b { printf "%s", held; on = 1; held = $0 "\n"; next }
    on && $0 == e { on = 0; held = ""; next }
    on { held = held $0 "\n"; next }
    { print }
    END { printf "%s", held }'
}

# pack_system_list TREE START [skipped]: the paths below START, one of TREE's, that a layer keeps of the
# system layer, NUL-ended, or with skipped, those it leaves out. Of var/log, it keeps only the folders,
# which services need to find, with none of the journal's.
pack_system_list() {
  local p out=() print=(-prune -o ! -type s -print0)
  [[ -z ${3:-} ]] || print=(-prune -print0)
  for p in "${pack_skip[@]}" "./var/lib/systemd/linger/$pack_user"; do out+=(-path "$p" -o); done
  (cd "$1" && find -P "$2" \( "${out[@]}" -path './etc/ssl/certs/*' -lname '*devvm-lima-*' \
    -o -path ./var/log/journal -o -path './var/log/*' ! -type d \) "${print[@]}") ||
    die "find failed in the system layer"
}

# pack_shown: what the layer leaves out and the parent stack has, such as base's empty /etc/machine-id,
# put in the stage where an opaque folder of the layer's would hide it.
pack_shown() {
  local p at
  pack_system_list "$lowers" . skipped > "$tmp/skipped"
  : > "$tmp/shown"
  while IFS= read -r -d '' p; do
    at=$stage/root/${p#./}
    if pack_in "$stage/root" "$p" && [[ ! -e $at && ! -L $at ]] && pack_hidden "/${p#./}"; then
      (cd "$lowers" && find -P "$p" ! -type s -print0) >> "$tmp/shown" || die "find failed in the parent stack"
      printf '%s\0' "${at%/*}" >> "$tmp/changed"
    fi
  done < "$tmp/skipped"
  [[ -s $tmp/shown ]] || return 0
  pack_copy "$lowers" "$stage/root" "$tmp/shown" --hard-dereference
  while IFS= read -r -d '' p; do pack_stamp "$p"; done < "$tmp/changed"
}

# pack_system: the VM's system layer into root/, its renamed folders whole before anything in them is
# changed.
pack_system() {
  local p f
  pack_system_list "$disk/system/upper" . > "$tmp/list"
  pack_copy "$disk/system/upper" "$stage/root" "$tmp/list"
  pack_strip "$stage/root"
  pack_redirects
  pack_shown
  pack_folder "$stage/root" etc "$lowers"
  # Lima's marked lines, and the one it adds to /etc/hosts. The rest of each file is the layer's.
  f=$stage/root/etc/environment
  if [[ -f $f && ! -L $f ]] && grep -qxF '#LIMA-START' "$f"; then
    pack_unlima '#LIMA-START' '#LIMA-END' < "$f" > "$tmp/edited"
    pack_rewrite "$tmp/edited" "$f"
  fi
  f=$stage/root/etc/hosts
  if [[ -f $f && ! -L $f ]] && grep -q 'host\.lima\.internal$' "$f"; then
    awk '!/^[0-9.]+\thost\.lima\.internal$/' "$f" > "$tmp/edited"
    pack_rewrite "$tmp/edited" "$f"
  fi
  for p in environment hosts ld.so.cache; do pack_same "/etc/$p"; done
}

# pack_accounts: the build user out of the account files, as each VM makes its own, and the groups the
# script gave it, beyond its own, its parents' layers' and Lima's, into meta/groups. An account that
# the script made has the snapshot's day as its password's. A file that's then the parent stack's goes.
pack_accounts() {
  local f e=$stage/root/etc parents=' ' g gid='' lima=''
  for f in passwd shadow group gshadow subuid subgid; do
    [[ ! -L $e/$f && ( ! -e $e/$f || -f $e/$f ) ]] || die "the layer's /etc/$f isn't a file"
  done
  [[ -f $e/passwd && -f $e/group ]] || die "the build's user isn't in the system layer"
  IFS=: read -r uid gid home < <(awk -F: -v u="$pack_user" '$1 == u { print $3 ":" $4 ":" $6; exit }' "$e/passwd") ||
    die "the build's user $pack_user isn't in /etc/passwd"
  [[ $uid =~ ^[0-9]+$ && $gid =~ ^[0-9]+$ ]] || die "the build's user $pack_user has no number"
  for f in "$pack_root"/run/devvm/layers/*/groups; do
    [[ -f $f ]] || continue
    while IFS= read -r g || [[ -n $g ]]; do parents+="$g "; done < "$f"
  done
  # Lima puts a user whose number is a system user's in it, as macOS's are.
  ((uid >= 1000)) || lima=systemd-journal
  awk -F: -v u="$pack_user" -v gid="$gid" -v parents="$parents" -v lima="$lima" '
    $1 == u || $1 == lima || index(parents, " " $1 " ") { next }
    $3 == gid { print $1; next }
    { n = split($4, m, ","); for (i = 1; i <= n; i++) if (m[i] == u) { print $1; next } }' "$e/group" > "$stage/meta/groups"
  [[ -s $stage/meta/groups ]] || rm "${stage:?}/meta/groups"

  for f in passwd shadow group gshadow subuid subgid; do
    [[ -f $e/$f ]] || continue
    awk -F: -v OFS=: -v f="$f" -v u="$pack_user" -v uid="$uid" -v day="$((SOURCE_DATE_EPOCH / 86400))" -v below="$lowers/etc/$f" '
      function without(list,   n, m, i, out) {
        n = split(list, m, ",")
        for (i = 1; i <= n; i++) if (m[i] != u && m[i] != "") out = out (out == "" ? "" : ",") m[i]
        return out
      }
      BEGIN { if (f == "shadow") while ((getline l < below) > 0) { sub(/:.*/, "", l); old[l] = 1 } }
      $1 == u || (f ~ /^sub/ && $1 == uid) { next }
      f == "shadow" && !($1 in old) && $3 > 0 { $3 = day }
      f == "group" && NF > 3 { $4 = without($4) }
      f == "gshadow" && NF > 3 { $3 = without($3); $4 = without($4) }
      { print }' "$e/$f" > "$tmp/accounts"
    pack_rewrite "$tmp/accounts" "$e/$f"
    pack_same "/etc/$f"
  done
}

# pack_in DIR PATH: whether each folder that PATH is in, below DIR, is one and not a link, so that
# DIR/PATH is what's at PATH and not at another path.
pack_in() {
  local at=$1 rest=${2#./}
  while [[ $rest == */* ]]; do
    at+=/${rest%%/*} rest=${rest#*/}
    [[ -d $at && ! -L $at ]] || return 1
  done
}

# pack_home_below PATH: whether the parent stack's /etc/skel has PATH.
pack_home_below() {
  pack_in "$lowers" "etc/skel/${1#./}" && [[ -e $lowers/etc/skel/$1 || -L $lowers/etc/skel/$1 ]]
}

# pack_home_file HOME FILE: whether HOME's FILE is one that Lima's boot adds lines to, by any of its
# names, then in $tmp/unlimaed without them.
pack_home_file() {
  local f
  [[ -f $1/$2 && ! -L $1/$2 ]] || return 1
  for f in .bashrc .profile .zshrc; do
    [[ $1/$2 -ef $1/$f ]] || continue
    grep -qxF '# Lima BEGIN' "$1/$2" || return 1
    pack_unlima '# Lima BEGIN' '# Lima END' < "$1/$2" > "$tmp/unlimaed" || die "can't take Lima's lines out of the home's $f"
    return 0
  done
  return 1
}

# pack_home_same HOME PATH: whether PATH of the build user's home is as the parent stack's /etc/skel has
# it, but for its owner, Lima's lines and an attribute that the home's lacks, as useradd copies a path's
# mode and access ACL and nothing else of its attributes, or is one of Lima's three files with its lines
# alone that /etc/skel hasn't.
pack_home_same() {
  local below=$lowers/etc/skel/$2 at=$1/$2 modes was attrs line
  ! pack_home_file "$1" "$2" || at=$tmp/unlimaed
  if ! pack_home_below "$2"; then
    case $2 in ./.bashrc | ./.profile | ./.zshrc) ;; *) return 1 ;; esac
    [[ $at == "$tmp/unlimaed" && ! -s $at ]]
    return
  fi
  modes=$(stat -c %f -- "$1/$2" "$below") || die "stat failed in the build user's home"
  [[ ${modes%$'\n'*} == "${modes#*$'\n'}" ]] || return 1
  if [[ -L $at ]]; then
    [[ $(readlink -- "$at" && echo .) == "$(readlink -- "$below" && echo .)" ]] || return 1
  elif [[ ! -d $at && ! -p $at ]]; then
    [[ -f $at ]] && cmp -s -- "$at" "$below" || return 1
  fi
  [[ -s $tmp/attributed ]] || return 0
  was=$(pack_attrs "$below") || exit 1
  attrs=$(pack_attrs "$1/$2") || exit 1
  while IFS= read -r line; do
    [[ -z $line || $'\n'$was$'\n' == *$'\n'"$line"$'\n'* ]] || return 1
  done <<<"$attrs"
  while IFS= read -r line; do
    [[ $line != system.posix_acl_access=* || $'\n'$attrs$'\n' == *$'\n'"$line"$'\n'* ]] || return 1
  done <<<"$was"
}

# pack_home_trim HOME: $tmp/home without the folders that hold nothing but what a layer leaves out of the
# home (pack_home_skip), and that the parent stack's /etc/skel hasn't, as a login makes ~/.cache.
pack_home_trim() {
  local p d only=''
  for p in "${pack_home_skip[@]}"; do
    [[ -e $1/$p || -L $1/$p ]] || continue
    d=./$p
    while d=${d%/*} && [[ $d != . ]]; do
      [[ -L $1/$d || " $only " == *" $d "* ]] || pack_home_below "$d" || only+=" $d"
    done
  done
  [[ -n $only ]] || return 0
  only+=' '
  while IFS= read -r -d '' p; do
    [[ $only != *" $p "* ]] || continue
    for d in $only; do
      [[ $p != "$d"/* ]] || only=${only/" $d "/ }
    done
  done < "$tmp/home"
  while IFS= read -r -d '' p; do
    [[ $only == *" $p "* ]] || printf '%s\0' "$p"
  done < "$tmp/home" > "$tmp/trimmed"
  cat "$tmp/trimmed" > "$tmp/home"
}

# pack_home_changed HOME FOLDER: whether FOLDER of the build user's home, or anything in it, isn't as the
# parent stack's /etc/skel has it, or with . whether anything in the home isn't.
pack_home_changed() {
  local q
  [[ $2 == . ]] || pack_home_same "$1" "$2" || return 0
  while IFS= read -r -d '' q; do
    [[ $q != "$2"/* ]] || pack_home_same "$1" "$q" || return 0
  done < "$tmp/home"
  return 1
}

# pack_home_list HOME SHOWN: what of the build user's home goes into /etc/skel, NUL-ended, in
# $tmp/changed, with the folders each is in, in $tmp/around. SHOWN is the script's /etc/skel as a VM would
# see it. A path goes when it isn't as the parent stack's /etc/skel has it, or when it's in a folder with
# such a path that SHOWN hasn't, as nothing would show in that one.
pack_home_list() {
  local p d rest in='' above='' trees=("$1")
  # Few homes have any attribute, so each path's are read only when some path has one.
  [[ ! -d $lowers/etc/skel || -L $lowers/etc/skel ]] || trees+=("$lowers/etc/skel")
  getfattr -R -P -h --absolute-names -m - -- "${trees[@]}" > "$tmp/attributed" || die "getfattr failed in the build user's home"
  : > "$tmp/changed"
  : > "$tmp/around"
  if [[ ! -d $2 || -L $2 ]]; then
    pack_home_changed "$1" . || return 0
    in=.
  fi
  while IFS= read -r -d '' p; do
    if [[ -n $in && $p == "$in"/* ]]; then
      # Of what /etc/skel hasn't, only a file of Lima's lines alone is the same.
      pack_home_below "$p" || ! pack_home_same "$1" "$p" || continue
    elif [[ -d $1/$p && ! -L $1/$p && (! -d $2/$p || -L $2/$p) ]]; then
      pack_home_changed "$1" "$p" || continue
      in=$p
    else
      ! pack_home_same "$1" "$p" || continue
    fi
    printf '%s\0' "$p" >> "$tmp/changed"
    [[ ${p%/*} != "$above" ]] || continue
    above=${p%/*} rest=${p#./} d=.
    while [[ $rest == */* ]]; do
      d+=/${rest%%/*} rest=${rest#*/}
      printf '%s\0' "$d" >> "$tmp/around"
    done
  done < "$tmp/home"
}

# pack_sorted: the paths on standard input, NUL-ended, each once and all of a folder right after it, or
# tar gives the folder its time and then puts more in it. So / sorts before any other character, changing
# places with \001.
pack_sorted() { LC_ALL=C tr '/\001' '\001/' | LC_ALL=C sort -zu | LC_ALL=C tr '/\001' '\001/'; }

# pack_home: what the script added to the build user's home or changed there, into /etc/skel, which
# each VM's own user gets a copy of. The rest of /etc/skel stays as the script left it, the folders around
# a change included. The files are root's there, as the build user's number, which a VM's user has too,
# would let that user change /etc/skel. A set-user-ID program of the user's would then be root's, so the
# bit goes. Where the script changed a file in both places, the home's is kept, and a folder of the
# home's in place of something else there is opaque, so nothing of the parent stack's shows in it.
pack_home() {
  local p f from=$disk$home skel=$stage/root/etc/skel shown=$view/etc/skel below=$lowers gone='' out=()
  [[ $home =~ ^/home/[^/]+$ && $home != /home/. && $home != /home/.. && -d $from && ! -L $from ]] ||
    die "the build user's home isn't a folder of /home: $(printf %q "$home")"
  for p in "${pack_home_skip[@]}"; do
    [[ $p != .cache/* ]] || continue # a login's own
    [[ ! -e $from/$p && ! -L $from/$p ]] || ! pack_in "$from" "$p" ||
      echo "devvm: the layer leaves out ~/$p, as each VM has its own"
  done
  for p in "$disk"/home/*; do
    [[ ! -d $p || -L $p || $p == "$from" ]] ||
      echo "devvm: the layer leaves out $(printf %q "${p#"$disk"}"), as it keeps only the build user's home, in /etc/skel"
  done
  for p in "${pack_home_skip[@]}"; do out+=(-path "./$p" -o); done
  (cd "$from" && find -P . -mindepth 1 \( "${out[@]}" -type s \) -prune -o -print0) > "$tmp/home" ||
    die "find failed in the build user's home"
  pack_flagged "$from" "$home" "$tmp/home"
  pack_plain "$from" "$home"
  # All of it is worked out first, as the stage can't change while it's mounted.
  pack_view "$stage/root:$lowers"
  pack_home_trim "$from"
  pack_home_list "$from" "$shown"
  [[ -d $shown && ! -L $shown ]] || below=$tmp/none # there's none for the new one to take after
  [[ -e $shown || -L $shown || ! -e $skel && ! -L $skel ]] || gone=1 # the script deleted the folder
  umount "$view"
  [[ -s $tmp/changed ]] || return 0
  pack_sorted < "$tmp/changed" > "$tmp/list"
  [[ -z $gone ]] || rm "${skel:?}"
  pack_folder "$stage/root" etc/skel "$below"
  [[ -z $gone ]] || setfattr -h -n trusted.overlay.opaque -v y -- "$skel"
  # A folder around a change that isn't one itself, and that only the parent stack has, comes from there.
  LC_ALL=C sort -z "$tmp/changed" > "$tmp/sorted"
  LC_ALL=C sort -zu "$tmp/around" | LC_ALL=C comm -z -23 - "$tmp/sorted" > "$tmp/unchanged"
  while IFS= read -r -d '' p; do
    [[ -d $skel/$p ]] || printf '%s\0' "$p"
  done < "$tmp/unchanged" | pack_sorted > "$tmp/missing"
  [[ ! -s $tmp/missing ]] || pack_copy "$lowers/etc/skel" "$skel" "$tmp/missing" --hard-dereference
  : > "$tmp/replaced"
  while IFS= read -r -d '' p; do
    if [[ -d $from/$p && ! -L $from/$p && ( -L $skel/$p || -e $skel/$p && ! -d $skel/$p ) ]]; then
      printf '%s\0' "$p" >> "$tmp/replaced"
    fi
    [[ ! -e $skel/$p && ! -L $skel/$p || -d $skel/$p && ! -L $skel/$p && -d $from/$p && ! -L $from/$p ]] ||
      { [[ -f $skel/$p && -f $lowers/etc/skel/$p ]] && pack_home_below "$p" && cmp -s -- "$skel/$p" "$lowers/etc/skel/$p"; } ||
      echo "devvm: the layer changed $(printf %q "${p#./}") in both /etc/skel and the home, and keeps the home's"
    # What the home's takes the place of goes before anything below it is looked at, as that would be
    # through a link of the script's, and tar won't put a file or a link in a folder's place.
    if [[ -d $from/$p && ! -L $from/$p ]]; then
      [[ ! -L $skel/$p && ( ! -e $skel/$p || -d $skel/$p ) ]] || rm "${skel:?}/${p:?}"
    elif [[ -d $skel/$p && ! -L $skel/$p ]]; then
      rm -rf "${skel:?}/${p:?}"
    fi
  done < "$tmp/list"
  pack_copy "$from" "$skel" "$tmp/list" --owner=0 --group=0
  while IFS= read -r -d '' p; do setfattr -h -n trusted.overlay.opaque -v y -- "$skel/$p"; done < "$tmp/replaced"
  while IFS= read -r -d '' p; do
    f=$skel/$p
    [[ -f $f && ! -L $f ]] || continue
    if [[ -u $f || -g $f ]]; then
      echo "devvm: the layer leaves out the set-ID bits of $(printf %q "$home/${p#./}"), which would be root's in /etc/skel"
      chmod ug-s "$f"
    fi
    if pack_home_file "$from" "$p"; then
      pack_rewrite "$tmp/unlimaed" "$f"
    fi
  done < "$tmp/list"
  while IFS= read -r -d '' p; do pack_stamp "$skel/$p"; done < "$tmp/unchanged"
  pack_stamp "$skel"
}

# pack_flagged DIR NAME LIST: names the files and folders of LIST, DIR's paths, that have an immutable
# or append-only flag, with NAME, where the VM has DIR, for pack_check to fail on. The home, Docker's
# data and /nix in the first layer with Nix have no overlay of the VM's over them, so there the flag is
# the file's own, which no copy takes, and not a mark of the overlay's.
pack_flagged() {
  local p found line
  while IFS= read -r -d '' p; do
    # A link or a device has none, and lsattr fails on it.
    [[ -L $1/$p || ! -f $1/$p && ! -d $1/$p ]] || printf '%s\0' "$p"
  done < "$3" > "$tmp/flaggable"
  (cd "$1" && xargs -0 -r lsattr -d -- < "$tmp/flaggable") > "$tmp/flags" || die "lsattr failed in $2"
  found=$(awk '$1 ~ /^[-A-Za-z]+$/ && length($1) > 15 && $1 ~ /[ia]/' "$tmp/flags")
  [[ -n $found ]] || return 0
  flagged=1
  while IFS= read -r line; do
    line=${line#* }
    echo "devvm: the layer set an immutable or append-only flag on $(printf %q "$2/${line#./}")"
  done <<<"$found"
}

# pack_plain DIR NAME: fails when DIR, which the VM has at NAME and which has no overlay over it, holds
# what overlayfs would take for its own in a layer, hiding files: a 0:0 device or one of its marks, as
# another program's overlay storage has, such as rootless Podman's.
pack_plain() {
  local p found='' bad=0
  pack_zeros "$tmp/zeros" "$1"
  while IFS= read -r -d '' p; do
    echo "devvm: $(printf %q "$2${p#"$1"}") is a whiteout of another program's overlay, which a layer can't keep"
    bad=1
  done < "$tmp/zeros"
  found=$(getfattr -R -P -h --absolute-names -m '^trusted\.overlay\.' -- "$1") || die "getfattr failed in $2"
  if [[ -n $found ]]; then
    echo "devvm: $2 has another program's overlay marks, which a layer can't keep: $(printf %q "${found:0:1000}")"
    bad=1
  fi
  [[ $bad == 0 ]] || exit 1
}

# pack_nix: what the script made under /nix, from the disk's folder of it, or from the upper one of
# /nix's overlay when the parent stack has Nix files, into meta/nix: all but Nix's database, with
# devvm's record in it of the layers it holds, and what the daemon makes as it runs. Each store path
# gets a garbage collector's root in devvm-layer-<name>, and its registration goes with it.
pack_nix() {
  local from=$disk/nix to=$stage/meta/nix roots l p bad=0
  for l in "$pack_root"/run/devvm/layers/*/nix; do
    [[ ! -d $l || -L $l ]] || from=$disk/nix/upper
  done
  [[ -d $from && ! -L $from ]] || return 0
  (cd "$from" && find -P . \( -path ./var/nix/db -o -path ./var/nix/daemon-socket -o -path ./var/nix/temproots \
    -o -path ./var/nix/gc.lock -o -path './var/nix/userpool*' -o -path './var/nix/builds/*' \) -prune -o ! -type s -print0) > "$tmp/list" ||
    die "find failed in /nix"
  mkdir "$to"
  pack_copy "$from" "$to" "$tmp/list"
  ! rmdir "$to" 2>/dev/null || return 0 # there was nothing
  pack_flagged "$from" /nix "$tmp/list"
  [[ $from != "$disk/nix" ]] || pack_plain "$from" /nix
  pack_strip "$to"
  [[ -e $to/store || -L $to/store ]] || return 0
  [[ -d $to/store && ! -L $to/store ]] || die "the layer's /nix/store isn't a folder"
  : > "$tmp/own"
  find -P "$to/store" -mindepth 1 -maxdepth 1 ! -name .links ! -type c -print0 > "$tmp/list" || die "find failed in /nix/store"
  while IFS= read -r -d '' p; do
    p=${p##*/}
    if [[ $p =~ ^[0-9a-z]{32}-[0-9A-Za-z+._?=-]+$ ]]; then
      printf '%s\n' "$p" >> "$tmp/own"
    else
      echo "devvm: the layer has $(printf %q "/nix/store/$p"), which Nix has no record of"
      bad=1
    fi
  done < "$tmp/list"
  [[ $bad == 0 ]] || exit 1
  [[ -s $tmp/own ]] || return 0
  pack_registrations "$tmp/own" > "$stage/meta/nix-registrations"
  roots=$to/var/nix/gcroots/devvm-layer-$pack_name
  pack_folder "$to" var/nix/gcroots "$to"
  rm -rf "${roots:?}"
  mkdir "$roots"
  chmod g-s "$roots"
  while IFS= read -r p; do ln -s "/nix/store/$p" "$roots/$p"; done < "$tmp/own"
  pack_stamp "$roots"/* "$roots" "${roots%/*}"
}

# pack_registrations OWN: the records of the store paths OWN names, one a line, from the dump of the
# stack's whole database, in its order. A record is what nix-store --load-db reads: a path, its hash,
# its size, its deriver or an empty line, how many references it has, and each of them. A path with
# no record, which a VM's Nix would collect, and a dump that isn't of such records fail the pack.
pack_registrations() {
  [[ -n $pack_dump ]] || die "the layer has paths in /nix/store, and no Nix database says what they are"
  printf '%s\n' "$pack_dump" | awk -v own="$1" '
    function bad(why) {
      print "devvm: line " NR " of the dump of the Nix database is " why > "/dev/stderr"
      failed = 1
      exit 1
    }
    function finish() {
      if (path in mine) { printf "%s", rec; delete mine[path] }
      field = 0
    }
    BEGIN { while ((getline p < own) > 0) mine["/nix/store/" p] = 1 }
    refs > 0 { if ($0 !~ /^\/nix\/store\/[^\/]+$/) bad("not a reference"); rec = rec $0 "\n"; if (--refs == 0) finish(); next }
    field == 0 { if ($0 !~ /^\/nix\/store\/[^\/]+$/) bad("not a store path"); path = $0; rec = "" }
    field == 1 && $0 == "" { bad("no hash") }
    field == 2 && $0 !~ /^[0-9]+$/ { bad("not a size") }
    field == 4 && $0 !~ /^[0-9]+$/ { bad("not a count of references") }
    { rec = rec $0 "\n"; field++ }
    field == 5 { refs = $0 + 0; if (refs == 0) finish() }
    END {
      if (failed) exit 1
      if (field != 0) { print "devvm: the dump of the Nix database ends inside a record" > "/dev/stderr"; exit 1 }
      for (p in mine) { print "devvm: the layer has " p ", which Nix has no record of" > "/dev/stderr"; n++ }
      exit n > 0
    }' || die "the layer's Nix store doesn't match its database"
}

# pack_seed_items DIR: the images, containers and volumes in DIR's docker and containerd, one a line. A
# dockerd that found no containerd running keeps its images in one of its own.
pack_seed_items() {
  local f
  for f in "$1"/docker/containers/* "$1"/docker/volumes/*/ "$1"/docker/image/*/imagedb/content/*/* \
    "$1"/docker/containerd/daemon/io.containerd.content.v1.content/blobs/*/* \
    "$1"/containerd/io.containerd.content.v1.content/blobs/*/*; do
    [[ ! -e $f ]] || printf '%q\n' "${f#"$1"/}"
  done
}

# pack_seed: Docker's and containerd's whole data into meta/seed, when the build made an image, a
# container or a volume, as the data starts from the parent stack's. The pack changes nothing in it, its
# own overlays' marks included, but what makes a daemon itself stays out: its ID, its networks and
# swarm. mkfs.erofs adds its mark to the folders with whiteouts there too, as Docker's own overlays have.
pack_seed() {
  local l d
  pack_seed_items "$disk" | LC_ALL=C sort -u > "$tmp/items"
  for l in "$pack_root"/run/devvm/layers/*/seed; do
    [[ ! -d $l ]] || pack_seed_items "$l"
  done | LC_ALL=C sort -u > "$tmp/parents"
  LC_ALL=C comm -23 "$tmp/items" "$tmp/parents" > "$tmp/new" || die "comm failed on Docker's data"
  [[ -s $tmp/new ]] || return 0
  mkdir "$stage/meta/seed"
  for d in docker containerd; do
    (cd "$disk/$d" && find -P . \( -path ./engine-id -o -path './network/files/*' -o -path './swarm/*' \
      -o -path '*/io.containerd.grpc.v1.introspection/uuid' \) -prune \
      -o ! -type s -print0) > "$tmp/list" || die "find failed in $d's data"
    mkdir "$stage/meta/seed/$d"
    pack_flagged "$disk/$d" "/var/lib/$d" "$tmp/list"
    pack_copy "$disk/$d" "$stage/meta/seed/$d" "$tmp/list"
  done
}

# pack_list TREE FILE: FILE, the paths of TREE's root/ and meta/nix/, the trees that come from an
# overlay's upper folder, NUL-ended. meta/seed/ is Docker's own.
pack_list() {
  local in=("$1/root")
  [[ ! -d $1/meta/nix ]] || in+=("$1/meta/nix")
  find -P "${in[@]}" -print0 > "$2" || die "find failed in the layer's files"
}

# pack_marks PATH: the names of PATH's overlay attributes, one a line. The line that names the file,
# whose newlines getfattr escapes, is dropped, no path is ever read out of one, and any other line that
# isn't such a name fails the pack.
pack_marks() {
  local names name
  names=$(getfattr -h --absolute-names -m '^trusted\.overlay\.' -- "$1") || die "getfattr failed on $(printf %q "$1")"
  while IFS= read -r name; do
    case $name in
      '' | '# file: '*) ;;
      trusted.overlay.*) printf '%s\n' "$name" ;;
      *) die "$(printf %q "$1") has an attribute whose name isn't one: $(printf %q "$name")" ;;
    esac
  done <<<"$names"
}

# pack_marked LIST: $tmp/marked, the paths of LIST that have any overlay attribute, NUL-ended and in
# LIST's order. Few have one, so a batch of paths is read at once, and one with any output is halved until
# it's down to the paths themselves. Whether there's output is all that's read of it, never a name.
pack_marked() {
  local p size=0 batch=()
  : > "$tmp/marked"
  while IFS= read -r -d '' p; do
    batch+=("$p")
    size=$((size + ${#p}))
    # Well within what one command's arguments may take, whatever the paths' length.
    if ((${#batch[@]} == 256 || size > 100000)); then
      pack_batch "${batch[@]}"
      batch=() size=0
    fi
  done < "$1"
  [[ ${#batch[@]} == 0 ]] || pack_batch "${batch[@]}"
}

# pack_batch PATH...: those that have any overlay attribute, for pack_marked.
pack_batch() {
  local found half=$(($# / 2))
  found=$(getfattr -h --absolute-names -m '^trusted\.overlay\.' -- "$@") || die "getfattr failed in the layer's files (above)"
  [[ -n $found ]] || return 0
  if (($# == 1)); then
    printf '%s\0' "$1" >> "$tmp/marked"
    return 0
  fi
  pack_batch "${@:1:half}"
  pack_batch "${@:half+1}"
}

# pack_strip TREE takes the build VM's own overlay marks off TREE, root/ or meta/nix/, as they mean
# nothing over another upper folder. What's the layer's stays: opaque, and the whiteouts, which are
# files. A folder that the script renamed is listed for pack_redirects.
pack_strip() {
  local p names name err
  : > "$tmp/redirects"
  find -P "$1" -print0 > "$tmp/list" || die "find failed in the layer's files"
  pack_marked "$tmp/list"
  while IFS= read -r -d '' p; do
    names=$(pack_marks "$p") || exit 1
    while IFS= read -r name; do
      case $name in
        trusted.overlay.origin | trusted.overlay.impure | trusted.overlay.uuid | trusted.overlay.nlink)
          err=$(setfattr -h -x "$name" -- "$p" 2>&1) || die "can't take $name off $(printf %q "${p#"$stage"}"): $err"
          ;;
        trusted.overlay.redirect) printf '%s\0' "$p" >> "$tmp/redirects" ;;
      esac
    done <<<"$names"
  done < "$tmp/marked"
}

# pack_view LOWERS [OPTION]: those folders, the top one first, as one read-only tree at pack/view.
pack_view() {
  mount -t overlay overlay -o "ro,lowerdir=$1,index=off,metacopy=off${2:+,$2}" "$view"
  mountpoint -q "$view" || die "the layer's files aren't mounted at $view"
}

# pack_redirects: each folder that the script renamed, which overlayfs keeps as a mark naming its old
# path, made whole: what the VM shows in it, of what a layer keeps, opaque, so that no layer depends on
# its parents' paths. The marks in it are checked first, as the copy has none.
pack_redirects() {
  local p rel last='' inner bad=0
  [[ -s $tmp/redirects ]] || return 0
  pack_view "$disk/system/upper:$lowers" redirect_dir=follow
  while IFS= read -r -d '' p; do
    [[ -z $last || $p != "$last"/* ]] || continue # it came whole with the folder it's in
    last=$p rel=${p#"$stage/root"}
    [[ $p == "$stage/root"/* && -d $p && ! -L $p && -d $view$rel && ! -L $view$rel ]] ||
      die "$(printf %q "${p#"$stage"}") is marked as a renamed folder, and isn't one"
    find -P "$p" -print0 > "$tmp/list" || die "find failed in $(printf %q "$rel")"
    pack_walk "$stage" redirects
    [[ $bad == 0 ]] || exit 1
    rm -rf "${p:?}"
    pack_system_list "$view" ".$rel" > "$tmp/list"
    pack_copy "$view" "$stage/root" "$tmp/list" --hard-dereference
    find -P "$p" -print0 > "$tmp/list" || die "find failed in $(printf %q "$rel")"
    pack_marked "$tmp/list"
    while IFS= read -r -d '' inner; do
      die "$(printf %q "${inner#"$stage"}") has overlay marks of its own, which a layer can't keep"
    done < "$tmp/marked"
    setfattr -h -n trusted.overlay.opaque -v y -- "$p"
    touch -h -r "$disk/system/upper${rel%/*}" -- "${p%/*}"
  done < "$tmp/redirects"
  umount "$view"
}

# pack_zeros FILE FOLDER [TEST...]: FILE, the character devices 0:0 below FOLDER, which overlayfs takes
# for whiteouts, of those that pass find's TESTs, NUL-ended.
pack_zeros() {
  local to=$1 below=$2 c dev
  shift 2
  find -P "$below" "$@" -type c -print0 > "$tmp/devices" || die "find failed in the layer's files"
  while IFS= read -r -d '' c; do
    dev=$(stat -c %t:%T -- "$c") || die "stat failed on $(printf %q "$c")"
    [[ $dev != 0:0 ]] || printf '%s\0' "$c"
  done < "$tmp/devices" > "$to"
}

# pack_empty_origin DIR: whether DIR has overlayfs's origin, with no value.
pack_empty_origin() {
  [[ $(getfattr -h --absolute-names --only-values -n trusted.overlay.origin -- "$1" | wc -c) -eq 0 ]] &&
    getfattr -h --absolute-names -n trusted.overlay.origin -- "$1" >/dev/null
}

# pack_walk TREE KIND: names each path of TREE in $tmp/list with an overlay attribute that isn't the
# layer's own, and sets bad. opaque always is. In an image, so is an origin with no value on a folder
# that directly holds a whiteout, as mkfs.erofs writes it there. KIND redirects is a renamed folder
# that's to be made whole. A file with a flag is named too, and sets flagged.
pack_walk() {
  local p at names name
  pack_marked "$tmp/list"
  while IFS= read -r -d '' p; do
    names=$(pack_marks "$p") || exit 1
    while IFS= read -r name; do
      case $2:$name in
        *:trusted.overlay.opaque | redirects:trusted.overlay.redirect) continue ;;
        *:trusted.overlay.protattr)
          at=${p#"$1/root"}
          echo "devvm: the layer set an immutable or append-only flag on $(printf %q "${at#"$1/meta"}")"
          flagged=1
          continue
          ;;
        image:trusted.overlay.origin)
          pack_zeros "$tmp/held" "$p" -mindepth 1 -maxdepth 1
          [[ ! -s $tmp/held ]] || ! pack_empty_origin "$p" || continue
          ;;
      esac
      echo "devvm: $(printf %q "${p#"$1"}") has $name, which a layer can't hold"
      bad=1
    done <<<"$names"
  done < "$tmp/marked"
}

# pack_check TREE KIND: every overlay attribute in TREE, the stage or the image, is the layer's own
# (pack_walk), and in an image each folder that holds a whiteout has mkfs.erofs's mark, as overlayfs
# shows the whiteout without it. Files with a flag exit 78, once all of them are named, when nothing
# else is wrong.
pack_check() {
  local t p bad=0
  for t in "$1/root" "$1/meta/nix"; do
    [[ $2 == image && -d $t ]] || continue
    pack_zeros "$tmp/whiteouts" "$t"
    while IFS= read -r -d '' p; do
      pack_empty_origin "${p%/*}" 2>/dev/null || die "$(printf %q "${p#"$1"}") would show in VMs, as mkfs.erofs didn't mark its folder"
    done < "$tmp/whiteouts"
  done
  pack_list "$1" "$tmp/list"
  pack_walk "$1" "$2"
  [[ $bad == 0 ]] || exit 1
  [[ -z $flagged ]] || exit "$pack_flags"
}

# pack_linked: no path that seal_checks reads is a link in the layer, or in a folder that is one, as it
# would be read in base's root rather than the layer's, and pass. And each file that it reads is one, as
# a pipe there would keep it waiting forever.
pack_linked() {
  local f c at bad=0
  for f in root/.ssh etc/ssh/devvm etc/skel/.ssh etc/environment etc/machine-id etc/apt/apt.conf etc/apt/apt.conf.d \
    etc/apt/sources.list etc/apt/sources.list.d etc/apt/preferences.d etc/ssl/certs/ca-certificates.crt etc/sudoers.d \
    var/log/journal var/lib/dbus var/lib/devvm var/lib/systemd usr/sbin usr/share/ca-certificates \
    usr/local/share/ca-certificates; do
    at=''
    while [[ -n $f ]]; do
      c=${f%%/*}
      at+=/$c
      if [[ -L $view$at ]]; then
        echo "devvm: the layer has a link at $at, where its checks need a file or a folder of its own"
        bad=1
        break
      fi
      [[ $f == */* ]] || break
      f=${f#*/}
    done
  done
  [[ $bad == 0 ]] || exit 1
  for f in "$view"/etc/environment "$view"/etc/apt/apt.conf "$view"/etc/apt/apt.conf.d/* "$view"/etc/apt/sources.list \
    "$view"/etc/apt/sources.list.d/* "$view"/etc/ssl/certs/ca-certificates.crt; do
    if [[ -L $f || -e $f && ! -f $f && ! -d $f ]]; then
      echo "devvm: the layer has a link or a device at $(printf %q "${f#"$view"}"), where its checks need a file of its own"
      bad=1
    fi
  done
  [[ $bad == 0 ]] || exit 1
}

# pack_mirrored: no file of the layer but Docker's data names one of your mirrors
# (DEVVM_LAYER_MIRRORS, an address a line), which only this machine's builds use.
pack_mirrored() {
  local f found rc=0 in=("$stage/root")
  [[ -n ${pack_mirrors//$'\n'/} ]] || return 0
  printf '%s\n' "$pack_mirrors" | grep . > "$tmp/mirrors"
  for f in "$stage"/meta/*; do [[ $f == */seed ]] || in+=("$f"); done
  # Without -a, which would read a file of zeros, such as a swap file, into memory as one line.
  found=$(grep -rlF --devices=skip -f "$tmp/mirrors" -- "${in[@]}") || rc=$?
  ((rc < 2)) || die "grep failed in the layer's files"
  [[ -n $found ]] || return 0
  while IFS= read -r f; do echo "devvm: the layer holds a mirror's address in $(printf %q "${f#"$stage"}")"; done <<<"$found"
  exit 1
}

# pack_owned: meta/owned, every path of the layer that no package has, as /PATH, NUL-ended and sorted,
# but for the whiteouts, the 0:0 devices: what a later move of a VM takes for the layer's and not its
# user's. dpkg's lists name some files by the links of a merged /usr, and a diverted file has another
# name. Without its lists, which a script may have deleted to save room, every path is the layer's.
pack_owned() {
  local p info=$view/var/lib/dpkg
  (cd "$stage/root" && find -P . -mindepth 1 -print0) > "$tmp/list" || die "find failed in the layer's files"
  {
    # awk and not cat, as a list's last line may have no end, and the next list's first would join it.
    [[ ! -d $info/info ]] || find -P "$info/info" -maxdepth 1 -name '*.list' -type f -exec awk 1 {} +
    [[ ! -f $info/diversions ]] || awk 'NR % 3 == 2' "$info/diversions"
  } | sed -E 's,^/(bin|sbin|lib[0-9a-z]*)(/|$),/usr/\1\2,; s,^,.,' | tr '\n' '\0' > "$tmp/dpkg"
  pack_zeros "$tmp/zeros" "$stage/root"
  while IFS= read -r -d '' p; do printf '.%s\0' "${p#"$stage/root"}"; done < "$tmp/zeros" > "$tmp/whiteouts"
  LC_ALL=C sort -zu "$tmp/dpkg" "$tmp/whiteouts" > "$tmp/unowned"
  LC_ALL=C sort -z "$tmp/list" | LC_ALL=C comm -z -23 - "$tmp/unowned" > "$tmp/owned"
  while IFS= read -r -d '' p; do printf '%s\0' "${p#.}"; done < "$tmp/owned" > "$stage/meta/owned"
}

# pack_image: the layer's image, and the check of it, as VMs read it and not the tree it's made of. Its
# UUID is "devvm-" in hex and the layer's key (version 8, whose digits are the maker's own), so the host
# reads whose image it is at a fixed place in it.
# Files keep their times (--mkfs-time, and no SOURCE_DATE_EPOCH, which caps them): Python's bytecode,
# for one, is only used while its source has the time it names.
pack_image() {
  env -u SOURCE_DATE_EPOCH mkfs.erofs --quiet -L devvm-layer "-T$SOURCE_DATE_EPOCH" --mkfs-time \
    "-U64657676-6d2d-8000-8000-$pack_key" -zlz4hc,12 -C65536 "$pack/layer.erofs" "$stage" || die "mkfs.erofs failed"
  loop=$(losetup -r -f --show "$pack/layer.erofs") || die "can't make a loop device for the layer's image"
  mount -t erofs -o ro "$loop" "$image"
  mountpoint -q "$image" || die "the layer's image isn't mounted"
  pack_check "$image" image
  umount "$image"
  losetup -d "$loop"
  loop=''
}

case ${1:-} in
  root | image)
    [[ $# == 2 ]] || die "usage: build.sh $1 ARG"
    "$1" "$2"
    ;;
  sources)
    [[ $# == 1 || $# == 2 ]] || die "usage: build.sh sources [URL]"
    sources "${2:-}"
    ;;
  bundle)
    [[ $# == 2 || $# == 3 ]] || die "usage: build.sh bundle TIME [full]"
    bundle "$2" "${3:-}"
    ;;
  tools | enter | finish | leave | lists | seal | out | pack)
    [[ $# == 1 ]] || die "usage: build.sh $1"
    "$1"
    ;;
  pack-layer)
    [[ $# == 3 ]] || die "usage: build.sh pack-layer NAME TIME"
    pack_layer "$2" "$3"
    ;;
  *) die "usage: build.sh sources|tools|root|enter|bundle|finish|leave|lists|seal|pack-layer|image|out|pack" ;;
esac

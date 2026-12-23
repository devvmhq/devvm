#!/bin/bash
# apt.sh begin, then end [ROOT], as root: base's packages, around base.sh and its features. apt.sh
# lists, before a layer's script, fetches the package lists that images keep none of, and close, after
# it, deletes them again. end and close, the last steps that can change an image's packages, write the
# image's own list of them (image_packages): end's of ROOT, where the build made the image's root in a
# folder of the build VM (a slim base's), else of this system. What the build gives begin in
# /var/cache/devvm/packages/in says how base's packages come:
#   Packages and *.deb  replay: the packages this image's key recorded at its first build, from
#                       devvm's cache on the host, and nothing else (no network)
#   pinned              record a slim base's or a kernel bundle's, pinned to lists devvm stored
#                       (snapshot, or mirror for ubuntu-mirror's own): no source here, as
#                       slim/build.sh sources writes the one source, the pin's, but devvm's cache
#                       of packages when the build has it (share), and no update; at the end, as
#                       for mirrors
#   mirrors             record: from Ubuntu's archive, the mirrors listed tried in order, apt
#                       checking their signatures with Ubuntu's archive key; at the end, each
#                       package downloaded goes to out/ with what apt's lists say of it, and so do
#                       the InRelease files and package lists apt used, which devvm checks again
#   neither             a --from image's own sources, as they are
# Both end with the image's own sources, no package lists and an empty apt cache, so a first build
# and a replay make the same image. A source that doesn't answer exits 75 at once: no retries. Once
# a source has answered, the packages' downloads are tried again after a failure, three times.
# DEVVM_SLIM_TEST is the tests' harness: its root/ stands for / and its bin/ is the whole PATH.
set -euo pipefail
# devvm-fetch's text comes before this script (internal/image's OwnScript), as begin runs before
# base.sh installs it.
: "${devvm_fetch_sh:?}"
R=
if [[ -n ${DEVVM_SLIM_TEST-} ]]; then
  R=$DEVVM_SLIM_TEST/root PATH=$DEVVM_SLIM_TEST/bin
fi
export DEBIAN_FRONTEND=noninteractive
dir=$R/var/cache/devvm/packages archives=$R/var/cache/apt/archives lists=$R/var/lib/apt/lists
etc=$R/etc/apt
aside=$etc/devvm-sources
# devvm's cache of packages, which a pinned recording's build VM may mount read-only: the files of
# those it holds that the pin's lists name, each under its SHA-256, and a Packages of their entries
# in the pin's lists. apt takes a version from the source it lists first, and this one sorts first.
share=$R/mnt/devvm-packages cachesrc=00devvm-cache.list
# Alpine (--from alpine) has apk, whose packages aren't pinned: begin and lists do nothing there. The
# system says which it is, as in bootify.sh, not a command's name: a layer may install Alpine's apt.
apt=1
# shellcheck source=/dev/null
case " $(. "$R/etc/os-release" && echo "$ID ${ID_LIKE-}") " in *" alpine "*) apt= ;; esac

# build_conf RETRIES: the build's apt settings, with RETRIES tries again of a failed download, each
# after a longer wait (apt's own backoff). Package lists kept as they're signed, uncompressed, for
# record to give back. Only the lists apt installs from: no translations, AppStream components or
# command-not-found metadata, a third of what an update fetches, which the image keeps none of.
build_conf() {
  printf 'Acquire::Retries "%s";\nAcquire::http::Timeout "30";\nAcquire::https::Timeout "30";\nAcquire::GzipIndexes "false";\n' \
    "$1" > "$etc/apt.conf.d/50devvm-build"
  printf 'Acquire::Languages "none";\nAcquire::IndexTargets::deb::DEP-11::DefaultEnabled "false";\nAcquire::IndexTargets::deb::CNF::DefaultEnabled "false";\n' \
    >> "$etc/apt.conf.d/50devvm-build"
}

begin() {
  build_conf 0
  if [[ -f $dir/in/Packages ]]; then
    # The host checked each file against the SHA-256 recorded for it, and Packages lists those.
    sources_aside
    echo "deb [trusted=yes] file:$dir/in ./" > "$etc/sources.list.d/devvm-replay.list"
    apt-get update
    return
  elif [[ -f $dir/in/pinned ]]; then
    keep
    sources_aside
    # The files' own hashes are what apt checks them by, the pin's lists' entries.
    [[ ! -f $share/Packages ]] || echo "deb [trusted=yes] copy:$share ./" > "$etc/sources.list.d/$cachesrc"
    build_conf 3
    return
  elif [[ -f $dir/in/mirrors ]]; then
    keep
    # Ubuntu's sources (deb822, as 26.04's are) with each archive's URI the mirrors listed, then
    # that archive. A one-line sources.list, which 26.04's holds only comments in, stays aside.
    sources_aside
    local f
    for f in "$aside"/sources.list.d/*.sources; do
      [[ -e $f ]] || continue
      mirrored "$f" "$etc/sources.list.d/${f##*/}"
    done
  fi
  if ! apt-get update --error-on=any; then
    echo "devvm: no package source answered (above)" >&2
    exit 75
  fi
  build_conf 3
}

# keep: a recording's settings, every package downloaded kept for record, from an empty cache.
# Phased updates too: devvm refuses a package older than a list it gives back has.
keep() {
  printf 'APT::Keep-Downloaded-Packages "true";\nBinary::apt::APT::Keep-Downloaded-Packages "true";\nAPT::Get::Always-Include-Phased-Updates "true";\n' \
    > "$etc/apt.conf.d/50devvm-keep"
  apt-get clean
}

# recording: whether begin recorded what the build downloads.
recording() { [[ -f $dir/in/pinned || -f $dir/in/mirrors ]]; }

# mirrored FROM TO writes FROM, a deb822 sources file, to TO with each archive's URI the list
# $dir/mirrors-<n> of in/mirrors' mirror, then that archive. Each line has its priority, 1 first:
# apt tries a list's mirrors without one in random order.
mirrored() {
  local u n
  cp "$1" "$2"
  while read -r u; do
    n=$(( $(find "$dir" -maxdepth 1 -name 'mirrors-*' | wc -l) + 1 ))
    { cat "$dir/in/mirrors"; echo "$u"; } |
      awk 'NF { printf "%s\tpriority:%d\n", $0, ++i }' > "$dir/mirrors-$n"
    sed -i.bak "s|^URIs: *$u *\$|URIs: mirror+file:$dir/mirrors-$n|" "$2" && rm -f "$2.bak"
  done < <(sed -n 's/^URIs: *\([^ ]*\) *$/\1/p' "$1" | sort -u)
}

# sources_aside moves the image's sources out of apt's way, kept to put back.
sources_aside() {
  mkdir -p "$aside/sources.list.d"
  [[ ! -f $etc/sources.list ]] || mv "$etc/sources.list" "$aside/"
  find "$etc/sources.list.d" -mindepth 1 -maxdepth 1 -exec mv {} "$aside/sources.list.d/" \;
}

# record moves each package the build downloaded to out/<sha256>.deb, and its entry in apt's lists,
# which apt checked against the archive's signature, to out/Packages. A package apt's lists don't
# have with that SHA-256 fails the build. Each InRelease and package list apt used goes to
# out/<n>.InRelease or out/<n>.Packages, so the host checks them with the archive's key itself:
# but the share's, whose entries are copies of the pin's lists' and which no InRelease signs.
record() {
  local deb pkg ver arch sum entry n=0 f
  mkdir -p "$dir/out"
  : > "$dir/out/Packages"
  for f in "$lists"/*_InRelease "$lists"/*_Packages; do
    [[ -e $f ]] || continue
    case ${f##*/} in _mnt_devvm-packages_*) continue ;; esac
    n=$((n + 1))
    cp "$f" "$dir/out/$n.${f##*_}"
  done
  for deb in "$archives"/*.deb; do
    [[ -e $deb ]] || continue
    pkg=$(dpkg-deb -f "$deb" Package) ver=$(dpkg-deb -f "$deb" Version) arch=$(dpkg-deb -f "$deb" Architecture)
    sum=$(sha256sum "$deb" | cut -d' ' -f1)
    # By name and version alone ("all" isn't an architecture apt names packages by): each
    # architecture's entry has its own SHA-256, which picks the one.
    entry=$(apt-cache show "$pkg=$ver" 2>/dev/null |
      awk -v s="$sum" 'BEGIN { RS = ""; ORS = "\n\n" } $0 ~ "(^|\n)SHA256: " s "(\n|$)" { print; exit }')
    if [[ -z $entry ]]; then
      echo "devvm: apt's lists have no $pkg $ver ($arch) with the SHA-256 of $deb" >&2
      exit 1
    fi
    printf '%s\n\n' "$entry" >> "$dir/out/Packages"
    mv "$deb" "$dir/out/$sum.deb"
  done
}

# image_packages [ROOT] writes the image's own list of its packages, which tells what a VM's user
# added, upgraded or removed from what the image had: every one the package manager knows in ROOT (this
# system without it), a package a line, sorted, in /usr/share/devvm/image-packages. Alpine's has
# apk's names and versions, and a copy of the world (what was asked for by name) beside it. An image's
# list takes the place of the one it got from the image it's built on. dpkg-query exits 0 with nothing
# to say where there's no database, so an empty list fails the build, as a failed one does.
image_packages() {
  local root=$R${1:-} to
  to=$root/usr/share/devvm
  mkdir -p "$to"
  rm -f "$to/image-packages" "$to/image-world"
  if ! installed "$root" | LC_ALL=C sort > "$to/image-packages"; then
    echo "devvm: couldn't list the image's packages (above)" >&2
    exit 1
  fi
  if [[ ! -s $to/image-packages ]]; then
    echo "devvm: the image's package manager lists no packages" >&2
    exit 1
  fi
  chmod 644 "$to/image-packages"
  if [[ -z $apt ]]; then
    cp "$root/etc/apk/world" "$to/image-world"
    chmod 644 "$to/image-world"
  fi
}

# installed ROOT: its packages as image_packages lists them, in the package manager's order.
installed() {
  if [[ -n $apt ]]; then
    # shellcheck disable=SC2016  # dpkg-query's own fields
    dpkg-query --admindir="$1/var/lib/dpkg" -W -f '${Package} ${Architecture} ${Version} ${db:Status-Status}\n'
  else
    apk info -v
  fi
}

# unlisted: no package lists, and an empty apt cache.
unlisted() {
  apt-get clean
  rm -rf "${lists:?}"/*
}

end() {
  if [[ -n $apt ]]; then
    ! recording || record
    if [[ -d $aside ]]; then
      rm -rf "$etc/sources.list.d"
      mkdir -p "$etc/sources.list.d"
      [[ ! -f $aside/sources.list ]] || mv "$aside/sources.list" "$etc/"
      find "$aside/sources.list.d" -mindepth 1 -maxdepth 1 -exec mv {} "$etc/sources.list.d/" \;
      rm -rf "$aside"
    fi
    rm -f "$etc/apt.conf.d/50devvm-build" "$etc/apt.conf.d/50devvm-keep"
    unlisted
  fi
  image_packages "${1:-}"
}

# close ends a layer's build as end does base's: its sources are its own already.
close() {
  [[ -z $apt ]] || unlisted
  image_packages
}

# lists fetches the package lists from the image's own sources when it has none, as devvm's images
# don't: a layer's script then installs as on any Ubuntu, from the archive as it is.
lists() {
  if ! compgen -G "$lists/*_Packages" >/dev/null &&! apt-get update --error-on=any; then
    echo "devvm: no package source answered (above)" >&2
    exit 75
  fi
}

case ${1:-} in
  begin) [[ -z $apt ]] || begin ;;
  end) end "${2:-}" ;;
  lists) [[ -z $apt ]] || lists ;;
  close) close ;;
  *) echo "usage: apt.sh begin|end [ROOT]|lists|close" >&2; exit 2 ;;
esac

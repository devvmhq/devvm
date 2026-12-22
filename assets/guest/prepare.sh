#!/bin/bash
# prepare.sh, as root in a running slim VM, before devvm moves the VM to another stack: it writes the
# start of the VM's new system layer, system.next on the VM's disk, which the next boot on the new stack
# takes (slim/overlay-init), with a record in it of what the old stack was, which is gone by then.
# design.md's "Preparing a move" lists what it writes. devvm sends it on standard input, in mounts of its
# own, which go when it ends however it ends:
#
#   unshare --mount bash -s -- base=KEY layers=LIST to='KEY KEY…' seed=BYTES made=SECONDS [drop-previous]
#
#   base           the old stack's root
#   layers         its layers, as the kernel command line's devvm.layers= has them, or nothing
#   to             the new stack's keys, the root's and then each layer's, top first
#   seed           what the new layers' Docker data takes on the VM's disk, or 0 when they bring none
#                  that the old ones didn't
#   made           when devvm made the VM, in seconds since 1970, by this machine's clock
#   drop-previous  delete the system that the VM's last move set aside, without which it's refused
#
# It finds the old stack's disks itself and needs nothing of the shim that booted the VM, as 0.2.1's
# makes no /run/devvm. The VM's old system stays as bootable as it was. Once it has seen that the VM is on
# the stack that devvm named, what an earlier run prepared goes, and until system.next has its name again,
# which is the last step, a run that stops anywhere leaves nothing that a boot acts on, and the next run
# starts again. devvm stops the VM next, as a VM on Nix layers then has no Nix daemon, and one that gets
# the new layers' Docker data has no Docker, until its next boot. Standard output has three lines for
# devvm, "devvm-prepare uuid UUID" of the VM's disk, "devvm-prepare room NEED FREE" in bytes, and last
# "devvm-prepare ready", and the rest is on standard error. The VM is prepared only when that line is there
# and it exits 0, as a script that arrives cut short can exit 0 too, having changed nothing. It exits 79
# when the VM's disk hasn't the room, and 1 for anything else that's wrong.
#
# DEVVM_SLIM_TEST is the tests' harness: its root/ stands for / and its bin/ is the whole PATH.
set -euo pipefail
if [[ -n ${DEVVM_SLIM_TEST-} ]]; then
  R=$DEVVM_SLIM_TEST/root PATH=$DEVVM_SLIM_TEST/bin
else
  R='' PATH=/usr/sbin:/usr/bin
fi
export PATH LC_ALL=C
umask 022
no_room=79
T=$R/run/devvm-prepare # its mount points
D=$T/disk
W=$D/prepare.tmp # its lists, and what it deletes
num='^[0-9]+$'
key='[0-9a-f]{12}'
part="$key@(0|[1-9][0-9]{0,7})[+][1-9][0-9]{0,7}"
vm_id='^[0-9a-f]{32}$'
store_name='^[0-9a-z]{32}-[0-9A-Za-z+._?=-]+$'

log() { echo "devvm-prepare: $*" >&2; }
die() {
  log "$*"
  exit 1
}
# refuse is die for what no full disk can cause, which refused says to ended. Nothing is written to the
# disk before main empties it, so until then every end is one.
refused=1
refuse() {
  refused=1
  die "$@"
}

# Root's profile in Nix is two links, each with its generations beside it as LINK-N-link. Nix's installer,
# and any nix command of root's that names no profile, use root's own, and Nix makes default a link to it.
# One that names default makes generations beside that link instead.
profiles=var/nix/profiles
root_links=("$profiles/default" "$profiles/per-user/root/profile")
root_file="^$profiles/(default|per-user/root/profile)(-[0-9]+-link)?\$"

# Those three settings and these functions are the shim's own (TestPrepareSharesTheShims), as the old
# stack's may be 0.2.1's, which has none of them.
there() { [[ -e $1 || -L $1 ]]; }
folder() {
  local at=$1 c IFS=/
  for c in $2; do
    at+=/$c
    [[ -d $at && ! -L $at ]] || return 1
  done
}
probe() {
  local out line t='' l=''
  out=$(blkid -p -s TYPE -s LABEL -o export "$1" 2>/dev/null)
  set -f
  local IFS=$'\n'
  for line in $out; do
    case $line in TYPE=*) t=${line#TYPE=} ;; LABEL=*) l=${line#LABEL=} ;; esac
  done
  set +f
  printf '%s:%s' "$t" "$l"
}
full() {
  local free files
  how=''
  free=$(LC_ALL=C df -P -k "$D" 2>/dev/null | { read -r _ && read -r _ _ _ a _ && echo "$a"; }) || free=''
  files=$(LC_ALL=C df -P -i "$D" 2>/dev/null | { read -r _ && read -r _ n _ a _ && [[ $n =~ $num ]] && ((n > 0)) && echo "$a"; }) || files=''
  if [[ $free =~ $num ]] && ((free < 1024)); then
    how=full
  elif [[ $files =~ $num ]] && ((files < 256)); then
    how='full of files'
  fi
  [[ -n $how ]]
}
read_keys() {
  was=''
  if [[ -f $1 && ! -L $1 ]]; then
    { was=$(head -c 1024 "$1"); } 2>/dev/null
    was=${was%%$'\n'*}
  fi
}
holds() {
  local dir=$1 f n
  shift
  for f in "$dir"/* "$dir"/.[!.]* "$dir"/..?*; do
    there "$f" || continue
    for n in "$@"; do
      [[ ${f##*/} != "$n" ]] || continue 2
    done
    return 0
  done
  return 1
}
whiteout() { whiteout_stat "$(stat -c '%f %t %T' "$1" 2>/dev/null)"; }
whiteout_stat() { [[ $1 == 2[0-9a-f][0-9a-f][0-9a-f]' 0 0' ]]; }
pinned() {
  local flags
  [[ ( -f $1 || -d $1 ) && ! -L $1 ]] && ! whiteout "$1" || return 1
  held="has flags that lsattr can't read"
  flags=$(lsattr -d "$1" 2>/dev/null) || return 0
  held="is immutable or append-only until chattr -i -a clears that"
  [[ ${flags%% *} == *[ia]* ]]
}
in_use() {
  local d=$D/docker f held
  local blobs=$D/containerd/io.containerd.content.v1.content/blobs own=$d/containerd/daemon/io.containerd.content.v1.content/blobs
  ! pinned "$d" && ! pinned "$D/containerd" || return 0
  for f in "$d" "$d/image" "$d/containers" "$d/volumes" "$d/swarm" "$d/plugins" "$D/containerd" "${blobs%/*}" "$blobs" \
    "$d/containerd" "$d/containerd/daemon" "${own%/*}" "$own"; do
    ! there "$f" || [[ -d $f && ! -L $f ]] || return 0
  done
  for f in "$d"/image/* "$d"/image/*/imagedb "$d"/image/*/imagedb/content "$d"/image/*/imagedb/content/* "$blobs"/* "$own"/*; do
    [[ ! -L $f ]] || return 0
  done
  ! holds "$d/containers" && ! holds "$d/swarm" && ! holds "$d/volumes" metadata.db backingFsBlockDev &&
    ! holds "$d/plugins" storage tmp || return 0
  for f in "$d"/image/*/repositories.json; do
    there "$f" || continue
    read_keys "$f"
    [[ $was == '{"Repositories":{}}' ]] || return 0
  done
  for f in "$d"/image/*/imagedb/content/*/* "$blobs"/*/* "$own"/*/*; do
    ! there "$f" || return 0
  done
  return 1
}
has_link() { folder "$1" "${2%/*}" && there "$1/$2"; }

# arguments: what devvm said of the move, from the script's own.
base='' layers='' to='' seed='' made='' drop=''
arguments() {
  local a given=' '
  for a; do
    case $given in *" ${a%%=*} "*) die "${a%%=*} is given twice" ;; esac
    given+="${a%%=*} "
    case $a in
    base=*) base=${a#*=} ;;
    layers=*) layers=${a#*=} ;;
    to=*) to=${a#*=} ;;
    seed=*) seed=${a#*=} ;;
    made=*) made=${a#*=} ;;
    drop-previous) drop=1 ;;
    *) die "not an argument: $a" ;;
    esac
  done
  [[ $given == *' layers '* ]] || die "no layers="
  [[ $base =~ ^$key$ ]] || die "no base= key"
  [[ -z $layers || $layers =~ ^$part(,$part)*$ ]] || die "layers= isn't a list of layers"
  [[ $to =~ ^$key(\ $key)*$ ]] || die "to= isn't a stack's keys"
  [[ $seed =~ $num && ${#seed} -le 15 ]] || die "seed= isn't a size"
  [[ $made =~ $num && ${#made} -le 15 ]] || die "made= isn't a time"
}

# booted_on: whether the kernel booted this VM on the stack that devvm named as its old one.
booted_on() {
  local line='' w b='' l=''
  IFS= read -r line < "$R/proc/cmdline" || [[ -n $line ]] || die "can't read the kernel command line"
  set -f
  for w in $line; do
    case $w in devvm.base=*) b=${w#*=} ;; devvm.layers=*) l=${w#*=} ;; esac
  done
  set +f
  [[ $b == "$base" && $l == "$layers" ]] || die "the VM runs on another stack than the one it would move from"
}

# mount_disk: the VM's disk, a second time, outside the overlay that's the VM's /.
mount_disk() {
  local d
  disk=''
  for d in "$R"/dev/vd[a-z]; do
    [[ -e $d && $(probe "$d") == ext4:devvm-disk ]] || continue
    [[ -z $disk ]] || die "two disks labelled devvm-disk, $disk and $d"
    disk=$d
  done
  [[ -n $disk ]] || die "no disk labelled devvm-disk"
  mkdir -p "$D"
  mount -t ext4 "$disk" "$D" || die "can't mount the VM's disk $disk"
}

# mount_stack: the old stack, read-only, from its disks: the root at T/root, each layer at T/layer<N>,
# N from 1 at the top, with keys its keys by N, and lowers, the stack without the VM's own changes.
# nixlower is what the layers have of /nix, merged, or nothing when they have none.
keys=() root=$T/root lowers='' nixlower=''
mount_stack() {
  local d l at size n=0 stacked='' over='' nix='' found=''
  mkdir -p "$root"
  for d in "$R"/dev/vd[a-z]; do
    [[ -e $d ]] || continue
    case $(probe "$d") in
    erofs:devvm-root)
      [[ -z $found ]] || continue
      mount -t erofs -o ro "$d" "$root" || die "can't mount $d"
      read_keys "$root/devvm/base-key"
      if [[ $was == "$base" ]]; then found=1; else umount "$root" || die "can't unmount $d"; fi
      ;;
    erofs:devvm-layer)
      [[ -z $stacked ]] || die "two disks labelled devvm-layer, $stacked and $d"
      stacked=$d
      ;;
    esac
  done
  [[ -n $found ]] || die "no disk has the root $base"
  lowers=$root
  [[ -n $layers ]] || return 0
  [[ -n $stacked ]] || die "no disk has the layers"
  local IFS=,
  for l in $layers; do
    n=$((n + 1)) keys[n]=${l%%@*} at=${l#*@} size=${l#*+}
    at=${at%+*}
    mkdir -p "$T/layer$n"
    mount -t erofs -o "ro,loop,offset=$((at * 1048576)),sizelimit=$((size * 1048576))" "$stacked" "$T/layer$n" ||
      die "can't mount the layer ${l%%@*}"
    read_keys "$T/layer$n/meta/key"
    [[ $was == "${l%%@*}" ]] || die "the layers disk has another layer where ${l%%@*} should be"
    over+=$T/layer$n/root:
    [[ ! -d $T/layer$n/meta/nix || -L $T/layer$n/meta/nix ]] || nix+=$T/layer$n/meta/nix:
  done
  view "$over$root" "$T/lowers"
  lowers=$T/lowers
  [[ $nix == *:*: ]] || { nixlower=${nix%:} && return 0; }
  view "${nix%:}" "$T/nix"
  nixlower=$T/nix
}
# view LOWERS AT: the folders LOWERS, top first with a colon between them, as an overlay shows them.
view() {
  mkdir -p "$2"
  mount -t overlay overlay -o "ro,lowerdir=$1" "$2" || die "can't mount the old stack"
}

# check_system: that the VM's system on the disk is the one that runs, made on the old stack, and that no
# move is halfway. A handover's mark with no system set aside is of a move that changed nothing, which
# only a boot on 0.2.1's root leaves, as its shim doesn't know the mark. With one set aside, that may be
# the VM's own system, and what runs a new one that 0.2.1's shim made in its place, so nothing is deleted.
check_system() {
  folder "$D" system/upper/var/lib/devvm || die "the VM's disk has no system"
  read_keys "$D/system/upper/var/lib/devvm/vm-id"
  id=$was
  read_keys "$R/var/lib/devvm/vm-id"
  [[ $id =~ $vm_id && $was == "$id" ]] || die "the system on the VM's disk isn't the one that runs, or has no ID"
  stack="$base${keys[*]:+ ${keys[*]}}"
  stamped=''
  if there "$D/system/stack"; then
    stamped=1
    read_keys "$D/system/stack"
    [[ $was == "$stack" ]] || die "the VM's system was made on another stack than the one it runs on"
  fi
  if there "$D/system.prev"; then
    if [[ -z $stamped ]] || there "$D/system.handover"; then
      die "the VM's last move didn't finish, and the system in system.prev on its disk may be its own"
    fi
    [[ -n $drop ]] || die "the system that the VM's last move set aside is still there"
  fi
  # The shim puts what's there in its place before a move ends, so this isn't a move's, and may be all
  # the Nix files that the VM has.
  if there "$D/nix.tmp" && { ! folder "$D" nix.tmp || holds "$D/nix.tmp"; }; then
    die "nix.tmp on the VM's disk is in the way of the move"
  fi
}

# discard NAME…: what's at each NAME on the disk gone, out of its place before any of it is deleted, so
# that no stop leaves half of it there. chattr's flags stop both, and are no reason to keep it.
discard() {
  local n held='' moved=''
  for n; do
    there "$D/$n" || continue
    ! pinned "$D/$n" || chattr -i -a "$D/$n" || refuse "$n on the VM's disk $held"
    mv -T "$D/$n" "$W/old.$n" || die "can't delete $n on the VM's disk"
    moved=1
  done
  [[ -n $moved ]] || return 0
  sync
  for n; do remove "$W/old.$n"; done
}
remove() {
  ! rm -rf "$1" 2>/dev/null || return 0
  chattr -R -f -i -a "$1" || true # what still has a flag fails next
  rm -rf "$1" || die "can't delete ${1##*/} on the VM's disk"
}

# generation_path ROOT LINK: in was, the name of the store path that LINK, a file of root's profile in the
# /nix at ROOT, leads to, or nothing when it leads to none there. It goes only through files of root's
# profile, for at most 40 links, as the shim's follow_default does when it decides whether default leads
# anywhere (TestPrepareFollowsAsTheShim).
generation_path() {
  local at=$2 to n
  was=''
  for ((n = 0; n < 40; n++)); do
    has_link "$1" "$at" && [[ -L $1/$at ]] || return 0
    to=$(readlink "$1/$at") || return 0
    case $to in
    /nix/store/*)
      to=${to#/nix/store/}
      [[ ! ${to%%/*} =~ $store_name || ! -d $1/store/${to%%/*} ]] || was=${to%%/*}
      return 0
      ;;
    /nix/*) at=${to#/nix/} ;;
    /*) return 0 ;;
    *) at=${at%/*}/$to ;;
    esac
    [[ $at =~ $root_file ]] || return 0
  done
}

# find_nix: own, whether the VM's own files have a link of root's profile, or its deletion; now, the store
# paths that root's lead to, a word each, and leads, the one that default does; shipped, those of the
# profiles that its layer gave it, which are read in the /nix at shipped_in; and nixbin, where the VM's Nix
# is, or nothing when none runs. A VM of 0.2.1's has its layer's files among its own, so there the layer's
# is the newest generation in each place from before the VM's first boot. No other VM is told by that time,
# as a move writes its ID again. That time is its ID's, or when devvm made it when that's later: on a Mac
# the clock can be months behind as the first boot writes the ID, which would take the layer's files for
# the user's, and devvm made the VM after its layer was built.
own='' now='' leads='' shipped='' shipped_in='' nixbin='' first_boot=''
find_nix() {
  local p f n newest changed gave
  own='' now='' shipped='' nixbin='' shipped_in=$nixlower
  if [[ -z $nixlower && ! -e $root/usr/share/devvm/image-packages ]]; then
    first_boot=$(stat -c %Z "$D/system/upper/var/lib/devvm/vm-id") && [[ $first_boot =~ $num ]] ||
      die "can't read the time of the VM's first boot"
    ((made <= first_boot)) || first_boot=$made
    shipped_in=$D/nix
  fi
  for p in "${root_links[@]}"; do
    gave=''
    if [[ -n $nixlower ]]; then
      ! has_link "$D/nix/upper" "$p" || own=1
      generation_path "$nixlower" "$p"
      gave=$was
    else
      ! has_link "$D/nix" "$p" || own=1
      newest=0
      for f in "$D/nix/$p"-*-link; do
        n=${f#"$D/nix/$p-"} n=${n%-link}
        [[ -n $first_boot && -L $f && $n =~ $num && ${#n} -le 9 ]] || continue
        changed=$(stat -c %Z "$f") || die "can't read the time of $f"
        ((10#$n > newest && changed <= first_boot)) || continue
        newest=$((10#$n))
        generation_path "$D/nix" "$p-$n-link"
        gave=$was
      done
    fi
    [[ -z $gave ]] || shipped+="${shipped:+ }$gave"
    generation_path "$R/nix" "$p"
    [[ $p != "$profiles/default" ]] || leads=$was
    [[ -z $was || " $now " == *" $was "* ]] || now+="${now:+ }$was"
  done
  # A distribution's own Nix is in no profile.
  for f in $now $shipped ''; do
    if [[ -n $f ]]; then f=$R/nix/store/$f; else f=$R/usr; fi
    [[ -x $f/bin/nix-store && -x $f/bin/nix-instantiate ]] || continue
    nixbin=$f/bin
    return 0
  done
}

# vm_nix COMMAND ARG…: the VM's own Nix, with nothing of root's home, and without the daemon that the VM's
# settings may send root to, as it's stopped.
vm_nix() {
  local c=$1
  shift
  env -i "PATH=$PATH" LC_ALL=C "HOME=$W/home" "$nixbin/$c" --store local "$@"
}

# elements ROOT NAME: what's installed in the profile at the store path NAME, in the /nix at ROOT, each
# as a line of its name and its store paths. Nix itself reads the list, which is JSON in a profile of
# nix profile's and Nix in one of nix-env's. A profile that has none was set to one package.
elements() {
  local f=$1/store/$2 line name paths p
  if [[ -f $f/manifest.json ]]; then
    f=$f/manifest.json
  elif [[ -L $f/manifest.nix ]]; then
    f=$(readlink "$f/manifest.nix")
    [[ $f == /nix/store/* ]] || refuse "can't read what's in root's Nix profile"
    f=$1/${f#/nix/}
  elif there "$f/manifest.nix"; then
    f=$f/manifest.nix
  else
    printf '%s /nix/store/%s\n' "${2#*-}" "$2"
    return 0
  fi
  [[ -n $nixbin ]] || refuse "the VM has a Nix profile of root's, and no Nix that can read it"
  # --json, as older ones have no --raw: one string, in which only the newlines between elements need
  # decoding, as anything else escaped is in no store path, and a name that has it isn't used.
  # shellcheck disable=SC2016  # Nix's own ${}
  vm_nix nix-instantiate --option restrict-eval false --eval --strict --json --argstr f "$f" -E '{ f }:
    let
      b = builtins;
      json = b.match ".*[.]json" f != null;
      m = if json then (b.fromJSON (b.unsafeDiscardStringContext (b.readFile f))).elements else import f;
      one = name: paths: b.concatStringsSep " " ([ name ] ++ paths);
      named = n: one n m.${n}.storePaths;
      listed = e: if e ? storePaths then one "-" e.storePaths else one e.name (map (o: e.${o}.outPath) e.outputs);
    in b.concatStringsSep "\n" (if b.isAttrs m then map named (b.attrNames m) else map listed m)' > "$W/elements" ||
    die "Nix can't read what's in root's profile (above)"
  line=$(< "$W/elements")
  [[ $line == \"*\" && ${#line} -ge 2 ]] || die "Nix can't read what's in root's profile"
  line=${line:1:${#line}-2}
  printf '%s\n' "${line//\\n/$'\n'}" > "$W/elements"
  while IFS= read -r line || [[ -n $line ]]; do
    [[ -n $line ]] || continue
    name=${line%% *} paths=${line#* }
    [[ $line == *' '* ]] || refuse "root's Nix profile has an element with no store path"
    set -f
    for p in $paths; do
      [[ $p == /nix/store/* && ${p#/nix/store/} =~ $store_name ]] || refuse "root's Nix profile has an element that isn't a store path"
    done
    set +f
    if ! [[ $name =~ ^[A-Za-z0-9_][A-Za-z0-9+._?=-]*$ ]]; then
      name=${paths%% *}
      name=${name##*/}
      name=${name#*-}
    fi
    printf '%s %s\n' "$name" "$paths"
  done < "$W/elements"
}

# list_installs: nix-root, what root installed in Nix: each element of root's profiles with a store path
# that's in none of the layer's own, once. Their names don't tell, as nix profile gives the layer's other
# ones once root uses it. A link that leads to no profile of root's has none.
list_installs() {
  local n
  : > "$W/nix-root"
  [[ -n $own ]] || return 0
  [[ -n $leads ]] || log "Nix's default profile leads to no profile of root's, so nothing is recorded of what it leads to"
  [[ -n $now ]] || return 0
  : > "$W/shipped"
  : > "$W/now"
  for n in $shipped; do elements "$shipped_in" "$n" >> "$W/shipped"; done
  for n in $now; do elements "$R/nix" "$n" >> "$W/now"; done
  awk -v shipped="$W/shipped" 'BEGIN { while ((getline line < shipped) > 0) { n = split(line, p, " "); for (i = 2; i <= n; i++) has[p[i]] = 1 } }
    { paths = $0; sub(/^[^ ]* /, "", paths); if (seen[paths]++) next
      for (i = 2; i <= NF; i++) if (!($i in has)) { print; next } }' "$W/now" > "$W/nix-root" || die "can't compare root's Nix profile"
}

# own_paths: the store paths that the VM's own files hold, or lead to as Nix's collector follows them,
# one a line: what's in /nix's upper folder, and each root in it, a link to a store path, a link to such
# a link, or a file named as one is.
own_paths() {
  local up=$D/nix/upper d f to
  if folder "$up" store; then
    find -P "$up/store" -mindepth 1 -maxdepth 1 ! -name .links ! -type c -print0 > "$W/list" || die "find failed in the VM's Nix store"
    while IFS= read -r -d '' f; do store_path "/nix/store/${f##*/}"; done < "$W/list"
  fi
  for d in var/nix/gcroots "$profiles"; do
    folder "$up" "$d" || continue
    find -P "$up/$d" \( -type l -o -type f \) -print0 > "$W/list" || die "find failed in the VM's Nix roots"
    while IFS= read -r -d '' f; do
      if [[ ! -L $f ]]; then
        store_path "/nix/store/${f##*/}"
        continue
      fi
      to=$(readlink "$f") || continue
      if [[ $to != /nix/store/* ]]; then
        if [[ $to != /* ]]; then
          f=/nix${f#"$up"}
          to=${f%/*}/$to
        fi
        [[ -L $R$to ]] || continue
        to=$(readlink "$R$to") || continue
      fi
      store_path "$to"
    done < "$W/list"
  done
}
# store_path PATH: PATH's store path, when it's one or below one.
store_path() {
  local p=${1#/nix/store/}
  p=${p%%/*}
  [[ $1 != /nix/store/* || ! $p =~ $store_name ]] || printf '%s\n' "/nix/store/$p"
}

# list_kept: copy, each file of the old layers that has to be among the VM's own, since the VM keeps a
# store path that needs it and the layer may be gone. Those paths are the whole closure, by Nix's own
# references, of own_paths, which the VM's default profile is in. nix-store --verify fails on a path
# that one it keeps refers to and that's gone, and Nix's daemon then never starts. Without a Nix to say
# what refers to what, it's every path that the VM shows.
list_kept() {
  local up=$D/nix/upper p f
  : > "$W/copy"
  [[ -n $nixlower ]] || return 0
  if [[ -n $nixbin ]]; then
    own_paths > "$W/own"
    vm_nix nix-store --dump-db > "$W/dump" || die "nix-store can't read Nix's database (above)"
    awk -v own="$W/own" '
      function bad() { print "devvm-prepare: the dump of the Nix database is wrong at line " NR > "/dev/stderr"; failed = 1; exit 1 }
      BEGIN { while ((getline p < own) > 0) todo[++n] = p }
      refs > 0 { if ($0 !~ /^\/nix\/store\/[^\/]+$/) bad(); ref[path, ++count[path]] = $0; refs--; next }
      field == 0 { if ($0 !~ /^\/nix\/store\/[^\/]+$/) bad(); path = $0; valid[path] = 1 }
      field == 4 { if ($0 !~ /^[0-9]+$/) bad(); refs = $0 + 0; field = 0; next }
      { field++ }
      END {
        if (failed) exit 1
        if (field || refs) bad()
        while (n) {
          p = todo[n--]
          if (!(p in valid) || p in seen) continue
          seen[p] = 1
          print p
          for (i = 1; i <= count[p]; i++) todo[++n] = ref[p, i]
        }
      }' "$W/dump" > "$W/kept" || die "can't tell which store paths the VM needs"
  else
    log "no Nix runs in the VM, so it keeps every store path that it shows"
    find -P "$R/nix/store" -mindepth 1 -maxdepth 1 ! -name .links > "$W/kept" || die "find failed in /nix/store"
  fi
  while IFS= read -r p; do
    p=store/${p##*/}
    if ! there "$nixlower/$p" || ! there "$R/nix/$p"; then continue; fi
    find -P "$R/nix/$p" -print0 > "$W/list" || die "find failed in /nix/$p"
    while IFS= read -r -d '' f; do
      there "$up/${f#"$R/nix/"}" || printf '%s\0' "$f"
    done < "$W/list"
  done < "$W/kept" > "$W/copy"
}

# settle_nix: the VM's Nix files with all that they need, and what root installed. A build that ends while
# they're copied can need more of the old layers, so the daemon and what it builds are stopped until the
# VM's next boot, and as root's own commands need no daemon, it looks again until nothing is missing.
settle_nix() {
  if [[ -n $nixlower ]]; then
    hold nix || refuse "can't stop Nix's daemon"
    for _ in 1 2 3 4 5 6 7 8 9 10; do
      ! no_daemon nix-daemon || break
      pkill -u 0 -x nix-daemon || true
      sleep 1
    done
    no_daemon nix-daemon || refuse "Nix's daemon doesn't stop"
    for _ in 1 2 3 4 5; do
      find_nix
      list_kept
      [[ -s $W/copy ]] || break
      copy_up
    done
    [[ ! -s $W/copy ]] || die "the VM's Nix store changes as it's read"
  fi
  find_nix
  list_installs
}

# copy_up: those files among the VM's own. Changing an owner to what it is makes overlayfs copy a file
# up, with its time, its mode and its owner as they were.
copy_up() {
  local f
  log "keeping the Nix store paths that the VM needs of its old layers"
  xargs -0 chown -h : < "$W/copy" || die "can't keep the Nix store paths that the VM needs"
  while IFS= read -r -d '' f; do
    there "$D/nix/upper/${f#"$R/nix/"}" || die "${f#"$R"} wasn't kept on the VM's disk"
  done < "$W/copy"
}

# wants_seed: whether the new layers' Docker data may take the place of the VM's, which holds nothing of
# the user's. Docker's networks are in a database that it never makes smaller, whose records are JSON,
# so one that was deleted may still count, and a database that doesn't name Docker's own can't be read.
wants_seed() {
  local db=$D/docker/network/files/local-kv.db names
  ((seed > 0)) || return 1
  ! in_use || return 1
  there "$D/docker/network" || return 0
  folder "$D" docker/network/files && ! holds "$D/docker/network/files" local-kv.db || return 1
  there "$db" || return 0
  [[ -f $db && ! -L $db ]] || return 1
  names=$(grep -a -o '"name":"[^"]*"' "$db") || return 1
  [[ $'\n'$names$'\n' == *$'\n"name":"host"\n'* ]] || return 1
  ! grep -qvxE '"name":"(bridge|host|none)"' <<< "$names"
}

# still_docker: wants empty again unless Docker, stopped until the VM's next boot, still holds nothing. The
# shim looks again at that boot, but it can't see a network, and the VM runs on until devvm stops it, so
# nothing may make one after the last look here. A daemon that won't stop, or that isn't systemd's, leaves
# the VM the Docker data it has.
still_docker() {
  [[ -n $wants ]] || return 0
  if hold docker && no_daemon dockerd && no_daemon containerd && wants_seed; then
    log "Docker holds nothing, so it's stopped until the VM's next boot, which gives it the new layers' data"
    return 0
  fi
  wants=''
  give_back docker
}
# no_daemon NAME: whether root runs no process of that name. A user's own, such as rootless Docker's, keeps
# its data in their home.
no_daemon() {
  local rc=0
  pgrep -u 0 -x "$1" > /dev/null || rc=$?
  [[ $rc == 1 ]]
}

# hold docker, or hold nix: the units of that daemon stopped, and kept from starting until the next boot or
# give_back, by a setting in /run, which applies wherever a unit's own file is, where a mask there gives way
# to a file in /etc. The list in /run of what ran, with the units that systemd stops with them, as they
# require one or say so, is whole before anything changes, so whatever stops this run, the next one gives
# them back. A unit that the VM doesn't have fails the stop, which says nothing of the others. Its caller
# reads whether it failed, so set -e doesn't end it, and each step says so itself.
units=$R/run/systemd/system
units_of() {
  case $1 in
  docker) daemon=(docker.socket docker.service containerd.service) ;;
  nix) daemon=(nix-daemon.socket nix-daemon.service) ;;
  esac
}
hold() {
  local u d i daemon=() stops=() ran='' list=$R/run/devvm-prepare.$1
  units_of "$1"
  stops=("${daemon[@]}")
  # The loop goes on to what it adds.
  for ((i = 0; i < ${#stops[@]}; i++)); do
    d=$(systemctl show -p RequiredBy -p RequisiteOf -p BoundBy -p ConsistsOf -p PropagatesStopTo --value -- "${stops[i]}") || return 1
    for d in $d; do
      [[ " ${stops[*]} " == *" $d "* ]] || stops+=("$d")
    done
  done
  for u in "${stops[@]}"; do
    case $(systemctl is-active -- "$u") in
    active | activating | reloading | refreshing) ran+=$u$'\n' ;;
    inactive | deactivating | failed | maintenance) ;;
    *) return 1 ;; # systemd doesn't answer
    esac
  done
  printf '%s' "$ran" > "$list.new" && mv -T "$list.new" "$list" || return 1
  for u in "${daemon[@]}"; do
    mkdir -p "$units/$u.d" &&
      printf '[Unit]\nAssertPathExists=/run/devvm-prepare/moving-to-a-new-stack\n' > "$units/$u.d/devvm-prepare.conf" || return 1
  done
  systemctl daemon-reload >&2 || return 1
  systemctl stop "${daemon[@]}" >&2 || true
  for u in "${daemon[@]}"; do
    case $(systemctl is-active -- "$u") in inactive | failed) ;; *) return 1 ;; esac
  done
}
# give_back docker, give_back nix, or give_back docker nix for both: what ran before hold runs again. Both
# may start before any unit does, as one can require both daemons, and the daemons' own units go first, as
# a socket can't start once another unit has brought up its service.
give_back() {
  local k u list daemon=() ran=() rest=() lists=()
  for k; do
    list=$R/run/devvm-prepare.$k
    [[ -f $list ]] || continue
    lists+=("$list")
    units_of "$k"
    for u in "${daemon[@]}"; do rm -f "$units/$u.d/devvm-prepare.conf"; done
    while IFS= read -r u; do
      if [[ " ${daemon[*]} " == *" $u "* ]]; then ran+=("$u"); else rest+=("$u"); fi
    done < "$list"
  done
  [[ ${#lists[@]} -gt 0 ]] || return 0
  ran+=(${rest[@]+"${rest[@]}"})
  systemctl daemon-reload >&2 || true
  [[ ${#ran[@]} == 0 ]] || systemctl start "${ran[@]}" >&2 || log "can't start ${ran[*]} again, which the VM's next boot does"
  rm -f "${lists[@]}"
}

# size PATH…: what they take on the disk, in KiB. A file that goes as it's read doesn't matter.
size() {
  local p n all=0
  for p; do
    there "$p" || continue
    n=$(du -s -k "$p" 2>/dev/null) || true
    n=${n%%[!0-9]*}
    [[ -n $n ]] || die "can't read the size of ${p##*/} on the VM's disk"
    all=$((all + n))
  done
  printf '%s' "$all"
}
# count PATH: how many files and folders are in it.
count() { { find -P "$1" -print0 2>/dev/null || true; } | tr -dc '\0' | wc -c | tr -dc 0-9; }

# check_room: that the disk has room for the move before anything changes: for as much as the old system
# layer holds, as the new one gets the user's files again, for the store paths that are copied up, for
# the Docker data that's asked for and for 256 MiB more. What this run deletes counts as free.
check_room() {
  local need=0 free files left
  if [[ -s $W/copy ]]; then
    need=$(xargs -0 stat -c %s < "$W/copy" | awk '{ n += int(($1 + 4095) / 4096) * 4 + 1 } END { printf "%.0f", n }') ||
      die "can't read the sizes of the Nix store paths to keep"
  fi
  need=$((need + $(size "$D/system/upper") + 262144))
  [[ -z $wants ]] || need=$((need + seed / 1024 + 1))
  free=$(df -P -k "$D" | { read -r _ && read -r _ _ _ a _ && echo "$a"; }) && [[ $free =~ $num ]] || die "can't read the room on the VM's disk"
  free=$((free + $(size "$D"/system.prev "$D"/docker.old "$D"/containerd.old)))
  echo "devvm-prepare room $((need * 1024)) $((free * 1024))"
  ((need <= free)) || no_room "the VM's disk has $((free / 1024)) MiB free, and the move needs $((need / 1024)) MiB"
  # The records are some 3000 files.
  files=$(($(count "$D/system/upper") + $(tr -dc '\0' < "$W/copy" | wc -c) + 8192))
  left=$(df -P -i "$D" | { read -r _ && read -r _ n _ a _ && [[ $n =~ $num ]] && ((n > 0)) && echo "$a"; }) || left=''
  [[ ! $left =~ $num ]] || ((files <= left)) || no_room "the VM's disk has room for $left more files, and the move needs $files"
}
short=''
no_room() {
  short=1
  log "$*"
  exit "$no_room"
}

# records ROOT LOWERS TO [KEY META]…: what the old stack was, into the folder TO: the root at ROOT, the
# stack without the VM's changes at LOWERS, and each layer's key and meta folder. It reads nothing of the
# VM's own, so the same stack gives the same records wherever it's mounted.
records() {
  local r=$1 l=$2 to=$3 f
  shift 3
  [[ -f $l/var/lib/dpkg/status && ! -L $l/var/lib/dpkg/status ]] || refuse "the old stack has no list of its packages"
  cp -a "$l/var/lib/dpkg" "$to/dpkg"
  [[ ! -d $l/var/lib/ucf ]] || cp -a "$l/var/lib/ucf" "$to/ucf"
  [[ ! -f $l/var/lib/apt/extended_states ]] || cp -a "$l/var/lib/apt/extended_states" "$to/extended_states"
  if [[ -f $l/usr/share/devvm/image-packages ]]; then
    cp -a "$l/usr/share/devvm/image-packages" "$to/image-packages"
  else
    # shellcheck disable=SC2016  # dpkg-query's own fields, as apt.sh's image_packages has them
    dpkg-query --admindir="$to/dpkg" -W -f '${Package} ${Architecture} ${Version} ${db:Status-Status}\n' | sort > "$to/image-packages"
  fi
  [[ -s $to/image-packages ]] || die "the old stack's package manager lists no packages"
  (cd "$l/etc" && find -P . -mindepth 1 -printf '%y %m %U:%G %p\0%l\0') > "$to/etc-list" || die "find failed in the old stack's /etc"
  (cd "$l/etc" && find -P . -type f -print0 | sort -z | xargs -0 sha256sum -z --) > "$to/etc-sums" || die "can't read the old stack's /etc"
  mkdir "$to/owned"
  unpackaged "$r" > "$to/owned/$base"
  while [[ $# -gt 0 ]]; do
    f=$2/owned
    [[ -f $f && ! -L $f ]] || refuse "the layer $1 doesn't say which files are its own"
    cp "$f" "$to/owned/$1"
    shift 2
  done
}

# unpackaged ROOT: every path of the root at ROOT that no package has, as a layer's meta/owned has the
# layer's (slim/build.sh, pack_owned): as /PATH, NUL-ended and sorted. dpkg's lists name some files by
# the links of a merged /usr, which a package has too, and a diverted file has another name.
unpackaged() {
  local info=$1/var/lib/dpkg p
  {
    find -P "$info/info" -maxdepth 1 -name '*.list' -type f -exec cat {} +
    [[ ! -f $info/diversions ]] || awk 'NR % 3 == 2' "$info/diversions"
  } | sed -E 's,^,.,; p; s,^\./(bin|sbin|lib[0-9a-z]*)(/|$),./usr/\1\2,' | tr '\n' '\0' | sort -zu > "$W/dpkg"
  (cd "$1" && find -P . -mindepth 1 -print0) | sort -z | comm -z -23 - "$W/dpkg" > "$W/owned" || die "can't list the old root's own files"
  while IFS= read -r -d '' p; do printf '%s\0' "${p#.}"; done < "$W/owned"
}

# identity TO: what makes the VM the one it is, so its next system is the same VM to ssh, to Lima and to
# itself: its ID, its ssh host keys, each a file of its own even where the VM has a link, and its
# machine ID. devvm-init makes a kind of key that the VM has none of.
identity() {
  local f mode
  mkdir -p "$1/var/lib/devvm" "$1/etc/ssh"
  printf '%s\n' "$id" > "$1/var/lib/devvm/vm-id"
  for f in "$R"/etc/ssh/ssh_host_*; do
    [[ -f $f ]] || continue
    mode=600
    [[ $f != *.pub ]] || mode=644
    (umask 077 && head -c 65536 "$f" > "$1/etc/ssh/${f##*/}") || die "can't copy the VM's ssh host keys"
    chmod "$mode" "$1/etc/ssh/${f##*/}"
  done
  read_keys "$R/etc/machine-id"
  [[ $was =~ $vm_id ]] || return 0
  printf '%s\n' "$was" > "$1/etc/machine-id"
  chmod 444 "$1/etc/machine-id"
}

# write_next: system.next, whole before it has its name.
write_next() {
  local n=$D/system.next.tmp move n_layer args=()
  move=$n/upper/var/lib/devvm/move
  mkdir -p "$n/upper"
  identity "$n/upper"
  mkdir "$move"
  for n_layer in ${keys[@]+"${!keys[@]}"}; do args+=("${keys[n_layer]}" "$T/layer$n_layer/meta"); done
  records "$root" "$lowers" "$move" ${args[@]+"${args[@]}"}
  printf '%s\n' "$stack" > "$move/stack"
  [[ -z $first_boot ]] || printf '%s\n' "$first_boot" > "$move/first-boot"
  [[ ! -s $W/nix-root ]] || cp "$W/nix-root" "$move/nix-root"
  [[ -z $wants ]] || : > "$move/seed"
  printf '%s\n' "$to" > "$n/stack"
  sync
  named=1
  mv -T "$n" "$D/system.next"
  sync
}

# ended: as the script ends, nothing half made is left to take the disk's room, the units that it held are
# given back unless the VM is ready, and a disk that filled up is what went wrong, whatever failed on it,
# but for a refusal. A script that a signal stops ends with the status of the last command, so only ready
# tells. named says that system.next may be this run's. While a system.next is there, or may be, the units
# stay held, as it says what the VM was without them.
#
# A signal ends bash and not the command that it ran, so write_next's last rename may still come. It and
# the first one here want the same folder, so one of them gets it whole, and none is deleted by that name.
ready='' named=''
ended() {
  local rc=$?
  trap - EXIT
  trap '' HUP INT TERM PIPE
  set +e
  [[ -n $ready || -n $short ]] || rc=1
  if mountpoint -q "$D"; then
    if [[ $rc == 1 && -z $refused ]] && full; then
      log "the VM's disk is $how"
      rc=$no_room
    fi
    [[ ! -d $W ]] || ! there "$D/system.next.tmp" || mv -T "$D/system.next.tmp" "$W/old.system.next.tmp"
    if [[ -z $ready && -n $named ]] && there "$D/system.next"; then
      mv -T "$D/system.next" "$W/old.system.next"
      sync
    fi
    rm -rf "$W"
    [[ -n $ready ]] || there "$D/system.next" || give_back docker nix
  fi
  exit "$rc"
}

main() {
  local uuid
  arguments "$@"
  [[ $(readlink "$R/proc/self/ns/mnt") != "$(readlink "$R/proc/1/ns/mnt")" ]] || die "it runs in the VM's own mounts, not in some of its own"
  booted_on
  (umask 077 && mkdir -p "$T")
  # A run whose connection broke may still be at work.
  exec 9>> "$R/run/devvm-prepare.lock"
  flock -w 60 9 || die "another run is still preparing this VM"
  trap ended EXIT
  mount_disk
  mount_stack
  check_system
  remove "$D/system.next.tmp"
  remove "$W"
  refused=''
  mkdir "$W" "$W/home"
  # What an earlier run prepared says what the VM was then, so it goes even if this one can't go on. The
  # mark goes first: without a system.next, a boot on the stack that it names would be refused.
  discard system.handover
  discard system.next
  # And what that run held, if it was killed, or if devvm didn't stop the VM.
  give_back docker nix
  uuid=$(blkid -p -s UUID -o value "$disk") && [[ $uuid =~ ^[0-9a-f-]{36}$ ]] || die "can't read the UUID of the VM's disk"
  echo "devvm-prepare uuid $uuid"
  find_nix
  list_installs
  list_kept
  wants=''
  ! wants_seed || wants=1
  check_room
  # From here on the VM changes. The room that this frees was counted, and the copies need it.
  discard system.prev docker.old containerd.old nix.tmp seed.copied docker.seed.tmp containerd.seed.tmp
  still_docker
  settle_nix
  if [[ -z $stamped ]]; then
    rm -rf "$D/system/stack.new"
    printf '%s\n' "$stack" > "$D/system/stack.new"
    sync "$D/system/stack.new"
    mv "$D/system/stack.new" "$D/system/stack"
  fi
  write_next
  # Said first, as a connection that broke fails this, and the VM isn't ready then. From here a signal can't
  # end the script, which would make that line wrong.
  trap '' HUP INT TERM PIPE
  echo "devvm-prepare ready"
  ready=1
}

# The only command, and the last line: bash runs what it has read of standard input, also when the
# connection breaks in the middle of a line.
main "$@"

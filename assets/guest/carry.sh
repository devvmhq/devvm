#!/bin/bash
# carry.sh, as root in a slim VM that has moved to another stack: it brings what the user had in the old
# system layer, which the shim set aside at /var/lib/devvm/previous, to the new one, by the records that
# prepare.sh made of the old stack. design.md's "Carrying a VM's own files" says what goes where. devvm
# sends it on standard input:
#
#   bash -s -- user=NAME
#
#   user  the VM's own user, the one that devvm logs in as
#
# Every path in previous gets one of four kinds, in /var/lib/devvm/move/kinds: place, it's in the new
# system now; aside, it couldn't be and is below /var/lib/devvm/carried; dpkg, it's a file of a package or
# of a stack, as they had it, or the mark of a deleted one; and again, the system makes it again. What
# can't be settled is put aside, and move/report names it. No file is ever left out for its time alone.
#
# It first plans all of it and changes nothing. Then it copies what it brings to folders of its own, and
# renames each file from there to its place, so a run that stops anywhere leaves no half of a file, and
# the next one goes on from there without touching what's in its place already. Standard output is for
# devvm: "devvm-carry KIND PATHS BYTES" for each kind, "devvm-carry named LINES" of the report, and last
# "devvm-carry done". The carry is whole only when that line is there and it exits 0, as a script that
# arrives cut short can exit 0 too, having changed nothing. A run after a whole one says the same again
# and does nothing. It exits 79 when the VM's disk hasn't the room, and 1 for anything else that's wrong.
#
# DEVVM_SLIM_TEST is the tests' harness: its root/ stands for / and its bin/ is the whole PATH.
set -euo pipefail
if [[ -n ${DEVVM_SLIM_TEST-} ]]; then
  PATH=$DEVVM_SLIM_TEST/bin
  R=$(cd -P "$DEVVM_SLIM_TEST/root" && env pwd -P)
else
  R='' PATH=/usr/sbin:/usr/bin
fi
export PATH LC_ALL=C
umask 022
no_room=79
P=$R/var/lib/devvm/previous # the old system layer, read-only
M=$R/var/lib/devvm/move     # prepare's records of the old stack, and what this script leaves
L=$R/run/devvm/lowers       # the new stack without the VM's changes
C=$R/var/lib/devvm/carried  # what outlives every system layer
S=$M/carry                  # this script's own work, which goes at its end
W=$S/tmp                    # its lists, made again by each run
G=$S/in                     # what goes in place, before it's there
A=$C/.devvm-carry           # what goes aside, before it's there
num='^[0-9]+$'
at='' laid=- # where the shell stands, and of carried

log() { echo "devvm-carry: $*" >&2; }
die() {
  log "$*"
  exit 1
}
there() { [[ -e $1 || -L $1 ]]; }
folder() { [[ -d $1 && ! -L $1 ]]; }
regular() { [[ -f $1 && ! -L $1 ]]; }
has() { command -v "$1" > /dev/null; }

# A name can hold any byte but NUL, so lists of them end in NUL. awk can't read those, so for it each is a
# line, with %, a tab and a newline written as %25, %09 and %0A.
lines() { sed -z 's/%/%25/g; s/\t/%09/g; s/\n/%0A/g' | tr '\0' '\n'; }
names() { tr '\n' '\0' | sed -z 's/%09/\t/g; s/%0A/\n/g; s/%25/%/g'; }

# note STEP LINE: a line of the report. Each step keeps its own, and starts them again when it runs again.
note() { printf '%s\n' "$2" >> "$S/named.$1"; }

user=''
arguments() {
  local a
  for a; do
    case $a in
    user=*) user=${a#*=} ;;
    *) die "not an argument: $a" ;;
    esac
  done
  [[ $user =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || die "no user= name"
}

# check: that this is a VM that moved, with all that the plan is made from, and tools that lose nothing.
# BusyBox's tar would drop every attribute and exit 0.
first_boot=''
check() {
  local k n=0
  [[ $(id -u) == 0 ]] || die "it doesn't run as root"
  folder "$P" || die "the VM has no previous system"
  folder "$L" || die "the new stack isn't at /run/devvm/lowers"
  folder "$C" || die "the VM has no folder for what's carried aside"
  for k in stack image-packages etc-list etc-sums dpkg/status; do
    regular "$M/$k" || die "there's no record of the old stack's $k"
  done
  for k in $(< "$M/stack"); do
    regular "$M/owned/$k" || die "there's no record of the files of $k"
    n=$((n + 1))
  done
  ((n > 0)) || die "there's no record of the old stack"
  if there "$M/first-boot"; then
    { regular "$M/first-boot" && first_boot=$(< "$M/first-boot") && [[ $first_boot =~ $num ]]; } || die "the time of the VM's first boot can't be read"
  fi
  k=$(tar --version) || k=''
  [[ $k == *'GNU tar'* ]] || die "$(command -v tar || echo tar) isn't GNU tar, which alone keeps every attribute"
  awk -F: -v u="$user" '$1 == u { found = 1 } END { exit !found }' "$R/etc/passwd" || die "the VM has no user $user"
}

# --- The plan ---

# list TREE [FIND'S EXPRESSION…]: each path below TREE, a folder before what's in it, as two of awk's
# lines: "TYPE MODE UID GID SIZE BLOCKS CHANGED DEVICE PATH", and a link's target or nothing.
list() {
  local top=$1
  shift
  (cd "$top" && find -P . -mindepth 1 "$@" -printf '%y %m %U %G %s %b %C@ %D %p\0%l\0') | lines
}

# marks TREE LIST: the paths of awk's LIST that have attributes that count, each as a line with its name
# and one with its attributes and their values, a tab between two: a file's capabilities, its ACLs, the
# user's own ones, and what overlayfs noted of the VM's own overlay. getfattr doesn't write every name as
# it is, so the few with an odd one are asked in batches, each halved until it's down to a path alone.
counts='^(security\.capability|system\.posix_acl_(access|default)|user\..*|trusted\.overlay\.(opaque|redirect|protattr|overlay\..*))$'
marks() {
  local p batch=()
  # shellcheck disable=SC2016  # awk's own $
  local plain='/^[A-Za-z0-9 .\/_+:@,~-]*$/ { if (!odd) print; next } odd'
  awk "$plain" "$2" | names > "$W/list"
  [[ ! -s $W/list ]] || (cd "$1" && xargs -0 getfattr -h -d -e hex -m "$counts" -- < "$W/list") |
    awk 'sub(/^# file: (\.\/)?/, "") { print "./" $0; next } $0 == "" { if (all != "") print all; all = ""; next } { all = all $0 "\t" } END { if (all != "") print all }'
  awk -v odd=1 "$plain" "$2" | names > "$W/list"
  while IFS= read -r -d '' p; do
    batch+=("$p")
    [[ ${#batch[@]} == 16 ]] || continue
    marked "$1" "${batch[@]}"
    batch=()
  done < "$W/list"
  [[ ${#batch[@]} == 0 ]] || marked "$1" "${batch[@]}"
}
marked() {
  local top=$1 found half
  shift
  found=$(cd "$top" && getfattr -h -d -e hex -m "$counts" -- "$@") || die "getfattr failed (above)"
  [[ -n $found ]] || return 0
  if (($# == 1)); then
    printf '%s\0' "$1" | lines
    sed '1d' <<< "$found" | tr '\n' '\t'
    echo
    return 0
  fi
  half=$(($# / 2))
  marked "$top" "${@:1:half}"
  marked "$top" "${@:half+1}"
}

# hashes TREE LIST COMMAND: "HASH PATH" with a tab between, for each path of awk's LIST. Ubuntu's own
# sha256sum and md5sum change a name that isn't UTF-8, so an answer is matched by its place.
hashes() {
  names < "$2" > "$W/list"
  [[ -s $W/list ]] || return 0
  (cd "$1" && xargs -0 "$3" -z -- < "$W/list") | lines | sed 's/ .*//' > "$W/hashes"
  paste "$W/hashes" "$2" | awk -F '\t' 'NF != 2 || $1 !~ /^[0-9a-f]+$/ { exit 1 } { print }' || die "$3 gave no answer for a file"
}

# machine FILE HOSTNAME [ours]: FILE, one that both the user and the machine write, without the lines
# that Lima's boot, devvm-init and devvm's launches put there, or those lines alone.
machine() {
  awk -v host="$2" -v ours="${3-}" '
    function put(line, mine) { if (mine ? ours : !ours) print line }
    function flush(mine, i) { for (i = 1; i <= held; i++) put(hold[i], mine); held = 0; end = "" }
    end != "" { hold[++held] = $0; if ($0 == end) flush(1); next }
    $0 == "#LIMA-START" { end = "#LIMA-END" }
    $0 == "# devvm-init begin" { end = "# devvm-init end" }
    $0 == "# devvm links begin" { end = "# devvm links end" }
    end != "" { hold[++held] = $0; next }
    { put($0, $0 ~ /^[0-9.]+\thost\.lima\.internal$/ || $0 == "!include devvm-cache.conf" || (host != "" && $0 == "127.0.1.1 " host)) }
    END { flush(0) }' "$1"
}
hostname_of() { if regular "$1/etc/hostname"; then head -n 1 "$1/etc/hostname"; fi; }
mixed=(etc/hosts etc/environment etc/fstab etc/nix/nix.conf)
login=root/.docker/config.json
bundle=etc/ssl/certs/ca-certificates.crt

# settle_mixed: "PATH same" or "PATH edited" for each of those files, and the user's part in S/mixed.
settle_mixed() {
  local f sum old
  mkdir -p "$S/mixed"
  for f in "${mixed[@]}"; do
    regular "$P/$f" || continue
    machine "$P/$f" "$(hostname_of "$P")" > "$S/mixed/${f##*/}"
    sum=$(sha256sum < "$S/mixed/${f##*/}")
    old=$(awk -v p="./${f#etc/}" 'substr($0, 67) == p { print substr($0, 1, 64) }' "$W/etc-sums")
    if [[ ${sum%% *} == "$old" ]] || [[ -z $old && ! -s $S/mixed/${f##*/} ]]; then
      echo "./$f same"
    else
      echo "./$f edited"
    fi
  done
  # devvm puts the proxy in root's Docker settings, where a login can be too.
  if regular "$P/$login"; then
    if jq -e '. == {} or keys == ["proxies"]' "$P/$login" > /dev/null 2>&1; then echo "./$login same"; else echo "./$login edited"; fi
  fi
  # update-ca-certificates makes the bundle again from the certificates in its folders, so one that was
  # only added to the bundle by hand is the user's.
  if regular "$P/$bundle"; then
    : > "$W/known"
    for old in "$L/$bundle" "$R/$bundle"; do ! regular "$old" || cat "$old" >> "$W/known"; done
    for old in "$P/usr/share/ca-certificates" "$P/usr/local/share/ca-certificates" "$L/usr/share/ca-certificates"; do
      ! folder "$old" || find -P "$old" -name '*.crt' -type f -exec cat {} + >> "$W/known"
    done
    if awk '/^-----BEGIN /{ on = 1; c = ""; next } /^-----END /{ on = 0; if (which == 1) known[c] = 1; else if (!(c in known)) more = 1; next }
      on { gsub(/[ \r]/, ""); c = c $0 } END { exit !more }' which=1 "$W/known" which=2 "$P/$bundle"; then
      echo "./$bundle edited"
    else
      echo "./$bundle same"
    fi
  fi
}

# packages: of the old system, as the user left it, what dpkg knows. dpkg keeps its records in files that
# previous has when it changed them, and the old stack's are in move/dpkg. Three files:
#   files        "PATH KEY MD5 CONF", a tab between two: each path of a package. MD5 is what the package
#                had there, or -, and CONF is conf for a file of settings
#   states       "KEY NAME VERSION BACK": each package. BACK is yes when dpkg can give it back as it was,
#                since the new stack has that version, or the user never changed the old stack's
#   stack-files  the paths of the old stack's own packages
# KEY is the package's name in dpkg's own files, which has the architecture for some.
packages() {
  local d=$P/var/lib/dpkg o=$M/dpkg f n lists=() sums=() status=$M/dpkg/status diverted=$M/dpkg/diversions new=$L/var/lib/dpkg/status image=$P/usr/share/devvm/image-packages
  ! regular "$d/status" || status=$d/status
  ! regular "$d/diversions" || diverted=$d/diversions
  regular "$diverted" || diverted=/dev/null
  # 0.2.1 had no layers apart, so a VM of its has them in previous, with their own list.
  regular "$image" || image=$M/image-packages
  regular "$new" || die "the new stack has no list of its packages"
  for f in "$d"/info/*.list "$o"/info/*.list; do
    n=${f##*/}
    regular "$f" || continue
    [[ $f != "$o"/* ]] || ! there "$d/info/$n" || continue # changed, or gone with its package
    lists+=("$f")
    f=${f%.list}.md5sums
    ! regular "$f" || sums+=("$f")
  done
  # shellcheck disable=SC2016  # awk's own $
  local whole='function whole(p) { sub(/\/+$/, "", p); if (p ~ /^\/(bin|sbin|lib[0-9a-z]*)(\/|$)/) p = "/usr" p; gsub(/%/, "%25", p); gsub(/\t/, "%09", p); return "." p }'
  : > "$W/states"
  : > "$W/removed"
  awk -v states="$W/states" -v removed="$W/removed" "$whole"'
    function field(line) { sub(/^[^:]*: */, "", line); return line "" }
    function entry() {
      if (name != "") {
        if (state != "installed" && state != "config-files") version = ""
        v[what, name ":" arch] = version; st[what, name ":" arch] = state
        if (!((what, name) in v) || state == "installed") { v[what, name] = version; st[what, name] = state }
        if (what == "old") iold[name]
      }
      name = arch = version = state = ""; conf = 0
    }
    function known(k, w) { return (w, k) in v && v[w, k] != "" && v[w, k] == v["was", k] && st[w, k] == "installed" }
    function start(  k) { k = FILENAME; sub(/.*\//, "", k); sub(/\.(list|md5sums)$/, "", k); key = k; pkg = k; sub(/:.*/, "", pkg) }
    function at(p) { return (p in by) && by[p] != pkg ? to[p] : p }
    what != "" {
      if ($0 == "") { entry(); next }
      if (/^Package: /) name = field($0)
      else if (/^Architecture: /) arch = field($0)
      else if (/^Version: /) version = field($0)
      else if (/^Status: /) state = $NF
      if (/^Conffiles:/) { conf = 1; next }
      if (!/^ /) conf = 0
      if (conf && what == "was" && match($0, / [0-9a-f]+( obsolete| remove-on-upgrade)*$/)) { line = substr($0, 2, RSTART - 2); split(substr($0, RSTART + 1), a, " "); md5c[whole(line)] = a[1] }
      next
    }
    kind == "image" { if ($4 == "installed") { v["old", $1 ":" $2] = v["old", $1] = $3 ""; st["old", $1 ":" $2] = st["old", $1] = $4; iold[$1] } next }
    kind == "diverted" { d[FNR % 3] = $0; if (FNR % 3 == 0) { to[whole(d[1])] = whole(d[2]); by[whole(d[1])] = d[0] } next }
    FNR == 1 { start() }
    kind == "sums" { md5[at(whole("/" substr($0, 35))), key] = substr($0, 1, 32); next }
    FNR == 1 { print key, pkg, (("was", key) in v && v["was", key] != "" ? v["was", key] : "-"), (known(key, "old") || known(key, "new") ? "yes" : "no") > states }
    $0 != "/." { p = at(whole($0)); print p "\t" key "\t" ((p in md5c) ? md5c[p] "\tconf" : ((p, key) in md5 ? md5[p, key] : "-") "\t-") }
    END { for (n in iold) if (st["old", n] == "installed" && st["was", n] != "installed" && st["new", n] == "installed") print n > removed }
    ' what=was "$status" what=old "$o/status" what=new "$new" what=x /dev/null what='' kind=image "$image" \
    kind=diverted "$diverted" kind=sums ${sums[@]+"${sums[@]}"} kind=lists ${lists[@]+"${lists[@]}"} > "$W/files" ||
    die "can't read the old system's packages"
  find -P "$o/info" -maxdepth 1 -name '*.list' -type f -exec cat {} + | awk "$whole"' $0 != "/." { print whole($0) }' > "$W/stack-files"
}

# each_group FUNCTION: calls FUNCTION for each group of alternatives that the old system had, with its file.
each_group() {
  local f n d=$P/var/lib/dpkg/alternatives o=$M/dpkg/alternatives
  for f in "$d"/* "$o"/*; do
    n=${f##*/}
    regular "$f" || continue
    [[ $f != "$o"/* ]] || ! there "$d/$n" || continue
    "$1" "$n" "$f"
  done
}
# A group's file is its state, its link, "NAME LINK" on two lines for each of its slaves, an empty line,
# and for each choice its path, its priority and a path for each slave.
links_of() {
  awk -v n="$1" 'BEGIN { name[0] = n }
    NR == 1 { next }
    !body && NR == 2 { print "." $0 "\t/etc/alternatives/" n; next }
    !body && $0 == "" { body = 1; next }
    !body { if (NR % 2) name[++s] = $0; else print "." $0 "\t/etc/alternatives/" name[s]; next }
    $0 == "" && i == 0 { exit }
    { of = (i > 1) ? i - 1 : 0; if (i != 1 && $0 != "") print "./etc/alternatives/" name[of] "\t" $0; i = (i == s + 1) ? 0 : i + 1 }' "$2"
}

# tmp_emptied: whether the old system emptied /tmp at every boot. Every root of devvm's mounts one of
# memory there, unless the user masked, replaced, changed or deleted the unit that does, or its link, in
# any folder that systemd reads. A deleted one is there too, as overlayfs's mark.
tmp_emptied() {
  local d
  for d in etc usr/local/lib usr/lib; do
    d=$P/$d/systemd/system
    ! there "$d/tmp.mount" && ! there "$d/tmp.mount.d" && ! there "$d/local-fs.target.wants/tmp.mount" || return 1
  done
}

# plan: S/decided, every path of previous with its kind and what becomes of it, and S/named.plan, what
# the report says of them. It changes nothing but this script's own folder.
plan() {
  local f emptied='' passwd=$P/etc/passwd group=$P/etc/group
  rm -rf "$S"
  (umask 077 && mkdir -p "$W")
  log "looking at the VM's previous system"
  list "$P" > "$W/previous"
  # Every owner's number, so no account that gets another one gets that of files that nobody has. Root can't
  # read everything in a home, such as a folder that a program of the user's has mounted there.
  {
    awk 'NR % 2 { print "passwd " $3; print "group " $4 }' "$W/previous"
    ! folder "$R/home" || (cd "$R/home" && find -P . -xdev -ignore_readdir_race -mindepth 1 -printf 'passwd %U\ngroup %G\n') || : > "$S/unread"
  } | awk '!seen[$0]++' > "$S/numbers"
  list "$L" > "$W/lowers"
  list "$R/" -xdev '(' -path ./proc -o -path ./sys -o -path ./dev -o -path ./run -o -path ./var/lib/devvm/previous \
    -o -path ./var/lib/devvm/carried -o -path ./var/lib/devvm/move ')' -prune -o > "$W/now"
  # overlayfs's marks of what was deleted are the character devices 0:0. stat can change a name, so its
  # answers are matched by their place.
  (cd "$P" && find -P . -type c -print0) > "$W/list"
  : > "$W/numbers"
  [[ ! -s $W/list ]] || (cd "$P" && xargs -0 stat -c %t:%T -- < "$W/list") > "$W/numbers"
  lines < "$W/list" | paste "$W/numbers" - | awk -F '\t' '$1 == "0:0" { print $2 }' > "$W/deleted"
  for f in "$M"/owned/*; do cat "$f"; done | lines | sed 's/^/./' > "$W/owned"
  lines < "$M/etc-list" > "$W/etc-list"
  lines < "$M/etc-sums" > "$W/etc-sums"
  packages
  each_group links_of > "$W/choices"
  settle_mixed > "$W/mixed.list"
  : > "$W/ucf"
  for f in "$M/ucf" "$P/var/lib/ucf"; do ! regular "$f/hashfile" || cat "$f/hashfile" >> "$W/ucf"; done
  # What dpkg was told by hand is in its own folder, which the new system has another of.
  : > "$W/told"
  for f in statoverride diversions arch; do
    regular "$P/var/lib/dpkg/$f" || continue
    ! cmp -s "$P/var/lib/dpkg/$f" "$M/dpkg/$f" || continue
    [[ $f != diversions ]] || awk 'NR % 3 == 0 && $0 == ":" { found = 1 } END { exit !found }' "$P/var/lib/dpkg/$f" || continue
    echo "./var/lib/dpkg/$f" >> "$W/told"
  done

  # What has to be read to compare it: only files that can be alike.
  awk -v W="$W" '
    function rest(s, i) { for (i = 0; i < 8; i++) sub(/^[^ ]* /, "", s); return s }
    function load(f, type, size, was, line, p, a) {
      while ((getline line < f) > 0) { split(line, a, " "); p = rest(line); if (was) order[++n] = p; if (was || p in t) { type[p] = a[1]; size[p] = a[5] } getline line < f }
    }
    BEGIN {
      load(W "/previous", t, s, 1); load(W "/lowers", lt, ls); load(W "/now", nt, ns)
      while ((getline line < (W "/files")) > 0) { split(line, a, "\t"); packaged[a[1]] = 1 }
      for (i = 1; i <= n; i++) {
        p = order[i]
        if (t[p] == "f" || t[p] == "d") {
          print p > (W "/marks.previous")
          if (lt[p] == t[p]) print p > (W "/marks.lowers")
          if (nt[p] == t[p]) print p > (W "/marks.now")
        }
        if (t[p] != "f") continue
        etc = p ~ /^\.\/etc\//
        l = lt[p] == "f" && (etc || ls[p] == s[p]); m = nt[p] == "f" && (etc || ns[p] == s[p])
        if (l) print p > (W "/sums.lowers")
        if (m) print p > (W "/sums.now")
        if (etc || l || m) print p > (W "/sums.previous")
        q = p
        if (sub(/\.(dpkg-dist|dpkg-old|ucf-dist)$/, "", q) || p in packaged || etc) print p > (W "/md5.previous")
      }
    }'
  for f in previous lowers now; do
    case $f in previous) set -- "$P" ;; lowers) set -- "$L" ;; now) set -- "$R/" ;; esac
    : >> "$W/sums.$f"
    : >> "$W/marks.$f"
    hashes "$1" "$W/sums.$f" sha256sum > "$W/sha.$f"
    marks "$1" "$W/marks.$f" > "$W/attributes.$f"
  done
  : >> "$W/md5.previous"
  hashes "$P" "$W/md5.previous" md5sum > "$W/md5"

  ! tmp_emptied || emptied=1
  regular "$passwd" || passwd=$R/etc/passwd
  regular "$group" || group=$R/etc/group
  : > "$S/named.plan"
  : > "$S/flags"
  : > "$S/gone"
  decide "$emptied" "$passwd" "$group" > "$S/decided" || die "the plan can't be made"
  kinds
  walk
  room
  sync
  : > "$S/planned"
}

# decide: the rules, for each path of previous in turn, a folder before what's in it. A line each:
# "KIND WHAT PATH FLAG BLOCKS", with a tab between two. WHAT is, of a path that goes in place:
#   new     it isn't there yet
#   log     so, or beside one that's there, as NAME.previous
#   edit    over the new stack's file, whose own version goes beside it when FLAG says .dpkg-dist or .ucf-dist
#   mode    the new stack's contents with the user's owner, mode and attributes
#   given   what the new system has there, with the user's owner, mode and attributes
#   mixed   the user's lines and the machine's, FLAG as for edit
#   folder  a folder that's there gets the user's owner, mode and attributes
#   have    it's there as it was, or its contents are merged
# and of one that goes aside, system or data, the form of its copy.
decide() {
  awk -v W="$W" -v S="$S" -v first="$first_boot" -v emptied="$1" -v passwd="$2" -v group="$3" -v R="$R" -v L="$L" '
    function rest(s, i) { for (i = 0; i < 8; i++) sub(/^[^ ]* /, "", s); return s }
    function parent(p) { sub(/\/[^\/]*$/, "", p); return p }
    # What is read here is kept as text, as two values that look like numbers would be compared as numbers,
    # and a link to 1.10 isn\047t one to 1.1.
    #
    # accounts: the name of each number. In the old system, of the names that share one, it\047s the first that
    # the new system knows too. 0 is root, whatever its names are.
    function accounts(f, by, names, new, line, a) {
      while ((getline line < f) > 0) {
        split(line, a, ":")
        if (new) names[a[1]]
        if (!(a[3] in by) || (!new && !(by[a[3]] in names) && (a[1] in names))) by[a[3]] = a[1]
      }
      by["0"] = "root"
      close(f)
    }
    function owner(u, g, un, gn) { return ((u in un) ? un[u] : u) ":" ((g in gn) ? gn[g] : g) }
    function load(f, type, mode, own, target, un, gn, line, p, a) {
      while ((getline line < f) > 0) {
        split(line, a, " "); p = rest(line); getline line < f
        if (!(p in t)) continue
        type[p] = a[1]; mode[p] = a[2] ""; own[p] = owner(a[3], a[4], un, gn); target[p] = line ""; dev[f, p] = a[8] ""
      }
    }
    function pairs(f, to, p, line) { while ((getline p < f) > 0 && (getline line < f) > 0) to[p] = line "" }
    function sums(f, to, line, a) { while ((getline line < f) > 0) { split(line, a, "\t"); to[a[2]] = a[1] "" } }
    function set(f, to, line) { while ((getline line < f) > 0) to[line] = 1 }

    # Reading an entry of an array makes it, so what lt and nt lack is "", and only the others are asked with in.
    # Whether p is the same in another of the lists: its contents, and then its owner, mode and attributes.
    function alike(p, ty, sh, tg) { return ty[p] == t[p] && (t[p] == "f" ? p in sh && sh[p] == sha[p] : t[p] == "l" ? tg[p] == target[p] : t[p] == "d") }
    function given(s, a, n, i, out) { n = split(s, a, "\t"); out = ""; for (i = 1; i <= n; i++) if (a[i] != "" && a[i] !~ /^trusted\./) out = out a[i] "\t"; return out }
    function held(p, md, ow, at) { return t[p] == "l" ? ow[p] == own[p] : md[p] == mode[p] && ow[p] == own[p] && given(at[p]) == given(attr[p]) }
    function as_lowers(p) { return alike(p, lt, lsha, ltarget) && held(p, lmode, lown, lattr) }
    function as_now(p) { return alike(p, nt, nsha, ntarget) && held(p, nmode, nown, nattr) }
    function as_was(p) { return t[p] == "l" ? oown[p] == numbers[p] : omode[p] == mode[p] && oown[p] == numbers[p] && given(attr[p]) == "" }

    function say(p, why) { print "/" substr(p, 3) ": " why > (S "/named.plan") }
    # Who has p and with which mode, as the report has it, and the names of its attributes when the ones it\047s
    # compared to are others.
    function as_said(p, ow, md, at, other, s) {
      s = given(at[p])
      if (s == given(other[p])) return ow[p] "\047s with mode " md[p]
      gsub(/=[^\t]*/, "", s); gsub(/\t/, " ", s); sub(/ $/, "", s)
      return ow[p] "\047s with mode " md[p] " and " (s == "" ? "no attributes" : "the attributes " s)
    }
    function out(p, kind, what, flag) { kinds[p] = kind; whats[p] = what; flags[p] = flag }
    function again(p) { out(p, "again", "-"); state[p] = "again" }
    function aside(p, why, form) {
      out(p, "aside", form == "" ? "system" : form); state[p] = form == "" ? "aside" : form
      if (why != "") say(p, why ", so yours is in /var/lib/devvm/carried" substr(p, 2))
    }
    function old_stacks(p) { return p in owned || p in shipped || p in otype }
    function unsettled(p) { return first != "" && changed[p] + 0 < first + 0 }

    # What the machine makes again, by its path. None of it is ever the user\047s work: caches, what a boot
    # or a launch writes, and what a package manager, systemd or a tool keeps of its own.
    function machines(p) {
      if (p ~ /^\.\/(proc|sys|dev|run|var\/cache|var\/lib\/(dpkg|apt|ucf))$/) return 1
      if (p ~ /^\.\/(etc\/(ld\.so\.cache|\.pwd\.lock|\.updated|machine-id|hostname|timezone|localtime|resolv\.conf)|var\/(\.updated|lib\/(dbus\/machine-id|shells\.state)))$/) return 1
      if (p ~ /^\.\/etc\/(passwd|group|shadow|gshadow|subuid|subgid)-$/) return 1
      if (p ~ /^\.\/etc\/ssh\/(ssh_host_[^\/]*|devvm)$/) return 1
      if (p ~ /^\.\/var\/lib\/systemd\/(catalog|timers|timesync|random-seed|rfkill|backlight|network|ephemeral-trees|deb-systemd-[^\/]*)$/) return 1
      if (p ~ /^\.\/var\/tmp\/systemd-private-[^\/]*$/ || (p == "./tmp" && emptied)) return 1
      if (p ~ /^\.\/var\/lib\/devvm\/(vm-id|move|carried|previous|kmod-[^\/]*)$/) return 1
      # Lima writes these at each boot, and devvm the next ones at each launch.
      if (p ~ /^\.\/(usr\/local\/bin\/lima-guestagent|etc\/systemd\/system\/(multi-user\.target\.wants\/)?lima-guestagent\.service)$/) return 1
      if (p ~ /^\.\/etc\/(systemd\/system\/user@\.service\.d\/lima\.conf|sysctl\.d\/99-lima\.conf|systemd\/resolved\.conf\.d\/00-lima-enable-mdns\.conf|ssh\/sshd_config\.d\/10-acceptenv-colorterm\.conf)$/) return 1
      if (p ~ /^\.\/etc\/(devvm|mise\/config\.toml|dotnet\/install_location|nix\/devvm-cache\.conf|ssl\/devvm\.pem|profile\.d\/devvm-[^\/]*\.sh|apt\/devvm-mirrors|apt\/apt\.conf\.d\/95devvm-proxy)$/) return 1
      if (p ~ /^\.\/etc\/(sudoers\.d\/(devvm-proxy|90-devvm-users)|systemd\/system\/(docker|nix-daemon)\.service\.d\/devvm-proxy\.conf)$/) return 1
      if (p ~ /^\.\/etc\/systemd\/system\/(multi-user\.target\.wants\/)?devvm-transparent\.service$/ || p == "./var/lib/devvm-ca" || p == "./usr/share/doc/devvm/README.md") return 1
      if (p ~ /^\.\/usr\/local\/(bin\/devvm-(ssh-proxy|local-proxy|why|help)|sbin\/devvm-(tools|transparent)|share\/ca-certificates\/devvm-[^\/]*\.crt)$/) return 1
      # The links of update-ca-certificates, one to each certificate and one to that by its hash.
      if (t[p] == "l" && p ~ /^\.\/etc\/ssl\/certs\/[^\/]*$/ && (target[p] ~ /\/share\/ca-certificates\// || (p ~ /\/[0-9a-f]+\.[0-9]+$/ && target[p] !~ /\//))) return 1
      # Those of update-alternatives, whose own choices the carry sets again.
      if (t[p] == "l" && (p "\t" target[p]) in choices) return 1
      if (compiled(p)) return 1
      if (match(p, /\.(dpkg-dist|dpkg-old|ucf-dist)$/) && p in md5 && (substr(p, 1, RSTART - 1) in conf) && md5[p] == conf[substr(p, 1, RSTART - 1)]) return 1
      return 0
    }
    # Python compiles a source of a package or a stack again.
    function compiled(p, s, b) {
      if (t[p] != "f" || p !~ /\/__pycache__\/[^\/]*\.pyc$/) return 0
      b = p; sub(/.*\//, "", b); sub(/\..*/, "", b); s = parent(parent(p)) "/" b ".py"
      return s in pkg || s in shipped || s in owned
    }
    # Where something is mounted, so what the layer has below it was never seen. The shim puts root\047s
    # Nix profile below ./nix.
    function mounted(p) {
      return t[p] == "d" && (p ~ /^\.\/(home|nix|mnt\/lima-cidata|mnt\/devvm-tools|opt\/devvm\/tools|var\/lib\/(docker|containerd))$/ || (nt[p] == "d" && dev[W "/now", p] != dev[W "/now", "./etc"]))
    }
    function log_area(p) { return p ~ /^\.\/var\/(log|tmp)\// || (p ~ /^\.\/tmp\// && !emptied) }
    # Folders that are the user\047s to arrange, though a stack has them too.
    function theirs(p) { return p ~ /^\.\/(root|srv|opt|media|mnt|usr\/local)(\/|$)/ || log_area(p) }

    function mark(p) {
      out(p, "dpkg", "-"); state[p] = "dpkg"
      if (lt[p] == "" || (p in shipped && !(p in pkg)) || machines(p) || log_area(p) || p ~ /\/__pycache__(\/|$)/ || p ~ /^\.\/etc\/ssl\/certs\//) return
      say(p, "you deleted it, and the new stack has it again")
    }

    function a_folder(p) {
      if (lt[p] == "d") {
        if (attr[p] ~ /trusted\.overlay\.opaque=/ && old_stacks(p)) say(p, "the folder was replaced whole, and what the new stack has in it is there again")
        out(p, "place", "have")
        if (held(p, lmode, lown, lattr) || (p in otype && otype[p] == "d" && as_was(p)) || (nt[p] == "d" && held(p, nmode, nown, nattr))) return
        if (unsettled(p) || !(p in otype || theirs(p))) return say(p, "the folder was " as_said(p, own, mode, attr, lattr) ", and stays as the new stack has it, " as_said(p, lown, lmode, lattr, attr))
        return out(p, "place", "folder")
      }
      if (lt[p] != "") return aside(p, "the new stack has something else there")
      if (nt[p] != "" && nt[p] != "d") return aside(p, "the new system has something else there")
      if (nt[p] != "") return out(p, "place", held(p, nmode, nown, nattr) ? "have" : "folder")
      out(p, "place", "new")
      if (p in pkg || old_stacks(p) || remade(p)) lazy[p] = 1
    }
    # Folders that the machine makes again: Python its own, and the shim one for each kernel, to mount its
    # modules on.
    function remade(p) { return p ~ /\/__pycache__$/ || p ~ /^\.\/usr\/lib\/modules\/[^\/]+$/ }

    function mine(p) {
      if (as_lowers(p)) return out(p, "place", "have")
      if (lt[p] != "") return aside(p, unsettled(p) ? "it was made before the VM first started, by an old layer or by you, and the new stack has another there" : "the new stack has one of its own there")
      if (as_now(p)) return out(p, "place", "have")
      if (unsettled(p)) return aside(p, "it was made before the VM first started, by an old layer or by you, and the new stack has none")
      if (nt[p] != "") return aside(p, "the new system has made one of its own there")
      out(p, "place", "new")
    }

    # A file below /etc that the old stack had. It\047s the user\047s when they changed it.
    function an_edit(p, dist) {
      if (as_lowers(p)) return out(p, "dpkg", "-")
      if (alike(p, otype, osum, otarget)) {
        if (as_was(p)) return out(p, "dpkg", "-")
        if (unsettled(p) || t[p] != "f" || lt[p] != "f") return mine(p)
        return out(p, "place", "mode")
      }
      if (t[p] == "f" && p in conf && md5[p] == conf[p]) return a_package(p)
      if (t[p] == "f" && p in ucf && md5[p] == ucf[p] && lt[p] == "f") {
        if (held(p, lmode, lown, lattr) || as_was(p)) return out(p, "dpkg", "-")
        return unsettled(p) ? mine(p) : out(p, "place", "mode")
      }
      if (lt[p] !~ /^[fl]$/ || t[p] !~ /^[fl]$/ || unsettled(p)) return mine(p)
      dist = (lt[p] == "l" ? "l" ltarget[p] : lsha[p]) != (otype[p] == "l" ? "l" otarget[p] : osum[p])
      out(p, "place", "edit", dist ? (p in ucf ? ".ucf-dist" : ".dpkg-dist") : "")
    }

    # A file of a package, as the package had it.
    function a_package(p) {
      if (as_lowers(p)) return out(p, "dpkg", "-")
      if (back[pkg[p]] != "yes") { gone[pkg[p]]++; return aside(p) }
      if (lt[p] == t[p] && !held(p, lmode, lown, lattr))
        return aside(p, "it was " as_said(p, own, mode, attr, lattr) ", and the new stack has it as " as_said(p, lown, lmode, lattr, attr))
      out(p, "dpkg", "-")
    }

    function a_file(p) {
      if (p in mixed) {
        if (mixed[p] == "same") {
          if (nt[p] == "" || held(p, nmode, nown, nattr) || (lt[p] == t[p] && held(p, lmode, lown, lattr)) || (p in otype && as_was(p))) return again(p)
          if (p != "./etc/ssl/certs/ca-certificates.crt") return out(p, "place", "given")
          say(p, "it was " as_said(p, own, mode, attr, nattr) ", and is " as_said(p, nown, nmode, nattr, attr) " now, as update-ca-certificates makes it")
          return again(p)
        }
        if (p == "./etc/ssl/certs/ca-certificates.crt") return aside(p, "it has certificates that update-ca-certificates doesn\047t put there")
        if (lt[p] != "f" && nt[p] != "f") return mine(p)
        return out(p, "place", "mixed", lt[p] == "f" && p in osum && lsha[p] != osum[p] ? ".dpkg-dist" : "")
      }
      if (p ~ /^\.\/etc\/(passwd|group|shadow|gshadow|subuid|subgid)$/) return out(p, "place", "have")
      if (p ~ /^\.\/var\/lib\/devvm\/clone$/) return mine(p)
      if (log_area(p)) return out(p, "place", as_now(p) ? "have" : "log")
      if (p in otype) return an_edit(p)
      if (p in conf) return t[p] == "f" && md5[p] == conf[p] ? a_package(p) : mine(p)
      if (p in pkg) {
        if (t[p] == "f" ? sum5[p] != "-" && md5[p] == sum5[p] : t[p] == "l" && back[pkg[p]] != "yes") return a_package(p)
        return as_lowers(p) ? out(p, "dpkg", "-") : aside(p, "it isn\047t as its package " pkg[p] " had it")
      }
      if (p in owned) return as_lowers(p) ? out(p, "dpkg", "-") : aside(p, unsettled(p) ? "it isn\047t as the old stack or the new one has it" : "you changed it, and the new stack has its own")
      mine(p)
    }

    function look(p, up, s) {
      up = parent(p); s = up == "." ? "" : state[up]
      if (s == "again" || t[p] == "s") return again(p)
      if (s == "data") return aside(p, "", "data")
      if (s == "mounted") {
        if (t[p] != "d" && !(p in deleted) && p !~ /^\.\/nix\/var\//) return aside(p, "something is mounted over its folder")
        out(p, "again", "-"); state[p] = s
        return
      }
      if (p in deleted) return s == "" ? mark(p) : out(p, "dpkg", "-")
      if (s != "aside" && machines(p)) return again(p)
      if (attr[p] ~ /trusted\.overlay\.redirect=/) return aside(p, "the folder was renamed from one of the old stack\047s, which is gone, and what you wrote in it is all that\047s left", "data")
      if (attr[p] ~ /trusted\.overlay\.overlay\./) return aside(p, "it has another overlay\047s marks", "data")
      if (s == "aside") return aside(p)
      if (mounted(p)) { out(p, "again", "-"); state[p] = "mounted"; return }
      if (t[p] == "d") return a_folder(p)
      a_file(p)
      if (p ~ /^\.\/var\/lib\/dkms\/[^\/]+\/[^\/]+\/source$/ && kinds[p] == "place") {
        split(p, a, "/")
        if (!(("./usr/src/" a[5] "-" a[6]) in pkg)) say(p, "sudo dkms install " a[5] "/" a[6] " builds the module for the new kernel")
      }
    }

    BEGIN {
      accounts(L "/etc/passwd", lun, users, 1); accounts(L "/etc/group", lgn, groups, 1)
      accounts(R "/etc/passwd", nun, users, 1); accounts(R "/etc/group", ngn, groups, 1)
      accounts(passwd, un, users); accounts(group, gn, groups)
      f = W "/previous"
      while ((getline line < f) > 0) {
        split(line, a, " "); p = rest(line); getline to < f
        order[++n] = p; t[p] = a[1]; mode[p] = a[2] ""; numbers[p] = a[3] ":" a[4]; own[p] = owner(a[3], a[4], un, gn)
        blocks[p] = a[6]; changed[p] = a[7]; target[p] = to ""
      }
      t["./etc"] = "./etc" in t ? t["./etc"] : "d"
      load(W "/lowers", lt, lmode, lown, ltarget, lun, lgn)
      load(W "/now", nt, nmode, nown, ntarget, nun, ngn)
      sums(W "/sha.previous", sha); sums(W "/sha.lowers", lsha); sums(W "/sha.now", nsha); sums(W "/md5", md5)
      pairs(W "/attributes.previous", attr); pairs(W "/attributes.lowers", lattr); pairs(W "/attributes.now", nattr)
      set(W "/deleted", deleted); set(W "/owned", owned); set(W "/stack-files", shipped); set(W "/choices", choices); set(W "/told", told)
      while ((getline line < (W "/etc-sums")) > 0) osum["./etc" substr(line, 68)] = substr(line, 1, 64)
      while ((getline line < (W "/etc-list")) > 0) {
        split(line, a, " "); p = line; sub(/^[^ ]* [^ ]* [^ ]* /, "", p); p = "./etc" substr(p, 2); getline line < (W "/etc-list")
        otype[p] = a[1]; omode[p] = a[2] ""; oown[p] = a[3] ""; otarget[p] = line ""
      }
      while ((getline line < (W "/states")) > 0) { split(line, a, " "); back[a[1]] = a[4]; version[a[1]] = a[3] }
      # A path can be in more than one package, as two architectures of one are: the one that it is as had.
      while ((getline line < (W "/files")) > 0) {
        split(line, a, "\t"); p = a[1]; sum = a[3] ""
        if (a[4] == "conf") conf[p] = sum
        if (p in pkg && !(sum == md5[p] && (sum5[p] != md5[p] || back[a[2]] == "yes"))) continue
        pkg[p] = a[2]; sum5[p] = sum
      }
      while ((getline line < (W "/ucf")) > 0) { p = line; sub(/^[^ ]* +/, "", p); ucf["." p] = substr(line, 1, 32) }
      while ((getline line < (W "/mixed.list")) > 0) { split(line, a, " "); mixed[a[1]] = a[2] }

      for (i = 1; i <= n; i++) look(order[i])
      # A package\047s folder goes in place only for what the user has in it.
      for (i = n; i >= 1; i--) {
        p = order[i]
        if (p in lazy && !(p in placed)) out(p, p in setaside ? "aside" : remade(p) ? "again" : "dpkg", p in setaside ? "system" : "-")
        if (kinds[p] == "place" && whats[p] != "have") placed[parent(p)] = 1
        if (kinds[p] == "aside") setaside[parent(p)] = 1
      }
      for (i = 1; i <= n; i++) {
        p = order[i]
        # The records of a package that nothing gives back go with its files.
        if (p ~ /^\.\/var\/lib\/dpkg\/info\// && !(p in deleted)) { k = substr(p, 21); sub(/\.[^.]*$/, "", k); if (k in gone) out(p, "aside", "system") }
        if (p in told) { out(p, "aside", "system"); say(p, (p ~ /arch$/ ? "you added an architecture to dpkg\047s" : "you gave dpkg rules of your own") ", and the new system doesn\047t have them, so yours are in /var/lib/devvm/carried" substr(p, 2)) }
        if (match(attr[p], /trusted\.overlay\.protattr=0x[0-9a-f]*/)) {
          v = substr(attr[p], RSTART + 27, RLENGTH - 27); f = (v ~ /^(..)*69/ ? "i" : "") (v ~ /^(..)*61/ ? "a" : "")
          if (kinds[p] == "aside" || kinds[p] == "again") say(p, "chattr +" f " was set on it, and isn\047t now")
          else print "+" f "\t" p > (S "/flags")
        }
        print kinds[p] "\t" whats[p] "\t" p "\t" flags[p] "\t" blocks[p]
      }
      for (k in gone) { print k > (S "/gone"); print "package " k " " version[k] ": the new system doesn\047t have that version, so the files of it that the VM had are in /var/lib/devvm/carried" > (S "/named.plan") }
      while ((getline k < (W "/removed")) > 0) print "package " k ": you removed it, and the new stack has it" > (S "/named.plan")
    }'
}

# kinds: move/kinds, "KIND PATH" and a NUL for each path of previous.
kinds() {
  # The names below root's own folders are for root alone.
  (umask 077 && awk -F '\t' '{ print $1 " " $3 }' "$S/decided" | names > "$M/kinds.new")
  mv -T "$M/kinds.new" "$M/kinds"
}

# walk: every path of previous has one kind, and nothing else has any.
walk() {
  local p
  (cd "$P" && find -P . -mindepth 1 -print0) | sort -z > "$W/walked"
  tr '\n\0' '\0\n' < "$M/kinds" | sed 's/^\(place\|aside\|dpkg\|again\) //' | tr '\n\0' '\0\n' | sort -z > "$W/kept"
  if ! cmp -s "$W/walked" "$W/kept"; then
    p=$(comm -z -3 "$W/walked" "$W/kept" | lines | awk 'NR == 1 { print substr($0, 1, 300) }')
    die "a path of the previous system has no kind, or more than one: $p"
  fi
}

# room: the copies fit on the disk beside what they're copies of.
room() {
  local need free files left
  read -r need files <<< "$(awk -F '\t' '($1 == "place" && $2 != "have") || $1 == "aside" { b += $5 / 2 + 4; f++ } END { printf "%.0f %d", b + 65536, f + 1024 }' "$S/decided")"
  free=$(df -P -k "$C" | awk 'NR == 2 { print $4 }')
  [[ $free =~ $num ]] || die "can't read the room on the VM's disk"
  ((need <= free)) || no_room "the VM's disk has $((free / 1024)) MiB free, and bringing its files to the new system needs $((need / 1024)) MiB"
  left=$(df -P -i "$C" | awk 'NR == 2 && $2 > 0 { print $4 }')
  [[ ! $left =~ $num ]] || ((files <= left)) || no_room "the VM's disk has room for $left more files, and bringing its files to the new system needs $files"
}
no_room() {
  log "$*"
  exit "$no_room"
}

# --- Accounts ---

# accounts: the old system's users and groups that the new one lacks, by name, with their numbers when
# those are free, and each group's members, before any file is copied, as a file's owner goes by name. A
# password that the user set comes too, as devvm-init made the VM's own user anew. Each file is written
# whole, and a second run finds every name there.
accounts() {
  local f new=$W/accounts kind what name was now by with all
  : > "$S/named.accounts"
  regular "$P/etc/passwd" && regular "$P/etc/group" || return 0
  rm -rf "$new"
  mkdir -m 700 "$new"
  for f in passwd group shadow gshadow subuid subgid; do
    : > "$new/old.$f"
    : > "$new/$f"
    ! regular "$P/etc/$f" || cat "$P/etc/$f" > "$new/old.$f"
    ! regular "$R/etc/$f" || cat "$R/etc/$f" > "$new/$f"
  done
  awk -F: -v OFS=: -v D="$new" -v user="$user" -v named="$S/named.accounts" -v numbers="$S/numbers" '
    function say(line) { print line > named }
    function read(f, line, name, a) {
      while ((getline line < (D "/" f)) > 0) {
        split(line, a, ":"); name = a[1]
        if (name ~ /^[+#-]/ && f ~ /^old\./) say("/etc/" substr(f, 5) " had a line that starts with " name ", which isn\047t an account\047s, and the new one doesn\047t")
        if (name == "" || name ~ /^[+#-]/ || (f, name) in row) continue
        row[f, name] = line; order[f, ++count[f]] = name
      }
    }
    # subuid and subgid can have more than one line for an account, and go by its name or its number.
    function read_ranges(f, line) { while ((getline line < (D "/" f)) > 0) if (line != "") ranges[f, ++count[f]] = line }
    function owner(key, what) { return key ~ /^[0-9]+$/ ? ((what, key) in first ? first[what, key] : "") : key }
    function put_ranges(f, i, j, k, u, a, b, out, seen, n) {
      n = 0
      for (i = 1; i <= count["old." f]; i++) {
        split(ranges["old." f, i], a, ":"); u = owner(a[1], "passwd")
        if (u != "" && !(("passwd", u) in row)) { say("/etc/" f " had numbers for " a[1] ", who has no account"); continue }
        if (u != "") mine[f, u]
        out[++n] = (a[1] == u || u == "" ? a[1] : part(row["passwd", u], 3)) ":" a[2] ":" a[3]
      }
      for (i = 1; i <= count[f]; i++) { split(ranges[f, i], a, ":"); if (!((f, a[1]) in mine)) out[++n] = ranges[f, i] }
      for (i = 1; i <= n; i++) if (!(out[i] in seen)) { seen[out[i]]; print out[i] > (D "/new." f) }
      for (i = 1; i <= n; i++) for (j = i + 1; j <= n; j++) {
        split(out[i], a, ":"); split(out[j], b, ":")
        if (a[1] != b[1] && a[2] + 0 < b[2] + b[3] && b[2] + 0 < a[2] + a[3]) say("the numbers of " a[1] " and " b[1] " in /etc/" f " overlap")
      }
    }
    # As text, or two that look like numbers would be compared as numbers.
    function part(line, i, a) { split(line, a, ":"); return a[i] "" }
    function change(line, i, to, a, n, j, out) { n = split(line, a, ":"); a[i] = to; out = a[1]; for (j = 2; j <= n; j++) out = out ":" a[j]; return out }
    function add(f, name, line) { row[f, name] = line; order[f, ++count[f]] = name }
    # The number n when nobody has it, or the next one of its kind that\047s free, and that no account and no
    # file of the old system had either: a system account\047s is below 1000. Adding 0 has every awk compare
    # numbers, as BusyBox\047s has what a function returns as text.
    function free(n, used, were) {
      if (!(n in used)) return n
      n += 0
      if (n < 1000) { for (n = 999; n > 99; n--) if (!(n in used) && !(n in were)) return n }
      for (n = 1000; n in used || n in were; n++)
        ;
      return n
    }
    # A name that shares its number with others shares the new number of the one that the new system knows, or
    # of the first. Root\047s is 0 whatever its names are.
    function share(what, name, was) {
      if (!((what, was) in first) || (!((what, first[what, was]) in row) && ((what, name) in row))) first[what, was] = name
    }
    function number(what, name, was, used, were) {
      if (was == "0") return was
      return first[what, was] != name ? part(row[what, first[what, was]], 3) : free(was, used, were)
    }
    function union(a, b, seen, x, n, i, out) {
      n = split(a (a != "" && b != "" ? "," : "") b, x, ","); out = ""
      for (i = 1; i <= n; i++) if (x[i] != "" && !(x[i] in seen) && (("passwd", x[i]) in row)) { seen[x[i]]; out = out (out == "" ? "" : ",") x[i] }
      return out
    }
    function renumbered(what, name, from, to) { if (from != to) print what, name, from, to > (D "/renumbered") }
    function secret(h) { return h ~ /^[!]?[$_a-zA-Z0-9.\/]/ && h != "x" && length(h) > 12 }
    # An account that both systems have. The VM\047s own user is made anew at each new system, and root is the
    # user\047s too, so they get back what they had. Any other is the stack\047s.
    function both(u, line, now, old, shadow, theirs, hash, has, i, g) {
      now = row["passwd", u]; theirs = u == user || u == "root"
      old = ("old.shadow", u) in row ? row["old.shadow", u] : ""; shadow = ("shadow", u) in row ? row["shadow", u] : ""
      if (old != "" && shadow != "") {
        hash = part(old, 2); has = part(shadow, 2)
        if (secret(hash) && hash != has) shadow = old
        else {
          if (hash == "" && has != "") say("user " u " had no password, and can\047t log in without one now")
          for (i = 4; i <= 8; i++) if (part(old, i) != part(shadow, i)) {
            if (theirs) shadow = change(shadow, i, part(old, i))
            else { say("user " u " had other limits for the age of the password in /etc/shadow, and has the new stack\047s"); break }
          }
        }
        row["shadow", u] = shadow
      } else if (old != "") add("shadow", u, old) # A run stopped between the two files.
      g = part(line, 4); g = ("group", g) in first ? first["group", g] : ""
      if (theirs) {
        now = change(now, 5, part(line, 5))
        if (g != "") now = change(now, 4, part(row["group", g], 3))
      } else {
        if (part(line, 5) != part(now, 5)) say("user " u " had the name " part(line, 5) ", and has the new stack\047s, " part(now, 5))
        if (part(line, 7) != part(now, 7)) say("user " u " had the shell " part(line, 7) ", and has the new stack\047s, " part(now, 7))
        if (g != "" && part(now, 4) != part(row["group", g], 3)) say("user " u " had the group " g ", and has the new stack\047s, number " part(now, 4))
      }
      if (part(line, 6) != part(now, 6)) say("user " u " had the home " part(line, 6) ", and has the new system\047s, " part(now, 6))
      row["passwd", u] = now
    }
    BEGIN {
      split("passwd group shadow gshadow subuid subgid", files, " ")
      for (i = 1; i <= 4; i++) { read(files[i]); read("old." files[i]) }
      for (i = 5; i <= 6; i++) { read_ranges(files[i]); read_ranges("old." files[i]) }
      for (i = count["passwd"]; i >= 1; i--) uid[part(row["passwd", order["passwd", i]], 3)] = order["passwd", i]
      for (i = count["group"]; i >= 1; i--) gid[part(row["group", order["group", i]], 3)] = order["group", i]
      for (i = 1; i <= count["old.passwd"]; i++) { u = order["old.passwd", i]; was = part(row["old.passwd", u], 3); olduid[was]; share("passwd", u, was) }
      for (i = 1; i <= count["old.group"]; i++) { g = order["old.group", i]; was = part(row["old.group", g], 3); oldgid[was]; share("group", g, was) }
      # The numbers of files that nobody had. One that\047s an account\047s in the new system is that one\047s file now.
      while ((getline line < numbers) > 0) {
        split(line, a, " ")
        if (a[1] == "passwd" && !(a[2] in olduid)) { olduid[a[2]]; if (a[2] in uid) say("files that had the user number " a[2] ", which was no account\047s, are " uid[a[2]] "\047s now") }
        if (a[1] == "group" && !(a[2] in oldgid)) { oldgid[a[2]]; if (a[2] in gid) say("files that had the group number " a[2] ", which was no group\047s, are " gid[a[2]] "\047s now") }
      }
      for (i = 1; i <= count["old.group"]; i++) {
        g = order["old.group", i]; line = row["old.group", g]; was = part(line, 3)
        if (!(("group", g) in row)) { now = number("group", g, was, gid, oldgid); gid[now]; add("group", g, change(line, 3, now)); if (("old.gshadow", g) in row) add("gshadow", g, row["old.gshadow", g]) }
        renumbered("group", g, was, part(row["group", g], 3))
      }
      for (i = 1; i <= count["old.passwd"]; i++) {
        u = order["old.passwd", i]; line = row["old.passwd", u]; was = part(line, 3)
        if (!(("passwd", u) in row)) {
          now = number("passwd", u, was, uid, olduid); uid[now]; line = change(line, 3, now); g = part(line, 4)
          if (("group", g) in first) line = change(line, 4, part(row["group", first["group", g]], 3))
          add("passwd", u, line)
          if (("old.shadow", u) in row) { if (("shadow", u) in row) row["shadow", u] = row["old.shadow", u]; else add("shadow", u, row["old.shadow", u]) }
        } else both(u, line)
        renumbered("user", u, was, part(row["passwd", u], 3))
      }
      for (i = 1; i <= count["old.group"]; i++) {
        g = order["old.group", i]; old = part(row["old.group", g], 4); now = part(row["group", g], 4)
        if (index("," now ",", "," user ",") && !index("," old ",", "," user ",") && part(row["old.passwd", user], 4) != part(row["old.group", g], 3)) say("user " user " wasn\047t in the group " g ", and is in it again")
        row["group", g] = change(row["group", g], 4, union(now, old))
        if (("old.gshadow", g) in row && !(("gshadow", g) in row)) add("gshadow", g, row["old.gshadow", g])
        else if (("old.gshadow", g) in row) {
          old = row["old.gshadow", g]; now = row["gshadow", g]
          if (secret(part(old, 2))) now = change(now, 2, part(old, 2))
          row["gshadow", g] = change(change(now, 3, union(part(now, 3), part(old, 3))), 4, union(part(now, 4), part(old, 4)))
        }
      }
      for (j = 1; j <= 4; j++) for (i = 1; i <= count[files[j]]; i++) print row[files[j], order[files[j], i]] > (D "/new." files[j])
      put_ranges("subuid"); put_ranges("subgid")
    }' < /dev/null || die "the accounts can't be read"
  for f in group gshadow passwd shadow subuid subgid; do
    regular "$new/new.$f" || continue
    ! cmp -s "$new/new.$f" "$R/etc/$f" || continue
    write "$R/etc/$f" "$new/new.$f"
  done
  regular "$new/renumbered" || return 0
  # The home isn't in the system layer, so its files keep the numbers that they have. One command does all
  # of a kind, since a file could get a number that a second one looks for. It works from each file's own
  # folder, as an account that swaps a folder of its for a link would have chown follow a whole path.
  for kind in user group; do
    by=-uid with=chown all=''
    [[ $kind == user ]] || by=-gid with=chgrp
    while IFS=: read -r what name was now; do
      [[ $what == "$kind" ]] || continue
      note accounts "$what $name was number $was and is $now now, and so are its files, but for those in /home and in Docker's volumes"
      f=''
      ! folder "$R/home" || f=$(find -P "$R/home" -xdev -ignore_readdir_race "$by" "$was" -print -quit) || : > "$S/unread"
      [[ -z $f ]] || all+="${all:+-o }$by $was -execdir $with -h $(printf %q "$name") {} + "
    done < "$new/renumbered"
    [[ -z $all ]] || note accounts "files in /home still have the old numbers of a $kind, and this gives them the new ones, though a program loses its setuid and setgid bits and its capabilities by it: sudo find /home -xdev \\( $all\\)"
  done
  [[ ! -f $S/unread ]] || note accounts "something in /home can't be read, such as a folder that a program has mounted there, so its files weren't looked at for the numbers above"
}

# write FILE FROM: FROM's contents to FILE at once, with FILE's own owner and mode.
write() {
  local tmp=$1.devvm-carry f
  rm -f "$tmp"
  if there "$1"; then
    cp -a "$1" "$tmp"
  else
    (umask 077 && : > "$tmp")
    # Only the shadow group reads the passwords.
    case $1 in
    */shadow | */gshadow)
      chmod 640 "$tmp"
      for f in "$R/etc/shadow" "$R/etc/gshadow"; do ! regular "$f" || chown --reference="$f" "$tmp"; done
      ;;
    *) chmod 644 "$tmp" ;;
    esac
  fi
  cat "$2" > "$tmp"
  sync "$tmp"
  mv -T "$tmp" "$1"
}

# --- The copies ---

# copy FORM FROM LIST TO: the paths of LIST, NUL-ended, below the folder FROM, to the folder TO, with every
# attribute. In the system form an owner and an ACL's account go by name, and the old overlay's own marks
# stay behind. The names are the old system's, so the tar that reads runs where that one's accounts are
# mounted over the new one's. In the data form it's all as it was, by number. GNU tar only warns when it
# can't set an attribute, so any line on standard error is a failure.
copy() {
  local err=$S/tar.err rc=0
  rm -f "$err.x"
  if [[ $1 == system ]]; then
    # shellcheck disable=SC2016  # the inner bash's own $
    unshare --mount bash -euc '
      for f in passwd group; do [[ ! -f $1/etc/$f || -L $1/etc/$f ]] || mount --bind "$1/etc/$f" "$2/etc/$f"; done
      exec tar -c --xattrs --acls --sparse -C "$3" --null --no-recursion -T "$4"' - "$P" "$R" "$2" "$3" 2> "$err" |
      tar -x --xattrs --xattrs-include='*' --xattrs-exclude='trusted.overlay.*' --acls --warning=no-timestamp -C "$4" 2>> "$err.x" || rc=$?
  else
    tar -c --xattrs --acls --sparse --numeric-owner -C "$2" --null --no-recursion -T "$3" 2> "$err" |
      tar -x --xattrs --xattrs-include='*' --acls --numeric-owner --warning=no-timestamp -C "$4" 2>> "$err.x" || rc=$?
  fi
  cat "$err.x" >> "$err"
  rm -f "$err.x"
  [[ $rc != 0 || -s $err ]] || return 0
  head -n 20 "$err" >&2
  ! grep -q 'No space left on device\|Disk quota exceeded' "$err" || no_room "the VM's disk filled up"
  die "tar can't copy the previous system's files with all that they had"
}

# stage: every file that goes somewhere, in G and A, whole and checked.
stage() {
  local form p
  rm -rf "$G" "$A"
  mkdir -m 700 "$G" "$A"
  log "copying the VM's own files"
  awk -F '\t' '$1 == "place" && $2 != "have" { print $3 }' "$S/decided" | names > "$W/in"
  [[ ! -s $W/in ]] || copy system "$P" "$W/in" "$G"
  while IFS= read -r -d '' p; do there "$G/$p" || die "a copy is missing: ${p:0:300}"; done < "$W/in"
  for form in system data; do
    awk -F '\t' -v form=$form '$1 == "aside" && $2 == form { print $3 }' "$S/decided" | names > "$W/out"
    [[ ! -s $W/out ]] || copy "$form" "$P" "$W/out" "$A"
    while IFS= read -r -d '' p; do there "$A/$p" || die "a copy is missing: ${p:0:300}"; done < "$W/out"
  done
  # The entries of the packages that nothing gives back, from dpkg's own list.
  if [[ -s $S/gone ]]; then
    p=$P/var/lib/dpkg/status
    regular "$p" || p=$M/dpkg/status
    mkdir -p "$A/var/lib/dpkg"
    awk 'function entry() { if ((name in gone) || ((name ":" arch) in gone)) print all; all = name = arch = "" }
      FILENAME == ARGV[1] { gone[$0]; next }
      { all = all $0 "\n" }
      /^Package: / { name = $2 }
      /^Architecture: / { arch = $2 }
      $0 == "" { all = substr(all, 1, length(all) - 1); entry() }
      END { if (all != "") entry() }' "$S/gone" "$p" > "$A/var/lib/dpkg/status" || die "can't read the old system's packages"
  fi
  sync
  : > "$S/staged"
}

# --- Into place ---

# stand FOLDER: the shell stands in FOLDER, an absolute path, and what follows works on names in it. Other
# accounts of the VM's can swap a folder of theirs for a link at any time, and root would write where it
# leads. So the kernel says where the shell is, and it stays in that folder whatever its path becomes. It
# fails when the folder isn't there, or when a link is on the way to it.
stand() {
  [[ $at != "$1" ]] || return 0
  leave
  # The dot keeps a newline at a name's end.
  if [[ -d $1 ]] && cd -P -- "$1" 2>/dev/null && [[ $(env pwd -P && echo .) == "$1"$'\n.' ]]; then
    at=$1
  else
    leave
    return 1
  fi
}
leave() {
  cd /
  at='' laid=-
}
# in_place PATH: the shell stands in the folder of the new system that has PATH, and n is its name there.
in_place() {
  local up=${1%/*}
  up=$R${up#.}
  n=./${1##*/}
  stand "${up:-/}"
}
# shown PATH: a path as the report has it.
shown() { printf '/%s\0' "${1#./}" | lines; }

same() {
  if [[ -L $1 || -L $2 ]]; then
    [[ -L $1 && -L $2 && $(readlink "$1") == "$(readlink "$2")" ]]
  else
    [[ -f $1 && -f $2 ]] && cmp -s "$1" "$2"
  fi
}
# twins A B: they're the same, with one owner, mode and attributes.
twins() { same "$1" "$2" && [[ $(stat -c %u:%g:%a -- "$1") == "$(stat -c %u:%g:%a -- "$2")" && $(attributes "$1") == "$(attributes "$2")" ]]; }
# unused NAME [FOLDER]: sets name to NAME, or to the first of NAME.1, NAME.2 … that's free here, and that
# no copy in FOLDER is still to have.
unused() {
  local i=0
  name=$1
  while there "$name" || { [[ -n ${2-} ]] && there "$2/$name"; }; do name=$1.$((i += 1)); done
}
# like FROM TO: TO gets FROM's owner, mode and attributes. TO is never a link: it's this script's own
# copy, or the folder that the shell stands in.
like() {
  local a
  chown --reference="$1" "$2"
  while IFS= read -r a; do [[ -z $a ]] || setfattr -x "$a" "$2"; done <<< "$(attributes "$2" | sed 's/=.*//')"
  chmod --reference="$1" "$2"
  while IFS= read -r a; do [[ -z $a ]] || setfattr -n "${a%%=*}" -v "${a#*=}" "$2"; done <<< "$(attributes "$1")"
}
attributes() { getfattr -h -d -e hex -m '^(security\.capability|system\.posix_acl_(access|default)|user\..*)$' -- "$1" | sed '1d; /^$/d'; }

# beside PATH SUFFIX: the new stack's own version of a file that the user's goes over, unless a run that
# stopped has put it there already.
beside() {
  local to=./${1##*/}$2 i=0 name
  [[ -n $2 ]] && there "$L/$1" || return 0
  name=$to
  while there "$name" || there "$G/${1%/*}/$name"; do
    ! same "$L/$1" "$name" || return 0
    name=$to.$((i += 1))
  done
  rm -rf "$W/beside"
  cp -a "$L/$1" "$W/beside"
  mv -T "$W/beside" "$name"
}

# put WHAT PATH FLAG: a copy from G to where decide says. One that finds something there that the plan
# didn't know of, or a link on its way, stays in G, and leftovers puts it aside.
put() {
  local n s=$G/$2 l=$L/$2
  in_place "$2" || return 0
  case $1 in
  new | folder)
    if ! folder "$s" || ! folder "$n"; then
      [[ $1 == folder ]] || there "$n" || mv -n -T "$s" "$n"
    elif stand "$R/${2#./}"; then
      like "$s" .
      [[ $1 == folder ]] || note settle "$(shown "$2"): the new system has made this folder too, and it has your owner, mode and attributes now"
    fi
    ;;
  log)
    if there "$n"; then
      ! twins "$s" "$n" || { rm -f "$s" && return 0; }
      unused "$n.previous" "$G/${2%/*}"
      n=$name
      printf '%s\0%s\0' "$2" "${2%/*}/${n#./}" | lines >> "$S/moved"
    fi
    mv -n -T "$s" "$n"
    ;;
  mode | given)
    [[ $1 == mode ]] || l=$n
    if regular "$n" && same "$l" "$n"; then
      rm -f "$W/mode"
      cp -a "$l" "$W/mode"
      like "$s" "$W/mode"
      mv -T "$W/mode" "$s"
      mv -T "$s" "$n"
    fi
    ;;
  edit)
    if ! there "$n" || same "$l" "$n"; then
      beside "$2" "$3"
      mv -T "$s" "$n"
    fi
    ;;
  mixed) mix "$2" "$3" ;;
  esac
}

# mix PATH FLAG: the user's part of a file and the machine's of the one that's there, n.
mix() {
  local s=$G/$1 l=$L/$1 f=$S/mixed/${1##*/} host
  if [[ $1 == "./$login" ]]; then
    if ! regular "$n"; then
      jq 'del(.proxies)' "$P/$login" > "$W/mix" 2>/dev/null || cat "$P/$login" > "$W/mix"
    else
      jq -s '(.[0] | del(.proxies)) + (.[1] | with_entries(select(.key == "proxies")))' "$P/$login" "$n" > "$W/mix" 2>/dev/null || return 0
      jq -e 'del(.proxies) == {}' "$n" > /dev/null 2>&1 || return 0
    fi
  else
    host=$(hostname_of "$R")
    : > "$W/theirs"
    : > "$W/mix"
    if regular "$n"; then
      # Whoever changed the user's part of the new one since it was made, it isn't the plan's to replace.
      machine "$n" "$host" > "$W/theirs"
      if regular "$l"; then machine "$l" "$host" > "$W/mix"; fi
      cmp -s "$W/theirs" "$W/mix" || return 0
      machine "$n" "$host" ours > "$W/theirs"
    fi
    cat "$f" "$W/theirs" > "$W/mix"
  fi
  beside "$1" "$2"
  cat "$W/mix" > "$s"
  mv -T "$s" "$n"
}

# settle: everything in G to its place. A link whose target isn't there waits for the second time, when
# all else is in place.
settle() {
  local what p flag to
  awk -F '\t' '$1 == "place" && $2 != "have" { print $2; print $3; print $4 }' "$S/decided" | names > "$W/in"
  while IFS= read -r -d '' what && IFS= read -r -d '' p && IFS= read -r -d '' flag; do
    there "$G/$p" || continue
    if [[ -n ${1-} && -L $G/$p ]]; then
      to=$(readlink "$G/$p")
      case $to in /*) to=$R$to ;; *) to=$R/${p#./} to=${to%/*}/$(readlink "$G/$p") ;; esac
      [[ -e $to ]] || continue
    fi
    put "$what" "$p" "$flag"
  done < "$W/in"
  leave
}

# into PATH: the shell stands in the folder below carried that PATH goes in. A folder that's made here is
# root's alone, as the one that it stands for may have been, and only such a folder of an earlier carry's
# gets more files. Any other one that's there was carried whole, for others to read or change, and stays.
into() {
  local c i name here=$C up=${1#./}
  if [[ $up == */* ]]; then up=${up%/*}; else up=''; fi
  [[ $laid != "$up" ]] || return 0
  stand "$C" || die "the folder for what's carried aside isn't where it was"
  c=$up
  while [[ -n $c ]]; do
    i=0 name=${c%%/*}
    until roots_own "./$name"; do
      there "./$name" || {
        mkdir -m 700 "./$name"
        break
      }
      name=${c%%/*}.$((i += 1))
    done
    here=$here/$name
    stand "$here" || die "a folder below carried changed as this script used it"
    if [[ $c == */* ]]; then c=${c#*/}; else c=''; fi
  done
  laid=$up
}
roots_own() { folder "$1" && [[ $(stat -c %u:%g:%a -- "$1") == 0:0:700 ]]; }
# lay FROM PATH: one copy to its place below carried, a folder with all that's in it.
lay() {
  local name to
  into "$2"
  unused "./${2##*/}"
  to=$at/${name#./}
  [[ $to == "$C/${2#./}" ]] || note aside "$(shown "$2"): it's $(shown "${to#"$R"/}"), as an earlier one was in its place"
  mv -T "$1" "$name"
}
settle_aside() {
  local p
  awk -F '\t' '$1 == "aside" { print $3 }' "$S/decided" | names > "$W/out"
  [[ ! -s $S/gone ]] || printf './var/lib/dpkg/status\0' >> "$W/out"
  while IFS= read -r -d '' p; do
    ! there "$A/$p" || lay "$A/$p" "$p"
  done < "$W/out"
  leave
  [[ -d $A ]] || return 0
  p=$(find -P "$A" -mindepth 1 ! -type d -print -quit)
  [[ -z $p ]] || die "a file didn't get to its place: ${p:0:300}"
  rm -rf "$A"
}

# leftovers: what's still in G found something in its place that the plan didn't know of, made since. A
# folder that's still there as a folder has its attributes from put, and any other one goes aside with
# all that's in it.
leftovers() {
  local p n
  : >> "$S/late"
  : >> "$S/late.tops"
  [[ -d $G ]] || mkdir -m 700 "$G"
  awk -F '\t' '$1 == "place" && ($2 == "new" || $2 == "folder") { print $3 }' "$S/decided" | names > "$W/in"
  while IFS= read -r -d '' p; do
    folder "$G/$p" || continue
    if in_place "$p" && folder "$n" && stand "$R/${p#./}"; then continue; fi
    late "$p"
  done < "$W/in"
  (cd "$G" && find -P . -mindepth 1 ! -type d -print0) > "$W/left"
  while IFS= read -r -d '' p; do late "$p"; done < "$W/left"
  leave
  rm -rf "$A" "$G"
  [[ -s $S/late ]] || return 0
  sort -zu "$S/late.tops" | lines > "$W/late"
  while IFS= read -r p; do
    note late "/${p#./}: the new system has made something of its own there since, so yours is in /var/lib/devvm/carried${p#.}"
  done < "$W/late"
  sort -zu "$S/late" | lines > "$W/late"
  awk -F '\t' -v OFS='\t' 'FILENAME == ARGV[1] { late[$0]; next } $3 in late { $1 = "aside"; $2 = "system" } { print }' "$W/late" "$S/decided" > "$S/decided.new"
  mv -T "$S/decided.new" "$S/decided"
}
# late PATH: one of those to carried, by way of A, as carried is another mount.
late() {
  (cd "$G" && find -P "$1" -print0) > "$S/late.one"
  rm -rf "$A"
  mkdir -m 700 "$A"
  copy data "$G" "$S/late.one" "$A"
  sync
  printf '%s\0' "$1" > "$W/ready"
  mv -T "$W/ready" "$S/late.ready"
  lay_late "$1"
}
# stopped_late: a run stopped after late had made a copy, and that one goes aside before anything else is
# settled, also when its place is free again.
stopped_late() {
  local p
  [[ -f $S/late.ready ]] || return 0
  IFS= read -r -d '' p < "$S/late.ready"
  lay_late "$p"
  leave
}
# lay_late PATH: what late copied is aside from here on.
lay_late() {
  cat "$S/late.one" >> "$S/late"
  printf '%s\0' "$1" >> "$S/late.tops"
  rm -rf "${G:?}/$1"
  ! there "$A/$1" || lay "$A/$1" "$1"
  sync
  rm -f "$S/late.ready"
}

# --- What a file alone doesn't do ---

# The user's own choices among alternatives, and the ones that they added.
alternatives() {
  has update-alternatives || return 0
  each_group choose
}
choose() {
  local n=$1 f=$2 new=$R/var/lib/dpkg/alternatives/$1 was=$M/dpkg/alternatives/$1 state link line cur='' i
  local slaves=() slinks=() choice prio args at best='' most=''
  regular "$was" || was=/dev/null
  exec 8< "$f"
  IFS= read -r state <&8 && IFS= read -r link <&8 || return 0
  while IFS= read -r line <&8 && [[ -n $line ]]; do
    slaves+=("$line")
    IFS= read -r line <&8 || return 0
    slinks+=("$line")
  done
  ! [[ -L $P/etc/alternatives/$n ]] || cur=$(readlink "$P/etc/alternatives/$n")
  while IFS= read -r choice <&8 && [[ -n $choice ]]; do
    IFS= read -r prio <&8 || return 0
    args=()
    for ((i = 0; i < ${#slaves[@]}; i++)); do
      IFS= read -r at <&8 || return 0
      [[ -z $at ]] || args+=(--slave "${slinks[i]}" "${slaves[i]}" "$at")
    done
    # What the group's link leads to when nobody chose, by the priorities.
    if [[ $prio =~ ^-?[0-9]+$ && -z $most ]] || [[ $prio =~ ^-?[0-9]+$ && $prio -gt $most ]] || [[ $prio == "$most" && $choice == "$cur" ]]; then most=$prio best=$choice; fi
    ! grep -qxF -- "$choice" "$was" || continue
    if regular "$new" && grep -qxF -- "$choice" "$new"; then continue; fi
    if [[ ! -e $R$choice ]] || ! update-alternatives --install "$link" "$n" "$choice" "$prio" ${args[@]+"${args[@]}"} >&2; then
      note alternatives "alternative $n: $choice was a choice of it, and isn't now"
    fi
  done
  # A link that somebody set by hand is a choice too, though dpkg didn't note it.
  [[ -n $cur ]] && [[ $state == manual || $cur != "$best" ]] || return 0
  [[ $(head -n 1 "$was") != manual || ! -L $L/etc/alternatives/$n || $(readlink "$L/etc/alternatives/$n") != "$cur" ]] || return 0
  if ! regular "$new" || ! grep -qxF -- "$cur" "$new" || ! update-alternatives --set "$n" "$cur" >&2; then
    note alternatives "alternative $n: you chose $cur, which the new system doesn't have"
  fi
}

# The shell of the VM's own user, whom devvm-init made anew, and root's.
shells() {
  local u was now
  regular "$P/etc/passwd" || return 0
  for u in root "$user"; do
    was=$(awk -F: -v u="$u" '$1 == u { print $7; exit }' "$P/etc/passwd")
    now=$(awk -F: -v u="$u" '$1 == u { print $7; exit }' "$R/etc/passwd")
    [[ -n $was && $was != "$now" ]] || continue
    if [[ -f $R$was && -x $R$was ]]; then
      awk -F: -v OFS=: -v u="$u" -v s="$was" '$1 == u { $7 = s } { print }' "$R/etc/passwd" > "$W/passwd"
      write "$R/etc/passwd" "$W/passwd"
    else
      note shells "user $u had the shell $was, which the new system doesn't have, so it's $now now"
    fi
  done
}

# Files for a new home that the old stack's /etc/skel didn't have, where the user's home has none. The
# user makes them, as a folder of the home can be a link of theirs.
skeleton() {
  local home f
  folder "$L/etc/skel" || return 0
  home=$(awk -F: -v u="$user" '$1 == u { print $6; exit }' "$R/etc/passwd")
  [[ $home == /* ]] && [[ -d $R$home ]] || return 0
  tr '\n\0' '\0\n' < "$M/etc-list" | sed -n '1~2{s/^[^ ]* [^ ]* [^ ]* //;p}' | tr '\n\0' '\0\n' | sort -z > "$W/skel.was"
  (cd "$L/etc" && find -P ./skel -mindepth 1 '(' -type f -o -type l ')' -print0) | sort -z | comm -z -23 - "$W/skel.was" > "$W/skel"
  while IFS= read -r -d '' f; do
    # shellcheck disable=SC2016  # the inner bash's own $
    runuser -u "$user" -- bash -euc '
      f=$1/$2
      [[ ! -e $f && ! -L $f ]] || exit 0
      mkdir -p "${f%/*}"
      cat > "$f.devvm-carry"
      [[ -z $3 ]] || chmod 755 "$f.devvm-carry"
      mv -n -T "$f.devvm-carry" "$f"
      rm -f "$f.devvm-carry"' - "$R$home" "${f#./skel/}" "$([[ ! -x $L/etc/$f ]] || echo x)" < "$L/etc/$f" ||
      note skeleton "$home/${f#./skel/}: the new stack has this file for a home, and it couldn't be made in yours"
  done < "$W/skel"
}

# What a package manager's triggers would do, and the files that chattr held, where each is now.
triggers() {
  local f p n was
  ! has ldconfig || ldconfig || note triggers "ldconfig failed, and sudo ldconfig runs it again"
  ! has update-ca-certificates || update-ca-certificates >&2 || note triggers "update-ca-certificates failed, and sudo update-ca-certificates runs it again"
  : >> "$S/moved"
  awk -F '\t' 'what == "moved" { if (FNR % 2) p = $0; else to[p] = $0; next }
    what == "decided" { if ($1 == "aside") aside[$3]; next }
    { print $1; print (($2 in aside) ? "aside" : ($2 in to) ? to[$2] : $2); print $2 }' what=moved "$S/moved" what=decided "$S/decided" what=flags "$S/flags" | names > "$W/flags"
  while IFS= read -r -d '' f && IFS= read -r -d '' p && IFS= read -r -d '' was; do
    if [[ $p != aside ]] && in_place "$p" && [[ -e $n && ! -L $n ]] && chattr "$f" "$n"; then continue; fi
    note triggers "$(shown "$was"): chattr $f was set on it, and isn't now"
  done < "$W/flags"
  leave
}

# Nothing runs from the daemons' data or settings while they change. held has what ran before.
daemons=(docker.socket docker.service containerd.service nix-daemon.socket nix-daemon.service)
booted() { has systemctl && [[ -d $R/run/systemd/system ]]; }
hold() {
  local u
  booted || return 0
  for u in "${daemons[@]}"; do
    ! systemctl is-active --quiet "$u" || grep -qxF "$u" "$S/held" 2>/dev/null || echo "$u" >> "$S/held"
  done
  systemctl stop "${daemons[@]}" 2>/dev/null || true
  for u in "${daemons[@]}"; do ! systemctl is-active --quiet "$u" || die "$u doesn't stop"; done
}
give_back() {
  local u
  booted && regular "$S/held" || return 0
  systemctl daemon-reload || true
  while IFS= read -r u; do systemctl start "$u" || log "$u doesn't start again"; done < "$S/held"
}

# Units that the user enabled are started, as the boot that would have done it was before they were here.
units() {
  local p u
  booted || return 0
  systemctl daemon-reload || true
  awk -F '\t' '$1 == "place" && $3 ~ /^\.\/etc\/systemd\/system\/[^\/]*\.wants\/[^\/]*$/ { print $3 }' "$S/decided" | names > "$W/units"
  while IFS= read -r -d '' p; do
    u=${p%.wants/*}
    systemctl is-active --quiet "${u##*/}" || continue
    # A package that isn't here has its own line, and its unit's link leads nowhere.
    u=$(readlink "$R/${p#./}") || continue
    [[ $u != /* || -e $R$u ]] || continue
    systemctl start "${p##*/}" || note units "${p##*/}: it's enabled and didn't start"
  done < "$W/units"
}

# step NAME: one of the steps above, once. A run that stopped in the middle of one does it again.
step() {
  [[ ! -f $S/did.$1 ]] || return 0
  rm -f "$S/named.$1"
  "$1"
  sync
  : > "$S/did.$1"
}

# finish: the last walk, the report, and what devvm reads. The mark that it's done is written last.
finish() {
  local f
  kinds
  walk
  # Something else in the VM can have taken a file away since.
  awk -F '\t' '$1 == "place" { print $3 }' "$S/decided" | names > "$W/in"
  while IFS= read -r -d '' f; do
    there "$R/${f#./}" || note finish "$(shown "$f"): it was brought here, and something has deleted it since"
  done < "$W/in"
  rm -f "$M/report"
  (umask 077 && : > "$M/report")
  for f in plan accounts settle aside late alternatives shells skeleton triggers units finish; do
    ! regular "$S/named.$f" || awk '!seen[$0]++' "$S/named.$f"
  done > "$M/report"
  {
    awk -F '\t' '{ n[$1]++; b[$1] += $5 * 512 } END { split("place aside dpkg again", k, " "); for (i = 1; i <= 4; i++) printf "devvm-carry %s %d %.0f\n", k[i], n[k[i]], b[k[i]] }' "$S/decided"
    echo "devvm-carry named $(wc -l < "$M/report" | tr -d ' ')"
    echo "devvm-carry done"
  } > "$S/result"
  sync
  give_back
  trap - EXIT
  mv -T "$S/result" "$M/carry.done"
  sync
}

ended() {
  local rc=$?
  trap - EXIT
  set +e
  give_back
  [[ $rc == 0 || $rc == "$no_room" ]] || ! full || {
    log "the VM's disk is full"
    rc=$no_room
  }
  exit "$rc"
}
# full: the disk has no room left, whichever command it was that failed for it.
full() {
  local free files
  free=$(df -P -k "$C" | awk 'NR == 2 { print $4 }')
  files=$(df -P -i "$C" | awk 'NR == 2 && $2 > 0 { print $4 }')
  { [[ $free =~ $num ]] && ((free < 1024)); } || { [[ $files =~ $num ]] && ((files < 256)); }
}

main() {
  arguments "$@"
  check
  # A run whose connection broke may still be at work.
  exec 9>> "$R/run/devvm-carry.lock"
  flock -w 60 9 || die "another run is still bringing this VM's files"
  if ! regular "$M/carry.done"; then
    trap ended EXIT
    [[ -f $S/planned ]] || plan
    rm -rf "$W"
    mkdir -m 700 "$W"
    hold
    step accounts
    [[ -f $S/staged ]] || stage
    step settle_aside
    if [[ ! -f $S/did.leftovers ]]; then
      stopped_late
      settle first
      # What installs the user's packages again goes here, so the links to their files have targets.
      settle
      step leftovers
    fi
    step alternatives
    step shells
    step skeleton
    step triggers
    step units
    finish
  fi
  rm -rf "$S"
  cat "$M/carry.done"
}

# The only command, and the last line: bash runs what it has read of standard input, also when the
# connection breaks in the middle of a line.
main "$@"

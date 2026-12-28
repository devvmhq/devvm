#!/bin/bash
# carry.sh, as root in a slim VM that has moved to another stack: it brings what the user had in the old
# system layer, which the shim set aside at /var/lib/devvm/previous, to the new one, by the records that
# prepare.sh made of the old stack. design.md's "Carrying a VM's own files" says what goes where. devvm
# sends it on standard input:
#
#   bash -s -- user=NAME [close]
#
#   user   the VM's own user, the one that devvm logs in as
#   close  wait for no package any longer: the files of those that still wait go aside
#
# Every path in previous gets one of four kinds, in /var/lib/devvm/move/kinds: place, it's in the new
# system now; aside, it couldn't be and is below /var/lib/devvm/carried; dpkg, it's a file of a package or
# of a stack, as they had it, or the mark of a deleted one; and again, the system makes it again. What
# can't be settled is put aside, and move/report names it. No file is ever left out for its time alone.
# The user's packages are installed again, and until the source of one answers, its files have a fifth
# kind, wait: they're in previous alone.
#
# It first plans all of it and changes nothing. Then it copies what it brings to folders of its own, and
# renames each file from there to its place, so a run that stops anywhere leaves no half of a file, and
# the next one goes on from there without touching what's in its place already. Standard output is for
# devvm: "devvm-carry KIND PATHS BYTES" for each kind, "devvm-carry waiting PACKAGES", "devvm-carry named
# LINES" of the report, and last "devvm-carry done". The carry is whole only when that line is there and
# it exits 0, as a script that arrives cut short can exit 0 too, having changed nothing. While packages
# wait, previous has to stay, and each later run tries those alone. A run after one that left none
# waiting says the same again and does nothing. It exits 79 when the VM's disk hasn't the room, and 1 for
# anything else that's wrong.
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
# A file below /etc that's bigger than this many KiB isn't hashed. The tests' harness can make it smaller.
big=65536
if [[ -n ${DEVVM_SLIM_TEST-} && ${DEVVM_CARRY_BIG-} =~ $num ]]; then big=$DEVVM_CARRY_BIG; fi

log() { echo "devvm-carry: $*" >&2; }
die() {
  log "$*"
  exit 1
}
there() { [[ -e $1 || -L $1 ]]; }
folder() { [[ -d $1 && ! -L $1 ]]; }
regular() { [[ -f $1 && ! -L $1 ]]; }
entry() { [[ -L $1 ]] || regular "$1"; } # what the record of /etc has: a regular file or a link
has() { command -v "$1" > /dev/null; }

# A name can hold any byte but NUL, so lists of them end in NUL. awk can't read those, so for it each is a
# line, with %, a tab and a newline written as %25, %09 and %0A.
lines() { sed -z 's/%/%25/g; s/\t/%09/g; s/\n/%0A/g' | tr '\0' '\n'; }
names() { tr '\n' '\0' | sed -z 's/%09/\t/g; s/%0A/\n/g; s/%25/%/g'; }

# note STEP LINE: a line of the report. Each step keeps its own, and starts them again when it runs again.
note() { printf '%s\n' "$2" >> "$S/named.$1"; }

user='' close=''
arguments() {
  local a
  for a; do
    case $a in
    user=*) user=${a#*=} ;;
    close) close=1 ;;
    *) die "not an argument: $a" ;;
    esac
  done
  [[ $user =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || die "no user= name"
}

# check: that this is a VM that moved, with all that the plan is made from, and tools that lose nothing.
# BusyBox's tar would drop every attribute and exit 0.
first_boot='' native=''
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
  native=$(dpkg --print-architecture) && [[ -n $native ]] || die "dpkg doesn't say which architecture the VM has"
}

# --- The plan ---

# list TREE [FIND'S EXPRESSION…]: each path below TREE, a folder before what's in it, as two of awk's
# lines: "TYPE MODE UID GID SIZE BLOCKS CHANGED DEVICE PATH", and a link's target or nothing. They're in the
# order of their names, what's in a folder right after it and before the name after it, whatever order a
# folder has them in, as the plan's order is that of what the carry does and says: each path is sorted with
# a slash as byte 1, the lowest that a line of awk's has, and a byte 1 or 2 of a name has a 2 before it.
list() {
  local top=$1
  shift
  (cd "$top" && find -P . -mindepth 1 "$@" -printf '%y %m %U %G %s %b %C@ %D %p\0%l\0') | lines |
    awk 'NR % 2 { p = $0; next } { k = p; for (i = 0; i < 8; i++) sub(/^[^ ]* /, "", k); gsub(/\002/, "\002\002", k); gsub(/\001/, "\002\001", k); gsub(/\//, "\001", k); print k "\t" p "\t" $0 }' |
    sort -t $'\t' -k 1,1 | awk -F '\t' '{ print $2; print $3 }'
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
# sha256sum and md5sum change a name that isn't UTF-8, so an answer is matched by its place. A caller that
# reads a failure, as for a file that went while it was read, runs it where errexit is off, so each step says
# its own.
hashes() {
  names < "$2" > "$W/list" || return 1
  [[ -s $W/list ]] || return 0
  (cd "$1" && xargs -0 "$3" -z -- < "$W/list") | lines | sed 's/ .*//' > "$W/hashes" || return 1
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
# KEY is the package's name in dpkg's own files, which has the architecture for some. status and image are
# where the old system's packages and the old stack's are listed.
status='' image=''
# shellcheck disable=SC2016  # awk's own $
# leads: the path, as these lists have it, that the link at path p leads to.
leads='function leads(p, to, a, b, n, m, i, out) {
      if (to !~ /^\//) { sub(/\/[^\/]*$/, "", p); to = substr(p, 2) "/" to }
      n = split(to, a, "/"); m = 0
      for (i = 1; i <= n; i++) { if (a[i] == "..") { if (m) m-- } else if (a[i] != "" && a[i] != ".") b[++m] = a[i] }
      out = "."; for (i = 1; i <= m; i++) out = out "/" b[i]
      if (out ~ /^\.\/(bin|sbin|lib[0-9a-z]*)(\/|$)/) out = "./usr" substr(out, 2)
      return out
    }'
# shellcheck disable=SC2016  # awk's own $
whole='function whole(p) { sub(/\/+$/, "", p); if (p ~ /^\/(bin|sbin|lib[0-9a-z]*)(\/|$)/) p = "/usr" p; gsub(/%/, "%25", p); gsub(/\t/, "%09", p); return "." p }'
packages() {
  local d=$P/var/lib/dpkg o=$M/dpkg f n lists=() sums=() diverted=$M/dpkg/diversions new=$L/var/lib/dpkg/status
  status=$M/dpkg/status image=$P/usr/share/devvm/image-packages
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
  : > "$W/states"
  awk -v states="$W/states" "$whole"'
    function field(line) { sub(/^[^:]*: */, "", line); return line "" }
    function entry() {
      if (name != "") {
        if (state != "installed" && state != "config-files") version = ""
        v[what, name ":" arch] = version; st[what, name ":" arch] = state
        if (!((what, name) in v) || state == "installed") { v[what, name] = version; st[what, name] = state }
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
    kind == "image" { if ($4 == "installed") { v["old", $1 ":" $2] = v["old", $1] = $3 ""; st["old", $1 ":" $2] = st["old", $1] = $4 } next }
    kind == "diverted" { d[FNR % 3] = $0; if (FNR % 3 == 0) { to[whole(d[1])] = whole(d[2]); by[whole(d[1])] = d[0] } next }
    FNR == 1 { start() }
    kind == "sums" { md5[at(whole("/" substr($0, 35))), key] = substr($0, 1, 32); next }
    FNR == 1 { print key, pkg, (("was", key) in v && v["was", key] != "" ? v["was", key] : "-"), (known(key, "old") || known(key, "new") ? "yes" : "no") > states }
    $0 != "/." { p = at(whole($0)); print p "\t" key "\t" ((p in md5c) ? md5c[p] "\tconf" : ((p, key) in md5 ? md5[p, key] : "-") "\t-") }
    ' what=was "$status" what=old "$o/status" what=new "$new" what=x /dev/null what='' kind=image "$image" \
    kind=diverted "$diverted" kind=sums ${sums[@]+"${sums[@]}"} kind=lists ${lists[@]+"${lists[@]}"} > "$W/files" ||
    die "can't read the old system's packages"
  find -P "$o/info" -maxdepth 1 -name '*.list' -type f -exec cat {} + | awk "$whole"' $0 != "/." { print whole($0) }' > "$W/stack-files"
}

# entries FILE: the packages in one of dpkg's status files, each as "ID STATE WANT VERSION". ID is what apt
# calls it, its name, with :ARCH after that for another architecture than the VM's own. One whose name,
# architecture or version dpkg wouldn't take isn't there, as they go to apt.
entries() {
  awk -v native="$native" '
    function entry() {
      if (name ~ /^[a-z0-9][a-z0-9+.-]*$/ && arch ~ /^[a-z0-9][a-z0-9-]*$/ && version ~ /^([A-Za-z0-9][A-Za-z0-9.+:~-]*)?$/)
        print name (arch == native || arch == "all" ? "" : ":" arch), state, want, (version == "" ? "-" : version)
      name = arch = version = state = want = ""
    }
    /^Package: / { name = $2 }
    /^Architecture: / { arch = $2 }
    /^Version: / { version = $2 }
    /^Status: / { want = $2; state = $4 }
    $0 == "" { entry() }
    END { entry() }' "$1"
}
# automatic FILE: the IDs of the packages that apt notes nobody asked for by name, from its own record.
automatic() {
  ! regular "$1" || awk -v native="$native" '
    /^Package: / { name = $2 }
    /^Architecture: / { arch = $2 }
    /^Auto-Installed: 1/ { print name (arch == native || arch == "all" ? "" : ":" arch) }' "$1"
}

# wishes: what the user did with packages, which installs does again, and what becomes of their files:
#   S/packages  "RANK WHAT ID VERSION HOLD MARK", sorted by RANK, the order in which one package gives way
#               to another. VERSION is the one that the VM had, HOLD is hold when the user held it, and MARK
#               is what apt has to note of it, auto or manual. WHAT is
#     remove, purge  the stack has it, and the user removed it, and its settings too for purge
#     want           the user installed it, or asked by name for one that this stack has no more
#     hold           the stack has it at another version than the one the user held it at
#     up             the stack has it, and the user had another version
#     keep           the stack has that version, and it's only marked or held
#     rc             the user installed it and removed it again, but not its settings
#     dropped        the user upgraded it, and the stack has it no more
#   S/keys      "KEY ID VERSION HOLD STATE" for each package of W/states that dpkg can't give back as it was
# In W/states, BACK is want for one whose settings come before it does, as for one that was removed.
wishes() {
  local marks=$P/var/lib/apt/extended_states
  regular "$marks" || marks=$M/extended_states
  entries "$status" > "$W/was"
  entries "$M/dpkg/status" > "$W/was.old"
  entries "$L/var/lib/dpkg/status" > "$W/was.new"
  automatic "$marks" > "$W/auto"
  automatic "$M/extended_states" > "$W/auto.old"
  automatic "$L/var/lib/apt/extended_states" > "$W/auto.new"
  awk -v W="$W" -v S="$S" -v image="$image" -v native="$native" '
    function read(f, st, wa, ve, line, a) { while ((getline line < (W "/" f)) > 0) { split(line, a, " "); st[a[1]] = a[2]; wa[a[1]] = a[3]; ve[a[1]] = a[4] "" } }
    function set(f, to, line) { while ((getline line < (W "/" f)) > 0) to[line] = 1 }
    function put(rank, what, id, mark) { did[id] = what; print rank, what, id, wv[id], (id in held ? "hold" : "-"), mark > (S "/packages") }
    BEGIN {
      printf "" > (S "/packages"); printf "" > (S "/keys")
      read("was", ws, ww, wv); read("was.old", os, ow, ov); read("was.new", ns, nw, nv)
      set("auto", wauto); set("auto.old", oauto); set("auto.new", nauto)
      for (id in os) known[id] = 1
      while ((getline line < image) > 0) {
        split(line, a, " "); id = a[1] (a[2] == native || a[2] == "all" ? "" : ":" a[2])
        if (a[4] == "installed") { os[id] = a[4]; ov[id] = a[3] "" }
      }
      for (id in ns) if (ns[id] == "installed") have[id] = 1
      for (id in os) if (os[id] == "installed") had[id] = 1
      for (id in ws) {
        if (ws[id] == "config-files" && !(id in ns) && !(id in had)) put(9, "rc", id, "-")
        if (ws[id] == "not-installed" || ws[id] == "config-files" || ws[id] == "half-installed") continue
        is[id] = 1
        if (ww[id] == "hold" && !((id in ow) && ow[id] == "hold")) held[id] = 1
        mine = !(id in had); named = !(id in wauto) && (id in oauto) && (id in known)
        if (!(id in have)) {
          if (mine || named || (id in held)) put(id in held ? 2 : id in wauto ? 5 : 4, "want", id, id in wauto ? "auto" : "manual")
          else if (wv[id] != ov[id]) put(9, "dropped", id, "-")
          continue
        }
        mark = (mine ? !(id in wauto) : named) || !(id in nauto) ? "manual" : "auto"
        if ((id in held) && wv[id] != nv[id]) put(2, "hold", id, mark)
        else if (wv[id] != nv[id] && (mine || wv[id] != ov[id])) put(3, "up", id, mark)
        else if ((id in held) || (mark == "manual" && (id in nauto))) put(9, "keep", id, mark)
      }
      for (id in have) if ((id in had) && !(id in is)) { if (!(id in wv)) wv[id] = "-"; put(1, (id in ws) && ws[id] == "config-files" ? "remove" : "purge", id, "-") }
      while ((getline line < (W "/states")) > 0) {
        split(line, a, " "); key = a[1]; id = key; arch = key
        if (sub(/^[^:]*:/, "", arch) && arch == native) sub(/:.*/, "", id)
        if (!(id in ws)) for (n in ws) if (index(n, a[2] ":") == 1) id = n
        what = (id in did) ? did[id] : ""
        if (what == "want" || what == "rc") a[4] = "want"
        else if (what == "hold") a[4] = "no"
        print a[1], a[2], a[3], a[4] > (W "/states.new")
        if (a[4] != "yes") print key, id, a[3], (id in held ? "hold" : "-"), ((id in ws) ? ws[id] : "-") > (S "/keys")
      }
    }' < /dev/null || die "can't tell which packages are the user's"
  sort -k 1,1n -k 3,3 "$S/packages" > "$W/packages"
  cat "$W/packages" > "$S/packages"
  [[ ! -f $W/states.new ]] || mv -T "$W/states.new" "$W/states"
}

# signers: the files that the user's sources are checked with, as they name them.
signers() {
  local f
  for f in "$P/etc/apt/sources.list" "$P"/etc/apt/sources.list.d/*; do
    ! regular "$f" || awk "$whole"'
      { sub(/#.*/, "") }
      /^[Ss]igned-[Bb]y:/ { for (i = 2; i <= NF; i++) if ($i ~ /^\//) print whole($i) }
      match($0, /signed-by=[^] ]*/) { n = split(substr($0, RSTART + 10, RLENGTH - 10), a, ","); for (i = 1; i <= n; i++) if (a[i] ~ /^\//) print whole(a[i]) }' "$f"
  done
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
  # read everything in a home, such as a folder that a program of the user's has mounted there. Those of the
  # home are sorted, as the report names them in this order.
  {
    awk 'NR % 2 { print "passwd " $3; print "group " $4 }' "$W/previous"
    ! folder "$R/home" || (cd "$R/home" && find -P . -xdev -ignore_readdir_race -mindepth 1 -printf 'passwd %U\ngroup %G\n' | sort -u) || : > "$S/unread"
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
  wishes
  signers > "$W/signers"
  each_group links_of > "$W/choices"
  settle_mixed > "$W/mixed.list"
  : > "$W/ucf"
  for f in "$M/ucf" "$P/var/lib/ucf"; do ! regular "$f/hashfile" || cat "$f/hashfile" >> "$W/ucf"; done
  # What dpkg was told by hand is in its own folder, which the new system has another of.
  : > "$W/told"
  for f in statoverride diversions; do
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
  decide "$emptied" "$passwd" "$group" > "$S/decided" || die "the plan can't be made"
  kinds
  walk
  room "$S/decided"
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
# and of one that goes aside, system or data, the form of its copy. A path that waits for its package has
# that one's KEY for its FLAG, and its WHAT is info when it's one of dpkg's own files of it. resolve then
# makes it dpkg, again or aside. A new one's FLAG is package when it's a package's settings, a folder that
# it set up, or a source that apt has it from, which all come before the package does.
decide() {
  awk -v W="$W" -v S="$S" -v first="$first_boot" -v emptied="$1" -v passwd="$2" -v group="$3" -v R="$R" -v L="$L" "$leads"'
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
      # The lists that the packages here make of themselves.
      if (p ~ /^\.\/(usr\/share\/info\/dir(\.old)?|var\/lib\/pam\/(seen|account|auth|password|session|session-noninteractive))$/) return 1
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
      if (p in pkg && back[pkg[p]] == "want" && (own[p] != "root:root" || mode[p] != "755" || given(attr[p]) != "")) return out(p, "place", "new", "package")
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
      if (t[p] == "f" && p in conf && md5[p] == conf[p]) return ahead(p) ? 0 : a_package(p)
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
      if (back[pkg[p]] != "yes") return out(p, "wait", "system", pkg[p])
      if (lt[p] == t[p] && !held(p, lmode, lown, lattr))
        return aside(p, "it was " as_said(p, own, mode, attr, lattr) ", and the new stack has it as " as_said(p, lown, lmode, lattr, attr))
      out(p, "dpkg", "-")
    }
    # Whether p is in place before its package is, and nothing is there: dpkg takes a file of settings that
    # isn\047t there for one that the user deleted, and apt needs its sources and their keys.
    function ahead(p) {
      if (!(p in pkg) || back[pkg[p]] != "want" || lt[p] != "" || nt[p] != "") return 0
      if (!(p in conf) && !(p in signers) && p !~ /^\.\/etc\/apt\/(sources\.list|trusted\.gpg|keyrings|preferences|auth\.conf)/) return 0
      out(p, "place", "new", "package")
      return 1
    }

    # A link where a package ships something, most often a folder that the user moved elsewhere: it leads to
    # what no package has. dpkg goes by the one that\047s there, so it\047s in place before the package is.
    function moved(p, to) {
      if (t[p] != "l" || !(p in pkg) || back[pkg[p]] != "want") return 0
      to = leads(p, target[p])
      # A link to /dev/null, or into the kernel\047s or a boot\047s folders, holds no files of anyone\047s. It\047s the
      # package\047s own, unless the package has a file with a sum there: then the user masked it, as with a unit.
      if (to ~ /^\.\/(dev|proc|sys|run|tmp)(\/|$)/) return sum5[p] != "" && sum5[p] != "-"
      return theirs(to) || !(to in pkg || old_stacks(to))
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
      if (ahead(p)) return
      if (p in conf) return t[p] == "f" && md5[p] == conf[p] ? a_package(p) : mine(p)
      if (moved(p) && !as_lowers(p)) return lt[p] == "" && nt[p] == "" ? out(p, "place", "new", "package") : aside(p, "it isn\047t as its package " pkg[p] " had it")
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
      set(W "/deleted", deleted); set(W "/owned", owned); set(W "/stack-files", shipped); set(W "/choices", choices); set(W "/told", told); set(W "/signers", signers)
      while ((getline line < (W "/etc-sums")) > 0) osum["./etc" substr(line, 68)] = substr(line, 1, 64)
      while ((getline line < (W "/etc-list")) > 0) {
        split(line, a, " "); p = line; sub(/^[^ ]* [^ ]* [^ ]* /, "", p); p = "./etc" substr(p, 2); getline line < (W "/etc-list")
        otype[p] = a[1]; omode[p] = a[2] ""; oown[p] = a[3] ""; otarget[p] = line ""
      }
      while ((getline line < (W "/states")) > 0) { split(line, a, " "); back[a[1]] = a[4] }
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
        if (p in lazy && !(p in placed)) {
          if (p in waits) out(p, "wait", "system", waits[p])
          else out(p, p in setaside ? "aside" : remade(p) ? "again" : "dpkg", p in setaside ? "system" : "-")
        }
        if (kinds[p] == "wait") waits[parent(p)] = flags[p]
        if (kinds[p] == "place" && whats[p] != "have") placed[parent(p)] = 1
        if (kinds[p] == "aside") setaside[parent(p)] = 1
      }
      for (i = 1; i <= n; i++) {
        p = order[i]
        # The records of a package that nothing gives back go with its files.
        if (p ~ /^\.\/var\/lib\/dpkg\/info\// && !(p in deleted)) { k = substr(p, 21); sub(/\.[^.]*$/, "", k); if (k in back && back[k] != "yes") out(p, "wait", "info", k) }
        if (p in told) out(p, "aside", "system") # rules names it, if the new system lacks any
        if (match(attr[p], /trusted\.overlay\.protattr=0x[0-9a-f]*/)) {
          v = substr(attr[p], RSTART + 27, RLENGTH - 27); f = (v ~ /^(..)*69/ ? "i" : "") (v ~ /^(..)*61/ ? "a" : "")
          if (kinds[p] == "aside" || kinds[p] == "again") say(p, "chattr +" f " was set on it, and isn\047t now")
          else print "+" f "\t" p > (S "/flags")
        }
        print kinds[p] "\t" whats[p] "\t" p "\t" flags[p] "\t" blocks[p]
      }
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
  tr '\n\0' '\0\n' < "$M/kinds" | sed 's/^\(place\|aside\|dpkg\|again\|wait\) //' | tr '\n\0' '\0\n' | sort -z > "$W/kept"
  if ! cmp -s "$W/walked" "$W/kept"; then
    p=$(comm -z -3 "$W/walked" "$W/kept" | lines | awk 'NR == 1 { print substr($0, 1, 300) }')
    die "a path of the previous system has no kind, or more than one: $p"
  fi
}

# room DECIDED: the copies fit on the disk beside what they're copies of.
room() {
  local need free files left
  read -r need files <<< "$(awk -F '\t' '($1 == "place" && $2 != "have") || $1 == "aside" || $1 == "wait" { b += $5 / 2 + 4; f++ } END { printf "%.0f %d", b + 65536, f + 1024 }' "$1")"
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

# whole_file FROM TO: a copy of FROM, with all that it has, put in place of TO at once, by way of W, which is on
# the same file system and which every run empties first, so a stop leaves no half of TO and nothing beside it.
whole_file() {
  rm -rf "$W/whole"
  cp -a "$1" "$W/whole"
  mv -T "$W/whole" "$2"
}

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
  # What the data copy put in a folder that the system one had made changed that folder's time, which it gets back.
  awk -F '\t' '$1 == "aside" && $2 == "system" { first[$3] } $1 == "aside" && $2 == "data" { up = $3; sub(/\/[^\/]*$/, "", up); if ((up in first) && !(up in did)) { did[up]; print up } }' "$S/decided" | names > "$W/in"
  while IFS= read -r -d '' p; do touch -m -r "$P/$p" "$A/$p"; done < "$W/in"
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
  # S/beside has it before it's there, so the record of /etc doesn't take it for the user's after a stop.
  { printf '%s\0' "${1%/*}/${name#./}" | lines && printf '%s\0' "$1" | lines; } | paste - - >> "$S/beside"
  sync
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
      [[ $1 == new ]] || return 0
      if ! there "$n"; then
        joins "$2"
        mv -n -T "$s" "$n"
      elif ! folder "$s" && twins "$s" "$n"; then # a package made it as it was
        rm -f "$s"
      fi
    elif stand "$R/${2#./}"; then
      like "$s" .
      [[ $1 == folder ]] || note settle "$(shown "$2"): the new system has made this folder too, and it has your owner, mode and attributes now"
    fi
    ;;
  log)
    if there "$n"; then
      if twins "$s" "$n"; then
        rm -f "$s"
        return 0
      fi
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
      joins "$2"
      mv -T "$s" "$n"
    fi
    ;;
  mixed) mix "$2" "$3" ;;
  esac
}

# mix PATH FLAG: the user's part of a file and the machine's of the one that's there, n.
mix() {
  local s=$G/$1 l=$L/$1 f=$S/mixed/${1##*/} host
  # Something else than a file there, such as a link that the user made, isn't the plan's to replace either.
  if there "$n" && ! regular "$n"; then return 0; fi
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
  # G's copy is the old system's file until the mix is whole in its place, so a run that stops loses neither.
  rm -f "$W/mixed"
  cp -a "$s" "$W/mixed"
  cat "$W/mix" > "$W/mixed"
  mv -T "$W/mixed" "$s"
  joins "$1"
  mv -T "$s" "$n"
}
# joins PATH: once /etc is copied for the scripts, what settle puts in place there is listed in S/put before it
# goes, so joined_etc adds it to that copy.
joins() {
  if [[ -d $S/etc ]]; then printf '%s\0' "$1" >> "$S/put"; fi
}

# settle [first]: everything in G to its place. The first time, before the packages, a link comes after all
# else, once what it leads to is there. One that leads nowhere waits for the second time, when the packages
# are in place too, as a package's script can fail on it. Those that enable a unit don't wait, since the
# package that has the unit goes by them.
settle() {
  local what p flag to more=${1:+yes}
  awk -F '\t' '$1 == "place" && $2 != "have" { print $2; print $3; print $4 }' "$S/decided" | names > "$W/in"
  while IFS= read -r -d '' what && IFS= read -r -d '' p && IFS= read -r -d '' flag; do
    there "$G/$p" || continue
    if [[ -n ${1-} && -L $G/$p && $p != ./etc/systemd/* ]]; then
      printf '%s\0%s\0%s\0' "$what" "$p" "$flag" >&7
    else
      put "$what" "$p" "$flag"
    fi
  done < "$W/in" 7> "$W/links"
  # A link can lead to another one.
  while [[ -n $more ]]; do
    more=''
    while IFS= read -r -d '' what && IFS= read -r -d '' p && IFS= read -r -d '' flag; do
      [[ -L $G/$p ]] || continue
      to=$(readlink "$G/$p")
      case $to in /*) to=$R$to ;; *) to=$R/${p#./} to=${to%/*}/$(readlink "$G/$p") ;; esac
      [[ -e $to ]] || continue
      put "$what" "$p" "$flag"
      [[ -L $G/$p ]] || more=yes
    done < "$W/links"
  done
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
# spot PATH: the shell stands where a copy of PATH goes below carried, name is its name there, and to its path.
spot() {
  into "$1"
  unused "./${1##*/}"
  to=$at/${name#./}
}
# lay FROM PATH: one copy to its place below carried, a folder with all that's in it.
lay() {
  local name to
  spot "$2"
  [[ $to == "$C/${2#./}" ]] || note aside "$(shown "$2"): it's $(shown "${to#"$R"/}"), as an earlier one was in its place"
  mv -T "$1" "$name"
}
settle_aside() {
  awk -F '\t' '$1 == "aside" { print $3 }' "$S/decided" | names > "$W/out"
  lay_all "$W/out"
}
# lay_all LIST [one]: the copies in A of LIST's paths, a folder before what's in it, to their places below
# carried. With one, what's in a folder that's there already for single files goes there one by one.
lay_all() {
  local p
  while IFS= read -r -d '' p; do
    there "$A/$p" || continue
    if [[ -n ${2-} ]] && folder "$A/$p" && roots_own "$C/${p#./}"; then continue; fi
    lay "$A/$p" "$p"
  done < "$1"
  leave
  [[ -d $A ]] || return 0
  # The first by name, so the line names the same one whatever order A's folders have.
  find -P "$A" -mindepth 1 ! -type d -print0 | sort -z > "$W/stray"
  if [[ -s $W/stray ]]; then
    IFS= read -r -d '' p < "$W/stray"
    die "a file didn't get to its place: ${p:0:300}"
  fi
  rm -rf "$A"
}

# leftovers: what's still in G found something in its place that the plan didn't know of, made since. A
# folder that's still there as a folder has its attributes from put, and any other one goes aside with
# all that's in it.
leftovers() {
  local p n to
  : >> "$S/late"
  : >> "$S/late.tops"
  [[ -d $G ]] || mkdir -m 700 "$G"
  awk -F '\t' '$1 == "place" && ($2 == "new" || $2 == "folder") { print $3 }' "$S/decided" | names > "$W/in"
  while IFS= read -r -d '' p; do
    folder "$G/$p" || continue
    if in_place "$p" && folder "$n" && stand "$R/${p#./}"; then continue; fi
    late "$p"
  done < "$W/in"
  # By name, as their order is that of the lines that lay says, and of S/late.
  (cd "$G" && find -P . -mindepth 1 ! -type d -print0) | sort -z > "$W/left"
  while IFS= read -r -d '' p; do
    # A file of settings that was to go in place before its package, as the package shipped it, is the package's.
    if [[ $p == ./etc/* ]] && ahead_as_shipped "$p"; then
      rm -f "$G/$p"
      continue
    fi
    late "$p"
  done < "$W/left"
  leave
  rm -rf "$A" "$G"
  [[ -s $S/late ]] || return 0
  sort -u "$S/late.tops" > "$W/late"
  while IFS=$'\t' read -r p to; do
    note late "/${p#./}: the new system has made something of its own there since, so yours is in /var/lib/devvm/carried${to#.}"
  done < "$W/late"
  sort -zu "$S/late" | lines > "$W/late"
  awk -F '\t' -v OFS='\t' 'FILENAME == ARGV[1] { late[$0]; next } $3 in late { $1 = "aside"; $2 = "system" } { print }' "$W/late" "$S/decided" > "$S/decided.new"
  mv -T "$S/decided.new" "$S/decided"
}
# late PATH: one of those to carried, by way of A, as carried is another mount. S/late.one lists what it has by
# name, as S/late keeps it. The copy goes by find's own order, which has what's in a folder together: tar gives a
# folder its time at the first path outside it, and by name a-b comes between a and a/x.
late() {
  (cd "$G" && find -P "$1" -print0) > "$W/late.list"
  sort -z "$W/late.list" > "$S/late.one"
  rm -rf "$A"
  mkdir -m 700 "$A"
  copy data "$G" "$W/late.list" "$A"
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
# lay_late PATH: what late copied is aside from here on. S/late.tops has a line of PATH and of the copy's place
# below carried, which the report names. S/late.place has that line before the copy goes there, so a run that
# goes on after a stop, and finds the copy gone from A, knows where it went.
lay_late() {
  local name to
  cat "$S/late.one" >> "$S/late"
  rm -rf "${G:?}/$1"
  if there "$A/$1"; then
    spot "$1"
    printf '%s\0%s\0' "$1" "./${to#"$C"/}" | lines | paste - - > "$S/late.place"
    sync
    lay "$A/$1" "$1"
  fi
  cat "$S/late.place" >> "$S/late.tops"
  sync
  rm -f "$S/late.ready"
}

# --- Packages ---

# manage COMMAND ARG…: a command of apt's or dpkg's that can change the system, or can take long. What it
# says is in W/said and at the end of move/packages.log. Nothing can ask, as there's nobody to answer. A
# service that it starts can outlive this script, so it gets neither its lock nor its output. A disk that
# fills up is no package's fault, so it ends the run, and the next one tries them all again. Each caller reads
# its status, so it runs where errexit is off, and its own steps end the run when they fail.
manage() {
  local rc=0
  printf '\n# %s\n' "$*" >> "$M/packages.log" || die "can't write to move/packages.log"
  env DEBIAN_FRONTEND=noninteractive UCF_FORCE_CONFFOLD=1 NEEDRESTART_SUSPEND=1 APT_LISTCHANGES_FRONTEND=none \
    timeout -k 60 3600 "$@" < /dev/null > "$W/said" 2>&1 9>&- || rc=$?
  cat "$W/said" >> "$M/packages.log" || die "can't write to move/packages.log"
  if [[ $rc != 0 ]] && { grep -q '^\(E:\|dpkg:\| \).*\(No space left on device\|Disk quota exceeded\|enough free space in\)' "$W/said" || full; }; then
    rm -f "$S/banned" || die "can't clear the list of the packages that failed"
    no_room "the VM's disk filled up as its packages were installed"
  fi
  return "$rc"
}
# spoken: the first error in W/said, on one line that fits the report.
spoken() {
  awk '/^(E|dpkg|dpkg-[a-z]+): / && !on { on = 1; out = $0; next } on && /^ / { out = out $0; next } on { exit } END { gsub(/[ \t]+/, " ", out); print substr(out, 1, 300) }' "$W/said" |
    tr -c '[:print:]\n' ' '
}
newer() { dpkg --compare-versions "$1" gt "$2"; }

# apt reads the user's settings, and then these. Their hooks don't run, as the program of one may not be
# here yet, and apt fails on that.
apt_settings() {
  mkdir -p "$R/var/cache/apt/devvm-carry"
  cat > "$W/apt.conf" << EOF
#clear DPkg::Pre-Invoke;
#clear DPkg::Post-Invoke;
#clear DPkg::Pre-Install-Pkgs;
#clear APT::Update::Pre-Invoke;
#clear APT::Update::Post-Invoke;
#clear APT::Update::Post-Invoke-Success;
#clear AptCli::Hooks;
#clear Binary::apt-get;
#clear Binary::apt-cache;
#clear DPkg::Options;
#clear Acquire::Languages;
Acquire::Languages "none";
DPkg::Options { "--no-force-confnew"; "--no-force-confmiss"; "--no-force-confask"; "--force-confold"; };
DPkg::Use-Pty "false";
DPkg::Lock::Timeout "60";
Dir::Cache::archives "$R/var/cache/apt/devvm-carry/";
APT::Install-Recommends "false";
APT::Install-Suggests "false";
APT::Get::AutomaticRemove "false";
APT::Get::Assume-Yes "true";
APT::Color "false";
Acquire::Retries "1";
Acquire::http::Timeout "20";
Acquire::https::Timeout "20";
EOF
}
# apt_get ARG…: it waits while another apt has a lock, such as one that a stopped run had started, since
# apt waits by itself for dpkg's locks alone.
apt_get() {
  local rc until=$((SECONDS + 300))
  while :; do
    rc=0
    manage apt-get -c "$W/apt.conf" "$@" || rc=$?
    if [[ $rc = 0 || $SECONDS -ge $until ]] || ! grep -q '^E: Could not get lock ' "$W/said"; then return "$rc"; fi
    sleep 2
  done
}
configure() { manage dpkg --no-force-confnew --no-force-confmiss --no-force-confask --force-confold --configure -a; }

# ready: dpkg is nobody else's, and what a run that stopped had begun is ended: what its install left halfway
# goes, and comes again, since the script that it was at may be one that hangs; or down says why not. Another
# program can be at work with dpkg, such as what that run had started. The tests' harness can make it try
# fewer times, at once. It answers in down rather than by its status, so that what it changes runs where
# errexit holds.
ready() {
  local i tries=60 pause=5
  down=''
  if [[ -n ${DEVVM_SLIM_TEST-} && ${DEVVM_CARRY_WAIT-} =~ $num ]]; then tries=$DEVVM_CARRY_WAIT pause=0; fi
  for ((i = 0; i < tries; i++)); do
    manage dpkg --set-selections || true
    if ! grep -q 'lock was locked by\|is locked by another' "$W/said"; then
      [[ ! -f $S/installing ]] || sweep
      configure || true
      grep -q 'lock was locked by\|is locked by another' "$W/said" || return 0
    fi
    ((pause == 0)) || sleep "$pause"
  done
  down="another program is using dpkg"
}

# because ID KIND TEXT: why a package isn't as the VM had it. KIND is wait for what may pass, and else out.
because() { printf '%s\t%s\t%s\n' "$1" "$2" "$3" >> "$S/why"; }

# todo: W/todo, the lines of S/packages that the new system isn't up to, each with "STATE VERSION" of the
# package now after it. A newer version than the VM had is what an upgrade gives, unless it was held.
todo() {
  local rank what id v hold mark state cur
  entries "$R/var/lib/dpkg/status" > "$W/now"
  awk 'FILENAME == ARGV[1] { state[$1] = $2; version[$1] = $4; next } { print $0, (($3 in state) ? state[$3] " " version[$3] : "- -") }' "$W/now" "$S/packages" > "$W/joined"
  while read -r rank what id v hold mark state cur; do
    case $what in
    remove | purge) [[ $state != - && $state != not-installed && $state != config-files ]] || continue ;;
    want | up | hold)
      if [[ $state == installed || $state == triggers-* ]]; then
        [[ $cur != "$v" ]] || continue
        [[ $hold == hold ]] || ! newer "$cur" "$v" || continue
      else
        cur=-
      fi
      ;;
    *) continue ;;
    esac
    printf '%s\n' "$rank $what $id $v $hold $mark $state $cur"
  done < "$W/joined" > "$W/todo"
}

# restore: what the old system's dpkg, debconf, ucf and systemd knew of the user's packages, before any of
# them is installed. To dpkg each is one that was removed and has its settings still, which are in place
# already. So it keeps those that the user changed or deleted, and a package's scripts find the VM set up,
# and don't do again what they do for a new one, such as enabling a unit that the user disabled.
restore() {
  local f n o
  if regular "$P/var/lib/dpkg/arch"; then
    while IFS= read -r n; do
      [[ $n =~ ^[a-z0-9][a-z0-9-]*$ && $n != "$native" ]] || continue
      manage dpkg --add-architecture "$n" || note restore "you added the architecture $n to dpkg's, and it can't be added: $(spoken)"
    done < "$P/var/lib/dpkg/arch"
  fi
  for f in config.dat passwords.dat templates.dat; do
    n=$R/var/cache/debconf/$f o=$P/var/cache/debconf/$f
    { regular "$n" && regular "$o"; } || continue
    # The user's answer wins over the stack's when it was given to a question that debconf showed.
    awk -v RS= 'function name() { return substr($0, 1, index($0 "\n", "\n") - 1) }
      FILENAME == ARGV[1] { old[name()] = $0; order[++count] = name(); next }
      { n = name(); if ((n in old) && old[n] ~ /\nFlags:[^\n]*seen/) $0 = old[n]; print $0 "\n"; did[n] }
      END { for (i = 1; i <= count; i++) if (!(order[i] in did)) print old[order[i]] "\n" }' "$o" "$n" > "$W/debconf"
    cmp -s "$W/debconf" "$n" || write "$n" "$W/debconf"
  done
  for f in hashfile registry; do
    n=$R/var/lib/ucf/$f o=$P/var/lib/ucf/$f
    { regular "$n" && regular "$o"; } || continue
    awk '{ p = $0; sub(/^[^ \t]*[ \t]+/, "", p) } FILENAME == ARGV[1] { has[p]; print; next } !(p in has)' "$n" "$o" > "$W/ucf"
    cmp -s "$W/ucf" "$n" || write "$n" "$W/ucf"
  done
  missing_from var/lib/ucf/cache
  for f in deb-systemd-helper-enabled deb-systemd-helper-masked deb-systemd-user-helper-enabled deb-systemd-user-helper-masked; do
    missing_from "var/lib/systemd/$f"
  done
  records
}
# missing_from FOLDER: the old system's files in FOLDER that the new one's lacks, which are root's own notes, by
# name, so a run that stops among them leaves the same ones whatever order the folder has.
missing_from() {
  local f
  folder "$P/$1" || return 0
  (cd "$P/$1" && find -P . -type f -print0) | sort -z > "$W/list"
  while IFS= read -r -d '' f; do
    ! there "$R/$1/$f" || continue
    mkdir -p "$R/$1/$(dirname "$f")"
    whole_file "$P/$1/$f" "$R/$1/$f"
  done < "$W/list"
}
# records: dpkg's entry for each of those packages, as it is for a removed one, with the list of its
# settings and the script that a purge runs. A file of settings that isn't in place though the user didn't
# delete it isn't in them, and dpkg brings it as a new one.
records() {
  local old=$P/var/lib/dpkg/status now=$R/var/lib/dpkg/status key id p f
  regular "$old" || old=$M/dpkg/status
  entries "$now" > "$W/now"
  awk 'FILENAME == ARGV[1] { if ($2 != "not-installed") here[$1]; next } FILENAME == ARGV[2] { if (($2 == "want" || $2 == "rc") && !($3 in here)) ask[$3]; next } $2 in ask { print $1, $2 }' "$W/now" "$S/packages" "$S/keys" > "$W/records"
  [[ -s $W/records ]] || return 0
  awk 'FILENAME == ARGV[1] { ask[$1]; next }
    function entry() { if ((name in ask) || ((name ":" arch) in ask)) printf "%s", all; all = name = arch = ""; conf = 0 }
    $0 == "" { entry(); next }
    /^Package: / { name = $2 }
    /^Architecture: / { arch = $2 }
    conf && !/^ / { conf = 0 }
    conf && match($0, / [0-9a-f]+( obsolete| remove-on-upgrade)*$/) { all = all substr($0, 2, RSTART - 2) "\n" }
    /^Conffiles:/ { conf = 1 }
    END { entry() }' "$W/records" "$old" > "$W/conffiles"
  lines < "$M/etc-list" | awk 'NR % 2 { sub(/^[^ ]* [^ ]* [^ ]* \./, ""); print "/etc" $0 }' > "$W/etc-was"
  while IFS= read -r p; do
    ! there "$R$p" || continue
    if [[ -f $P$p || -L $P$p ]] || { ! there "$P$p" && grep -qxF -- "$p" "$W/etc-was"; }; then printf '%s\n' "$p"; fi
  done < "$W/conffiles" > "$W/lost"
  mkdir "$W/info"
  while read -r key id; do
    for f in "$P/var/lib/dpkg/info/$key.postrm" "$M/dpkg/info/$key.postrm"; do
      if regular "$f"; then
        cp -a "$f" "$W/info/$key.postrm"
        break
      fi
    done
  done < "$W/records"
  (cd "$W/info" && find -P . -name '*.postrm' -print) | sed 's,^\./,,; s,\.postrm$,,' > "$W/scripts"
  awk -v info="$W/info/" '
    function entry(i, line) {
      key = (name in ask) ? name : name ":" arch
      if (name != "" && (key in ask) && (files || (key in script))) {
        for (i = 1; i <= n; i++) print line_[i]
        print ""
        list = info key ".list"
        printf "" > list
        for (i = 1; i <= files; i++) print file[i] > list
        close(list)
      }
      name = arch = ""; n = files = conf = 0
    }
    what == "ask" { ask[$1]; next }
    what == "scripts" { script[$0]; next }
    what == "lost" { lost[$0]; next }
    $0 == "" { entry(); next }
    /^Package: / { name = $2 }
    /^Architecture: / { arch = $2 }
    /^(Config-Version|Triggers-Pending|Triggers-Awaited):/ { next }
    conf && !/^ / { conf = 0 }
    conf && match($0, / [0-9a-f]+( obsolete| remove-on-upgrade)*$/) { p = substr($0, 2, RSTART - 2); if (p in lost) next; file[++files] = p }
    /^Conffiles:/ { conf = 1 }
    /^Status: / { $0 = "Status: deinstall ok config-files" }
    { line_[++n] = $0 }
    /^Version: / { line_[++n] = "Config-" $0 }
    END { entry() }' what=ask "$W/records" what=scripts "$W/scripts" what=lost "$W/lost" what=status "$old" > "$W/entries" || die "can't read the old system's packages"
  [[ -s $W/entries ]] || return 0
  mkdir "$W/admin"
  { cat "$now" && echo && cat "$W/entries"; } > "$W/admin/status"
  if ! dpkg-query --admindir="$W/admin" -W > /dev/null 2> "$W/said"; then
    note restore "dpkg can't read what the old system had noted of your packages, so they're installed as new ones: $(spoken)"
    return 0
  fi
  # By name, so a run that stops among them leaves the same ones.
  (cd "$W/info" && find -P . -type f -print) | sort > "$W/list"
  while IFS= read -r f; do mv -T "$W/info/$f" "$R/var/lib/dpkg/info/${f#./}"; done < "$W/list"
  write "$now" "$W/admin/status"
}

# readable ARG…: whether apt can read its sources.
readable() { apt-get -c "$W/apt.conf" "$@" indextargets > /dev/null 2> "$W/said" < /dev/null; }
# sources: apt can read its sources, or down says why not. One of the user's that it can't read beside the
# stack's, as when both name one archive with different keys, would keep it from all the others too, so
# that one goes aside. It answers in down alone, as ready does.
sources() {
  local f p d=$R/etc/apt/sources.list.d
  ! readable || return 0
  rm -rf "$W/parts"
  mkdir "$W/parts"
  for f in "$L"/etc/apt/sources.list.d/*; do ! regular "$d/${f##*/}" || cp "$d/${f##*/}" "$W/parts/"; done
  if readable -o Dir::Etc::sourceparts="$W/parts"; then
    for f in "$d"/*; do
      p=./etc/apt/sources.list.d/${f##*/}
      { regular "$f" && regular "$P/$p" && ! there "$W/parts/${f##*/}"; } || continue
      cp "$f" "$W/parts/"
      ! readable -o Dir::Etc::sourceparts="$W/parts" || continue
      rm -f "$W/parts/${f##*/}"
      displaced "$p" "apt can't read its sources with it ($(spoken))"
      rm -f "$f"
    done
  fi
  readable || down="apt can't read its sources: $(spoken)"
}
# displaced PATH WHY: what came to its place, and can't be there after all, as one line of S/displaced, its path
# as lines writes it and the report's line after a tab. resolve puts it aside and names it, so no stop leaves one
# without the other.
displaced() {
  local p n
  p=$(printf '%s\0' "$1" | lines)
  n=$(printf '%s\0' "$(shown "$1"): $2, so yours is in /var/lib/devvm/carried${1#.}" | lines)
  # A line that a kill cut short gets its end first, so this one starts a line of its own.
  if [[ -s $S/displaced ]] && [[ $(tail -c 1 "$S/displaced") ]]; then printf '\n' >> "$S/displaced"; fi
  printf '%s\t%s\t.\n' "$p" "$n" >> "$S/displaced"
}
# displaced_path PATH: S/displaced has a whole line for PATH. A line that a kill cut short has no third field, a dot,
# and is none.
displaced_path() {
  want=$(printf '%s\0' "$1" | lines) awk -F '\t' 'NF == 3 && $3 == "." && $1 == ENVIRON["want"] { found = 1 } END { exit !found }' "$S/displaced" > /dev/null
}

# update: apt's lists. down says which source doesn't answer, when one that may answer later doesn't. It
# may not when it's gone for good: it says so itself, its name leads nowhere though others answer, or
# nothing that the VM has checks its signature.
update() {
  ! apt_get update --error-on=any || return 0
  down=$(awk '
    function final(s) { return s ~ /(^|[^0-9])(404|410) |does not have a Release file|no longer has a Release file|is not signed|NO_PUBKEY|(EXP|REV)KEYSIG|signatures? (couldn.t be verified|were invalid)|signature verification failed|Missing key|Release file .* is expired|index files failed to download/ || (answered && s ~ /Could not resolve/) }
    function block() { if (source != "" && !final(reason)) say(source ":" reason); source = reason = "" }
    function say(s) { if (out == "") out = s }
    { line[NR] = $0 }
    # A folder of this VM says nothing of the network.
    /^(Get|Hit):[0-9]+ [^ ]*:\/\// { answered = 1 }
    # An index that apt can do without: it says so after the failure.
    /^Ign:/ { split($1, a, ":"); without[a[2]] = NR }
    END {
      for (i = 1; i <= NR; i++) {
        if (source != "" && line[i] ~ /^ /) { reason = reason line[i]; continue }
        block()
        if (line[i] ~ /^Err:/) {
          split(line[i], a, " "); split(a[1], b, ":"); any = 1
          if (without[b[2]] < i) source = a[2]
        }
        else if (line[i] ~ /^E: /) { any = 1; if (!final(line[i])) last = last == "" ? line[i] : last }
      }
      block()
      if (out == "") out = last
      if (out == "" && !any) out = "apt-get update failed"
      gsub(/[ \t]+/, " ", out); print substr(out, 1, 300)
    }' "$W/said" | tr -c '[:print:]\n' ' ')
  # When the network gives nothing at all, no download is tried, as each one would take as long to fail.
  if [[ -n $down ]] && ! grep -q '^\(Get\|Hit\):[0-9]* [^ ]*://' "$W/said"; then tried=$down; fi
}

# offers: W/offers, "ID CANDIDATE VERSION…" for each package to install, of what the sources have.
offers() {
  awk '$2 ~ /^(want|up|hold)$/ { print $3 }' "$W/todo" > "$W/ids"
  : > "$W/madison"
  : > "$W/policy"
  [[ -s $W/ids ]] || return 0
  xargs apt-cache -c "$W/apt.conf" madison < "$W/ids" > "$W/madison" 2>> "$M/packages.log" || true
  xargs apt-cache -c "$W/apt.conf" policy < "$W/ids" > "$W/policy" 2>> "$M/packages.log" || true
  awk 'FILENAME == ARGV[1] { split($0, a, "|"); gsub(/ /, "", a[1]); gsub(/ /, "", a[2]); if (!((a[1], a[2]) in has)) { has[a[1], a[2]]; all[a[1]] = all[a[1]] " " a[2] } next }
    /^[^ ].*:$/ { id = substr($0, 1, length($0) - 1); next }
    /^  Candidate: / && (id in all) { print id, ((id, $2) in has ? $2 : "-") all[id] }' "$W/madison" "$W/policy" > "$W/offers"
}

# requests: the terms that apt is asked for, in W/terms: ID- to remove one, and ID=VERSION to install one.
requests() {
  local rank what id v hold mark state cur offered cand term
  : > "$W/terms"
  : > "$W/removable"
  exact=' '
  while read -r rank what id v hold mark state cur; do
    if [[ $what == remove || $what == purge ]]; then
      if [[ $id == attr || $id == jq ]]; then
        because "$id" out "devvm needs it"
      else
        echo "$id" >> "$W/removable"
        echo "$id-" >> "$W/terms"
      fi
      continue
    fi
    offered=$(awk -v id="$id" '$1 == id { sub(/^[^ ]* /, ""); print; exit }' "$W/offers")
    cand=${offered%% *} term=''
    [[ $cand != - ]] || cand=''
    if [[ " ${offered#* } " == *" $v "* ]] && { [[ $hold == hold || -z $cand ]] || newer "$v" "$cand"; }; then
      term=$v
    elif [[ $hold != hold && -n $cand ]] && { [[ $cand == "$v" ]] || newer "$cand" "$v"; }; then
      term=$cand
    elif [[ -n $down ]]; then
      because "$id" wait "$down"
    elif [[ -z $cand ]]; then
      because "$id" out "no source has it"
    else
      because "$id" out "no source has the version that you had"
      if [[ $what == want ]] || { [[ $what == up ]] && newer "$cand" "$cur"; }; then term=$cand; fi
    fi
    [[ -n $term ]] || continue
    [[ $hold != hold ]] || exact+="$id=$term "
    echo "$id=$term" >> "$W/terms"
  done < "$W/todo"
}

# fit JUDGE TERM…: adds to kept each term that JUDGE lets through beside those that are in it, in their
# order, and gives the reason for each other one. It asks for all at once first, and halves them until it
# finds which can't be there, since most often all can. A judge answers in fits, 1 when it lets them through,
# rather than by its status, so that what it changes runs where errexit holds.
fit() {
  local judge=$1 half id
  shift
  (($# > 0)) || return 0
  "$judge" ${kept[@]+"${kept[@]}"} "$@"
  if [[ -n $fits ]]; then
    kept+=("$@")
  elif (($# == 1)); then
    id=$1
    if [[ $id == *=* ]]; then id=${id%%=*}; else id=${id%-}; fi
    because "$id" "$kind" "$said"
  else
    half=$(($# / 2))
    fit "$judge" "${@:1:half}"
    fit "$judge" "${@:half+1}"
  fi
}
# simulated TERM…: apt can do all of it, and it removes only what the user had removed, takes nothing back
# to an older version but what the user held there, and needs nothing whose scripts failed.
simulated() {
  local id old new
  kind=out fits=''
  if ! apt-get -c "$W/apt.conf" -s install --allow-downgrades "$@" > "$W/sim" 2> "$W/said" < /dev/null; then
    [[ -z $down ]] || kind='wait'
    said="apt can't: $(spoken)"
    return 0
  fi
  said=$(awk 'FILENAME == ARGV[1] { may[$1]; next } FILENAME == ARGV[2] { banned[$1]; next }
    /^Remv / && !($2 in may) { if (++n <= 5) out = out (n > 1 ? ", " : "") $2 }
    /^Inst / && ($2 in banned) && bad == "" { bad = $2 }
    END { if (n) print "that would remove " out (n > 5 ? " and " n - 5 " more" : ""); else if (bad != "") print "it needs " bad ", which can\047t be installed" }' "$W/removable" "$S/banned" "$W/sim")
  [[ -z $said ]] || return 0
  # One of the stack's own that dpkg can't set up is still there, and apt would try it each time.
  said=$(awk 'FILENAME == ARGV[1] { banned[$1]; next } /^Inst / { inst[$2] } /^Conf / && !($2 in inst) && ($2 in banned) { print "dpkg can\047t set up " $2 ", which comes first"; exit }' "$S/banned" "$W/sim")
  [[ -z $said ]] || {
    kind='wait'
    return 0
  }
  awk '/^Inst / && $3 ~ /^\[/ { print $2, substr($3, 2, length($3) - 2), substr($4, 2) }' "$W/sim" > "$W/changes"
  while read -r id old new; do
    [[ $old != "$new" && $exact != *" $id=$new "* ]] || continue
    ! newer "$old" "$new" || {
      said="that would take $id back from $old to $new"
      return 0
    }
  done < "$W/changes"
  fits=1
}
# fetched TERM…: apt has the files of all of it. It downloads each one that it can at the first call, and
# the later ones only look, as a source that doesn't answer can take long to say so each time.
fetched() {
  local p
  kind='wait' fits=''
  if [[ -z $tried ]]; then
    if apt_get install --allow-downgrades --download-only "$@"; then
      fits=1
      return 0
    fi
    tried=$(spoken)
    [[ -n $tried ]] || tried="apt doesn't say why"
  fi
  said="it can't be downloaded: $tried"
  apt-get -c "$W/apt.conf" --print-uris -qq install --allow-downgrades "$@" 2> /dev/null < /dev/null | sed -n "s/^'\([^']*\)' .*/\1/p" > "$W/uris"
  while IFS= read -r p; do
    case $p in
    file:/* | copy:/*) regular "$R${p#*:}" || return 0 ;;
    *) return 0 ;;
    esac
  done < "$W/uris"
  fits=1
}

# installed TERM…: apt has done all of it. When it can't, what it left halfway is gone again.
installed() {
  local remove=--no-remove rc=0 id ids=()
  simulated "$@"
  [[ -n $fits ]] || return 0
  if ! grep -q '^\(Inst\|Remv\|Conf\) ' "$W/sim"; then return 0; fi
  fits=''
  ! grep -q '^Remv ' "$W/sim" || remove=--remove
  while read -r _ id _; do ids+=("$id"); done <<< "$(grep '^\(Inst\|Remv\) ' "$W/sim")"
  disown keep "${ids[@]}"
  halves
  mv -T "$W/half" "$S/installing"
  # With --no-download, apt can't find what a source has in a folder of this VM.
  apt_get install --allow-downgrades "$remove" "$@" || rc=$?
  if [[ $rc == 0 ]]; then
    rm -f "$S/installing"
    fits=1
    return 0
  fi
  kind='wait' said="apt can't: $(spoken)"
  if [[ $rc == 124 || $rc == 137 ]]; then
    # A dpkg that was stopped leaves its last notes beside its list, and the next one takes them in.
    manage dpkg --set-selections || true
    halves "$S/installing" stopped
    sed 's/$/	 its script ran for an hour/' "$W/half" > "$W/culprits"
    said="apt ran for an hour"
  else
    failed
    lend_state
    if [[ -n $lent ]]; then
      sweep
      installed "$@"
      return 0
    fi
  fi
  ban
  sweep
}
# lend_state: a package's first script can go by the state that its earlier ones had left below /var/lib, and
# call a program of its own that isn't here yet, as Emacs's does. Such a one is tried once more without that
# state. give_state puts it back, with what the package has made beside it. lent is 1 when it lent any, as it
# answers so rather than by its status, for what it changes to run where errexit holds.
lend_state() {
  local id name
  lent=''
  while IFS=$'\t' read -r id _; do
    name=${id%%:*}
    if grep -qxF -- "$name" "$S/lent" 2> /dev/null || ! folder "$P/var/lib/$name" || ! folder "$R/var/lib/$name"; then continue; fi
    [[ -d $S/state ]] || mkdir -m 700 "$S/state"
    mkdir -p "$S/state/old" "$S/state/new"
    # One that something is mounted at can't be moved.
    mv -T "$R/var/lib/$name" "$S/state/old/$name" 2> /dev/null || continue
    echo "$name" >> "$S/lent"
    lent=1
  done < "$W/unpacked"
}
give_state() {
  local old new d f
  [[ -d $S/state ]] || return 0
  for old in "$S/state/old"/*; do
    folder "$old" || continue
    d=$R/var/lib/${old##*/} new=$S/state/new/${old##*/}
    if there "$d"; then
      rm -rf "$new"
      mv -T "$d" "$new"
    fi
    if folder "$new"; then
      # They're put together here, where only root comes, by name, a folder before what's in it.
      (cd "$new" && find -P . -mindepth 1 -print0) | sort -z > "$W/in"
      while IFS= read -r -d '' f; do
        f=${f#./}
        if there "$old/$f" || ! within "$old" "$f"; then continue; fi
        # Each is whole, with its owner and mode, before it has its name, so a run that stops leaves no half.
        if folder "$new/$f"; then
          rm -rf "$W/piece"
          mkdir "$W/piece"
          like "$new/$f" "$W/piece"
          mv -T "$W/piece" "$old/$f"
        else
          whole_file "$new/$f" "$old/$f"
        fi
      done < "$W/in"
    fi
    sync
    mv -T "$old" "$d"
  done
  sync
  rm -rf "$S/state"
}
# within FOLDER PATH: each folder of PATH's in FOLDER is a real one, and no link or file of the user's.
within() {
  local at=$1 rest=$2
  while [[ $rest == */* ]]; do
    at+=/${rest%%/*} rest=${rest#*/}
    folder "$at" || return 1
  done
}
# failed: W/culprits, the packages that apt couldn't install, as their files or scripts failed, and
# W/unpacked, those of them that dpkg couldn't unpack.
failed() {
  : > "$W/unpacked"
  awk -v native="$native" -v unpacked="$W/unpacked" '
    function put(id) { sub(":" native "$", "", id); if (id != "" && !(id in did)) { did[id]; print id "\t" why; if (unpack) print id "\t" why > unpacked } }
    /^dpkg: error processing (archive|package) / { id = $5; unpack = $4 == "archive"; pending = 1; next }
    pending { pending = 0; why = $0; gsub(/[ \t]+/, " ", why); why = substr(why, 1, 200); if (why ~ /dependency problems/) next
      if (unpack) { sub(/.*\//, "", id); arch = id; sub(/\.deb$/, "", arch); sub(/.*_/, "", arch); sub(/_.*/, "", id); if (arch != "all") id = id ":" arch }
      put(id) }' "$W/said" > "$W/culprits"
  configure || awk -v native="$native" '
    /^dpkg: error processing package / { id = $5; pending = 1; next }
    pending { pending = 0; if ($0 ~ /dependency problems/) next; sub(":" native "$", "", id); why = $0; gsub(/[ \t]+/, " ", why); print id "\t" substr(why, 1, 200) }' "$W/said" >> "$W/culprits"
  [[ ! -s $W/culprits ]] || return 0
  halves "$S/installing" stopped
  sed 's/$/	 dpkg stopped at it/' "$W/half" > "$W/culprits"
}
# ban: the culprits are out for good, and sweep takes them away with those that dpkg left halfway since they
# need them, so that apt and dpkg work again. What the stack ships stays.
ban() {
  local id why
  while IFS=$'\t' read -r id why; do
    ! awk -v id="$id" '$1 == id { found = 1 } END { exit !found }' "$S/banned" || continue
    printf '%s\tout\t%s\n' "$id" "dpkg can't install it:$(printf %s "$why" | tr -c '[:print:]' ' ')" >> "$S/banned"
  done < "$W/culprits"
}
# halves [BEFORE [stopped]]: W/half, the packages that dpkg has halfway, but for those of the list BEFORE.
# With stopped, it's the ones whose files or scripts dpkg was at, and not those that only had their turn to
# come, unless there are no others.
halves() {
  entries "$R/var/lib/dpkg/status" > "$W/now"
  awk -v stopped="${2-}" 'FILENAME == ARGV[1] { before[$1]; next }
    $2 !~ /^(installed|not-installed|config-files|triggers-.*)$/ && !($1 in before) { if ($2 ~ /^half-/) at[++n] = $1; all[++m] = $1 }
    END { if (stopped != "" && n) for (i = 1; i <= n; i++) print at[i]; else for (i = 1; i <= m; i++) print all[i] }' "${1:-/dev/null}" "$W/now" > "$W/half"
}
# sweep: those that an install of this script's left halfway go, but for the stack's, which the next
# install ends. S/installing is there from before an install until then, with those that aren't its own.
sweep() {
  local id away=()
  halves "$S/installing"
  entries "$L/var/lib/dpkg/status" > "$W/was.new"
  awk 'FILENAME == ARGV[1] { if ($2 == "installed") stack[$1]; next } !($1 in stack)' "$W/was.new" "$W/half" > "$W/away"
  while read -r id; do away+=("$id"); done < "$W/away"
  if [[ ${#away[@]} != 0 ]]; then
    lend
    disown keep "${away[@]}"
    manage dpkg --remove "${away[@]}" || manage dpkg --remove --force-remove-reinstreq "${away[@]}" || true
  fi
  give_links
  rm -f "$S/installing"
}
# lend: copies of the links that the user has where a package has a folder, since dpkg takes such a link away
# with the package, and give_links puts back those that are gone.
lend() {
  local p i=0
  [[ ! -d $S/links ]] || return 0
  rm -rf "$S/links.new"
  mkdir -m 700 "$S/links.new"
  led "$R/"
  names < "$W/links" > "$W/in"
  while IFS= read -r -d '' p && IFS= read -r -d '' && IFS= read -r -d ''; do
    cp -a "$R/${p#./}" "$S/links.new/$((i += 1))"
    printf '%s\0' "$p"
  done < "$W/in" > "$S/links.new/names"
  sync
  mv -T "$S/links.new" "$S/links"
}
give_links() {
  local p up i=0
  [[ -d $S/links ]] || return 0
  while IFS= read -r -d '' p; do
    i=$((i + 1)) up=${p%/*}
    ! there "$R/${p#./}" || continue
    if [[ ! -d $R/${up#./} ]]; then
      mkdir -p "$R/${up#./}"
      ! folder "$P/$up" || like "$P/$up" "$R/${up#./}"
    fi
    whole_file "$S/links/$i" "$R/${p#./}"
  done < "$S/links/names"
  sync
  rm -rf "$S/links"
}
# led TREE: W/links, three lines for each link of the user's own, as it is in TREE: its path, the path it
# leads to in the end, and in or out. in is for one that leads to a folder of the system layers, and out for
# one that leads out of them, such as into the user's home or project, which the carry has no part in.
led() {
  local p to dev where up
  dev=$(stat -c %d -- "$R/etc")
  {
    awk -F '\t' '$1 == "place" || $1 == "aside" { print $3 }' "$S/decided" | names
    # The links that the user has made between runs, as reopen gathers them, such as for a folder moved since.
    if [[ -n $later && $1 == "$R/" ]] && regular "$S/mine.links"; then cat "$S/mine.links"; fi
  } > "$W/in"
  while IFS= read -r -d '' p; do
    [[ -L $1/$p ]] || continue
    ends "$1" "$p"
    # A link into the kernel's or a boot's folders holds nobody's files, and only one to something that isn't a
    # folder, such as /dev/null, is a mask, which stays: dpkg puts a package's files where any other one leads,
    # as the plan has it in the old layer.
    if [[ $to =~ ^\./(dev|proc|sys|run|tmp)(/|$) && -d $R/$to ]]; then continue; fi
    up=$to where=in
    # overlayfs gives a folder its own device, but a file or a link a lower layer's unless xino is on, so the
    # deepest folder that's there says where it leads.
    while ! folder "$R/$up" && [[ $up == */* ]]; do up=${up%/*}; done
    if [[ $to =~ ^\./(home|nix|dev|proc|sys|run|tmp|mnt/lima-cidata|mnt/devvm-tools|opt/devvm/tools|var/lib/(docker|containerd))(/|$) || $(stat -c %d -- "$R/$up") != "$dev" ]]; then
      where=out
    elif [[ ! -d $1/$to && ! -d $R/$to ]]; then
      continue
    fi
    printf '%s\0' "$p" "$to" "$where"
  done < "$W/in" | lines > "$W/links"
}
# ends TREE PATH: the caller's to, the path in TREE that PATH is once every link on the way is followed.
ends() {
  local rest=${2#./}/ part link n=0
  to=
  while [[ -n $rest ]]; do
    part=${rest%%/*} rest=${rest#*/}
    case $part in
    '' | .) continue ;;
    ..)
      to=${to%/*}
      continue
      ;;
    esac
    if [[ -L $1$to/$part && $n -lt 40 ]]; then
      n=$((n + 1)) link=$(readlink "$1$to/$part")
      [[ $link != /* ]] || to=
      rest=$link/$rest
    else
      to+=/$part
    fi
  done
  [[ ! $to =~ ^/(bin|sbin|lib[0-9a-z]*)(/|$) ]] || to=/usr$to
  to=.$to
}
# through in|out: of the paths of standard input, those that stay in the system layers, each as the path that
# such links lead it to, or the others. Of these it prints three lines: the path itself, where it leads, and
# the link that leads out, which counts as one of them too.
through() {
  awk -v only="$1" 'FILENAME == ARGV[1] { if (FNR % 3 == 1) p = $0; else if (FNR % 3 == 2) to[p] = $0; else { where[p] = $0; any = 1 } next }
    { p = $0; out = ""
      for (n = 0; any && n < 40 && out == ""; n++) {
        up = p; sub(/\/$/, "", up); found = ""
        if ((up in to) && where[up] == "out") found = up
        while (found == "" && sub(/\/[^\/]*$/, "", up) && up != ".") if (up in to) found = up
        if (found == "") break
        p = to[found] substr(p, length(found) + 1)
        if (where[found] == "out") out = found
      }
      if (out == "" && only == "in") print p
      if (out != "" && only == "out") { print; print p; print out } }' "$W/links" -
}

# What a package has where a link of the user's leads out of the system layers never gets there, since what is
# there is the user's, and dpkg neither writes nor deletes anything there. exclude has it leave those of
# W/coming out, and disown takes such paths out of its lists of what these packages have, before it
# deletes their files or puts others in their place.
exclude() {
  through out < "$W/coming" | awk '
    function line(p) { printf "DPkg::Options { \"--path-exclude=%s\"; \"--path-exclude=%s/*\"; };\n", p, p }
    NR % 3 == 1 { sub(/\/$/, ""); if (!($0 in all)) { all[$0]; path[++n] = $0 } }
    END {
      for (i = 1; i <= n; i++) {
        up = path[i]; while (sub(/\/[^\/]*$/, "", up) && !(up in all)) { }
        if (up in all) continue
        # Any other character could mean something to apt or to dpkg.
        p = substr(path[i], 2); gsub(/%(25|09|0A)/, "?", p); gsub(/[^A-Za-z0-9\/._+:,@=~-]/, "?", p)
        line(p); if (p ~ /^\/usr\/(bin|sbin|lib[0-9a-z]*)(\/|$)/) line(substr(p, 5))
      }
    }' >> "$W/apt.conf"
}
#
# disown purge|keep ID…: only a purge deletes a package's files of settings, and dpkg follows a link there. An
# install, an upgrade and a removal leave them, and dpkg forgets a file's sum when its list hasn't the file.
disown() {
  local id f how=$1
  shift
  led "$R/"
  awk 'FNR % 3 == 0 && $0 == "out" { found = 1 } END { exit !found }' "$W/links" || return 0
  # Every file of settings that dpkg knows of, from its packages' Conffiles, as removed packages have them too.
  : > "$W/conffiles"
  [[ $how != keep ]] || awk "$whole"'
    conf && !/^ / { conf = 0 }
    conf && match($0, / ([0-9a-f]+|newconffile)( obsolete| remove-on-upgrade)*$/) { print whole(substr($0, 2, RSTART - 2)) }
    /^Conffiles:/ { conf = 1 }' "$R/var/lib/dpkg/status" > "$W/conffiles"
  for id; do
    for f in "$R/var/lib/dpkg/info/$id.list" "$R/var/lib/dpkg/info/$id:$native.list"; do
      regular "$f" || continue
      awk "$whole"' { print whole($0) }' "$f" | through out | awk 'NR % 3 == 1' |
        awk 'FILENAME == ARGV[1] { conf[$0]; next } !($0 in conf)' "$W/conffiles" - > "$W/out"
      [[ -s $W/out ]] || continue
      awk "$whole"' FILENAME == ARGV[1] { out[$0]; next } !(whole($0) in out)' "$W/out" "$f" > "$W/list"
      like "$f" "$W/list"
      touch -r "$f" "$W/list"
      mv -T "$W/list" "$f"
    done
  done
  sync
}

# bring: what todo says, as far as it can be done. Everything is downloaded before the first install.
kept=() said='' kind='' down='' exact=' ' tried='' fits='' lent=''
bring() {
  local again=() term
  todo
  [[ -s $W/todo ]] || return 0
  : > "$W/offers"
  if grep -q '^[0-9]* \(want\|up\|hold\) ' "$W/todo"; then
    log "installing the VM's own packages again"
    sources
    if [[ -z $down ]]; then update; fi
    offers
  fi
  requests
  while IFS= read -r term; do again+=("$term"); done < "$W/terms"
  kept=()
  fit simulated ${again[@]+"${again[@]}"}
  again=(${kept[@]+"${kept[@]}"}) kept=()
  fit fetched ${again[@]+"${again[@]}"}
  again=(${kept[@]+"${kept[@]}"}) kept=()
  if [[ ${#again[@]} != 0 ]]; then
    coming "${again[@]}"
    exclude
    [[ -z $later ]] || since
  fi
  fit installed ${again[@]+"${again[@]}"}
  # A package that was purged is only removed so far.
  again=()
  entries "$R/var/lib/dpkg/status" > "$W/now"
  awk 'FILENAME == ARGV[1] { if ($2 == "config-files") rc[$1]; next } $2 == "purge" && ($3 in rc) { print $3 }' "$W/now" "$S/packages" > "$W/purge"
  while IFS= read -r term; do again+=("$term"); done < "$W/purge"
  [[ ${#again[@]} == 0 ]] || disown purge "${again[@]}"
  for term in ${again[@]+"${again[@]}"}; do
    manage dpkg --purge "$term" || note installs "package $term: you purged it, and dpkg can only remove it: $(spoken)"
  done
}

# coming TERM…: W/coming, the paths of what's in these packages, a folder with a / at its end, and W/links.
coming() {
  local d p debs=()
  apt-get -c "$W/apt.conf" --print-uris -qq install --allow-downgrades "$@" 2> /dev/null < /dev/null | sed -n "s/^'\(file\|copy\):\([^']*\)' .*/\2/p" > "$W/uris"
  while IFS= read -r p; do debs+=("$R$p"); done < "$W/uris"
  for d in "$R/var/cache/apt/devvm-carry"/*.deb ${debs[@]+"${debs[@]}"}; do
    ! regular "$d" || dpkg-deb --fsys-tarfile "$d" 2>> "$M/packages.log" | tar -t --quoting-style=literal 2>> "$M/packages.log" || true
  done | awk "$whole"' { sub(/^\./, ""); print whole($0) (/\/$/ ? "/" : "") }' > "$W/coming"
  led "$R/"
}

# since: in a later run, what the user has made in the meantime where one of the packages has a file of its
# own. dpkg would overwrite it, so a copy goes aside first.
since() {
  local d p
  find -P "$R/var/lib/dpkg/info" -maxdepth 1 -name '*.list' -type f -exec cat {} + | awk "$whole"' { print whole($0) }' | through in > "$W/shipped"
  awk '!/\/$/' "$W/coming" | through in > "$W/theirs"
  # dpkg leaves the settings that it finds, and trampled has what the first run brought.
  awk 'what == "shipped" { shipped[$0]; next } what == "decided" { split($0, a, "\t"); if (a[1] == "place") brought[a[3]] = 1; next }
    !($0 in shipped) && !/^\.\/etc\// && !($0 in did) { did[$0]; print ($0 in brought) ? "brought" : "-"; print }' \
    what=shipped "$W/shipped" what=decided "$S/decided" what='' "$W/theirs" | names > "$W/in"
  while IFS= read -r -d '' d && IFS= read -r -d '' p; do
    if ! there "$R/${p#./}" || folder "$R/${p#./}"; then continue; fi
    [[ $d != brought ]] || ! same "$P/$p" "$R/${p#./}" || continue
    printf '%s\0' "$p"
  done < "$W/in" > "$W/mine"
  keep "$R/" "a package that waited has one of its own there now" < "$W/mine"
}
# keep TREE WHY: copies of what the user has made or changed since the first run go aside from TREE, each of
# standard input's paths, unless a run that stopped has done it.
keep() {
  local p line
  kept
  # The version from before the scripts, once this run has named it, as one that stopped did after its copy,
  # isn't named again; S/named.since has only this run's lines, as reopen takes the earlier ones. A copy that's
  # there already, by any of the names that lay gives, stays, and is named now. Any other is named once it's
  # laid, so no line names a copy that isn't there.
  : > "$W/keep.notes"
  while IFS= read -r -d '' p; do
    line="$(shown "$p"): $2, so yours is in /var/lib/devvm/carried${p#.}"
    if [[ $1 == "$S" ]] && a="$(shown "$p"): " b=", so yours is in /var/lib/devvm/carried${p#.}" \
      awk 'index($0, ENVIRON["a"]) == 1 && substr($0, length($0) - length(ENVIRON["b"]) + 1) == ENVIRON["b"] { found = 1 } END { exit !found }' "$S/named.since" 2> /dev/null; then
      line=''
    fi
    if laid_as "$1/$p" "$p"; then
      [[ -z $line ]] || note since "$line"
    else
      printf '%s\0' "$p"
      [[ -z $line ]] || printf '%s\n' "$line" >> "$W/keep.notes"
    fi
  done > "$W/keep"
  [[ -s $W/keep ]] || return 0
  rm -rf "$A" "$S/keeping"
  mkdir -m 700 "$A"
  copy data "$1" "$W/keep" "$A"
  mkdir -m 700 "$W/keeping"
  cat "$W/keep" > "$W/keeping/paths"
  cat "$W/keep.notes" > "$W/keeping/notes"
  sync
  mv -T "$W/keeping" "$S/keeping"
  kept
}
# kept: what keep has copied to A, its whole list in S/keeping, goes below carried, and only then is it named. A
# run that stopped after the copy does it first.
kept() {
  [[ -d $S/keeping ]] || return 0
  lay_all "$S/keeping/paths" one
  sync
  cat "$S/keeping/notes" >> "$S/named.since"
  sync
  rm -rf "$S/keeping"
}
# laid_as FROM PATH: below carried, PATH or one of the names that lay gives beside it is FROM's twin.
laid_as() {
  local name=$C/${2#./} i=0
  while there "$name"; do
    ! twins "$1" "$name" 2> /dev/null || return 0
    name=$C/${2#./}.$((i += 1))
  done
  return 1
}

# --- The record of /etc ---
#
# A file below /etc may be the user's, so that a package's script that changes it puts theirs aside first.
# S/etc.rec says so of each regular file and link, "SUM\tFLAG\tPATH": its SHA-256, or big when it's over 64 MiB,
# which always counts as changed, so hashing stays bounded, and as one that may be the user's when nothing says
# it's theirs, as nobody can tell, or -> and where a link leads; and mine when it's
# the user's, maybe when it may be, as
# the carry can't tell what a run that stopped wrote from what the user did meanwhile, or - when it's neither.
# The last line counts the others, and the record is written whole, so one that's cut short is none. It's
# written at each run's start, before the packages' scripts, after them and at the end, so what has changed
# since the last one, the carry didn't change while it ran, but for what it writes itself before the scripts:
# what the plan puts in place, the accounts, which the scripts' own make again, and the new stack's own version
# that it puts beside a file of the user's, which S/beside lists.

# whole_record FILE: it's a record that was written whole.
whole_record() {
  regular "$1" && awk 'END { exit !(NR > 0 && $0 == "devvm-etc " (NR - 1)) }' "$1"
}
# etc_now FILE: "SUM\tPATH" for each regular file and link below /etc as it is now. A link's SUM is -> and where
# it leads. A file that goes while it's being read, as an editor's or a lock does, makes it look again. The files,
# the big ones and the links are each by name, as the record has them in this order.
etc_now() {
  local try
  for try in 1 2 3 4 5; do
    (cd "$R/" && find -P ./etc -type f -size -$((big + 1))k -print0) | sort -z | lines > "$W/small"
    if (hashes "$R/" "$W/small" sha256sum) > "$W/sums" 2> /dev/null; then
      (cd "$R/" && find -P ./etc -type f -size +"$big"k -print0) | sort -z | lines | awk '{ print "big\t" $0 }' >> "$W/sums"
      etc_links "$R/" >> "$W/sums"
      mv -T "$W/sums" "$1"
      return 0
    fi
  done
  die "the files below /etc changed each time they were read, $try times"
}
# etc_links TREE: "->TARGET\tPATH" for each link below TREE's /etc, by PATH.
etc_links() {
  (cd "$1" && find -P ./etc -type l -printf '%p\0%l\0') | lines | awk 'NR % 2 { p = $0; next } { print "->" $0 "\t" p }' | sort -t $'\t' -k 2
}
# flags: "FLAG\tPATH" for each file of the record, when it's whole.
flags() {
  if whole_record "$S/etc.rec"; then awk -F '\t' '!/^devvm-etc / { print $2 "\t" $3 }' "$S/etc.rec"; fi
}
# checkpoint FLAGS: the record, of /etc as it is now, with the flags of FLAGS, "FLAG\tPATH". Any other file is -.
# A path that's flagged and isn't there yet, as what the plan puts in place before it is, keeps its flag, with
# none for its sum.
checkpoint() {
  etc_now "$W/now"
  awk -F '\t' 'FILENAME == ARGV[1] { flag[$2] = $1; order[++n] = $2; next } { here[$2]; print $1 "\t" (($2 in flag) ? flag[$2] : "-") "\t" $2 }
    END { for (i = 1; i <= n; i++) if (!(order[i] in here) && flag[order[i]] != "-") print "none\t" flag[order[i]] "\t" order[i] }' "$1" "$W/now" > "$S/etc.rec.next"
  echo "devvm-etc $(wc -l < "$S/etc.rec.next" | tr -d ' ')" >> "$S/etc.rec.next"
  sync
  mv -T "$S/etc.rec.next" "$S/etc.rec"
  sync
}
# look_etc: at a run's start, what has changed below /etc since the last record. After a run that ended, or one
# that stopped before any package's script began (S/scripts), only the user can have changed it, but for what the
# carry writes itself then, so it's theirs: a file the plan put in place is theirs once it differs from the old
# system's, one that the plan's copy didn't get to may be theirs, and what S/beside lists is nobody's while it's as
# the new stack has it.
# After one that stopped later, it may also be what that run's packages wrote, so it's maybe, and once /etc was
# copied for the scripts, a copy of it as it is now goes to S/since/N, the Nth time that the run goes on. A file of
# settings just as its package ships it is the package's either way. With no whole record, every file has changed,
# and the first run's are what the plan puts in place, flagged plan until the scripts have run, or maybe once they
# began, and any other file that isn't as the new stack has it may be the user's too; in a later run,
# any file may be. So plan never outlasts the first run's scripts.
look_etc() {
  local p k n unsure=''
  [[ -z $stopped || ! -f $S/scripts ]] || unsure=1
  etc_now "$W/now"
  : > "$W/changed"
  if whole_record "$S/etc.rec"; then
    # A path that's flagged and isn't there keeps its flag, as what the plan puts in place before it is.
    awk -F '\t' -v unsure="$unsure" -v changed="$W/changed" '
      FILENAME == ARGV[1] { if (!/^devvm-etc /) { was[$3] = $1; flag[$3] = $2; order[++n] = $3 } next }
      { f = ($2 in flag) ? flag[$2] : "-"; here[$2]
        if (!($2 in was) || was[$2] != $1) { print $2 > changed; if (unsure) f = "maybe"; else if (f != "plan") f = "mine" }
        else if ($1 == "big") { print $2 > changed; if (unsure || f == "-") f = "maybe" }
        print f "\t" $2 }
      END { for (i = 1; i <= n; i++) if (!(order[i] in here) && flag[order[i]] != "-") print flag[order[i]] "\t" order[i] }' "$S/etc.rec" "$W/now" > "$W/flags"
  elif [[ -z $later ]]; then
    # Once the scripts have begun, or are done, as a run that stopped after its last record can leave it unmarked.
    k=$unsure
    [[ ! -f $S/did.installs ]] || k=1
    awk -F '\t' -v unsure="$k" '$1 == "place" && ($2 == "new" || $2 == "edit" || $2 == "mixed") && $3 ~ /^\.\/etc\// { print (unsure ? "maybe" : "plan") "\t" $3 }' "$S/decided" > "$W/flags"
    # Where something is in place of what the plan puts there, as neither stack nor the old system has it, the plan's
    # copy doesn't go in, and what's there may be the user's.
    awk -F '\t' '$1 == "plan" { print $2 }' "$W/flags" | names > "$W/in"
    while IFS= read -r -d '' p; do
      if entry "$R/${p#./}" && ! same "$L/$p" "$R/${p#./}" && ! same "$P/$p" "$R/${p#./}"; then printf '%s\0' "$p"; fi
    done < "$W/in" | lines > "$W/taken"
    awk -F '\t' 'FILENAME == ARGV[1] { taken[$0]; next } ($2 in taken) { $0 = "maybe\t" $2 } { print }' "$W/taken" "$W/flags" > "$W/flags.next"
    mv -T "$W/flags.next" "$W/flags"
    # The user may have changed any other file before the carry first ran, or while one that left no mark of its own
    # was stopped, unless it's as the new stack has it.
    (cd "$L" && find -P ./etc -type f -size -$((big + 1))k -print0) | lines > "$W/small"
    hashes "$L" "$W/small" sha256sum > "$W/stack"
    etc_links "$L" >> "$W/stack"
    awk -F '\t' 'FILENAME == ARGV[1] { plan[$2]; next } FILENAME == ARGV[2] { stack[$2] = $1; next }
      !($2 in plan) && (!($2 in stack) || stack[$2] != $1) { print "maybe\t" $2 }' "$W/flags" "$W/stack" "$W/now" > "$W/maybe"
    cat "$W/maybe" >> "$W/flags"
  else
    awk -F '\t' '{ print "maybe\t" $2 }' "$W/now" > "$W/flags"
  fi
  # Without a record, any file may have changed since.
  whole_record "$S/etc.rec" || awk -F '\t' '{ print $2 }' "$W/now" > "$W/changed"
  : > "$W/pristine"
  if [[ -s $W/changed ]]; then
    # A file of settings as its package ships it is the package's. One that has gone since is no package's either,
    # and a link none.
    awk -F '\t' 'FILENAME == ARGV[1] { if ($1 !~ /^->/) file[$2]; next } $0 in file' "$W/now" "$W/changed" > "$W/changed.files"
    (hashes "$R/" "$W/changed.files" md5sum) > "$W/md5" 2> /dev/null || : > "$W/md5"
    awk -v pristines="$W/pristine" "$whole"'
      FILENAME == ARGV[1] { if (conf && !/^ /) conf = 0; if (conf && match($0, / [0-9a-f]+( obsolete| remove-on-upgrade)*$/)) { p = substr($0, 2, RSTART - 2); split(substr($0, RSTART + 1), s, " "); shipped[whole(p), s[1]] }
        if (/^Conffiles:/) conf = 1; next }
      FILENAME == ARGV[2] { split($0, m, "\t"); if ((m[2], m[1]) in shipped) { pristine[m[2]]; print m[2] > pristines } next }
      { split($0, a, "\t"); if (a[1] != "plan" && (a[2] in pristine)) $0 = "-\t" a[2]; print }' "$R/var/lib/dpkg/status" "$W/md5" "$W/flags" > "$W/flags.next"
    mv -T "$W/flags.next" "$W/flags"
  fi
  if [[ -s $W/changed ]]; then
    # Of what the plan puts in place (flagged plan), while the run was stopped before its scripts: a file that the
    # plan's copy got to, and that differs from the old system's now, the user changed. One that it didn't get to,
    # as something was there first, may be the user's or the system's, unless it's as the new stack has it. What
    # the carry put beside a file of the user's, as the new stack has it, is nobody's.
    : > "$W/edited"
    if [[ -n $stopped && -z $unsure && -z $later ]]; then
      awk -F '\t' 'FILENAME == ARGV[1] { changed[$0]; next } $1 == "plan" && ($2 in changed) { print $2 }' "$W/changed" "$W/flags" | names > "$W/in"
      while IFS= read -r -d '' p; do
        entry "$R/${p#./}" || continue
        ! same "$L/$p" "$R/${p#./}" || continue
        if there "$G/$p" || [[ ! -f $S/staged ]]; then
          printf 'maybe\0%s\0' "$p"
        elif entry "$P/$p" && ! same "$P/$p" "$R/${p#./}"; then
          printf 'mine\0%s\0' "$p"
        fi
      done < "$W/in" | lines | paste - - > "$W/edited"
    fi
    : > "$W/theirs"
    if regular "$S/beside"; then
      awk -F '\t' 'FILENAME == ARGV[1] { changed[$0]; next } ($1 in changed) { print $1; print $2 }' "$W/changed" "$S/beside" | names > "$W/in"
      while IFS= read -r -d '' p && IFS= read -r -d '' k; do
        if same "$L/$k" "$R/${p#./}"; then printf '%s\0' "$p"; fi
      done < "$W/in" | lines > "$W/theirs"
    fi
    awk -F '\t' 'FILENAME == ARGV[1] { e[$2] = $1; next } FILENAME == ARGV[2] { s[$0]; next }
      ($2 in s) { $0 = "-\t" $2 } $1 == "plan" && ($2 in e) { $0 = e[$2] "\t" $2 } { print }' "$W/edited" "$W/theirs" "$W/flags" > "$W/flags.next"
    mv -T "$W/flags.next" "$W/flags"
  fi
  # A run that stopped before its scripts began copies /etc again for them, as the user may have changed it since.
  if [[ -n $stopped && -z $unsure ]]; then rm -rf "${S:?}/etc" "$S/etc.list" "$S/put"; fi
  if [[ -n $unsure && -s $W/changed && -d $S/etc ]]; then
    n=1
    while there "$S/since/$n"; do n=$((n + 1)); done
    rm -rf "$S/since/$n.tmp"
    awk 'FILENAME == ARGV[1] { pristine[$0]; next } !($0 in pristine)' "$W/pristine" "$W/changed" | names > "$W/in"
    while IFS= read -r -d '' p; do
      entry "$R/${p#./}" || continue
      ! same "$S/$p" "$R/${p#./}" || continue
      for k in "$S/since"/*; do
        ! { [[ $k != *.tmp ]] && same "$k/$p" "$R/${p#./}"; } || continue 2
      done
      mkdir -p "$S/since/$n.tmp/${p%/*}"
      whole_file "$R/${p#./}" "$S/since/$n.tmp/$p"
    done < "$W/in"
    if [[ -d $S/since/$n.tmp ]]; then
      sync
      mv -T "$S/since/$n.tmp" "$S/since/$n"
    fi
  fi
  checkpoint "$W/flags"
}
# own_etc: once the packages' scripts have run, which files are still the user's, or may be: those that are as
# the user had them before the scripts, and those as a run that stopped found them, which may be. What the plan
# put in place is the user's in the same way, when no script displaced it, and a copy that found the system's own
# in its place, still in G, goes aside. One that a script changed is aside, and what's there is the package's.
own_etc() {
  local flag p k
  # What the plan's copy hasn't got to yet, which settle puts in place after the scripts, as a link that leads
  # nowhere until its package is here, or a file whose place a script has freed. placed flags it then.
  awk -F '\t' '$1 == "place" && ($2 == "new" || $2 == "edit" || $2 == "mixed") && $3 ~ /^\.\/etc\// { print $3 }' "$S/decided" | names > "$W/in"
  while IFS= read -r -d '' p; do
    if there "$G/$p" && ! displaced_path "$p"; then printf '%s\0' "$p"; fi
  done < "$W/in" > "$S/unplaced.next"
  mv -T "$S/unplaced.next" "$S/unplaced"
  {
    awk -F '\t' '{ print $1; print $2 }' "$S/etc.list"
    [[ ! -d $S/since ]] || (cd "$S/since" && find -P . -mindepth 2 '(' -type f -o -type l ')' -print0) | lines |
      awk '{ sub(/^\.\/[^\/]*\//, "./"); print "maybe"; print }'
  } | names > "$W/in"
  while IFS= read -r -d '' flag && IFS= read -r -d '' p; do
    entry "$R/${p#./}" || continue
    if [[ $flag == plan ]]; then
      if there "$G/$p" || displaced_path "$p" || shipped_ahead "$p"; then continue; fi
      flag=mine
    fi
    if same "$S/$p" "$R/${p#./}"; then
      printf '%s\0%s\0' "$flag" "$p"
      continue
    fi
    for k in "$S/since"/*; do
      if [[ $k != *.tmp ]] && same "$k/$p" "$R/${p#./}"; then
        printf 'maybe\0%s\0' "$p"
        break
      fi
    done
  done < "$W/in" | lines | awk '{ f = $0; getline p; if (!(p in seen) || f == "mine") seen[p] = f } END { for (p in seen) print seen[p] "\t" p }' > "$W/flags"
  checkpoint "$W/flags"
}
# joined_etc: in a run that goes on after its scripts began, what settle has put in place below /etc since /etc was
# copied for them, as S/put lists it, joins that copy, as no script has run since. So own_etc and trampled know it
# as the plan's. What the scripts found there before, which the user has taken away since, is kept first, as a run
# that stopped keeps what changed meanwhile, in S/since/N, and only once that's in place does the copy for the
# scripts change: S/since/N.tmp holds nothing that isn't still where it came from, so a stop anywhere leaves each
# version in S/etc or S/since/N, and the next run, which deletes the half-made N.tmp, makes it again.
joined_etc() {
  local p n=1
  [[ -d $S/etc && -f $S/put ]] || return 0
  while there "$S/since/$n"; do n=$((n + 1)); done
  rm -rf "$S/since/$n.tmp"
  while IFS= read -r -d '' p; do
    if joining "$p" && entry "$S/$p"; then
      mkdir -p "$S/since/$n.tmp/${p%/*}"
      whole_file "$S/$p" "$S/since/$n.tmp/$p"
    fi
  done < "$S/put"
  if [[ -d $S/since/$n.tmp ]]; then
    sync
    mv -T "$S/since/$n.tmp" "$S/since/$n"
  fi
  while IFS= read -r -d '' p; do
    if ! joining "$p" || { ! entry "$S/$p" && there "$S/$p"; }; then continue; fi
    mkdir -p "$S/${p%/*}"
    whole_file "$R/${p#./}" "$S/$p"
  done < "$S/put"
  sync
  rm -f "$S/put"
}
# joining PATH: PATH is below /etc, settle has put it in place, so G holds nothing of it, it's there, and it isn't as
# the copy for the scripts has it, so joined_etc joins it to that copy.
joining() {
  [[ $1 == ./etc/* ]] && ! there "$G/$1" && entry "$R/${1#./}" && ! same "$S/$1" "$R/${1#./}"
}
# shipped_ahead PATH: it's a file of settings of the user's package that the plan put in place before the package,
# as the package shipped it, and is still so: it's the package's, not the user's.
shipped_ahead() { ahead_as_shipped "$1" && same "$P/$1" "$R/${1#./}"; }
# ahead_as_shipped PATH: the plan puts it in place before its package, and the old system had it as the package
# shipped it, so that copy is the package's.
ahead_as_shipped() {
  local had=$P/var/lib/dpkg/status sum
  regular "$had" || had=$M/dpkg/status
  # Through the environment, as -v would read a backslash in the name as the start of an escape.
  want=$(printf '%s\0' "$1" | lines) awk -F '\t' '$3 == ENVIRON["want"] && $1 == "place" && $2 == "new" && $4 == "package" { found = 1 } END { exit !found }' "$S/decided" || return 1
  regular "$P/$1" && sum=$(md5sum < "$P/$1") && grep -qF -- " ${1#.} ${sum:0:32}" "$had"
}
# placed: once settle has put in place, after the scripts, what own_etc found still in G, it's the user's in the
# record, as later runs go by it. It runs before leftovers takes G away, so a run that stops after it does it again.
placed() {
  local p
  [[ -s $S/unplaced ]] || return 0
  # What leftovers has put aside, as a run that stopped in it did, isn't in G either, and isn't the plan's, and
  # neither is a file of settings as its package shipped it, which leftovers takes away.
  : > "$W/late.lines"
  [[ ! -f $S/late ]] || lines < "$S/late" > "$W/late.lines"
  while IFS= read -r -d '' p; do
    if ! there "$G/$p" && entry "$R/${p#./}" && ! grep -qxF -- "$(printf '%s\0' "$p" | lines)" "$W/late.lines" && ! ahead_as_shipped "$p"; then printf '%s\0' "$p"; fi
  done < "$S/unplaced" | lines | awk '{ print "mine\t" $0 }' > "$W/placed"
  flags | awk -F '\t' 'FILENAME == ARGV[1] { mine[$2]; next } !($2 in mine) { print } END { for (p in mine) print "mine\t" p }' "$W/placed" - > "$W/flags"
  checkpoint "$W/flags"
}
# lists_now FILE: "MD5  PATH" for each of dpkg's lists, whose names are plain, by name, as S/lists.later keeps it.
lists_now() {
  find -P "$R/var/lib/dpkg/info" -maxdepth 1 -name '*.list' -type f -print0 | sort -z | xargs -0 -r md5sum > "$1"
}
# trampled: a file that came before the packages, and that one of them has overwritten with its own, or that
# a script of theirs has deleted or, below /etc, changed, goes aside as the VM had it. Elsewhere a program
# that's started may go on with its own data. remade is what the packages' scripts make of all that's there,
# with what the user has in it.
remade='^\./etc/((passwd|group|shadow|gshadow|subuid|subgid)-?|ld\.so\.cache|\.pwd\.lock|alternatives/.*|mailcap|ssl/certs/(ca-certificates\.crt|java/cacerts)|(xml|sgml)/.*\.old)$'
trampled() {
  local how what p to
  : >> "$S/displaced"
  # What a package has below a folder that the user's link leads to is where that leads. In a later run, only
  # the lists that this run's packages have changed count, by their contents, as reopen recorded them.
  led "$R/"
  if [[ -n $later ]]; then
    lists_now "$W/lists"
    regular "$S/lists.later" || : > "$S/lists.later"
    awk 'FILENAME == ARGV[1] { had[$0]; next } !($0 in had) { sub(/^[0-9a-f]*  /, ""); print }' "$S/lists.later" "$W/lists" > "$W/changed.lists"
  else
    find -P "$R/var/lib/dpkg/info" -maxdepth 1 -name '*.list' -type f -print > "$W/changed.lists"
  fi
  awk "$whole"' { f = $0; while ((getline line < f) > 0) print whole(line); close(f) }' "$W/changed.lists" | through in > "$W/shipped"
  awk -F '\t' 'what == "shipped" { shipped[$0]; next } what == "displaced" { if (NF == 3 && $3 == ".") did[$1]; next }
    $1 == "place" && $2 != "have" && !($3 in did) { print (($3 in shipped) && $2 == "new" ? ($4 == "package" ? "ahead" : "shipped") : "-"); print $2; print $3 }' \
    what=shipped "$W/shipped" what=displaced "$S/displaced" what=decided "$S/decided" | names > "$W/in"
  while IFS= read -r -d '' how && IFS= read -r -d '' what && IFS= read -r -d '' p; do
    ! there "$G/$p" || continue
    # In a later run, what's below /etc is the user's by the record alone, as below. A file of settings that the
    # plan put in place before its package, as the package shipped it, is the package's to change.
    [[ -z $later || $p != ./etc/* ]] || continue
    if [[ $p == ./etc/* ]] && ahead_as_shipped "$p"; then continue; fi
    to=$R/${p#./}
    if ! there "$to"; then
      # In a later run, the user may have deleted it before.
      if [[ -n $later ]] && ! grep -qxF -- "$(printf '%s\0' "$p" | lines)" "$S/was"; then
        :
      elif [[ $p == ./etc/* && -d $S/etc ]] && ! there "$S/$p"; then
        # /etc as the scripts found it hadn't it: what deleted it was the user, while the run was stopped.
        displaced "$p" "it was gone before the packages' scripts ran"
      else
        displaced "$p" "a package's script has deleted it"
      fi
    elif folder "$P/$p" || same "$P/$p" "$to"; then
      continue
    elif [[ $how == shipped || ($how == ahead && -L $P/$p) ]]; then
      displaced "$p" "a package has one of its own there now"
    elif [[ $p == ./etc/* ]] && same "$S/$p" "$to"; then
      # As it was before the scripts: what changed it was the user, while the run was stopped.
      continue
    elif [[ -z $later && $p == ./etc/* && ! $p =~ $remade && ($what == new || $what == edit) ]] && ! as_shipped "$P" "$p"; then
      displaced "$p" "a package's script has changed it"
    fi
  done < "$W/in"
  [[ -d $S/etc ]] || return 0
  # S/etc.list has the files below /etc that are the user's, or may be, and S/etc has them as the run found them
  # before the scripts. What the plan put in place is settled above. One that changed while a run was stopped, as
  # S/since has it, may have changed by the user's hand or a script's, so it's named so.
  # Of what the plan put in place, a file that both the user and the machine write has the user's lines in it
  # alone, so it's theirs here.
  local flag k n sure=() maybe=() before=() before_maybe=()
  awk -F '\t' 'FILENAME == ARGV[1] { if ($1 == "place" && $2 == "mixed") mixed[$3]; next }
    { if ($1 == "plan" && ($2 in mixed)) $1 = "mixed"; print $1; print $2 }' "$S/decided" "$S/etc.list" | names > "$W/in"
  while IFS= read -r -d '' flag && IFS= read -r -d '' p; do
    if [[ $flag == mixed ]]; then
      if there "$G/$p"; then continue; fi
      flag=mine
    fi
    [[ ! $p =~ $remade && $flag != plan ]] || continue
    entry "$S/$p" || continue
    if same "$S/$p" "$R/${p#./}" || as_shipped "$S" "$p"; then continue; fi
    for k in "$S/since"/*; do
      if [[ $k != *.tmp ]] && same "$k/$p" "$R/${p#./}"; then
        if [[ $flag == mine ]]; then before+=("$p"); else before_maybe+=("$p"); fi
        continue 2
      fi
    done
    if [[ $flag == mine ]]; then sure+=("$p"); else maybe+=("$p"); fi
  done < "$W/in"
  [[ ${#sure[@]} == 0 ]] || keep "$S" "a package's script has changed or deleted it" < <(printf '%s\0' "${sure[@]}")
  [[ ${#maybe[@]} == 0 ]] || keep "$S" "a package's script has changed or deleted it, and it may be yours" < <(printf '%s\0' "${maybe[@]}")
  [[ ${#before[@]} == 0 ]] || keep "$S" "it changed while the carry was stopped, by your hand or a package's script, and what it was before is yours" < <(printf '%s\0' "${before[@]}")
  [[ ${#before_maybe[@]} == 0 ]] || keep "$S" "it changed while the carry was stopped, by your hand or a package's script, and what it was before may be yours" < <(printf '%s\0' "${before_maybe[@]}")
  # Each copy that a run that stopped made, of a file that a script has changed again, by its number, the order that
  # they were made in, as keep numbers what it lays in this order. A glob has the tenth before the second.
  for ((n = 1; ; n++)); do
    k=$S/since/$n
    [[ -d $k ]] || break
    # By name, as keep lays and names them in this order.
    (cd "$k" && find -P . '(' -type f -o -type l ')' -print0) | sort -z > "$W/in"
    while IFS= read -r -d '' p; do
      [[ ! $p =~ $remade ]] || continue
      ! same "$k/$p" "$R/${p#./}" || continue
      printf '%s\0' "$p"
    done < "$W/in" > "$W/since"
    keep "$k" "it changed while the carry was stopped, by you or by a package's script, so it may be yours, and a package's script has changed it again" < "$W/since"
  done
}
# as_shipped TREE PATH: it's a file of settings as its package ships it, and TREE had it as the old one did, so
# dpkg has only put the new version's in its place.
as_shipped() {
  local old new had=$P/var/lib/dpkg/status
  regular "$had" || had=$M/dpkg/status
  if ! regular "$R/${2#./}" || ! regular "$1/$2"; then return 1; fi
  old=$(md5sum < "$1/$2") new=$(md5sum < "$R/${2#./}")
  grep -qF -- " ${2#.} ${new:0:32}" "$R/var/lib/dpkg/status" && grep -qF -- " ${2#.} ${old:0:32}" "$had"
}

# asked_for: what apt notes of each package that's here and waits for nothing: whether the user asked for it
# by name, and holds it.
asked_for() {
  local what ids term
  entries "$R/var/lib/dpkg/status" > "$W/now"
  for what in auto manual hold; do
    ids=()
    awk -v what=$what 'FILENAME == ARGV[1] { if ($2 == "installed" || $2 ~ /^triggers-/) here[$1]; next } FILENAME == ARGV[2] { waits[$1]; next }
      ($3 in here) && !($3 in waits) && (what == "hold" ? $5 == "hold" : $6 == what) { print $3 }' "$W/now" "$S/waiting" "$S/packages" > "$W/ids"
    while IFS= read -r term; do ids+=("$term"); done < "$W/ids"
    [[ ${#ids[@]} == 0 ]] || manage apt-mark -c "$W/apt.conf" "$what" "${ids[@]}" || note installs "apt can't mark as $what: ${ids[*]}"
  done
}

# installs: the user's packages, as S/packages has them. S/waiting has the IDs of those that a later run
# tries again. The files that the VM had of any other that isn't here go aside in resolve.
installs() {
  local rank what id v hold mark state cur k n why ending='' carried="What the VM had of it is in /var/lib/devvm/carried"
  rm -f "$S/named.waiting"
  (umask 077 && : > "$M/packages.log")
  : >> "$S/why"
  : >> "$S/banned"
  apt_settings
  # To give up on what waits, there's only what a run that stopped had begun to end first.
  if [[ -n $close && -n $later ]]; then ending=yes; fi
  if [[ -z $ending || -d $S/etc ]]; then
    [[ -n $ending ]] || : > "$S/why"
    down=''
    if [[ ! -d $S/etc ]]; then
      # Before a script runs: the files below /etc that are the user's or may be, by the record, /etc as it is
      # then, and the record of it. In a later run, also what of the old layer is there.
      flags | awk -F '\t' '$1 == "mine" || $1 == "maybe" || $1 == "plan"' > "$S/etc.list.next"
      mv -T "$S/etc.list.next" "$S/etc.list"
      if [[ -n $later ]]; then
        awk -F '\t' '$1 == "place" { print $3 }' "$S/decided" | names > "$W/in"
        while IFS= read -r -d '' why; do ! there "$R/${why#./}" || printf '%s\0' "$why"; done < "$W/in" | lines > "$S/was"
      fi
      rm -rf "$S/etc.new"
      cp -a "$R/etc" "$S/etc.new"
      sync
      mv -T "$S/etc.new" "$S/etc"
      flags > "$W/flags"
      checkpoint "$W/flags"
    fi
    # From here on until the run ends, the carry's own steps write below /etc: ready's dpkg already can.
    : > "$S/scripts"
    sync
    ready
    if [[ -z $down ]]; then
      if [[ -z $ending ]]; then
        step restore
        bring
      fi
    elif [[ -f $S/installing || -d $S/state ]]; then
      die "$down, so the installs that a run that stopped had begun can't be ended yet"
    elif [[ ! -f $S/did.restore && ! -s $S/packages ]]; then
      note installs "$down, so it doesn't have the architectures that you added, and debconf and ucf don't have your answers"
    fi
    give_state
    trampled
    own_etc
  fi
  todo
  : > "$W/waiting"
  while read -r rank what id v hold mark state cur; do
    IFS=$'\t' read -r k why <<< "$(awk -F '\t' -v id="$id" '$1 == id { line = $2 "\t" $3 } END { print line }' "$S/why" "$S/banned")"
    [[ -n $k ]] || k=wait why=${down:-"apt didn't get to it"}
    if [[ $k == wait && -z $close ]]; then echo "$id" >> "$W/waiting"; else k=out; fi
    if [[ $what == remove || $what == purge ]]; then
      note "$([[ $k == wait ]] && echo waiting || echo installs)" "package $id: you removed it, and the new stack has it again: $why"
    elif [[ $k == wait ]]; then
      if [[ $cur == - ]]; then
        note waiting "package $id $v: it waits for its source, and isn't installed yet: $why"
      else
        note waiting "package $id: you had $v, which waits for its source, and it's $cur until then: $why"
      fi
    elif [[ $cur == - ]]; then
      note installs "package $id $v: it isn't installed: $why. $carried"
    else
      note installs "package $id: you had $v, and it's $cur now: $why. $carried"
    fi
  done < "$W/todo"
  [[ -n $later ]] || awk 'FILENAME == ARGV[1] { if ($2 == "installed") here[$1]; next }
    $2 == "dropped" && !($3 in here) { print "package " $3 " " $4 ": the new stack doesn\047t have it any more. What the VM had of it is in /var/lib/devvm/carried, and sudo apt-get install " $3 " brings it back" }' "$W/now" "$S/packages" >> "$S/named.installs"
  sync
  mv -T "$W/waiting" "$S/waiting"
  asked_for
  rm -rf "$R/var/cache/apt/devvm-carry"
}

# resolve: what becomes of each path that waited for its package, now that it's known: dpkg's when the
# package is here as the VM had it or newer, aside when it isn't, or waiting still. And what installs
# displaced goes aside.
resolve() {
  local key id v hold state cur as p
  if [[ ! -f $S/resolved ]]; then
    rm -rf "$A"
    mkdir -m 700 "$A"
    : >> "$S/displaced"
    entries "$R/var/lib/dpkg/status" > "$W/now"
    awk 'FILENAME == ARGV[1] { v[$1] = $4; s[$1] = $2; next } { print $0, (($2 in s) ? (s[$2] ~ /^(installed|triggers-.*)$/ ? v[$2] : s[$2] == "config-files" ? "rc" : "-") : "-") }' "$W/now" "$S/keys" > "$W/joined"
    while read -r key id v hold state cur; do
      as=aside
      if [[ $cur != - ]] && [[ $state == config-files || $cur == "$v" ]]; then
        as=dpkg
      elif grep -qxF -- "$id" "$S/waiting"; then
        as='wait'
      elif [[ $cur != - && $cur != rc && $hold != hold ]] && newer "$cur" "$v"; then
        as=dpkg
      fi
      printf '%s\t%s\t%s\n' "$key" "$as" "$([[ $cur != "$v" ]] || echo same)"
    done < "$W/joined" > "$W/outcomes"
    : > "$W/out.lines"
    : > "$W/again.lines"
    awk -F '\t' -v OFS='\t' -v out="$W/out.lines" -v again="$W/again.lines" '
      what == "outcomes" { as[$1] = $2; same[$1] = $3; next }
      what == "displaced" { if (NF == 3 && $3 == ".") away[$1]; next }
      $1 == "wait" && as[$4] == "dpkg" { if ($2 != "info") print $3 "\t" $4 "\t" same[$4] > again; $1 = $2 == "info" ? "again" : "dpkg"; $2 = "-"; $4 = "" }
      $1 == "wait" && as[$4] == "aside" { $1 = "aside"; $2 = "system"; $4 = ""; print > out }
      $1 == "place" && ($3 in away) { $1 = "aside"; $2 = "system"; $4 = ""; print > out }
      { print }' what=outcomes "$W/outcomes" what=displaced "$S/displaced" what=decided "$S/decided" > "$S/decided.next"
    awk 'FILENAME == ARGV[1] { if ($2 == "wait") waits[$1]; next } $1 in waits' "$W/outcomes" "$S/keys" > "$S/keys.next"
    # The report's line of each that goes aside so, from the whole lines alone.
    awk -F '\t' 'NF == 3 && $3 == "." { print $2 }' "$S/displaced" | names | tr '\0' '\n' >> "$S/named.displaced"
    altered
    undeleted
    elsewhere
    awk -F '\t' '{ print $3 }' "$W/out.lines" | names > "$S/out"
    if [[ -s $S/out ]]; then
      room "$W/out.lines"
      copy system "$P" "$S/out" "$A"
    fi
    while IFS= read -r -d '' p; do there "$A/$p" || die "a copy is missing: ${p:0:300}"; done < "$S/out"
    # The entries of the packages that aren't here, from dpkg's own list.
    if awk '$2 == "aside" { found = 1 } END { exit !found }' "$W/outcomes"; then
      p=$P/var/lib/dpkg/status
      regular "$p" || p=$M/dpkg/status
      mkdir -p "$A/var/lib/dpkg"
      awk 'function entry() { if ((name in gone) || ((name ":" arch) in gone)) print all; all = name = arch = "" }
        FILENAME == ARGV[1] { if ($2 == "aside") gone[$1]; next }
        { all = all $0 "\n" }
        /^Package: / { name = $2 }
        /^Architecture: / { arch = $2 }
        $0 == "" { all = substr(all, 1, length(all) - 1); entry() }
        END { if (all != "") entry() }' "$W/outcomes" "$p" > "$W/entries" || die "can't read the old system's packages"
      # An earlier run of this carry has put the ones of other packages there.
      rm -f "$S/joined"
      if [[ -n $later ]] && regular "$C/var/lib/dpkg/status" && roots_own "$C/var" && roots_own "$C/var/lib" && roots_own "$C/var/lib/dpkg"; then
        cat "$C/var/lib/dpkg/status" "$W/entries" > "$A/var/lib/dpkg/status"
        : > "$S/joined"
      else
        cat "$W/entries" > "$A/var/lib/dpkg/status"
      fi
      printf './var/lib/dpkg/status\0' >> "$S/out"
    fi
    sync
    : > "$S/resolved"
  fi
  [[ ! -f $S/joined || ! -f $A/var/lib/dpkg/status ]] || rm -f "$C/var/lib/dpkg/status"
  lay_all "$S/out" one
  [[ ! -f $S/decided.next ]] || mv -T "$S/decided.next" "$S/decided"
  [[ ! -f $S/keys.next ]] || mv -T "$S/keys.next" "$S/keys"
  sync
  rm -f "$S/displaced" "$S/joined" "$S/resolved"
}
# rules: what dpkg was told by hand in the old system and wasn't in the new one. The scripts of packages
# tell it such things too, and those that are here have done it again.
rules() {
  local f p
  for f in statoverride diversions; do
    regular "$P/var/lib/dpkg/$f" || continue
    rules_in "$P/var/lib/dpkg/$f" > "$W/rules"
    for p in "$M/dpkg/$f" "$R/var/lib/dpkg/$f"; do ! regular "$p" || rules_in "$p"; done > "$W/rules.known"
    ! awk 'FILENAME == ARGV[1] { known[$0]; next } !($0 in known) { found = 1 } END { exit !found }' "$W/rules.known" "$W/rules" ||
      note rules "/var/lib/dpkg/$f: you gave dpkg rules of your own, and the new system doesn't have them, so yours are in /var/lib/devvm/carried/var/lib/dpkg/$f"
  done
}
# rules_in FILE: one a line, and of the diversions only those that no package made.
rules_in() {
  case $1 in
  */diversions) awk 'NR % 3 == 1 { from = $0 } NR % 3 == 2 { to = $0 } NR % 3 == 0 && $0 == ":" { print from " " to }' "$1" ;;
  *) cat "$1" ;;
  esac
}
# altered: the files in W/again.lines, whose packages are here again, that had another owner, mode or
# attributes than their package gives them now, and the links that the user had made lead elsewhere. In a
# newer version, a link that's as old as its package was the package's own.
altered() {
  local p key same to
  # What a link of the user's leads out of the system to is theirs, and elsewhere names such a link.
  led "$R/"
  awk -F '\t' '{ print $1 }' "$W/again.lines" | through out | awk 'NR % 3 == 1' > "$W/out"
  awk -F '\t' -v OFS='\n' 'FILENAME == ARGV[1] { out[$0]; next } !($1 in out) { print $1, $2, $3 }' "$W/out" "$W/again.lines" | names > "$W/in"
  while IFS= read -r -d '' p && IFS= read -r -d '' key && IFS= read -r -d '' same; do
    to=$R/${p#./}
    if [[ -L $P/$p ]]; then
      ! same "$P/$p" "$to" || continue
      # To the nanosecond, as a script can make the link in the second that its package came.
      [[ -n $same ]] || { there "$to" && regular "$P/var/lib/dpkg/info/$key.list" && [[ -n $(find -P "$P/$p" -prune -newer "$P/var/lib/dpkg/info/$key.list" -print) ]]; } || continue
      note altered "$(shown "$p"): it was a link to $(readlink "$P/$p" | tr -c '[:print:]\n' ' '), and its package has its own there now"
    elif regular "$P/$p" && regular "$to"; then
      printf '%s\0' "$p"
    fi
  done < "$W/in" > "$W/both"
  [[ -s $W/both ]] || return 0
  lines < "$W/both" > "$W/both.lines"
  (cd "$P" && xargs -0 stat -c %u:%g:%a -- < "$W/both") > "$W/had"
  (cd "$R/" && xargs -0 stat -c %u:%g:%a -- < "$W/both") > "$W/has"
  marks "$P" "$W/both.lines" > "$W/had.marks"
  marks "$R/" "$W/both.lines" > "$W/has.marks"
  for p in passwd group; do
    if regular "$P/etc/$p"; then cat "$P/etc/$p"; else cat "$R/etc/$p"; fi > "$W/$p.had"
    cat "$R/etc/$p" > "$W/$p.has"
  done
  paste "$W/had" "$W/has" "$W/both.lines" | awk -F '\t' -v W="$W" '
    function names_of(f, to, line, a) { while ((getline line < (W "/" f)) > 0) { split(line, a, ":"); if (!(a[3] in to)) to[a[3]] = a[1] } to["0"] = "root" }
    function marks_in(f, to, p, line) { while ((getline p < (W "/" f)) > 0 && (getline line < (W "/" f)) > 0) to[p] = line }
    function own(s, users, groups, attrs, a, n, i, b, out) {
      split(s, a, ":"); n = split(attrs, b, "\t"); out = ""
      for (i = 1; i <= n; i++) if (b[i] != "" && b[i] !~ /^trusted\./) out = out b[i] "\t"
      all = out; gsub(/=[^\t]*/, "", out); gsub(/\t/, " ", out); sub(/ $/, "", out)
      return ((a[1] in users) ? users[a[1]] : a[1]) ":" ((a[2] in groups) ? groups[a[2]] : a[2]) "\047s with mode " a[3] (out == "" ? "" : " and the attributes " out)
    }
    BEGIN { names_of("passwd.had", u1); names_of("group.had", g1); names_of("passwd.has", u2); names_of("group.has", g2); marks_in("had.marks", m1); marks_in("has.marks", m2) }
    { was = own($1, u1, g1, m1[$3]); a1 = all; is = own($2, u2, g2, m2[$3]); if (was != is || a1 != all) print "/" substr($3, 3) ": it was " was ", and its package has it as " is " now" }' >> "$S/named.altered"
}
# elsewhere: the links of the user's that lead out of the system layers, where a package of theirs has files
# that aren't there, or not as it ships them, since the carry leaves what's there alone.
elsewhere() {
  local key f sum link to last=''
  led "$R/"
  # Each package that this run has installed, at whichever version.
  awk '$6 != "-" && $6 != "rc" { print $1 }' "$W/joined" > "$W/installed"
  while read -r key; do
    f=$R/var/lib/dpkg/info/$key
    regular "$f.list" || continue
    # When a package has no sums of its files, dpkg makes those of what it has put in place. Of the others
    # there's only whether they're there.
    if regular "$f.md5sums"; then cat "$f.md5sums"; fi | awk -v key="$key" "$whole"' what == "sums" { sum[whole("/" substr($0, 35))] = substr($0, 1, 32); next }
      $0 != "/." { p = whole($0); print key "\t" (p in sum ? sum[p] : "-") "\t" p }' what=sums - what=list "$f.list"
  done < "$W/installed" > "$W/sums"
  awk -F '\t' '{ print $3 }' "$W/sums" | through out > "$W/out"
  awk -F '\t' 'FILENAME == ARGV[1] { if (FNR % 3 == 1) p = $0; else if (FNR % 3 == 2) to[p] = $0; else link[p] = $0; next }
    $3 in to { print $1; print $2; print link[$3]; print to[$3] }' "$W/out" "$W/sums" | names > "$W/in"
  while IFS= read -r -d '' key && IFS= read -r -d '' sum && IFS= read -r -d '' link && IFS= read -r -d '' to; do
    [[ $key/$link != "$last" ]] || continue
    # The user's mask of a package's file, a link to /dev/null, holds no files of theirs.
    [[ ! $to =~ ^\./(dev|proc|sys|run|tmp)(/|$) ]] || continue
    f=$R/${to#./}
    if [[ $sum == - ]]; then
      ! there "$f" || continue
    elif regular "$f" && [[ $(md5sum < "$f") == "$sum "* ]]; then
      continue
    fi
    last=$key/$link
    printf '%s\0%s\0' "$key" "$link"
  done < "$W/in" | lines | awk 'NR % 2 { key = $0; next } !((key, $0) in did) { did[key, $0]; if (!($0 in keys)) order[++n] = $0; keys[$0] = keys[$0] " " key }
    END { for (i = 1; i <= n; i++) { print order[i]; print substr(keys[order[i]], 2) } }' | names > "$W/in2"
  while IFS= read -r -d '' link && IFS= read -r -d '' key; do
    note altered "$(shown "$link"): it leads to files of your own out of the system, which stay as they are, so not all that these packages ship is among them: $key. sudo apt-get install --reinstall $key puts it there, over yours"
  done < "$W/in2"
}

# undeleted: the files that the user had deleted from a package of their own, which has them again. The
# whole of such a package was in the old layer, so what its list has and the layer hasn't was deleted. Only
# an upgrade leaves out a link that's the same in both versions, and dpkg doesn't write a file again that a
# package of the stack's shares with it, as the two architectures of one do.
undeleted() {
  local key what p f
  awk 'FILENAME == ARGV[1] { if ($2 == "want" || $2 == "up") mine[$3] = $2; next } FILENAME == ARGV[2] { if ($2 == "dpkg") back[$1]; next } ($2 in mine) && ($1 in back) { print $1, mine[$2] }' "$S/packages" "$W/outcomes" "$S/keys" > "$W/ids"
  led "$P"
  find -P "$M/dpkg/info" -maxdepth 1 -name '*.list' -type f -exec cat {} + | awk "$whole"' { print whole($0) }' > "$W/shared"
  while read -r key what; do
    f=$P/var/lib/dpkg/info/$key.list
    ! regular "$f" || { echo "$what" && cat "$f"; }
  done < "$W/ids" | awk "$whole"' $0 == "/." { next } /^\// { $0 = whole($0) } { print }' | through in |
    awk -F '\t' 'FILENAME == ARGV[1] { had[$3]; next } FILENAME == ARGV[2] { shared[$0]; next } !/^\.\// { what = $0; next }
      !($0 in had) && !(what == "want" && ($0 in shared)) && !/^\.\/etc\// { print what; print }' "$S/decided" "$W/shared" - > "$W/pairs"
  # What a link that the user has made since leads out of the system to is theirs, and elsewhere names it.
  led "$R/"
  awk 'NR % 2 == 0' "$W/pairs" | through out | awk 'NR % 3 == 1' > "$W/out"
  awk 'FILENAME == ARGV[1] { out[$0]; next } FNR % 2 { what = $0; next } !($0 in out) { print what; print }' "$W/out" "$W/pairs" | names > "$W/in"
  while IFS= read -r -d '' what && IFS= read -r -d '' p; do
    f=$R/${p#./}
    [[ $what == want || ! -L $f ]] || continue
    ! there "$f" || folder "$f" || note altered "$(shown "$p"): you deleted it, and its package has it again"
  done < "$W/in"
}

# --- Nix ---

# nixed COMMAND ARG…: the new system's own Nix, as root, with nothing of root's home and without the daemon,
# which is stopped.
nixed() {
  local c=$1
  shift
  env -i "PATH=$PATH" LC_ALL=C "HOME=$W/home" "$nixbin/$c" --store local "$@" < /dev/null 9>&-
}
# in_profile: W/nix.has, a line for each store path in the profile that profile found: its name, and it.
in_profile() {
  if regular "$R$store/manifest.json"; then
    jq -r '.elements | if type == "object" then to_entries[] | .key as $n | .value.storePaths[] | "\($n) \(.)" else .[].storePaths[] | "\(.[44:]) \(.)" end' "$R$store/manifest.json" 2> "$W/said" > "$W/nix.has"
  else
    nixed nix-env -p "$link" -q --out-path 2> "$W/said" | awk '{ n = $1; $1 = ""; while (match($0, /\/nix\/store\/[^; ]*/)) { print n, substr($0, RSTART, RLENGTH); $0 = substr($0, RSTART + RLENGTH) } }' > "$W/nix.has"
  fi
}
# profile: link, the link that root's Nix profile is changed by, and store, the store path it's on. default
# can lead to root's own profile, whose generations are beside that one.
profile() {
  local n=0
  link='' store=/nix/var/nix/profiles/default
  while [[ -L $R$store ]] && ((n++ < 40)); do
    [[ $store =~ -[0-9]+-link$ ]] || link=$store
    p=$(readlink "$R$store")
    [[ $p == /* ]] || p=${store%/*}/$p
    store=$p
  done
  [[ $store =~ ^/nix/store/[^/]+$ && -d $R$store ]]
}

# nix_installs: what root had installed in Nix, when the shim set root's profile aside for the new stack's.
# Its store paths are in the VM's /nix. One that can't go in the new profile gets a root of its own, so that
# Nix keeps it.
nix_installs() {
  local name line p paths why d=nix/var/nix/profiles nixbin='' link='' store='' roots=$R/nix/var/nix/gcroots/devvm-carried
  regular "$M/nix-root" || return 0
  there "$P/$d/default" || there "$P/$d/per-user/root/profile" || return 0
  : > "$W/nix.has"
  if profile && [[ -x $R$store/bin/nix-env ]]; then nixbin=$R$store/bin; fi
  while read -r name line <&7; do
    paths=() why=''
    [[ $name =~ ^[A-Za-z0-9_][A-Za-z0-9+._?=-]*$ ]] || continue
    for p in $line; do
      [[ $p =~ ^/nix/store/[0-9a-z]{32}-[0-9A-Za-z+._?=-]+$ ]] || continue 2
      there "$R$p" || why="$p isn't there any more"
      paths+=("$p")
    done
    if [[ -n $why ]]; then
      note nix_installs "$name in root's Nix profile: $why"
      continue
    fi
    [[ ${#paths[@]} -gt 0 ]] || continue
    if [[ -z $nixbin ]]; then
      why="the new system has no Nix of root's"
    elif ! profile || ! in_profile; then
      why="the new system's Nix can't read it"
    else
      printf '%s\n' "${paths[@]}" > "$W/nix.want"
      ! awk 'FILENAME == ARGV[1] { has[$2]; next } !($1 in has) { lacks = 1 } END { exit lacks }' "$W/nix.has" "$W/nix.want" || continue
      if awk -v n="${name%%-[0-9]*}" '{ sub(/-[0-9].*/, "", $1) } $1 == n { found = 1 } END { exit !found }' "$W/nix.has"; then
        why="the new profile has another one of that name"
      elif regular "$R$store/manifest.json"; then
        # nix profile on a profile of nix-env's, and nix-env on one of nix profile's, would each break it.
        nixed nix --extra-experimental-features nix-command --option substitute false profile add --profile "$link" "${paths[@]}" > "$W/said" 2>&1 || why=1
      else
        nixed nix-env --option substitute false -p "$link" -i --preserve-installed "${paths[@]}" > "$W/said" 2>&1 || why=1
      fi
      [[ $why != 1 ]] || why="Nix can't: $(awk '/error:/ { on = 1 } on { out = out " " $0 } END { gsub(/[ \t]+/, " ", out); print substr(out, 2, 300) }' "$W/said" | tr -c '[:print:]\n' ' ')"
    fi
    [[ -n $why ]] || continue
    mkdir -p "$roots"
    for p in "${paths[@]}"; do
      line=$roots/$name
      while there "$line" && [[ $(readlink "$line") != "$p" ]]; do line+=.1; done
      there "$line" || ln -s "$p" "$line"
      note nix_installs "$name in root's Nix profile: it isn't in the new one: $why. Nix keeps $p for as long as /${line#"$R"/} is there"
    done
  done 7< "$M/nix-root"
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
  if [[ -n $later ]]; then
    awk -v head="alternative $n: " 'index($0, head) == 1 { found = 1 } END { exit !found }' "$S/undone.alternatives" || return 0
    # What the user has chosen since stays.
    ! regular "$new" || [[ $(head -n 1 "$new") != manual ]] || return 0
  fi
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
  local u was now lacks
  regular "$P/etc/passwd" || return 0
  for u in root "$user"; do
    was=$(awk -F: -v u="$u" '$1 == u { print $7; exit }' "$P/etc/passwd")
    now=$(awk -F: -v u="$u" '$1 == u { print $7; exit }' "$R/etc/passwd")
    [[ -n $was && $was != "$now" ]] || continue
    lacks="user $u had the shell $was, which the new system doesn't have, so it's $now now"
    [[ -z $later ]] || grep -qxF -- "$lacks" "$S/undone.shells" || continue
    if [[ -f $R$was && -x $R$was ]]; then
      awk -F: -v OFS=: -v u="$u" -v s="$was" '$1 == u { $7 = s } { print }' "$R/etc/passwd" > "$W/passwd"
      write "$R/etc/passwd" "$W/passwd"
    else
      note shells "$lacks"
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
  if [[ -z $later ]]; then
    awk -F '\t' '$1 == "place" { print $3 }' "$S/decided" | names > "$W/in"
    while IFS= read -r -d '' f; do
      there "$R/${f#./}" || note finish "$(shown "$f"): it was brought here, and something has deleted it since"
    done < "$W/in"
  fi
  rm -f "$M/report"
  (umask 077 && : > "$M/report")
  for f in waiting plan accounts settle aside late displaced since restore installed installs altered rules nix_installs alternatives shells skeleton triggers units finish; do
    ! regular "$S/named.$f" || cat "$S/named.$f"
  done | awk '!seen[$0]++' | while IFS= read -r f; do
    # A package that was purged again took it along.
    [[ $f != *": you deleted it, and the new stack has it again" || $f == *%*:\ you* ]] || there "$R${f%": you deleted it, "*}" || continue
    printf '%s\n' "$f"
  done > "$M/report"
  {
    awk -F '\t' '{ n[$1]++; b[$1] += $5 * 512 } END { split("place aside dpkg again wait", k, " "); for (i = 1; i <= 5; i++) printf "devvm-carry %s %d %.0f\n", k[i], n[k[i]], b[k[i]] }' "$S/decided"
    echo "devvm-carry waiting $(wc -l < "$S/waiting" | tr -d ' ')"
    echo "devvm-carry named $(wc -l < "$M/report" | tr -d ' ')"
    echo "devvm-carry done"
  } > "$S/result"
  # When this run ended, and the record of /etc: what has changed when the next one starts is the user's.
  : > "$S/ended"
  flags > "$W/flags"
  checkpoint "$W/flags"
  rm -f "$M/carry.running" "$S/scripts"
  sync
  give_back
  rm -f "$S/held"
  trap - EXIT
  mv -T "$S/result" "$M/carry.done"
  sync
}

ended() {
  local rc=$?
  trap - EXIT
  set +e
  # The run ends with its own status, and give_back says which daemon doesn't start again.
  give_back || true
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

# gather: in a later run, S/mine.links, the links that the user has made or changed since the run before ended,
# added to those of the runs before. A run that stopped gathers again as it goes on, as the user may have made
# more since. A link that a package's script makes is in no list, so it counts as the user's, as does one that
# dpkg had put in place when it was stopped before it wrote its list.
gather() {
  local p of
  regular "$S/ended" || die "an earlier run left no mark of when it ended"
  # Each path that a package has, with its list, the first by name of those that have it. dpkg's own files have
  # plain names.
  find -P "$R/var/lib/dpkg/info" -maxdepth 1 -name '*.list' -type f -print | sort > "$W/lists"
  awk "$whole"' { f = $0; while ((getline line < f) > 0) print whole(line) "\t" f; close(f) }' "$W/lists" > "$W/packaged"
  (cd "$R/" && find -P . -xdev -path ./home -prune -o -path ./var/lib/devvm -prune -o -type l -cnewer "$S/ended" -print0) | lines |
    awk -F '\t' 'FILENAME == ARGV[1] { if (!($1 in of)) of[$1] = $2; next } { print $0; print (($0 in of) ? of[$0] : "") }' "$W/packaged" - | names > "$W/in"
  while IFS= read -r -d '' p && IFS= read -r -d '' of; do
    # dpkg puts a link that it unpacks in place at the end of the unpack and writes the list after, so a link
    # that hasn't changed since the list that has it was written is that package's. A link that's moved or
    # copied with its time changes all the same.
    [[ -z $of || -n $(find -P "$R/${p#./}" -prune -cnewer "$of" -print) ]] || continue
    printf '%s\0' "$p"
  done < "$W/in" > "$W/found"
  [[ -f $S/mine.links ]] || : > "$S/mine.links"
  cat "$S/mine.links" "$W/found" | sort -zu > "$S/mine.links.next"
  mv -T "$S/mine.links.next" "$S/mine.links"
}

# after_installs: what the installs kept for a run that stops in them goes, once they're done.
after_installs() {
  [[ ! -f $S/did.installs ]] || rm -rf "${S:?}/etc" "$S/since" "$S/etc.list" "$S/was" "$S/put"
}

# carry: all the steps, but for those that a run that stopped has done.
carry() {
  trap ended EXIT
  [[ ! -f $S/later ]] || later=1
  # M/carry.running is there from a run's start to its end, so the next one knows whether this one stopped, also
  # in its plan, which begins S anew.
  stopped=''
  [[ ! -f $M/carry.running ]] || stopped=1
  : > "$M/carry.running"
  sync
  [[ -f $S/planned ]] || plan
  rm -rf "$W"
  mkdir -m 700 "$W" "$W/home"
  look_etc
  if [[ -n $later ]]; then gather; else hold; fi
  step accounts
  [[ -f $S/staged ]] || stage
  step settle_aside
  if [[ ! -f $S/did.leftovers ]]; then
    stopped_late
    settle first
    joined_etc
    step installs
    after_installs
    settle
    placed
    step leftovers
  fi
  step installs
  after_installs
  step resolve
  step rules
  step nix_installs
  step alternatives
  step shells
  step skeleton
  step triggers
  step units
  finish
}

main() {
  arguments "$@"
  check
  # A run whose connection broke may still be at work.
  exec 9>> "$R/run/devvm-carry.lock"
  flock -w 60 9 || die "another run is still bringing this VM's files"
  if [[ -n $close && -f $S/did.installs && -s $S/waiting ]] && ! regular "$M/carry.done"; then
    # A run that stopped had settled what waits, so it ends first.
    close=''
    carry
    close=1
  fi
  ! regular "$M/carry.done" || [[ ! -s $S/waiting ]] || reopen
  regular "$M/carry.done" || carry
  if [[ -s $S/waiting ]]; then rm -rf "$W"; else rm -rf "$S"; fi
  cat "$M/carry.done"
}
# reopen: an earlier run ended with packages that wait, and this one tries those again, with what was left
# undone for the lack of them. Everything else is the user's since then, and stays as it is.
later=''
reopen() {
  local f
  regular "$S/ended" || die "an earlier run left no mark of when it ended"
  lists_now "$S/lists.later.next"
  mv -T "$S/lists.later.next" "$S/lists.later"
  : > "$S/later"
  awk 'FILENAME == ARGV[1] { waits[$1]; next } $3 in waits' "$S/waiting" "$S/packages" > "$S/packages.next"
  mv -T "$S/packages.next" "$S/packages"
  for f in alternatives shells; do
    ! regular "$S/named.$f" || cp "$S/named.$f" "$S/undone.$f"
    : >> "$S/undone.$f"
    rm -f "$S/did.$f"
  done
  # The earlier runs' lines stay in the report, and keep looks only at this run's.
  for f in installs since; do
    ! regular "$S/named.$f" || cat "$S/named.$f" >> "$S/named.installed"
  done
  sync
  rm -f "$S/named.since" "$S/did.installs" "$S/did.resolve" "$S/did.rules"
  sync
  rm -f "$M/carry.done"
}

# The only command, and the last line: bash runs what it has read of standard input, also when the
# connection breaks in the middle of a line.
main "$@"

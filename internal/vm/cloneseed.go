package vm

import (
	"archive/tar"
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/gitprotect"
	"github.com/devvmhq/devvm/internal/hostgit"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/redact"
	"github.com/devvmhq/devvm/internal/safefile"
	"github.com/devvmhq/devvm/internal/vmname"
)

// The seed: how a --clone VM's clone of a repo gets the repo's commits.
// No git transport carries it, so no receive-pack policy (a shallow
// repo's, a SHA-256 repo's) can refuse it. In the VM, one script makes
// every repo (initRepos); then, for each repo not yet seeded, the host
// sends two parts through the backend's Exec: a small tar of named
// entries (the refs, HEAD, the shallow file), unpacked under the repo's
// git dir, and a pack of the objects the refs reach, made by git
// pack-objects and read by git index-pack as it's sent, never held whole
// on either side. The VM's script then sets the refs and checks out the
// branch, and marks the repo seeded last, so a seed that fails part-way
// runs again in full at the next launch.

// seeder makes a --clone VM's clone, a folder's own repo's (seedClone) or
// a workspace clone's repos' (seedWorkspace, seedRepo), and copies a
// workspace's own files (copyFiles): what clones' other methods, which
// check, fetch and remove what the clone has, build on.
type seeder struct{ clones }

// seedMarker is the file in a VM's repo's git dir that says how far its
// seed got: seedPending from the repo's init, then seedDone once applied.
// A repo with none and a commit was seeded by devvm 0.1.0 or 0.1.1-rc.2's
// push.
const seedMarker = "devvm-seeded"

// seedTreeRecord is the file in a VM's repo's git dir that records what
// its seed put at each path of the repo's uncommitted changes
// (seedTree.record), which the clone check reads back (cloneState).
const seedTreeRecord = "devvm-seeded-tree"

// seedStashRecord is the file in a VM's repo's git dir that lists the
// stash entries its seed stored, one commit a line, which the clone check
// leaves out of the VM's own (cloneState).
const seedStashRecord = "devvm-seeded-stash"

// seedConfigMarker is the file in a VM's repo's git dir that says its
// seed set its settings and hooks (seedConfig), so a try again doesn't
// set them over what the VM changed since.
const seedConfigMarker = "devvm-seeded-config"

// initRepos is the script that makes a --clone VM's repos, all in one
// command: the project folder ($1), the user's; whether ($2) the folder's
// own repo's info/exclude gets what's on stdin; then for each repo its
// path relative to it, the host repo's object format, and remake when the
// user agreed to make its empty repo again; and last, whether devvm
// started the VM just now (target.freshly). A repo there already that's
// seeded (mark's done, or no marker and a commit) is left as it is, and
// printed as landed; only what a seed cut short left goes (clear_cut),
// before devvm asks what the VM has free (seedRoom). One of another object
// format with no commit is printed as format, or with remake made again; a
// git before 2.29 has only SHA-1, and its rev-parse prints
// --show-object-format back, so any answer but sha1 or sha256 is sha1.
// Otherwise it's made, unless it's there (git 2.54's git init of a
// reftable repo drops its extensions.refStorage, which breaks it), taking
// pushes to its checked-out branch and shallow updates, as the user's own
// git push devvm BRANCH needs, unless the VM set that otherwise, and marked
// pending. It's made beside its
// place (.git.devvm-init), synced and then renamed there whole, so a git
// init cut short, by a VM killed as well, leaves nothing that the next
// launch doesn't delete. The stage goes before the marker is read, as the
// seed whose stage it was can't finish from then on (seedApply): read
// first, another devvm's seed could finish in between, and this one's
// would run over the finished clone.
//
// A git folder that git can't read, where git would find the repo above it
// instead, is what a git init of devvm 0.2.1 and older cut short left: a
// new repo takes its place, with its hooks and info, unless it holds an
// object, a ref or an index (holds), which fails. Cut short between the
// two renames, the old one is put back first. A reftable repo's refs/heads
// is a file that names no ref, and its first table, which holds HEAD
// alone, is read in a copy to tell whether it has a ref. A git init that
// was whole, its config locked by a git config the VM was killed in, has
// no marker and nothing in it, and only that lock goes, once it's older
// than the boot and no git runs (no_git). A failure names the locks in the
// repo it stopped at (say_locks), and so does seedApply's.
//
// --object-format is passed only for SHA-256, which gits older than 2.29
// don't know: one that fails prints oldgit and its git --version, and
// stops. Its git runs no hook (core.hooksPath=/dev/null), as git init can
// run reference-transaction.
const initRepos = cutFuncs + `ws=$1; ex=$2; shift 2
for started; do :; done
g=; trap 'say_locks "$?" "$g"' EXIT
git() { command git -c core.hooksPath=/dev/null "$@"; }
set_conf() { [ -n "$(git -C "$1" config --local --get "$2")" ] || git -C "$1" config "$2" "$3"; }
holds() {
  [ -z "$(cd -- "$1" && find objects packed-refs index refs -type f ! -path refs/heads 2>/dev/null | head -n 1)" ] || return 0
  [ -n "$(find "$1/reftable" -type f ! -name '*.lock' ! -name '*.temp.*' 2>/dev/null | head -n 1)" ] || return 1
  [ -d "$2/reftable" ] && rm -rf -- "$2/reftable" && cp -R -- "$1/reftable" "$2/reftable" || return 0
  find "$2/reftable" -type f \( -name '*.lock' -o -name '*.temp.*' \) -exec rm -f -- {} +
  [ -s "$2/reftable/tables.list" ] || (cd -- "$2/reftable" && for f in *.ref; do printf '%s\n' "$f"; done > tables.list) || return 0
  refs=$(git --git-dir="$2" for-each-ref 2>&1) && [ -z "$refs" ] || return 0
  git --git-dir="$2" rev-parse -q --verify HEAD >/dev/null 2>&1
}
sudo mkdir -p -- "$ws" && sudo chown -- "$(id -u):$(id -g)" "$ws" || exit 1
while [ "$#" -ge 3 ]; do
  p=$1 fmt=$2 how=$3; shift 3
  d=$ws/$p; g=$ws/$p/.git; t=$ws/$p/.git.devvm-init; m=; old=
  if [ ! -e "$g" ] && [ -d "$t/old" ]; then mv -- "$t/old" "$g" || exit 1; fi
  rm -rf -- "$t" || exit 1
  if [ -e "$g" ]; then
    clear_cut "$g"; m=$(mark "$g")
    if [ "$m" = 'done' ]; then
      [ "$(cat -- "$g/` + seedMarker + `" 2>/dev/null)" = 'done' ] || set_mark "$g" 'done' || exit 1
      printf 'landed %s\n' "$p"; continue
    fi
    if [ -d "$g" ] && ! git --git-dir="$g" rev-parse --git-dir >/dev/null 2>&1; then old=1; fi
  fi
  if [ -z "$old" ] && [ -e "$g" ]; then
    if [ -z "$m" ] && git -C "$d" rev-parse -q --verify HEAD >/dev/null 2>&1; then
      printf 'landed %s\n' "$p"; continue
    fi
    have=$(git -C "$d" rev-parse --show-object-format 2>/dev/null) || have=sha1
    case $have in sha1|sha256) ;; *) have=sha1 ;; esac
    if [ "$have" != "$fmt" ]; then
      if [ "$how" != remake ] || git -C "$d" rev-parse -q --verify HEAD >/dev/null 2>&1 || [ -n "$(git -C "$d" for-each-ref 2>/dev/null)" ]; then
        printf 'format %s\n' "$p"; continue
      fi
      rm -rf -- "$g" || exit 1
    elif [ -z "$m" ] && [ -f "$g/config.lock" ] && [ -z "$(find "$g/objects" "$g/index" -type f 2>/dev/null | head -n 1)" ] && [ -z "$(git -C "$d" for-each-ref 2>&1)" ]; then
      if at=$(stat -c %Y -- "$g/config.lock") && [ "$at" -lt "$(booted "$g/HEAD")" ] && no_git; then rm -f -- "$g/config.lock"; fi
    fi
  fi
  r=$d
  if [ -n "$old" ] || [ ! -e "$g" ]; then
    r=$t
    mkdir -p -- "$t" || exit 1
    if [ "$fmt" = sha256 ]; then
      git -C "$t" init -q --object-format=sha256 || { rm -rf -- "$t"; printf 'oldgit %s\n' "$(git --version | head -n 1)"; exit 3; }
    else
      git -C "$t" init -q || exit 1
    fi
    git -C "$t" symbolic-ref HEAD > "$t/.git/` + seedHead + `" || exit 1
  fi
  if [ -n "$old" ]; then
    if holds "$g" "$t/.git"; then rm -rf -- "$t"; printf 'git cannot read %s\n' "$g" >&2; exit 1; fi
    for f in hooks info; do
      if [ -d "$g/$f" ]; then cp -R -- "$g/$f" "$t/.git/" || exit 1; fi
    done
  fi
  set_conf "$r" receive.denyCurrentBranch updateInstead && set_conf "$r" receive.shallowUpdate true || exit 1
  [ "$(cat -- "$r/.git/` + seedMarker + `" 2>/dev/null)" = pending ] || set_mark "$r/.git" pending || exit 1
  if [ "$r" = "$t" ]; then
    if [ -n "$old" ]; then mv -- "$g" "$t/old" || exit 1; fi
    mv -- "$t/.git" "$g" && rm -rf -- "$t" || exit 1
  fi
done
if [ "$ex" = exclude ]; then
  mkdir -p -- "$ws/.git/info" && cat >> "$ws/.git/info/exclude" || exit 1
fi`

// seedStage is the script that unpacks a seed's tar, on stdin, into the
// repo at $1's git dir (devvm-seed), never /tmp, which can be in memory,
// once its init marked it: in a folder of this try's own ($2), any other
// try's gone, so one that still runs in the VM fails (seedApply). It notes
// when the seed began and this try's boot (seedTry). One that another devvm's
// seed has finished since its init fails, as nothing may run over it: read
// again once the other's stage is gone, as it can't finish from then on.
const seedStage = cutFuncs + `s=$1/.git/devvm-seed/$2; started=-
[ "$(mark "$1/.git")" = pending ] || exit 1
t=$1/.git/` + seedTry + `; from=$t; [ -e "$from" ] || from=$1/.git/` + seedMarker + `
printf '%s\n' "$(boot_id)" > "$t.new" && touch -r "$from" -- "$t.new" && mv -f -- "$t.new" "$t" || exit 1
rm -rf -- "$1/.git/devvm-seed" && [ "$(mark "$1/.git")" = pending ] && mkdir -p -- "$s" && exec tar -x -f - --no-same-owner -C "$s"`

// seedApply is the script that applies a staged seed (seedStage) to the
// repo at $1, the pack on stdin: git index-pack reads it into the repo
// (and checks every object), a promisor pack for a partial clone's
// (partial), whose missing objects the VM's git fetches from the remote
// the settings name as their promisor, then the shallow file, the refs,
// HEAD and the checkout, then the settings, then the repo is marked done
// and, last, the stage goes: a seed cut short in between is whole, so no
// later one runs over it, and initRepos deletes what's left. Everything
// is synced before the marker says done, as a VM killed within about half
// a minute of writing a new file can have it empty. The marker is written
// in the stage and renamed from there: the stage is this try's own ($2),
// so one that's gone, as a later try's stage takes its place, fails the
// seed, never marked done. Its git runs no hook
// (core.hooksPath=/dev/null), the VM's own or one the seed brings, so
// none can fail a try or a try again. devvm-seeded-refs is there once the
// pack is in (seedBegun).
// It never moves a ref the VM moved: a ref is set when it's missing, at
// the host's value already, or at a value an earlier try of this seed set
// (devvm-seeded-refs), unless the VM's user has it checked out (busy). Any
// other is left and printed (kept-ref), and one that the VM moves
// meanwhile fails the try. One that git can't have beside a ref of the
// VM's is printed (clash) and fails it before anything changes. A symref
// (symrefs: "NAME TARGET" lines, such as origin/HEAD) is set only where
// NAME isn't a ref already. Each stash entry (stash: "SHA MESSAGE" lines,
// oldest first) is stored once, and all are recorded (seedStashRecord) once
// synced, so a try again skips as many as the record has, and those past it
// that the stash has already, and an entry the stash holds twice is stored
// twice. A stash with no entries, as a killed VM can have it, gets them all
// again, whatever the record says, over the VM's own when its ref still
// names one, whose entry is written back first.
//
// HEAD, a branch's full name or, detached, a commit, is set only when it
// was unborn on the branch devvm put it on (seedHead; an older devvm didn't
// note it, so git init's then), it's on the branch the seed sets, or
// it's detached at the commit (or at one an earlier try set). With no
// index, HEAD at a commit that a try set there, on the branch or detached
// as devvm noted, or with no note, counts as unborn too: that try was cut
// before its index (an older devvm's, on git init's branch, as it set the
// refs first), and a checkout of anything else moves HEAD off that. It's
// never set to a branch that a linked worktree has checked out (busy), as
// git refuses that.
//
// So a VM that checked out a branch of its own, a new one with no commit
// too, keeps it, and so does one that moved its detached HEAD. A new one
// stays with no commit, though the host has a branch of its name. HEAD
// is set before any ref, or a try cut between the two would leave it on
// git init's branch with a commit of the host's, like one the user checked
// out. It's read again just before it's set and before the index goes in,
// and one that the VM moved meanwhile fails the try. A HEAD left where the
// VM put it, which isn't where the host has it, is printed (kept-head),
// once the branch it's on, if the VM moved that, has been (kept-ref).
//
// With HEAD to be set, a try that would replace what the VM's user staged,
// or an operation they're in (own_index, own_op), prints own-changes (or
// own-flags) and fails before it moves a ref, git's lock on the index held
// from then until the index is in, which fails if that lock is another's
// by then (held). What an earlier try staged, or an operation it copied,
// goes in again though the user took it back since, and undone says so,
// noted in seedWrote until the copy is done, as this try can be cut too,
// unless the host has nothing staged and no operation by then. The index
// is then the host's (index, from seedTree), or HEAD's when the host has
// none, noted before (seedWrote), and so are the state files (state/,
// seedState), the pseudo-refs and the operation's refs (pseudo: "SHA NAME"
// lines, set with update-ref), once an earlier try's are gone (drop_op),
// and the record goes in the git dir (tree.rec, seedTreeRecord). With
// HEAD where the VM put it, the index is the VM's, or HEAD's when a killed
// VM has it empty. One that git can't read is kept beside it
// (index.unreadable).
//
// No file is ever written at its own path in the working tree. The paths
// with nothing there are checked out into the stage (checkout-index
// --prefix, tree/): those checkout lists, or every one of the index's
// with none sent, from a copy of the index with the bit of skip.list's
// (skip-worktree here) off, so git writes them. Then, all synced, they and
// the working copies the host sent (changed/) move to their paths where
// nothing is (put). So the VM's own files stay, and so do those that an
// older devvm's seed left cut, as nothing tells the two apart. applied-tree
// says that the host's working tree went in. The files that differ from
// the index are printed, after a kept-files line, each ending in a NUL;
// then, after applied-tree, an empty one, and those at the paths of the
// copies sent and of gone.list (each ending in a NUL) that aren't the
// seed's (pre), to the end.
//
// The Git LFS objects (lfs/<oid>, writeLFS) go into the git dir's
// lfs/objects, over any there, as each is named by its content and a
// killed VM can have one empty, before anything else, and where the VM has
// git-lfs, its filter is set in this repo's config alone (git lfs install
// --local --skip-repo: no hooks), never the VM's, so a VM that mounts its
// folder keeps the pointers as git stores them, and a failure prints
// lfs-setup-failed. The checkout skips git-lfs's smudge
// (GIT_LFS_SKIP_SMUDGE=1, so it never fetches), and in the stage, git lfs
// smudge then fills each file whose object is there. A pointer that an
// earlier try left in the working tree, unchanged since, moves out first,
// so it's written again with its object.
//
// The settings (config: key, value, each ending in a NUL; config.keys,
// each key) go in once, last, all in one rename under git's lock, and the
// hooks (hooks/NAME), with seedConfigMarker written once they're in and
// synced. A key or a hook that the VM has stays, and one that isn't the
// host's is printed (kept-setting), and so is a state file (info/).
// The shallow file keeps the VM's lines at a try again, and gets only
// those of the host's whose parents the VM lacks, so history that the user
// fetched stays in reach. What the copy set the refs to
// (devvm-seeded-refs) is kept as devvm-seed-tips, where the walk for the
// VM's own LFS objects stops (vmLFS.only).
const seedApply = cutFuncs + placeFuncs + ownFuncs + lfsFuncs + `d=$1; g=$1/.git; s=$1/.git/devvm-seed/$2; started=-; held=
trap 'r=$?; let_go; say_locks "$r" "$g"' EXIT
trap 'exit 1' HUP INT TERM PIPE
git() { command git -c core.hooksPath=/dev/null "$@"; }
[ -f "$s/HEAD" ] && [ -f "$s/refs" ] && head=$(cat -- "$s/HEAD") && [ -n "$head" ] || exit 1
tree=; if [ -f "$s/index" ]; then tree=1; fi
if [ -f "$s/partial" ]; then
  git -C "$d" index-pack --stdin --promisor >/dev/null || exit 1
else
  git -C "$d" index-pack --stdin >/dev/null || exit 1
fi
[ -d "$s" ] && : >> "$g/devvm-seeded-refs" || exit 1
if [ -d "$s/lfs" ]; then
  for f in "$s/lfs"/*; do
    [ -f "$f" ] || continue
    o=${f##*/}; a=$(printf %s "$o" | cut -c1-2); b=$(printf %s "$o" | cut -c3-4)
    mkdir -p -- "$g/lfs/objects/$a/$b" || exit 1
    mv -f -- "$f" "$g/lfs/objects/$a/$b/$o" || exit 1
  done
fi
if command -v git-lfs >/dev/null 2>&1; then git -C "$d" lfs install --local --skip-repo >/dev/null 2>&1 || printf 'lfs-setup-failed\n'; fi
if [ -f "$s/shallow" ]; then
  hold "$g/shallow"
  if [ -s "$g/shallow" ]; then cat -- "$g/shallow"; fi > "$s/shallow.new" || exit 1
  if [ -s "$s/shallow.new" ]; then grep -vxF -f "$s/shallow.new" "$s/shallow"; else cat -- "$s/shallow"; fi > "$s/shallow.add"
  if [ -s "$s/shallow.add" ]; then
    (GIT_NO_REPLACE_OBJECTS=1 GIT_NO_LAZY_FETCH=1; export GIT_NO_REPLACE_OBJECTS GIT_NO_LAZY_FETCH
      git -C "$d" rev-list --no-walk --ignore-missing --parents --stdin < "$s/shallow.add" > "$s/parents" &&
      awk '{ for (i = 2; i <= NF; i++) print $i }' "$s/parents" | git -C "$d" cat-file --batch-check | awk '$2 == "missing" { print $1 }' > "$s/lacks") || exit 1
    awk 'NR == FNR { lacks[$1] = 1; next } { for (i = 2; i <= NF; i++) if ($i in lacks) { print $1; next } }' "$s/lacks" "$s/parents" >> "$s/shallow.new" || exit 1
  fi
  held
  if [ -s "$s/shallow.new" ]; then mv -f -- "$s/shallow.new" "$g/shallow" || exit 1; fi
  let_go
fi
on=$(git -C "$d" symbolic-ref -q HEAD) || on=
was=$(git -C "$d" rev-parse -q --verify HEAD) || was=
unborn=; if [ -z "$was" ] || { [ ! -e "$g/index" ] && grep -qxF -- "$was ${on:-HEAD}" "$g/devvm-seeded-refs"; }; then unborn=1; fi
if [ -n "$unborn" ] && [ "$on" != "$head" ]; then
  if [ -s "$g/` + seedHead + `" ]; then
    grep -qxF -- "${on:-HEAD}" "$g/` + seedHead + `" || unborn=
  else
    case $on in "" | refs/heads/master | refs/heads/main | "refs/heads/$(git -C "$d" config init.defaultBranch)") ;; *) unborn= ;; esac
  fi
fi
set=; undone=; flags=
case $head in
refs/heads/*) if [ -n "$unborn" ]; then set=1; fi ;;
*) if [ -n "$unborn" ] || { [ -z "$on" ] && { [ "$was" = "$head" ] || grep -qxF -- "$was HEAD" "$g/devvm-seeded-refs"; }; }; then set=1; fi ;;
esac
busy > "$s/busy" && clash > "$s/clash" || exit 1
if [ -s "$s/clash" ]; then cat -- "$s/clash"; exit 1; fi
if [ "$on" != "$head" ] && grep -qxF -- "$head" "$s/busy"; then set=; fi
: > "$s/update" && zeros=$(git -C "$d" hash-object --stdin < /dev/null | sed 's/./0/g') || exit 1
while read -r sha ref; do
  cur=$(git -C "$d" rev-parse -q --verify "$ref") || cur=
  if [ "$cur" = "$sha" ] || { { [ -z "$cur" ] || grep -qxF -- "$cur $ref" "$g/devvm-seeded-refs"; } && ! grep -qxF -- "$ref" "$s/busy"; }; then
    printf '%s %s\n' "$sha" "$ref" >> "$g/devvm-seeded-refs" && printf 'update %s %s %s\n' "$ref" "$sha" "${cur:-$zeros}" >> "$s/update" || exit 1
  else
    printf 'kept-ref %s\n' "$ref"
  fi
done < "$s/refs"
case $head in
refs/heads/*)
  if grep -qF -- "update $head " "$s/update"; then
    if [ "$on" = "$head" ]; then set=1; fi
  elif awk -v r="$head" '$2 == r { f = 1 } END { exit !f }' "$s/refs"; then
    set=
  fi ;;
esac
if [ -z "$set" ] && [ -z "$was" ] && [ "$on" != "$head" ] && grep -qF -- "update $on " "$s/update"; then
  awk -v r="$on" '$2 != r' "$s/update" > "$s/update.new" && mv -f -- "$s/update.new" "$s/update" || exit 1
  printf 'kept-ref %s\n' "$on"
fi
hold "$g/index"
if [ -n "$set" ]; then
  case $head in refs/heads/*) new=$(awk -v r="$head" '$2 == r { print $1 }' "$s/refs") ;; *) new=$head ;; esac
  if [ -z "$tree" ]; then with "$s/index" read-tree "${new:---empty}" || exit 1; fi
  cp -- "$s/index" "$s/index.out" || exit 1
  if [ -s "$s/skip.list" ]; then with "$s/index.out" update-index --no-skip-worktree -z --stdin < "$s/skip.list" || exit 1; fi
  if own_index || own_op; then printf 'own-%s\n' "${flags:-changes}"; exit 1; fi
  ended_op
  if wrote undone; then undone=1; fi
  if [ -n "$undone" ]; then
    if [ -f "$s/pseudo" ] || files "$s/state" . | grep -qv '^info/' || [ -z "$new" ] || ! with "$s/index" diff-index --cached --quiet --ignore-submodules=none "$new"; then printf 'undone\n'; else undone=; fi
  fi
  { if [ -f "$g/` + seedWrote + `" ]; then grep -vxF undone "$g/` + seedWrote + `" || [ "$?" = 1 ] || exit 1; fi
    if [ -n "$undone" ]; then echo undone || exit 1; fi
    printf 'index %s\n' "$(index_hash "$s/index")" || exit 1
    files "$s/state" . | ops "$s/state" || exit 1
    if [ -f "$s/pseudo" ]; then sed 's/^/ref /' "$s/pseudo"; fi; } > "$s/wrote" && mv -f -- "$s/wrote" "$g/` + seedWrote + `" || exit 1
  case $head in refs/heads/*) to=$head ;; *) to=HEAD; printf '%s HEAD\n' "$head" >> "$g/devvm-seeded-refs" || exit 1 ;; esac
  printf '%s\n' "${on:-HEAD}" "$to" > "$s/head" && mv -f -- "$s/head" "$g/` + seedHead + `" || exit 1
fi
sync || exit 1
at_head() { [ "$(git -C "$d" symbolic-ref -q HEAD)" = "$1" ] || { printf 'the VM moved HEAD meanwhile\n' >&2; exit 1; }; }
if [ -n "$set" ]; then
  at_head "$on"
  [ "$(git -C "$d" rev-parse -q --verify HEAD)" = "$was" ] || { printf 'the VM made a commit meanwhile\n' >&2; exit 1; }
  case $head in
  refs/heads/*) if [ "$on" != "$head" ]; then git -C "$d" symbolic-ref HEAD "$head" || exit 1; fi ;;
  *) git -C "$d" update-ref --no-deref HEAD "$head" ${was:+"$was"} || exit 1 ;;
  esac
  printf '%s\n' "$to" > "$s/head" && mv -f -- "$s/head" "$g/` + seedHead + `" || exit 1
elif [ "$on" != "$head" ]; then
  printf 'kept-head\n'
fi
git -C "$d" update-ref --stdin < "$s/update" || exit 1
if [ -f "$s/symrefs" ]; then
  while read -r name target; do
    git -C "$d" rev-parse -q --verify "$name" >/dev/null 2>&1 || git -C "$d" symbolic-ref "$name" "$target" || exit 1
  done < "$s/symrefs"
fi
if [ -f "$s/stash" ]; then
  : >> "$g/` + seedStashRecord + `" && : > "$s/stash.seen" && cp -- "$g/` + seedStashRecord + `" "$s/stash.rec" || exit 1
  git -C "$d" reflog show --format=%H refs/stash -- > "$s/stash.have" 2>/dev/null || : > "$s/stash.have"
  if [ ! -s "$s/stash.have" ]; then
    if top=$(git -C "$d" rev-parse -q --verify refs/stash); then
      if grep -qF -- "$top " "$s/stash"; then
        git -C "$d" update-ref -d refs/stash || exit 1
      elif [ ! -e "$g/reftable" ]; then
        printf '%s %s devvm <devvm> %s +0000\t%s\n' "$(printf %s "$top" | sed 's/./0/g')" "$top" "$(date +%s)" "$(git -C "$d" log -1 --format=%s "$top")" > "$g/logs/refs/stash" || exit 1
      fi
    fi
    : > "$s/stash.rec" || exit 1
  fi
  stored=$(wc -l < "$s/stash.rec") && n=0 || exit 1
  while read -r sha m; do
    n=$((n+1)); printf '%s\n' "$sha" >> "$s/stash.seen" || exit 1
    if [ "$n" -le "$stored" ]; then continue; fi
    if [ "$(grep -cxF -- "$sha" "$s/stash.have")" -lt "$(grep -cxF -- "$sha" "$s/stash.seen")" ]; then git -C "$d" stash store -m "$m" "$sha" || exit 1; fi
    printf '%s\n' "$sha" >> "$s/stash.rec" || exit 1
  done < "$s/stash"
  sync && mv -f -- "$s/stash.rec" "$g/` + seedStashRecord + `" || exit 1
fi
: > "$s/settings" && : > "$s/pre" || exit 1
held
if [ -s "$g/index" ] && ! readable "$g/index"; then mv -f -- "$g/index" "$g/index.unreadable" || exit 1; fi
if [ -n "$set" ]; then
  case $head in refs/heads/*) at_head "$head" ;; *) at_head "" ;; esac
  mv -f -- "$s/index" "$g/index" && printf 'index-in\nop-out\n' >> "$g/` + seedWrote + `" && drop_op || exit 1
  if [ -f "$s/tree.rec" ]; then mv -f -- "$s/tree.rec" "$g/` + seedTreeRecord + `" || exit 1; fi
  if [ -d "$s/state" ]; then (put "$s/state" "$g" "") >> "$s/settings" || exit 1; fi
  if [ -f "$s/pseudo" ]; then
    while read -r sha name; do git -C "$d" update-ref --no-deref "$name" "$sha" || exit 1; done < "$s/pseudo"
  fi
  echo op-in >> "$g/` + seedWrote + `" || exit 1
elif [ ! -s "$g/index" ]; then
  if git -C "$d" rev-parse -q --verify HEAD >/dev/null 2>&1; then new=HEAD; else new=--empty; fi
  with "$s/index.new" read-tree "$new" && mv -f -- "$s/index.new" "$g/index" || exit 1
fi
let_go
from=$g/index; list=
if [ -n "$set" ]; then from=$s/index.out; if [ -n "$tree" ]; then list=1; fi; fi
if [ -d "$s/lfs" ] && command -v git-lfs >/dev/null 2>&1; then lfs_files "$from" > "$s/lfs.list" || exit 1; else : > "$s/lfs.list"; fi
mkdir -p -- "$s/old" || exit 1
top=$(cd -P -- "$d" && pwd -P) || exit 1
while IFS= read -r p; do
  f=$d/$p; case $p in */*) up=/${p%/*} ;; *) up= ;; esac
  if [ "$(cd -P -- "$d$up" 2>/dev/null && pwd -P)" != "$top$up" ] || ! object "$f" || [ "$(git -C "$d" hash-object --no-filters -- "$f")" != "$(with "$from" rev-parse -q --verify ":0:$p")" ]; then continue; fi
  mv -- "$f" "$s/old/file" || exit 1
  if [ "$(git -C "$d" hash-object --no-filters -- "$s/old/file")" != "$(with "$from" rev-parse -q --verify ":0:$p")" ]; then link "$s/old/file" "$f" || exit 1; fi
  rm -f -- "$s/old/file" || exit 1
done < "$s/lfs.list"
if [ -n "$list" ]; then
  xargs -0 sh -c 'd=$1; shift
    for p; do
      if [ ! -e "$d/$p" ] && [ ! -L "$d/$p" ]; then printf "%s\000" "$p"; fi
    done' sh "$d" < "$s/checkout" > "$s/missing" || exit 1
else
  with "$from" diff-files --name-only --diff-filter=D --ignore-submodules=dirty -z > "$s/missing" || exit 1
fi
mkdir -p -- "$s/tree" "$s/changed" && (GIT_LFS_SKIP_SMUDGE=1; export GIT_LFS_SKIP_SMUDGE; with "$from" checkout-index --prefix="$s/tree/" -z --stdin < "$s/missing") || exit 1
while IFS= read -r p; do
  if ! object "$s/tree/$p"; then continue; fi
  if (GIT_LFS_SKIP_SMUDGE=0; export GIT_LFS_SKIP_SMUDGE; git -C "$d" lfs smudge -- "$p") < "$s/tree/$p" > "$s/smudged" 2>/dev/null; then cat -- "$s/smudged" > "$s/tree/$p" || exit 1; fi
done < "$s/lfs.list"
rm -f -- "$s/smudged"
sync || exit 1
if [ -n "$list" ]; then (put "$s/changed" "$d" "") > "$s/pre" || exit 1; fi
(put "$s/tree" "$d" "") > /dev/null || exit 1
rm -rf -- "$s/changed" "$s/tree" || exit 1
if [ -n "$list" ]; then
  xargs -0 sh -c 'd=$1; shift
    for p; do
      if [ -e "$d/$p" ] || [ -L "$d/$p" ]; then printf "%s\000" "$p"; fi
    done' sh "$d" < "$s/gone.list" >> "$s/pre" || exit 1
  if [ -f "$s/exclude" ] && ! grep -qxF '# devvm: from info/exclude on the host' "$g/info/exclude" 2>/dev/null; then
    { if [ -f "$g/info/exclude" ]; then cat -- "$g/info/exclude"; fi; echo '# devvm: from info/exclude on the host'; cat -- "$s/exclude"; } > "$s/exclude.new" &&
    sync && mkdir -p -- "$g/info" && mv -f -- "$s/exclude.new" "$g/info/exclude" || exit 1
  fi
  printf 'applied-tree\n'
fi
git -C "$d" update-index -q --refresh >/dev/null 2>&1
git -C "$d" diff-files --name-only --ignore-submodules=dirty -z > "$s/kept" || exit 1
if [ -f "$s/config" ] && [ ! -f "$g/` + seedConfigMarker + `" ]; then
  hold "$g/config"
  cp -p -- "$g/config" "$s/config.new" && : > "$s/config.sent" && : > "$s/config.have" || exit 1
  if [ -s "$s/config.keys" ]; then
    tr '\000' '\n' < "$s/config.keys" > "$s/config.names" || exit 1
    git -C "$d" config --file "$g/config" --name-only --list | grep -xF -f "$s/config.names" | sort -u > "$s/config.have"
  fi
  if [ -s "$s/config.have" ]; then
    xargs -0 -n 2 git -C "$d" config --file "$s/config.sent" --add < "$s/config" || exit 1
    while IFS= read -r k; do
      [ "$(git -C "$d" config --file "$g/config" --get-all "$k")" = "$(git -C "$d" config --file "$s/config.sent" --get-all "$k")" ] || printf '%s\000' "$k" >> "$s/settings" || exit 1
    done < "$s/config.have"
  fi
  if [ -s "$s/config" ]; then
    xargs -0 -n 2 sh -c 'if ! grep -qxF -- "$3" "$1/config.have"; then git -C "$2" config --file "$1/config.new" --add "$3" "$4"; fi' sh "$s" "$d" < "$s/config" || exit 1
  fi
  sync || exit 1
  held
  mv -f -- "$s/config.new" "$g/config" || exit 1
  let_go
  if [ -d "$s/hooks" ]; then mkdir -p -- "$g/hooks" && (put "$s/hooks" "$g/hooks" hooks/) >> "$s/settings" || exit 1; fi
  sync && [ -d "$s" ] && : > "$g/` + seedConfigMarker + `" || exit 1
fi
tr '\000' '\n' < "$s/settings" | sed 's/^/kept-setting /'
echo kept-files; cat -- "$s/kept"
if [ -n "$list" ]; then printf '\000'; cat -- "$s/pre"; fi
{ [ ! -f "$g/devvm-seeded-refs" ] || cp -- "$g/devvm-seeded-refs" "$g/devvm-seed-tips"; } &&
echo 'done' > "$s/done" && sync && mv -f -- "$s/done" "$g/` + seedMarker + `" && sync &&
rm -rf -- "$g/devvm-seed" "$g/devvm-seeded-refs" "$g/` + seedTry + `"* "$g/` + seedWrote + `" "$g/` + seedHead + `"`

// shallowMax is the most of a repo's shallow file the seed sends: a line
// of at most 65 bytes for each shallow commit.
const shallowMax = 16 << 20

// refPair is a ref the seed sends: src, the host repo's ref, and dst, its
// name in the VM's clone.
type refPair struct{ src, dst string }

// seedRef is a ref the seed sets in the VM's clone: its name there, and
// its object (a commit, or a tag's own object).
type seedRef struct{ sha, name string }

// seedSymref is a symbolic ref the seed sets in the VM's clone, such as
// refs/remotes/origin/HEAD: its name, and the ref it points to.
type seedSymref struct{ name, target string }

// seedData is what one repo's seed sends: its refs and symrefs, what the
// clone checks out (head: a branch's full name, or for a detached HEAD
// the commit), the repo's shallow file, nil when it isn't shallow, and
// its working tree (seedTree), nil when it has no index, its state
// (seedState: an operation in progress, the stash) and its settings
// (seedConfig: the config's allowed keys, the hooks).
type seedData struct {
	refs    []seedRef
	symrefs []seedSymref
	head    string
	shallow []byte
	tree    *seedTree
	state   seedState
	config  seedConfig
	// partial: the repo is a partial clone (partialClone), whose pack is
	// made from a list of the objects it has (packCmd) and is a promisor
	// pack in the VM (the tar's partial); the refs whose object it lacks,
	// left out (readSeed), and its promisor remotes whose settings don't
	// go (keptPromisors), both named.
	partial       bool
	refsMissing   []string
	promisorsKept []string
	// lfs: the Git LFS objects the index's pointers name that the repo
	// has (readLFS).
	lfs lfsSeed
}

// seedNamespaces are the namespaces of the refs a seed sends: branches,
// tags, notes, replace refs and remote-tracking branches. Nothing else
// goes, such as refs/original (filter-branch's backups, which often hold
// what was scrubbed), refs/prefetch or refs/stash.
func seedNamespaces() []string {
	return []string{"refs/heads", "refs/tags", "refs/notes", "refs/replace", "refs/remotes"}
}

// objectFormat is the object format of the repo at dir: sha1 or sha256,
// the two git has.
func objectFormat(ctx context.Context, dir string) (string, error) {
	return formatIn(ctx, seedGit(ctx, dir))
}

// formatIn is objectFormat of the repo g runs git in.
func formatIn(ctx context.Context, g repoGit) (string, error) {
	f, err := gitOut(ctx, g, "rev-parse", "--show-object-format")
	if err != nil || f != "sha1" && f != "sha256" {
		return "", errors.New("unknown object format " + f)
	}
	return f, nil
}

// headOf is what the repo at dir has checked out: a branch's full name,
// or "" for a detached HEAD.
func headOf(ctx context.Context, dir string) string {
	if ref, err := hostGit(ctx, dir, "symbolic-ref", "-q", "HEAD"); err == nil && strings.HasPrefix(ref, "refs/heads/") {
		return ref
	}
	return ""
}

// seedTips are the refs the seed of the repo at dir sends, head its
// branch checked out ("" for a detached HEAD), each at its own name. A
// repo (a folder's own, or a workspace's) sends every ref of
// seedNamespaces. A linked worktree, whose repo is elsewhere and shared
// with other worktrees, sends what's published and its own work: its
// branch and that branch's upstream, if it has one and it's one ref (the
// repo's config can make it a pattern, which would send every branch),
// the repo's default branch (defaultBranchOf), every remote-tracking
// branch and every tag, and not the repo's other local branches, which
// are other worktrees' work. Neither sends a devvm VM's remote-tracking
// branches (vmRemotes).
func seedTips(ctx context.Context, dir, head string, worktree bool) ([]refPair, error) {
	out, err := gitOut(ctx, seedGit(ctx, dir), append([]string{"for-each-ref", "--format=%(refname)"}, seedNamespaces()...)...)
	if err != nil {
		return nil, err
	}
	vms := vmRemotes(ctx, dir)
	var refs []refPair
	seen := map[string]bool{}
	// Every pair, a worktree's upstream and default branch included, comes
	// from the namespaces, never from another VM's remote.
	add := func(src, dst string) {
		inSpace := slices.ContainsFunc(seedNamespaces(), func(n string) bool { return strings.HasPrefix(src, n+"/") })
		fromVM := slices.ContainsFunc(vms, func(p string) bool { return strings.HasPrefix(src, p) })
		if inSpace && !fromVM && !seen[dst] {
			seen[dst] = true
			refs = append(refs, refPair{src, dst})
		}
	}
	if worktree && head != "" {
		add(head, head)
		if up, err := hostGit(ctx, dir, "for-each-ref", "--format=%(upstream)", head); err == nil && strings.HasPrefix(up, "refs/") && up != head && validRef(up) {
			add(up, up)
		}
	}
	if def, from := defaultBranchOf(ctx, dir); worktree && def != "" {
		add(from, "refs/heads/"+def)
	}
	for _, r := range strings.Fields(out) {
		if published := strings.HasPrefix(r, "refs/remotes/") || strings.HasPrefix(r, "refs/tags/"); worktree && !published {
			continue
		}
		add(r, r)
	}
	return refs, nil
}

// vmRemotes are the remote-tracking namespaces ("refs/remotes/NAME/") of
// the repo at dir's remotes any of whose URLs, as git resolves them
// (hostgit.ResolvedURLs, insteadOf applied), reaches a devvm VM (vmHost): another
// VM's work, which no seed sends. devvm reads the repo's config itself
// (repoConfig), so git opens none of its files.
func vmRemotes(ctx context.Context, dir string) []string {
	r, err := openRepo(ctx, dir)
	if err != nil {
		return nil
	}
	defer func() { _ = r.Close() }()
	cfg, err := r.Config()
	if err != nil {
		return nil
	}
	all, _ := r.AllRemoteURLs(ctx)
	// Every URL resolved in one call (hostgit.ResolvedURLs, a git each),
	// at most remoteURLsMax of them: a remote
	// past those counts as a VM's, so its branches stay out, as a VM can
	// write a config that names any number.
	var urls []string
	var owner []string
	var vms []string
	for _, name := range slices.Sorted(maps.Keys(all)) {
		if len(urls)+len(all[name]) > remoteURLsMax {
			vms = append(vms, "refs/remotes/"+name+"/")
			continue
		}
		for _, u := range all[name] {
			urls, owner = append(urls, u), append(owner, name)
		}
	}
	for i, u := range hostgit.ResolvedURLs(ctx, cfg, urls) {
		if vmHost(urlHost(u)) && !slices.Contains(vms, "refs/remotes/"+owner[i]+"/") {
			vms = append(vms, "refs/remotes/"+owner[i]+"/")
		}
	}
	return vms
}

// remoteURLsMax is the most remote URLs vmRemotes resolves, each one git
// command.
const remoteURLsMax = 1000

// urlHost is the host a git URL names, lower case: an ssh://,
// git+ssh:// or ssh+git:// URL's, or a scp-like [user@]host:path's; ""
// for a path or another URL.
func urlHost(u string) string {
	scheme, _, ok := strings.Cut(u, "://")
	if !ok {
		host, _, _ := scpHost(u)
		return strings.ToLower(host)
	}
	switch strings.ToLower(scheme) {
	case "ssh", "git+ssh", "ssh+git":
	default:
		return ""
	}
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return strings.ToLower(p.Hostname())
}

// vmHost reports whether host is a devvm VM's name in ssh: a project VM's
// full name (vmname.IsVM), or its shorter one (vmname.Short:
// devvm-<folder>), which is a full name without its hash.
func vmHost(host string) bool {
	return vmname.IsVM(host) || strings.HasPrefix(host, vmname.Prefix) && vmname.IsVM(host+"-"+strings.Repeat("0", vmname.HashLen))
}

// hostRef is a ref of the host's repo as readSeed reads it: its object,
// that object's type, and for a symbolic ref, the ref it points to.
type hostRef struct{ sha, kind, symref string }

// hostRefs is every ref of seedNamespaces in the repo at dir, read at
// once, each object's type read after (git cat-file), "missing" for one
// the repo lacks, such as a partial clone's tag of a blob it never
// fetched, which git for-each-ref's %(objecttype) would fail on.
func hostRefs(ctx context.Context, dir string) (map[string]hostRef, error) {
	out, err := gitOut(ctx, seedGit(ctx, dir), append([]string{"for-each-ref", "--format=%(objectname) %(refname) %(symref)"}, seedNamespaces()...)...)
	if err != nil {
		return nil, err
	}
	refs := map[string]hostRef{}
	var ids strings.Builder
	for line := range strings.Lines(out) {
		f := strings.Fields(line)
		if len(f) < 2 || !objectName.MatchString(f[0]) {
			continue
		}
		r := hostRef{sha: f[0], kind: "missing"}
		if len(f) > 2 {
			r.symref = f[2]
		}
		refs[f[1]] = r
		ids.WriteString(f[0] + "\n")
	}
	cmd := seedGit(ctx, dir).command(ctx, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	cmd.Stdin = strings.NewReader(ids.String())
	types, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	kinds := map[string]string{}
	for line := range strings.Lines(string(types)) {
		if f := strings.Fields(line); len(f) == 2 && objectName.MatchString(f[0]) {
			kinds[f[0]] = f[1]
		}
	}
	for name, r := range refs {
		if k, ok := kinds[r.sha]; ok {
			r.kind = k
			refs[name] = r
		}
	}
	return refs, nil
}

// readSeed reads what the seed of the repo at dir sends: refs' objects,
// as they are now (a tag's own object, so an annotated tag stays one),
// a symbolic ref as one, when the ref it points to goes too, head (a
// branch's full name, else the commit HEAD is detached at), and its
// shallow file, read from the repo's common dir (a linked worktree's is
// its repo's) through safefile, so a link there can't send another file.
// A branch that's no commit, which git refuses to set, is left out, and
// the branch to check out must be one.
func readSeed(ctx context.Context, dir, head string, refs []refPair) (seedData, error) {
	all, err := hostRefs(ctx, dir)
	if err != nil {
		return seedData{}, err
	}
	s := seedData{head: head}
	var symrefs []seedSymref
	for _, p := range refs {
		r, ok := all[p.src]
		switch {
		case !ok:
		case r.symref != "" && p.src == p.dst:
			symrefs = append(symrefs, seedSymref{name: p.dst, target: r.symref})
		case r.kind == "missing":
			s.refsMissing = append(s.refsMissing, p.dst)
		case strings.HasPrefix(p.dst, "refs/heads/") && r.kind != "commit":
		default:
			s.refs = append(s.refs, seedRef{sha: r.sha, name: p.dst})
		}
	}
	// A symref goes only when the ref it points to does.
	for _, sr := range symrefs {
		if slices.ContainsFunc(s.refs, func(r seedRef) bool { return r.name == sr.target }) {
			s.symrefs = append(s.symrefs, sr)
		}
	}
	if head == "" {
		sha, err := gitOut(ctx, seedGit(ctx, dir), "rev-parse", "-q", "--verify", "HEAD^{commit}")
		if err != nil || !objectName.MatchString(sha) {
			return seedData{}, errors.New("HEAD is no commit")
		}
		s.head = sha
	} else if !slices.ContainsFunc(s.refs, func(r seedRef) bool { return r.name == head }) {
		return seedData{}, errors.New("no " + head + " to check out")
	}
	_, common, err := gitprotect.OwnRepo(dir)
	if err != nil {
		return seedData{}, err
	}
	shallow, err := safefile.Read(filepath.Join(common, "shallow"), shallowMax, safefile.Opts{})
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return seedData{}, err
	default:
		s.shallow = shallow
	}
	return s, nil
}

// readSeedState is readSeed of s, with its state (readRepoState) and its
// settings (readConfig).
func readSeedState(ctx context.Context, s repoSeed) (seedData, error) {
	data, err := readSeed(ctx, s.dir, s.head, s.refs)
	if err != nil {
		return seedData{}, err
	}
	// Only a partial clone lacks objects of its own refs; any other repo
	// that does is broken.
	if data.partial = partialClone(ctx, s.dir); !data.partial && len(data.refsMissing) > 0 {
		return seedData{}, msg.CloneRefNoObject(data.refsMissing[0])
	}
	if data.state, err = readRepoState(ctx, s.dir, s.worktree); err != nil {
		return seedData{}, err
	}
	if data.config, err = readConfig(ctx, s.dir, data.refs); err != nil {
		return seedData{}, err
	}
	if data.partial {
		data.promisorsKept = data.keptPromisors(ctx, s.dir)
	}
	return data, nil
}

// todoMissing are the commits the state's todo lists name that s's pack
// won't carry (missingCommits): its refs and head reach none of them.
func (s seedData) todoMissing(ctx context.Context, dir string) []string {
	if len(s.state.todo) == 0 {
		return nil
	}
	var tips strings.Builder
	for _, r := range s.refs {
		tips.WriteString(r.sha + "\n")
	}
	if objectName.MatchString(s.head) {
		tips.WriteString(s.head + "\n")
	}
	for _, r := range slices.Concat(s.state.pseudo, s.state.refs) {
		if r.name != "AUTO_MERGE" { // a tree, which rev-list refuses
			tips.WriteString(r.sha + "\n")
		}
	}
	tips.WriteString(strings.Join(s.state.tips, "\n"))
	return missingCommits(ctx, dir, s.state.todo, tips.String())
}

// tips are the objects s's pack is made of, its refs', a detached HEAD's,
// its index's blobs and its state's (seedState.objects), one a line, each
// once.
func (s seedData) tips() string {
	var b strings.Builder
	seen := map[string]bool{}
	shas := make([]string, 0, len(s.refs)+1)
	for _, r := range s.refs {
		shas = append(shas, r.sha)
	}
	if objectName.MatchString(s.head) {
		shas = append(shas, s.head)
	}
	if s.tree != nil {
		shas = append(shas, s.tree.blobs...)
	}
	shas = append(shas, s.state.objects()...)
	for _, sha := range shas {
		if !seen[sha] {
			seen[sha] = true
			b.WriteString(sha + "\n")
		}
	}
	return b.String()
}

// tarEntry is one file of a seed's tar.
type tarEntry struct {
	name string
	data []byte
}

// writeTar writes s's tar to w: refs ("SHA NAME" lines), HEAD (a branch's
// full name, or a commit), and when there are any, symrefs ("NAME TARGET"
// lines), for a shallow repo, shallow, the state's entries
// (seedState.entries), the settings' (seedConfig.entries, each with its
// mode) and the working tree's (seedTree.write).
func (s seedData) writeTar(w io.Writer) error {
	var refs, symrefs strings.Builder
	for _, r := range s.refs {
		refs.WriteString(r.sha + " " + r.name + "\n")
	}
	for _, r := range s.symrefs {
		symrefs.WriteString(r.name + " " + r.target + "\n")
	}
	tw := tar.NewWriter(w)
	entries := []tarEntry{{"refs", []byte(refs.String())}, {"HEAD", []byte(s.head + "\n")}}
	if symrefs.Len() > 0 {
		entries = append(entries, tarEntry{"symrefs", []byte(symrefs.String())})
	}
	if s.shallow != nil {
		entries = append(entries, tarEntry{"shallow", s.shallow})
	}
	if s.partial {
		entries = append(entries, tarEntry{"partial", nil})
	}
	for _, e := range append(entries, s.state.entries()...) {
		if err := writeEntry(tw, e); err != nil {
			return err
		}
	}
	for _, e := range s.config.entries() {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: e.name, Size: int64(len(e.data)), Mode: e.mode}); err != nil {
			return err
		}
		if _, err := tw.Write(e.data); err != nil {
			return err
		}
	}
	if s.tree != nil {
		if err := s.tree.write(tw); err != nil {
			return err
		}
	}
	if err := writeLFS(tw, s.lfs); err != nil {
		return err
	}
	return tw.Close()
}

// initAnswer is what the VM said to initRepos, of the seeds it was asked
// about only: those seeded already (landed), those whose empty repo has
// another object format (format), and, when its git couldn't make a
// SHA-256 repo, that git's version (oldGit, "" when it could).
type initAnswer struct {
	landed, format []string
	oldGit         string
}

// seedLocked are the paths of the locks that a script of the seed that
// failed in vm found in the repo, in out, what it printed (say_locks).
func seedLocked(out string) []string {
	var locks []string
	for line := range strings.Lines(out) {
		if l, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), "locked "); ok && l != "" {
			locks = append(locks, l)
		}
	}
	return locks
}

// seedFailed is a script of the seed that failed in vm, out what it
// printed: clone_locked, with what to do about them, when git's locks are
// there, which devvm leaves when a git could still hold them (clear_cut),
// or clone_own_changes, when going on would replace what the VM's user
// staged or the operation they're in (own_index, own_op), clone_own_flags,
// when it would replace only their flags on files in the index, or
// clone_ref_clash, when git can't have a ref beside one of the VM's (clash).
func seedFailed(vm vmname.VM, out string) error {
	if strings.Contains("\n"+out, "\nown-changes\n") {
		return backend.Logged(msg.CloneOwnChanges(vm))
	}
	if strings.Contains("\n"+out, "\nown-flags\n") {
		return backend.Logged(msg.CloneOwnFlags(vm))
	}
	for line := range strings.Lines(out) {
		if f := strings.Split(strings.TrimSuffix(line, "\n"), " "); len(f) == 3 && f[0] == "clash" {
			return backend.Logged(msg.CloneRefClash(shown(f[1:2]), vm, shown(f[2:])))
		}
	}
	if locks := seedLocked(out); len(locks) > 0 {
		return backend.Logged(msg.CloneLocked(len(locks), shown(locks), vm))
	}
	return backend.Logged(msg.CloneSeedFailed(vm))
}

// gitVersion matches what git --version prints, as the VM's answer may
// name it: anything else is shown as unknown.
var gitVersion = regexp.MustCompile(`^git version [0-9A-Za-z.+ ()-]{1,64}$`)

// parseInit reads the VM's answer to initRepos, out, for seeds: a line
// counts only when it names one of them, as the VM wrote it.
func parseInit(out string, seeds []repoSeed) initAnswer {
	var a initAnswer
	s := bufio.NewScanner(strings.NewReader(out))
	for s.Scan() {
		kind, rest, _ := strings.Cut(s.Text(), " ")
		ours := slices.ContainsFunc(seeds, func(r repoSeed) bool { return r.path == rest })
		switch {
		case kind == "landed" && ours:
			a.landed = append(a.landed, rest)
		case kind == "format" && ours:
			a.format = append(a.format, rest)
		case kind == "oldgit":
			a.oldGit = "unknown"
			if gitVersion.MatchString(rest) {
				a.oldGit = rest
			}
		}
	}
	return a
}

// seedKept is what a seed's apply left of the VM's own (seedApply): the
// branches the VM moved, which it didn't move to the host's, and the
// files whose content isn't the branch's, which it didn't write over.
type seedKept struct {
	refs, files []string
	// Its settings, hooks and files in .git that differ from the host's.
	settings []string
	head     bool // HEAD stays where the VM put it
	// undone: what an earlier try staged, or an operation it copied, which
	// the VM had unstaged or ended, is there again.
	undone bool
	// The working tree the host sent was applied (applied-tree), and the
	// paths of it the VM had a file at already.
	tree bool
	pre  []string
	// lfs: git-lfs's filter couldn't be set in the VM's repo
	// (lfs-setup-failed).
	lfs bool
}

// parseKept reads seedApply's answer, out: kept-ref, kept-head,
// kept-setting, undone, applied-tree and lfs-setup-failed lines, then,
// after a kept-files line, paths each ending in a NUL, and after an empty
// one, pre's. What the VM printed is untrusted, so it's only shown (shown).
func parseKept(out string) seedKept {
	var k seedKept
	refs, files, _ := strings.Cut("\n"+out, "\nkept-files\n")
	for line := range strings.Lines(refs) {
		line = strings.TrimSuffix(line, "\n")
		if r, ok := strings.CutPrefix(line, "kept-ref "); ok && r != "" {
			k.refs = append(k.refs, strings.TrimPrefix(r, "refs/heads/"))
		}
		if s, ok := strings.CutPrefix(line, "kept-setting "); ok && s != "" {
			k.settings = append(k.settings, s)
		}
		k.undone = k.undone || line == "undone"
		k.head = k.head || line == "kept-head"
		k.tree = k.tree || line == "applied-tree"
		k.lfs = k.lfs || line == "lfs-setup-failed"
	}
	into := &k.files
	for f := range strings.SplitSeq(strings.TrimSuffix(files, "\x00"), "\x00") {
		switch {
		case f != "":
			*into = append(*into, f)
		case k.tree:
			into = &k.pre
		}
	}
	return k
}

// shownMax is the most of each name shown shows.
const shownMax = 200

// shown is names, at most cloneShown of them, each cut to shownMax bytes
// and quoted (quoted).
func shown(names []string) string {
	cut := make([]string, 0, cloneShown)
	for _, n := range names[:min(len(names), cloneShown)] {
		if len(n) > shownMax {
			n = strings.ToValidUTF8(n[:shownMax], "") + "…"
		}
		cut = append(cut, n)
	}
	return quoted(cut)
}

// seed copies the repo of s into its clone in t's running VM, which
// initRepos made: it reads what to send (readSeed), then sends the tar
// (seedStage) and the pack (seedApply), showing step meanwhile, and names
// what the VM's own it kept. Its git that reads the repo's index or
// working tree runs in the repo's mirror (seedTree.load), and so does
// what reads the objects it sends (openSeed, seedGit).
func (e seeder) seed(ctx context.Context, t *target, s repoSeed, step msg.M) error {
	ctx, h, err := e.openSeed(ctx, s.dir)
	if err != nil {
		return msg.CloneSeedFailed(t.f.Name).Because(err)
	}
	defer h.close()
	data, err := readSeedState(ctx, s)
	if err != nil {
		return msg.CloneSeedFailed(t.f.Name).Because(err)
	}
	tree, err := newSeedTree(e.Dirs)
	if err != nil {
		return msg.CloneSeedFailed(t.f.Name).Because(err)
	}
	// Its index's copy goes, however the seed ends.
	done := e.AddCleanup(func(context.Context) { tree.close() })
	defer func() { tree.close(); done() }()
	if ok, err := tree.load(ctx, h); err != nil {
		return msg.CloneSeedFailed(t.f.Name).Because(err)
	} else if ok {
		data.tree = tree
		if data.lfs, err = readLFS(ctx, s.dir, tree.blobs); err != nil {
			return msg.CloneSeedFailed(t.f.Name).Because(err)
		}
		if bad := data.lfs.bad; len(bad) > 0 {
			e.Warn(msg.CloneLfsBad(len(bad), shown(bad), s.path))
		}
		if data.lfs.elsewhere {
			e.Warn(msg.CloneLfsStorage(s.path))
		}
	}
	stop := e.Status(step)
	defer stop()
	if err := seedRoom(ctx, t, s.dir, data); err != nil {
		return err
	}
	try := rand.Text()
	if err := e.sendTar(ctx, t, s.dir, try, data); err != nil {
		return diskFull(ctx, t.b, t.f.Name, t.agent, err)
	}
	out, err := e.sendPack(ctx, t, s.dir, try, data)
	if err != nil {
		return diskFull(ctx, t.b, t.f.Name, t.agent, err)
	}
	stop()
	kept := parseKept(out)
	e.sayState(ctx, s.dir, data, kept.tree)
	e.sayConfig(s.dir, data.config)
	e.sayPartial(t, s.dir, data)
	e.sayKept(s.dir, data.tree, kept)
	if kept.lfs {
		e.Warn(msg.CloneLfsSetupFailed(s.path))
	}
	return nil
}

// sayState names what of the state of the repo at dir its seed (data)
// left on this machine: the stash entries of git stash --all, and those
// past stashMax, and, when the state went in (applied), the commits its
// todo lists name that the VM lacks.
func (e seeder) sayState(ctx context.Context, dir string, data seedData, applied bool) {
	if all := data.state.stashAll; len(all) > 0 {
		e.Warn(msg.CloneStashAllKept(len(all), dir, shown(all)))
	}
	if over := data.state.stashOver; len(over) > 0 {
		e.Warn(msg.CloneStashOverKept(len(over), dir, shown(over), strconv.Itoa(stashMax)))
	}
	if !applied {
		return
	}
	if missing := data.todoMissing(ctx, dir); len(missing) > 0 {
		e.Warn(msg.CloneTodoMissing(shown(missing), len(missing), dir))
	}
}

// sayKept names what the seed of the repo at dir, whose working tree was
// tree (nil for none), kept of the VM's own (kept), and what of the
// repo's own changes it didn't copy: those that a filter changes and
// those that aren't a file any more, or, when the VM's HEAD was kept, all
// of them, an operation in progress included.
func (e seeder) sayKept(dir string, tree *seedTree, kept seedKept) {
	if len(kept.refs) > 0 {
		e.Warn(msg.CloneKeptBranches(shown(kept.refs), len(kept.refs), dir))
	}
	if kept.head {
		e.Warn(msg.CloneKeptHead(dir))
	}
	if kept.undone {
		e.Warn(msg.ClonePutBack(dir))
	}
	switch {
	case tree == nil:
	case !kept.tree:
		if len(tree.covered) > 0 {
			e.Warn(msg.CloneUncommittedKept(dir))
		}
	default:
		kept.files = tree.ownFiles(kept.files, kept.pre)
		if len(tree.filtered) > 0 {
			e.Warn(msg.CloneFilteredKept(len(tree.filtered), dir, shown(tree.filtered)))
		}
		if len(tree.typechanged) > 0 {
			e.Warn(msg.CloneTypechangeKept(len(tree.typechanged), dir, shown(tree.typechanged)))
		}
		if len(tree.skipped) > 0 {
			e.Warn(msg.CloneSkipWorktreeKept(len(tree.skipped), dir, shown(tree.skipped)))
		}
	}
	if len(kept.files) > 0 {
		e.Warn(msg.CloneKeptFiles(len(kept.files), dir, shown(kept.files)))
	}
	if len(kept.settings) > 0 {
		e.Warn(msg.CloneKeptSettings(len(kept.settings), dir, shown(kept.settings)))
	}
}

// sendTar sends data's tar into the clone at dir in t's VM (seedStage),
// as the stage of try, written as the VM reads it.
func (e seeder) sendTar(ctx context.Context, t *target, dir, try string, data seedData) error {
	pr, pw := io.Pipe()
	go func() { _ = pw.CloseWithError(data.writeTar(pw)) }()
	log := e.vmLog()
	err := t.exec(ctx, []string{"sh", "-c", seedStage, "sh", dir, try}, backend.ExecOpts{Stdin: pr, Stdout: log, Stderr: log})
	_ = pr.Close()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return backend.Logged(msg.CloneSeedFailed(t.f.Name))
	}
	return nil
}

// packErrMax is the most of git pack-objects' errors the run log gets.
const packErrMax = 64 << 10

// packCmd is the host git command whose output is data's pack, its
// errors into stderr, and for a partial clone the command whose output is
// its input (list), which its caller starts too: git pack-objects --revs
// of the tips, which uses bitmaps, or for a partial clone, whose walk
// would want objects only its remote has, git rev-list --objects
// --missing=allow-promisor of the tips the repo has (haveObjects: a
// sparse checkout's index can name blobs it never fetched), piped into
// git pack-objects, whose pack goes through packTail, which cuts it short
// when rev-list fails. Each command's line goes into log, the run log,
// redacted as LoggedCmd's are: not LoggedCmd, which runs a command to its
// end, while this one's output is the VM command's input, read as it's
// made.
func packCmd(ctx context.Context, dir string, data seedData, stderr, log io.Writer) (cmd *exec.Cmd, list *packList, err error) {
	// Both commands' errors, written at once.
	stderr = &lockedWriter{w: stderr}
	// Each a transfer, whose progress on its standard error (--progress)
	// keeps it going past its stall limit, those lines left out of stderr.
	// In the repo's mirror (seedGit), which reads no link or config of the
	// repo's.
	g := seedGit(ctx, dir)
	logged := func(ctx context.Context, args ...string) *exec.Cmd {
		c, p := g.transfer(ctx, args...)
		_, _ = io.WriteString(log, redact.String("+ "+strings.Join(c.Args, " "))+"\n")
		c.Stderr = p.Quiet(stderr)
		return c
	}
	if !data.partial {
		cmd = logged(ctx, "pack-objects", "--revs", "--stdout", "--progress")
		cmd.Stdin = strings.NewReader(data.tips())
		return cmd, nil, nil
	}
	have, err := haveObjects(ctx, dir, strings.Fields(data.tips()))
	if err != nil {
		return nil, nil, err
	}
	listCtx, cancel := context.WithCancel(ctx)
	rl := logged(listCtx, "rev-list", "--objects", "--missing=allow-promisor", "--progress=Listing objects", "--stdin")
	rl.Stdin = strings.NewReader(strings.Join(have, "\n") + "\n")
	cmd = logged(ctx, "pack-objects", "--stdout", "--progress")
	pr, pw, err := os.Pipe()
	if err != nil {
		cancel()
		return nil, nil, err
	}
	rl.Stdout, cmd.Stdin = pw, pr
	return cmd, &packList{cmd: rl, cancel: cancel, pr: pr, pw: pw}, nil
}

// packStream is a pack as the host's git makes it, running: what's read
// of it is the pack, its end held back for a partial clone's (packTail).
type packStream struct {
	io.Reader
	out  io.ReadCloser
	cmd  *exec.Cmd
	list *packList
}

// startPack starts packCmd's commands, whose output is the pack it
// returns, which its caller finishes.
func startPack(cmd *exec.Cmd, list *packList) (*packStream, error) {
	pack, err := cmd.StdoutPipe()
	if err == nil && list != nil {
		err = list.cmd.Start()
	}
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		if pack != nil {
			_ = pack.Close()
		}
		if list != nil {
			_ = list.finish()
		}
		return nil, err
	}
	p := &packStream{Reader: pack, out: pack, cmd: cmd, list: list}
	if list != nil {
		list.started()
		p.Reader = &packTail{r: pack, check: list.wait}
	}
	return p, nil
}

// finish ends p's commands, which stop when the pack wasn't read to its
// end, as their output then goes nowhere, and returns pack-objects' error
// and, for a partial clone, rev-list's.
func (p *packStream) finish() (packErr, listErr error) {
	_ = p.out.Close()
	packErr = p.cmd.Wait()
	if p.list != nil {
		listErr = p.list.finish()
	}
	return packErr, listErr
}

// sendPack sends the pack of data's commits into the clone at dir in t's
// VM and applies the seed of try there (seedApply): git pack-objects'
// output is the command's input, as it's made, and it stops once the
// command ends (packStream.finish). It returns what the VM printed.
func (e seeder) sendPack(ctx context.Context, t *target, dir, try string, data seedData) (string, error) {
	vm := t.f.Name
	stderr := &bounded{max: packErrMax}
	cmd, list, err := packCmd(ctx, dir, data, stderr, e.LogWriter())
	if err != nil {
		return "", msg.CloneSeedFailed(vm).Because(err)
	}
	pack, err := startPack(cmd, list)
	if err != nil {
		return "", msg.CloneSeedFailed(vm).Because(err)
	}
	out := &bounded{max: cloneOutMax}
	err = t.exec(ctx, []string{"sh", "-c", seedApply, "sh", dir, try}, backend.ExecOpts{Stdin: pack, Stdout: out, Stderr: e.vmLog()})
	werr, lerr := pack.finish()
	_, _ = io.WriteString(e.LogWriter(), redact.String(stderr.String()))
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case lerr != nil:
		_, _ = io.WriteString(e.LogWriter(), redact.String(out.String()))
		return "", msg.CloneSeedFailed(vm).Because(lerr)
	case werr != nil && err == nil:
		return "", msg.CloneSeedFailed(vm).Because(werr)
	case err != nil:
		_, _ = io.WriteString(e.LogWriter(), redact.String(out.String()))
		return "", seedFailed(vm, out.String())
	}
	return out.String(), nil
}

// askRemake asks whether to make the empty repos at paths in vm again,
// which have another object format than the host's repo: an earlier
// devvm made them SHA-1 (initRepos). Only the user can judge whether
// what's in them, hooks or settings, can go, so no flag answers it.
func (e seeder) askRemake(vm vmname.VM, paths []string) error {
	names := quoted(paths)
	yes, err := e.Ask(msg.CloneRepoFormat(names, vm).RefusedWith(msg.CloneRepoFormatKept(names, vm)))
	if err != nil {
		return err
	}
	if !yes {
		return msg.CloneRepoFormatKept(names, vm)
	}
	return nil
}

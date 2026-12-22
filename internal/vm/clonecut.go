package vm

import (
	"context"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
)

// A seed cut short, by a VM killed or a disk that filled up, leaves its
// own files in the VM's repo: its stage, git's part of the pack, and the
// locks its git held. The VM's scripts share what tells how far a repo's
// seed got and what deletes those files (cutFuncs), which the next launch
// does before it sets the VM up (clearCut), as a full disk fails the
// setup, and again as it makes the repos (initRepos).

// seedTry is the file in a VM's repo's git dir that each try of its seed
// writes before anything else: the ID of the VM's boot it began in
// (boot_id), with the time the repo was marked pending (seedMarker), which
// the next tries keep. It stays until the seed is done: what's older than
// it isn't the seed's.
const seedTry = "devvm-seeded-try"

// seedWrote is the file in a VM's repo's git dir where each try of its seed
// notes, before it writes them, the hash of the index and of each file of an
// operation in progress that it puts there, and each pseudo-ref, so the
// next try tells what the VM's user made since (ownFuncs).
const seedWrote = "devvm-seeded-wrote"

// seedHead is the file in a VM's repo's git dir with the branch that devvm
// put its HEAD on: git init's, noted as the repo is made, then the seed's,
// or HEAD when the seed detached it, and both, a line each, while the seed
// moves it.
// While that branch has no commit, it tells HEAD there from one on a new
// branch that the VM's user made with git checkout --orphan.
const seedHead = "devvm-seeded-head"

// cutFuncs are the shell functions of the seed's scripts for a repo whose
// git dir is $1.
//
// mark prints how far its seed got: done, pending, or nothing for a repo
// with no marker (seedMarker). A new file's content reaches ext4's disk
// well after its name does, so a VM killed soon after the marker was made
// can have it empty. The seed's own files say more: devvm-seed-tips is
// made once everything is in, and devvm-seeded-refs goes only after that,
// so the first without the second is a finished seed, which no later one
// may run over, whatever its marker says, and anything else is pending,
// never a repo without a marker, whose commit would count as a whole copy.
//
// set_mark writes the marker $2 whole: synced under another name first,
// with everything before it, then renamed. It keeps the time of one that
// was there, which is when the seed began.
//
// own_locks prints the locks in the git dir it runs in, from the places
// where git makes one for that repo: never another file whose name ends in
// .lock, such as one beside a hook, nor a lock of the submodules' and
// worktrees' repos there, which aren't the seed's. lock_id tells a lock from
// a later one of its name.
// say_locks prints them, for the git dir $2, as "locked PATH" lines when a
// script ends with the status $1 and it isn't 0, as a lock may be why
// (seedLocked).
//
// no_git is whether no git runs in the VM, in a container there included:
// no process is named after one (git-lfs and nix's .git-wrapped are too).
// A git that held a lock when the locks were listed and holds it still ran
// all the while, so a whole look at the processes since then finds it. With
// none, no other git takes that lock's place as long as the lock is there,
// as git makes one only where none is. Someone who deletes it by hand
// meanwhile lets a new git make another, which is told apart just before a
// deletion (lock_id), but for one made between those two. A process that's
// gone before its name is read could have left a child that the look
// missed, so the look starts over. A VM that hides its processes from the
// user can't say, so a git may run.
//
// booted prints when the VM booted, in seconds, for what was there before
// its boot, such as $1. It's 0, before everything, unless devvm started
// the VM (target.freshly, $started) and $1 doesn't hold this boot's ID, as
// what a seed that began since that start wrote does (boot_id): only then
// is $1 surely from before. It's the earlier of the kernel's own time and
// the oldest in /dev, which the VM makes at each boot, that's later than
// $1's: a clock set forward since the boot moves the first, and a Mac's VM
// makes much of /dev before it has its clock, with a time of 1970 or of its
// systemd's build.
//
// clear_cut deletes what a seed cut short left: its stage, and for a
// pending one, git's unfinished packs, when no git runs that could be
// writing one, and its locks, else the seed's other files. A lock goes only
// when all of these hold, else it stays, and the seed that fails on it says
// so: no git runs in the VM (no_git), so none holds it, whatever the clock
// did; it's older than the VM's boot, so another program that made it, such
// as one with a git library of its own, is gone too; and it's no older than
// seedTry, or the marker of an older devvm's seed, which has none, so it
// wasn't there before the seed. Those of other repos in the git dir stay
// (own_locks). A ref that a crash left empty, which git refuses to set,
// gets back the newest commit in its reflog that the repo has, so the VM's
// own there aren't lost, and goes when there's none.
//
// own_locks spells its letters out, as a range takes lower case ones too in
// some locales, which would name index.lock twice.
const cutFuncs = `mark() {
  [ -e "$1/` + seedMarker + `" ] || return 0
  if [ "$(cat -- "$1/` + seedMarker + `" 2>/dev/null)" = 'done' ] || { [ -f "$1/devvm-seed-tips" ] && [ ! -e "$1/devvm-seeded-refs" ]; }; then echo 'done'; else echo pending; fi
}
set_mark() {
  printf '%s\n' "$2" > "$1/` + seedMarker + `.new" || return 1
  if [ -e "$1/` + seedMarker + `" ]; then touch -r "$1/` + seedMarker + `" -- "$1/` + seedMarker + `.new" || return 1; fi
  sync && mv -f -- "$1/` + seedMarker + `.new" "$1/` + seedMarker + `"
}
own_locks() {
  for l in ./index.lock ./config.lock ./config.worktree.lock ./packed-refs.lock ./shallow.lock ./gc.pid.lock ./gc.log.lock ./[ABCDEFGHIJKLMNOPQRSTUVWXYZ]*.lock; do if [ -f "$l" ]; then printf '%s\n' "$l"; fi; done
  find ./refs ./logs ./reftable ./objects ./rebase-merge ./rebase-apply ./sequencer ./info/sparse-checkout.lock -name '*.lock' -type f -print 2>/dev/null
}
lock_id() { stat -c '%i %Y' -- "$1" 2>/dev/null; }
say_locks() { [ "$1" = 0 ] || [ -z "$2" ] || (cd -- "$2" 2>/dev/null && own_locks | while IFS= read -r l; do printf '\nlocked %s\n' "$PWD/${l#./}"; done); }
no_git() {
  for _ in 1 2 3 4 5; do
    [ -r /proc/1/comm ] || return 1
    gone=
    for p in /proc/[0-9]*/comm; do
      c=; read -r c 2>/dev/null < "$p" || gone=1
      case $c in *git*) return 1 ;; esac
    done
    [ -n "$gone" ] || return 0
  done
  return 1
}
boot_id() { cat /proc/sys/kernel/random/boot_id 2>/dev/null; }
booted() {
  k=; n=; id=$(boot_id)
  if [ "$started" = started ] && [ -n "$id" ] && [ "$(cat -- "$1" 2>/dev/null)" != "$id" ] && f=$(stat -c %Y -- "$1" 2>/dev/null); then
    k=$(sed -n 's/^btime //p' /proc/stat 2>/dev/null)
    n=$(stat -c %Y /dev/* 2>/dev/null | sort -n | awk -v f="$f" '$1 > f { print; exit }')
  fi
  if [ -z "$k" ] || [ -z "$n" ]; then echo 0; elif [ "$n" -lt "$k" ]; then echo "$n"; else echo "$k"; fi
}
clear_cut() (
  cd -- "$1" 2>/dev/null || exit 0
  case $(mark .) in
  'done') rm -rf -- devvm-seed devvm-seeded-refs ` + seedTry + `* ` + seedWrote + ` ` + seedHead + `; exit 0 ;;
  pending) ;;
  *) exit 0 ;;
  esac
  from=` + seedTry + `; [ -e "$from" ] || from=` + seedMarker + `
  boot=$(booted "$from")
  old=$(own_locks | while IFS= read -r l; do
    id=$(lock_id "$l") || continue
    if [ "${id#* }" -lt "$boot" ] && [ ! "$l" -ot "$from" ]; then printf '%s %s\n' "$id" "$l"; fi
  done)
  packs=$(find objects/pack -name 'tmp_*' 2>/dev/null)
  if [ -n "$old$packs" ] && no_git; then
    printf '%s\n' "$old" | while read -r ino at l; do
      if [ -n "$l" ] && [ "$(lock_id "$l")" = "$ino $at" ]; then rm -f -- "$l"; fi
    done
    printf '%s\n' "$packs" | while IFS= read -r l; do if [ -n "$l" ]; then rm -f -- "$l"; fi; done
  fi
  rm -rf -- devvm-seed
  if [ ! -e reftable ]; then
    find refs -type f -size 0 ! -name '*.lock' -print 2>/dev/null | while IFS= read -r r; do
      was=
      for c in $(tail -n 100 -- "logs/$r" 2>/dev/null | cut -d' ' -f2 | sed '1!G;h;$!d'); do
        if git --git-dir=. cat-file -e "$c^{commit}" 2>/dev/null; then was=$c; break; fi
      done
      if [ -n "$was" ]; then printf '%s\n' "$was" > "$r"; else printf 'deleted %s, empty and with no commit in its reflog\n' "$r" >&2; rm -f -- "$r"; fi
    done
  fi
)
`

// placeFuncs are the shell functions that put a copy's files in their
// places, each written whole and synced beside them first, so a VM that's
// killed or a disk that fills leaves none cut at its path.
//
// put moves what the folder $1 holds to its paths in the folder $2, each
// only where nothing is: it never replaces or deletes what's there, though
// it was made just now, as a hard link, a symbolic link, a new folder and
// a folder's rename each fail where something is (a rename takes an empty
// folder's place). It never goes through a link in $2 either. Each path,
// after $3, that has something else than the copy's is printed, ending in
// a NUL. A folder goes in with one rename where mv has -T.
const placeFuncs = `same() {
  if [ -L "$1" ] || [ -L "$2" ]; then [ -L "$1" ] && [ -L "$2" ] && [ "$(readlink -- "$1")" = "$(readlink -- "$2")" ]; return; fi
  [ -f "$1" ] && [ -f "$2" ] && cmp -s -- "$1" "$2"
}
put() {
  for f in "$1"/* "$1"/.[!.]* "$1"/..?*; do
    if [ ! -e "$f" ] && [ ! -L "$f" ]; then continue; fi
    n=${f##*/}; at=$2/$n; free=
    if [ ! -e "$at" ] && [ ! -L "$at" ]; then free=1; fi
    if [ -d "$f" ] && [ ! -L "$f" ]; then
      mode=
      if [ -n "$free" ]; then
        if [ ! -w "$f" ]; then mode=$(stat -c %a -- "$f") && chmod u+w "$f" || exit 1; fi
        if mv -T -- "$f" "$at" 2>/dev/null; then f=; elif mkdir -- "$at" 2>/dev/null; then : "${mode:=$(stat -c %a -- "$f" 2>/dev/null)}"; fi
      fi
      if [ -d "$at" ] && [ ! -L "$at" ]; then
        if [ -n "$f" ]; then (put "$f" "$at" "$3$n/") || exit 1; fi
        if [ -n "$mode" ]; then chmod "$mode" "$at" || exit 1; fi
        continue
      fi
    elif [ -L "$f" ]; then
      if [ -n "$free" ] && ln -sn -- "$(readlink -- "$f")" "$at" 2>/dev/null; then continue; fi
    elif link "$f" "$at" 2>/dev/null; then
      continue
    fi
    if [ ! -e "$at" ] && [ ! -L "$at" ]; then printf 'devvm could not write %s\n' "$at" >&2; exit 1; fi
    same "$f" "$at" || printf '%s\000' "$3$n"
  done
}
`

// ownFuncs are seedApply's shell functions that tell what the VM's user
// made in a repo whose copy was cut short from what an earlier try wrote,
// and that write git's files as git does, under its locks.
//
// hold takes git's lock on the file $1, as git takes it, and fails when
// another has it; held fails the script when the lock isn't its own any
// more, as someone deleted it, so another git may have written the file;
// let_go gives it back, if it's still this script's.
//
// index_hash is a hash of the entries and flags of the index at $1, which
// a git status in the VM doesn't change. own_index is whether the VM's
// index has something of its user's: it isn't the one being sent, with
// or without its skipped files' bits, nor the last one that an earlier try
// put there or noted since (seedWrote), nor just HEAD's. An older try's,
// replaced since, is the user's, who staged the same again. One that's
// missing or that git can't read, as after a kill, has nothing, and so has
// one with no entries while HEAD has no commit; with one, the user staged
// the removal of every file.
//
// ops prints a line for each of the files on stdin, by their paths in the
// folder $1, with its hash. own_op is whether the VM has an operation in
// progress of its user's, or one that they went on with: a file of one, or
// a pseudo-ref, that isn't the one being sent, nor of the last one that a
// try put there or noted since (last_op, into the stage's last), as with
// the index. drop_op deletes those that a try wrote and that stand as it
// wrote them.
//
// own_index sets flags when only the flags of its files are the user's,
// such as a sparse checkout's. It and ended_op set undone when the user took
// back what an earlier try put there, by unstaging it or ending the
// operation, as the seed puts it there again. Lines in seedWrote say that
// the index went in (index-in) and that the operation did (op-in, until the
// next op-out), as nobody took back what a cut try never put there.
//
// busy prints the branches that a try mustn't move, as the VM's user has
// them checked out, so the index and files there would be another
// commit's: HEAD's, when it isn't where devvm put it, those of linked
// worktrees, and those that a rebase going on there will set, with
// --update-refs too, whose file has its commits as well. clash prints
// each ref being sent (refs) that git can't have beside one of the VM's,
// such as dev beside dev/x, with that one.
const ownFuncs = `hold() {
  : > "$s/hold" && link "$s/hold" "$1.lock" || exit 1
  held=$1.lock; held_id=$(lock_id "$held")
}
let_go() {
  if [ -n "$held" ] && [ "$(lock_id "$held")" = "$held_id" ]; then rm -f -- "$held"; fi
  held=
}
held() { [ "$(lock_id "$held")" = "$held_id" ] || { printf 'another git took the place of %s\n' "$held" >&2; exit 1; }; }
with() { (GIT_INDEX_FILE=$1; export GIT_INDEX_FILE; shift; git -C "$d" "$@"); }
index_hash() { with "$1" ls-files -s -v -z | git -C "$d" hash-object --stdin; }
wrote() { grep -qxF -- "$1" "$g/` + seedWrote + `" 2>/dev/null; }
readable() { [ -s "$1" ] && with "$1" ls-files >/dev/null 2>&1; }
own_index() {
  readable "$g/index" && { [ -z "$unborn" ] || [ -n "$(git -C "$d" ls-files | head -n 1)" ]; } || return 1
  h=$(index_hash "$g/index")
  if awk -v h="$h" '$1 == "index" { v[++n] = $2 } $1 == "index-in" && n { v[1] = v[n]; n = 1 } END { for (i = 1; i <= n; i++) if (v[i] == h) f = 1; exit !f }' "$g/` + seedWrote + `" 2>/dev/null; then return 1; fi
  for i in "$s/index" "$s/index.out"; do if [ -f "$i" ] && [ "$h" = "$(index_hash "$i")" ]; then return 1; fi; done
  [ -z "$unborn" ] && git -C "$d" diff-index --cached --quiet --ignore-submodules=none HEAD || return 0
  if git -C "$d" ls-files -v | grep -qv '^H '; then flags=flags; return 0; fi
  if wrote index-in; then undone=1; fi
  return 1
}
ops() { while IFS= read -r f; do if [ -f "$1/$f" ]; then printf 'op %s %s\n' "$(git -C "$d" hash-object --no-filters -- "$1/$f")" "$f" || return 1; fi; done; }
files() { (cd -- "$1" 2>/dev/null && shift && find "$@" -type f 2>/dev/null | sed 's,^\./,,'); }
pseudo() { if [ "$(git -C "$d" rev-parse -q --verify --symbolic-full-name "$1" 2>/dev/null)" = "$1" ]; then git -C "$d" rev-parse -q --verify "$1"; fi; }
last_op() { awk '{ l[NR] = $0 } $1 == "index" { b = NR } $0 == "op-in" { for (i = 1; i < b; i++) delete l[i] } END { for (i = 1; i <= NR; i++) if (i in l) print l[i] }' "$g/` + seedWrote + `"; }
own_op() {
  : > "$s/last" && { [ ! -f "$g/` + seedWrote + `" ] || last_op > "$s/last"; } || exit 1
  { files "$g" MERGE_HEAD BISECT_START rebase-merge rebase-apply sequencer; files "$s/state" . | grep -v '^info/'; } | sort -u | ops "$g" > "$s/ops" || exit 1
  while read -r k h f; do
    if ! grep -qxF -- "$k $h $f" "$s/last" && ! same "$s/state/$f" "$g/$f"; then return 0; fi
  done < "$s/ops"
  for n in CHERRY_PICK_HEAD REVERT_HEAD; do
    h=$(pseudo "$n")
    if [ -n "$h" ] && ! grep -qxF -- "ref $h $n" "$s/last" && ! grep -qxF -- "$h $n" "$s/pseudo" 2>/dev/null; then return 0; fi
  done
  return 1
}
ended_op() {
  readable "$g/index" && [ "$(grep -E '^op-(in|out)$' "$g/` + seedWrote + `" 2>/dev/null | tail -n 1)" = op-in ] || return 0
  for f in MERGE_HEAD BISECT_START rebase-merge rebase-apply sequencer; do
    if [ -e "$s/state/$f" ] && [ ! -e "$g/$f" ] && grep -q "^op [0-9a-f]* $f" "$s/last"; then undone=1; fi
  done
  for n in CHERRY_PICK_HEAD REVERT_HEAD; do
    if grep -q " $n\$" "$s/pseudo" 2>/dev/null && [ -z "$(pseudo "$n")" ] && grep -q "^ref [0-9a-f]* $n\$" "$s/last"; then undone=1; fi
  done
}
drop_op() {
  while read -r k h f; do
    case $k in
    op) if [ -f "$g/$f" ] && [ "$(git -C "$d" hash-object --no-filters -- "$g/$f")" = "$h" ]; then rm -f -- "$g/$f" || return 1; fi ;;
    ref) if [ "$(pseudo "$f")" = "$h" ]; then git -C "$d" update-ref --no-deref -d "$f" "$h" || return 1; fi ;;
    esac
  done < "$g/` + seedWrote + `"
  for f in rebase-merge rebase-apply sequencer; do if [ -d "$g/$f" ]; then rmdir -- "$g/$f" 2>/dev/null; fi; done
  return 0
}
busy() {
  git -C "$d" worktree list --porcelain 2>/dev/null | awk 'linked && /^branch / { print $2 } /^$/ { linked = 1 }'
  cat -- "$g"/worktrees/*/rebase-*/head-name "$g"/worktrees/*/rebase-merge/update-refs 2>/dev/null
  if [ -z "$set" ] && [ "$on" != "$head" ]; then printf '%s\n' "$on"; cat -- "$g"/rebase-*/head-name "$g/rebase-merge/update-refs" 2>/dev/null; fi
  return 0
}
clash() {
  git -C "$d" for-each-ref --format='%(refname)' > "$s/have" || return 1
  awk 'NR == FNR { have[$0] = 1; p = $0; while (sub(/\/[^\/]*$/, "", p)) if (!(p in under)) under[p] = $0; next }
    $2 in have { next }
    $2 in under { print "clash " $2 " " under[$2]; next }
    { p = $2; while (sub(/\/[^\/]*$/, "", p)) if (p in have) { print "clash " $2 " " p; break } }' "$s/have" "$s/refs"
}
`

// lfsFuncs are seedApply's shell functions for Git LFS's files, whose
// objects the seed brings.
//
// lfs_files prints the paths in the index at $1 that git-lfs filters, a
// line each. A path with a newline in it doesn't come out as one, so its
// file stays the pointer. object is whether the file $1 is a pointer whose
// Git LFS object is in the repo, whole.
const lfsFuncs = `lfs_files() {
  with "$1" ls-files -z | git -C "$d" check-attr -z --stdin filter | tr '\n\000' '\000\n' | awk 'NR%3 == 1 { p = $0 } NR%3 == 0 && $0 == "lfs" { print p }'
}
object() {
  [ -f "$1" ] && [ ! -L "$1" ] && [ "$(($(wc -c < "$1")))" -le 1024 ] || return 1
  o=$(LC_ALL=C sed -n 's/^oid sha256:\([0-9a-f]*\)$/\1/p' "$1"); z=$(LC_ALL=C sed -n 's/^size \([0-9]*\)$/\1/p' "$1")
  b=${o#????}; a=${o%"$b"}; o=$g/lfs/objects/${a%??}/${a#??}/$o
  [ -n "$b" ] && [ -f "$o" ] && [ "$(($(wc -c < "$o")))" = "$z" ]
}
`

// filesStage is the folder, in a workspace clone's, that the workspace's
// own files are unpacked in before they go to their places (putFiles).
const filesStage = ".devvm-files"

// putFiles is the script that puts a workspace's own files, a tar on
// stdin, in the folder $1: unpacked in a folder of their own there
// (filesStage), synced, then each moved to its path where nothing is
// (put). It prints the paths whose file there isn't the copy's, each
// ending in a NUL.
const putFiles = placeFuncs + `s=$1/` + filesStage + `
gone() { [ ! -d "$s" ] || { chmod -R u+w "$s" && rm -rf -- "$s"; }; }
gone && mkdir -- "$s" && tar -x -f - --no-same-owner -C "$s" && sync && put "$s" "$1" "" && sync && gone`

// clearCutRepos is the script that clears what a seed cut short left in
// the folder $1, in a VM that devvm started just now when $2 says so
// (target.freshly): in each repo, by its path in it (clear_cut), and of a
// workspace's own files (filesStage).
const clearCutRepos = cutFuncs + `ws=$1 started=$2; shift 2
rm -rf -- "$ws/` + filesStage + `"
for p; do clear_cut "$ws/$p/.git"; done`

// freshly is what the seed's scripts are told of the VM's boot ($started):
// started when this command started it, so it booted just now, after
// anything a cut seed left, else "-".
func (t *target) freshly() string {
	if t.fresh {
		return "started"
	}
	return "-"
}

// cutRepos are the paths of c's repos whose seed began and isn't recorded
// as done, one that devvm clone add added to a clone that is done too. A
// repo with no remote recorded has had no seed, and a submodule not copied
// when its repo was done never gets another (seedSubmodule). some is
// whether there's anything a cut seed could have left: those, or a
// workspace's own files, which go in after its repos.
func cutRepos(c cloneInVM) (repos []string, some bool) {
	if !c.On {
		return nil, false
	}
	parentDone := false
	for _, r := range c.allRepos() {
		if !r.submodule {
			parentDone = r.Seeded
		}
		some = some || r.Remote != "" && !c.Made.Seeded
		if r.Remote != "" && !r.Seeded && (!r.submodule || !parentDone) {
			repos, some = append(repos, r.Path), true
		}
	}
	return repos, some
}

// holdSeed takes the lock that a devvm holds while it copies into t's VM
// (paths.SeedLock), waiting, under a status line, for another that
// does, then reads the VM's state again, as that one may have finished
// what this one was about to copy. Until release, t says that it's held
// (t.seedHeld).
func (e seeder) holdSeed(ctx context.Context, t *target) (release func(), err error) {
	f := e.Dirs.VM(t.f.Name)
	if err := state.PrivateDir(f.Run()); err != nil {
		return nil, err
	}
	unlock, err := platform.LockFile(ctx, paths.SeedLock(f), msg.Waiting(e.Status, msg.CloneSeedWaiting(t.f.Name)))
	if err != nil {
		return nil, err
	}
	st, err := state.ReadVM(e.Dirs, t.f.Name)
	if err != nil {
		unlock()
		return nil, err
	}
	t.st, t.seedHeld = st, true
	return func() {
		t.seedHeld = false
		unlock()
	}, nil
}

// clearCut deletes, in t's running VM, what an earlier launch's seed cut
// short left in each repo of its clone (cutRepos), once for t. It runs as
// a start of the VM ends (bringUp), when a lock left there can be told from
// one made since; and before a launch's setup (setUpVM), which a disk that
// such a seed filled would fail, so the launch never got to initRepos,
// which deletes it too. A copy that another devvm is making now, which
// holds its lock (holdSeed), is left alone; a remake that starts the VM
// holds that lock itself (t.seedHeld). Nothing a start
// relies on changes, so a failure is left to what comes after, and the run
// log has it.
func (e seeder) clearCut(ctx context.Context, t *target) {
	repos, some := cutRepos(sectionOf[cloneInVM](t.st, cloneSection))
	if !some || t.cleared {
		return
	}
	if !t.seedHeld {
		f := e.Dirs.VM(t.f.Name)
		if err := state.PrivateDir(f.Run()); err != nil {
			return
		}
		unlock, ok, err := platform.TryLockFile(paths.SeedLock(f))
		if err != nil || !ok {
			return
		}
		defer unlock()
	}
	t.cleared = true
	argv := append([]string{"sh", "-c", clearCutRepos, "sh", t.f.Dir, t.freshly()}, repos...)
	ctx, cancel := context.WithTimeout(ctx, answerWait)
	defer cancel()
	log := e.vmLog()
	_ = t.exec(ctx, argv, backend.ExecOpts{Stdout: log, Stderr: log})
}

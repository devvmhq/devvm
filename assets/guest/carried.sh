#!/bin/bash
# A remake's copy of /var/lib/devvm/carried, the files an update put aside for the user, run in
# the old VM and then in the new one as bash -c SCRIPT devvm-carried COMMAND DIR, with the script
# itself as the argument, so nothing of it is left on disk.
#   measure DIR   prints how many bytes save writes: 0 when DIR is missing or empty
#   save DIR      writes DIR as a tar stream, which is the same bytes each time DIR is the same
#   restore DIR   makes DIR hold what the stream on its input has, and nothing else
# The copy is whole: owners by number, modes, times, sparse files, device files, ACLs and every
# extended attribute, which only root can read and set, and only GNU tar keeps. tar exits 0 when it
# leaves an attribute out, so any line of its own on stderr fails the copy. Sockets alone stay
# behind, as their server makes them again. DIR is emptied before restore, as GNU tar holds a
# stream inside the folder it unpacks in only when nothing of another's is there.
set -euo pipefail
cmd=$1 dir=$2
export LC_ALL=C

# gone: nothing is at $1, as far as this user can see.
gone() {
  local up=${1%/*}
  [[ ! -e $1 && ! -L $1 ]] && { [[ -x ${up:-/} ]] || gone "${up:-/}"; }
}
fail() { echo "devvm: $1" >&2; exit 1; }

# A VM without the folder needs neither root nor GNU tar.
if [[ $cmd == measure ]] && gone "$dir"; then
  echo 0
  exit 0
fi
[[ $(id -u) == 0 ]] || exec sudo -n bash -c "$BASH_EXECUTION_STRING" "$0" "$@"

[[ ! -L $dir ]] || fail "$dir is a link"
if [[ $cmd == restore ]]; then mkdir -p "$dir"; fi
[[ -d $dir ]] || fail "$dir isn't a folder"
if [[ $cmd == measure ]]; then
  # On a line of its own, so a find that fails isn't an empty folder.
  first=$(find "$dir" -mindepth 1 -print -quit)
  if [[ -z $first ]]; then
    echo 0
    exit 0
  fi
fi
version=$(tar --version 2>/dev/null) || true
[[ $version == *'GNU tar'* ]] || fail "copying $dir needs GNU tar"
cd "$dir"

# checked runs a command, passes its output and its errors on, and fails when it fails or when
# tar wrote a line.
checked() {
  local err ok=1
  { err=$("$@" 2>&1 >&3) || ok=; } 3>&1
  [[ -z $err ]] || printf '%s\n' "$err" >&2
  [[ -n $ok && $'\n'$err != *$'\n'tar:* ]]
}

# The list names every file, so tar never walks into a folder and meets a socket. Reading a file
# can change its access time, so neither that nor the change time, which can't be set, is kept, and
# a header's name leaves out tar's process ID: measure and save then write the same bytes.
pack() {
  find . ! -type s -print0 |
    tar -cf - --xattrs --acls --sparse --numeric-owner \
      --pax-option=delete=atime,delete=ctime,exthdr.name=%d/PaxHeaders/%f \
      --null --no-recursion -T -
}

case $cmd in
measure) checked pack | wc -c | tr -d ' ' ;;
save) checked pack ;;
restore)
  find . -mindepth 1 -delete
  # A file dated ahead of this VM's clock is copied all the same.
  checked tar -xf - --xattrs '--xattrs-include=*' --acls --numeric-owner --warning=no-timestamp
  # On its disk before the old one goes.
  sync
  ;;
*) fail "no command $cmd" ;;
esac

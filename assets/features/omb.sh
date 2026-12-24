#!/bin/bash
# oh-my-bash: themed prompt, completions, aliases
set -euxo pipefail
# Pinned commit (scripts/bump.sh updates it); git checks the content against it. devvm reads both
# lines, and makes the bundle below of that commit from that repository on the host.
omb_repo=https://github.com/ohmybash/oh-my-bash
omb_commit=94c2977eda06f230aafa9628fcd869123f01896b

# Its own installer, from the pinned commit and cloning from it (OSH_REPOSITORY), so nothing comes
# from master. It replaces ~/.bashrc, backed up first, which is put back below.
# It's cloned from a git bundle of the pinned commit and its history: the one devvm made on the
# host and shares with the build (devvm-fetch's text says where), or else one made here from
# GitHub's repository, so the clone is the same either way. git works each object's id out again
# from its bytes. devvm never takes a bundle back from a build.
tmp=$(mktemp -d)
given=/mnt/devvm-downloads/$omb_commit.bundle back=/var/cache/devvm/downloads
# clone BUNDLE: $tmp/omb, at the pinned commit; it fails when BUNDLE doesn't hold it whole.
clone() {
  rm -rf "$tmp/omb"
  git clone -q -b pinned "$1" "$tmp/omb" && [[ $(git -C "$tmp/omb" rev-parse HEAD) == "$omb_commit" ]]
}
if [[ -f $given ]] && clone "$given"; then
  echo "omb.sh: oh-my-bash is from devvm's cache" >&2
  # So the image's record names it, which devvm gc keeps.
  if [[ -d $back/out ]] && ! echo "$omb_commit.bundle" >> "$back/used"; then
    echo "omb.sh: can't note oh-my-bash for devvm's cache" >&2
  fi
else
  # A clone that fails, or stays slower than 1 KB/s for 30 s, is tried again, five tries in all.
  for try in 1 2 3 4 5; do
    GIT_HTTP_LOW_SPEED_LIMIT=1024 GIT_HTTP_LOW_SPEED_TIME=30 \
      git clone -q --bare "$omb_repo" "$tmp/net" && break
    rm -rf "$tmp/net"
    (( try < 5 )) || { echo "omb.sh: cloning oh-my-bash failed $try times" >&2; exit 1; }
    sleep $(( try * 2 ))
  done
  git -C "$tmp/net" branch -f pinned "$omb_commit"
  git -C "$tmp/net" bundle create -q "$tmp/bundle" pinned
  clone "$tmp/bundle"
fi
OSH_REPOSITORY="$tmp/omb" bash "$tmp/omb/tools/install.sh" --unattended
rm -rf "$tmp"
git -C ~/.oh-my-bash rev-parse HEAD | grep -x "$omb_commit"
git -C ~/.oh-my-bash remote set-url origin "$omb_repo"
# Its .bashrc becomes ~/.bashrc.omb, which base's ~/.bashrc reads in place of the system's settings
# while omb is on in the VM, and base's ~/.bashrc, which the installer backed up, comes back.
mv ~/.bashrc ~/.bashrc.omb
backups=(~/.bashrc.omb-backup-*)
[[ ${#backups[@]} == 1 && -f ${backups[0]} ]] || { echo "omb.sh: no one backup of ~/.bashrc" >&2; exit 1; }
mv "${backups[0]}" ~/.bashrc
grep -q '^# devvm: settings' ~/.bashrc
# No background update checks; the image is rebuilt to update.
sed -i 's/^# *DISABLE_AUTO_UPDATE="true"/DISABLE_AUTO_UPDATE="true"/' ~/.bashrc.omb
grep -q '^DISABLE_AUTO_UPDATE="true"' ~/.bashrc.omb

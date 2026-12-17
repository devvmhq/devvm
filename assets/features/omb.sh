#!/bin/bash
# oh-my-bash: themed prompt, completions, aliases
set -euxo pipefail
# Pinned commit (scripts/bump.sh updates it); git checks the content against it.
omb_commit=94c2977eda06f230aafa9628fcd869123f01896b

# Its own installer, from the pinned commit and cloning from it (OSH_REPOSITORY), so nothing comes
# from master. It replaces ~/.bashrc, backed up first, which is put back below.
# A clone that fails, or stays slower than 1 KB/s for 30 s, is tried again, five tries in all.
tmp=$(mktemp -d)
for try in 1 2 3 4 5; do
  GIT_HTTP_LOW_SPEED_LIMIT=1024 GIT_HTTP_LOW_SPEED_TIME=30 \
    git clone -q https://github.com/ohmybash/oh-my-bash "$tmp/omb" && break
  rm -rf "$tmp/omb"
  (( try < 5 )) || { echo "omb.sh: cloning oh-my-bash failed $try times" >&2; exit 1; }
  sleep $(( try * 2 ))
done
git -C "$tmp/omb" checkout -q -B pinned "$omb_commit"
OSH_REPOSITORY="$tmp/omb" bash "$tmp/omb/tools/install.sh" --unattended
rm -rf "$tmp"
git -C ~/.oh-my-bash rev-parse HEAD | grep -x "$omb_commit"
git -C ~/.oh-my-bash remote set-url origin https://github.com/ohmybash/oh-my-bash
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

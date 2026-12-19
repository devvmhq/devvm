#!/bin/bash
# install.sh SRC ROOT: the slim base's guest files from SRC (this folder, as a build gets it) at
# their paths in the root being built at ROOT, each with its mode, the shim's mount points and
# devvm's folders made, and devvm's units enabled as systemctl enable would, with links in
# /etc/systemd/system. The initrd's files (initrd-init, mkinitrd.sh) and this script stay out.
set -euo pipefail
[[ $# == 2 ]] || { echo "usage: install.sh SRC ROOT" >&2; exit 2; }
src=$1 root=$2

# Each file: its name here, its path in the root, its mode.
files=(
  "overlay-init /usr/lib/devvm/overlay-init 755"
  "devvm-init /usr/lib/devvm/devvm-init 755"
  "devvm-kmod /usr/lib/devvm/devvm-kmod 755"
  "devvm-nix-layers /usr/lib/devvm/devvm-nix-layers 755"
  "devvm-ro.shutdown /usr/lib/systemd/system-shutdown/devvm-ro.shutdown 755"
  "devvm-init.service /usr/lib/systemd/system/devvm-init.service 644"
  "devvm-lima-boot.service /usr/lib/systemd/system/devvm-lima-boot.service 644"
  "devvm-kmod.service /usr/lib/systemd/system/devvm-kmod.service 644"
  "devvm-nix-layers.service /usr/lib/systemd/system/devvm-nix-layers.service 644"
  "sshd-keys.conf /etc/ssh/sshd_config.d/00-devvm-keys.conf 644"
  "eth0.network /etc/systemd/network/10-eth0.network 644"
  "vsock.conf /etc/modprobe.d/devvm-vsock.conf 644"
  "kernel.pref /etc/apt/preferences.d/devvm-kernel 644"
  "journald.conf /etc/systemd/journald.conf.d/devvm.conf 644"
)
# Each unit and the folder of the unit that wants or requires it.
units=(
  "devvm-init.service sysinit.target.wants"
  "devvm-lima-boot.service multi-user.target.wants"
  "devvm-kmod.service multi-user.target.wants"
  "devvm-nix-layers.service sockets.target.wants"
  "devvm-nix-layers.service nix-daemon.socket.requires"
  "devvm-nix-layers.service nix-daemon.service.requires"
)

for f in "${files[@]}"; do
  read -r name to mode <<< "$f"
  mkdir -p "$root${to%/*}"
  cp "$src/$name" "$root$to"
  chmod "$mode" "$root$to"
done
# The mount points are on the read-only root, so nothing writes to it: the shim's, layer1 to layer16
# for a stack's layers and carry, carry-older and carry-image for a carry's disks among them, and
# those of the unit that packs a layer.
folders=(/var/lib/devvm /var/lib/devvm/carried /etc/ssh/devvm)
for d in disk root mods layer{1..16} carry carry-older carry-image pack-disk pack-work pack-lowers pack-image; do
  folders+=("/usr/lib/devvm/mnt/$d")
done
for d in "${folders[@]}"; do
  mkdir -p "$root$d"
  chmod 755 "$root$d"
done
for u in "${units[@]}"; do
  read -r unit folder <<< "$u"
  mkdir -p "$root/etc/systemd/system/$folder"
  ln -sfn "/usr/lib/systemd/system/$unit" "$root/etc/systemd/system/$folder/$unit"
done

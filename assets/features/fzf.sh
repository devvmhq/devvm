#!/bin/bash
# fzf: fuzzy Ctrl-R history and Ctrl-T file search
set -euxo pipefail
: "${devvm_libc:?}"   # devvm's prelude (prelude.sh) comes before this script
if [[ $devvm_libc == musl ]]; then sudo apk add --no-cache fzf
else sudo DEBIAN_FRONTEND=noninteractive apt-get install -y fzf; fi
# fzf 0.48+ prints its own bash setup; older ones (Debian 12 has 0.38) ship it as files.
# Its shell setup, which each launch puts in ~/.bashrc.d while fzf is on in the VM (guest/sync.sh).
d=/usr/share/devvm/features/fzf
sudo mkdir -p "$d"
if fzf --bash >/dev/null 2>&1; then
  echo 'eval "$(fzf --bash)"' | sudo tee "$d/fzf.sh" >/dev/null
else
  f=/usr/share/doc/fzf/examples/key-bindings.bash
  [[ -f $f ]] || { echo "fzf: no 'fzf --bash' and no $f" >&2; exit 1; }
  printf '. %s\n' "$f" /usr/share/bash-completion/completions/fzf | sudo tee "$d/fzf.sh" >/dev/null
fi

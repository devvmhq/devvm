#!/bin/sh
# The CAs a VM or a build VM trusts besides its system's, run as root:
#   ca.sh DIR   trust DIR's devvm-*.crt files (one certificate each) and no other of devvm's
#   ca.sh       trust none of devvm's: what an image keeps
# guest/sync.sh runs it at each launch (devvm's proxy's CAs, devvm-proxy.crt and its next, and the
# user's, devvm-extra-N.crt); a build VM before anything in it downloads, then without DIR
# once its scripts are done; oci/build.sh in the chroot of an image it converts, around bootify.sh.
# They go in /usr/local/share/ca-certificates, and with update-ca-certificates into the system's
# bundle and hashed links, which are made again from scratch. Without it (a container image before
# its ca-certificates package) they're added to the bundle file itself, and the bundle as it was
# is kept in $keep and put back once they go. /etc/ssl/devvm.pem holds them all, for tools that
# take one file of extra CAs (Node's NODE_EXTRA_CA_CERTS): empty with DIR and none in it, gone
# without DIR. DEVVM_CA_ROOT, for the unit tests alone, is a folder that stands for /.
set -eu
src=${1:-}
r=${DEVVM_CA_ROOT:-}
# update-ca-certificates is in sbin, which a user's PATH may leave out.
[ -n "$r" ] || PATH=$PATH:/usr/local/sbin:/usr/sbin:/sbin
dir=$r/usr/local/share/ca-certificates
bundle=$r/etc/ssl/certs/ca-certificates.crt
one=$r/etc/ssl/devvm.pem
keep=$r/var/lib/devvm-ca

hooks=$r/etc/ca-certificates/update.d
# There from before a change until the system's bundle has it, with the names whose CA it takes out
# or replaces: a run that stops between, as on a full disk, leaves the next one to finish, so no CA
# that's gone stays trusted. When only a hook failed, the names wait in $untold for the next run to
# tell it. An image keeps that file when a hook failed in its build, for its VMs' first launch.
mark=$dir/devvm.changing
untold=$dir/devvm.untold

# wanted NAME: whether DIR has the CA NAME.
wanted() { [ -n "$src" ] && [ -f "$src/$1" ]; }

changed=false went=""
# gone NAME: adds a name whose CA is taken out or replaced to $went, once.
gone() { case "$went " in *" $1 "*) ;; *) went="$went $1" ;; esac; }
[ ! -e "$mark" ] || changed=true
for f in "$mark" "$untold"; do
  [ -e "$f" ] || continue
  while read -r n; do gone "$n"; done < "$f"
done
# The user's CAs are named in order, so taking one out gives its name to the next.
for f in "$dir"/devvm-*.crt; do
  n=${f##*/}
  if [ ! -e "$f" ] || { wanted "$n" && cmp -s "$src/$n" "$f"; }; then continue; fi
  changed=true
  gone "$n"
done
if [ -n "$src" ]; then
  for f in "$src"/devvm-*.crt; do
    [ ! -e "$f" ] || cmp -s "$f" "$dir/${f##*/}" || changed=true
  done
fi
if $changed; then
  mkdir -p "$dir"
  for n in $went; do echo "$n"; done > "$mark.new"
  # On the disk before a CA's file goes, or a power cut could leave the mark without its names.
  sync
  mv -f "$mark.new" "$mark"
  for f in "$dir"/devvm-*.crt; do
    [ ! -e "$f" ] || wanted "${f##*/}" || rm -f "$f"
  done
  if [ -n "$src" ]; then
    for f in "$src"/devvm-*.crt; do
      [ ! -e "$f" ] || cmp -s "$f" "$dir/${f##*/}" || install -m 644 "$f" "$dir/${f##*/}"
    done
  fi
fi
any=false told=true
for f in "$dir"/devvm-*.crt; do [ ! -e "$f" ] || any=true; done

if command -v update-ca-certificates >/dev/null 2>&1; then
  # Made again from scratch whenever devvm's changed, so none that went stays in the bundle.
  # Its warnings (openssl rehash skipping the bundle file) are noise; a failure still stops this.
  if $changed || [ -d "$keep" ]; then
    update-ca-certificates --fresh >/dev/null 2>&1 || update-ca-certificates >/dev/null 2>&1
  fi
  # update-ca-certificates tells its hooks (Java's cacerts, Mono's store) only of the CAs it links,
  # never of a file gone from $dir, and hides a hook that failed. So each hook gets the names that
  # went as Debian's would, a line each on stdin: "-/etc/ssl/certs/NAME.pem", or with a + for a name
  # that another CA has now. Hooks that rebuild from the bundle read no input. run-parts' names
  # only: no dots.
  if [ -n "$went" ]; then
    for h in "$hooks"/*; do
      case ${h##*/} in *[!A-Za-z0-9_-]*) continue ;; esac
      [ -f "$h" ] && [ -x "$h" ] || continue
      for n in $went; do
        if wanted "$n"; then echo "+/etc/ssl/certs/${n%.crt}.pem"; else echo "-/etc/ssl/certs/${n%.crt}.pem"; fi
      done | "$h" >/dev/null 2>&1 || {
        told=false
        echo "devvm: $h failed removing devvm's CAs, so it's run again the next time they're set up" >&2
      }
    done
  fi
  rm -rf "$keep"   # a bundle kept from before the package came is the package's now
elif $any; then
  # The bundle as it was, kept once: a copy, or a mark that there was none.
  if [ ! -d "$keep" ]; then
    mkdir -p "$keep"
    if [ -f "$bundle" ]; then cp -p "$bundle" "$keep/bundle"; else : > "$keep/none"; fi
  fi
  mkdir -p "${bundle%/*}"
  if [ -f "$keep/bundle" ]; then cat "$keep/bundle" "$dir"/devvm-*.crt > "$bundle.devvm"; else cat "$dir"/devvm-*.crt > "$bundle.devvm"; fi
  chmod 644 "$bundle.devvm"
  mv -f "$bundle.devvm" "$bundle"
elif [ -d "$keep" ]; then
  if [ -f "$keep/bundle" ]; then cp -p "$keep/bundle" "$bundle"; else rm -f "$bundle"; fi
  rm -rf "$keep"
fi
# The bundle and the hooks' stores are on the disk before the names go, or a power cut could leave
# them empty for good. A rename needs no room there.
if $changed || [ -n "$went" ]; then sync; fi
if $told; then rm -f "$untold" "$mark"; elif [ -e "$mark" ]; then mv -f "$mark" "$untold"; fi

if [ -z "$src" ]; then
  rm -f "$one"
else
  mkdir -p "${one%/*}"
  if $any; then cat "$dir"/devvm-*.crt > "$one.new"; else : > "$one.new"; fi
  chmod 644 "$one.new"
  if cmp -s "$one.new" "$one"; then rm -f "$one.new"; else mv -f "$one.new" "$one"; fi
fi

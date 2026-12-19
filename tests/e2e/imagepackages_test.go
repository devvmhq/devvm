//go:build e2e

package e2e

import "fmt"

// packagesNow is a shell function, now ROOT, that lists the packages of
// the system at ROOT ("" for the VM's own) as the image's own list has
// them (assets/layers/apt.sh).
const packagesNow = `set -eo pipefail
now() {
  if command -v apk >/dev/null; then apk info -v
  else dpkg-query --admindir="$1/var/lib/dpkg" -W -f '${Package} ${Architecture} ${Version} ${db:Status-Status}\n'; fi | LC_ALL=C sort
}
own=/usr/share/devvm/image-packages
`

// ownPackages checks that vm, in which nothing was installed since it was
// made, has its image's own package list, with a package whose line
// starts with has, which one of its layers installs, and on Alpine the
// world beside it; and that its image keeps no package lists of apt's,
// which a container image's apt compresses (_Packages.lz4).
func ownPackages(s *S, vm, has string) error {
	r, err := s.InVM(vm, packagesNow+`now "" | diff "$own" - || { echo "the image's list isn't its packages"; exit 1; }
grep -q '^`+has+`' "$own" || { echo "no `+has+` in the list"; exit 1; }
[[ $(stat -c '%U %a' "$own") == 'root 644' ]] || { stat "$own"; exit 1; }
if command -v apk >/dev/null; then cmp /etc/apk/world /usr/share/devvm/image-world; fi
! compgen -G '/var/lib/apt/lists/*_Packages*' || { echo "the image has package lists"; exit 1; }`)
	if err != nil {
		return fmt.Errorf("%w: %s", err, r.Out)
	}
	return nil
}

// slimRootPackages checks the list in the read-only root of vm, a slim
// VM: the root's own packages, with none of the layer's, whose line
// starts with not.
func slimRootPackages(s *S, vm, not string) error {
	r, err := s.InVM(vm, packagesNow+`d=$(mktemp -d)
sudo mount -t erofs -o ro "$(sudo blkid -L devvm-root)" "$d"
trap 'sudo umount "$d"; rmdir "$d"' EXIT
[[ -s $d$own ]] || { echo "the root has no list"; exit 1; }
now "$d" | diff "$d$own" - || { echo "the root's list isn't its packages"; exit 1; }
! grep '^`+not+`' "$d$own" || { echo "the root's list has the layer's package"; exit 1; }`)
	if err != nil {
		return fmt.Errorf("%w: %s", err, r.Out)
	}
	return nil
}

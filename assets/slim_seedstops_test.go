package assets

import (
	"os"
	"path/filepath"
	"testing"
)

// Wherever a new VM's first boot stops as it puts its layers' Docker data
// in place, and however many boots after it stop too, the boot that ends
// it leaves the same Docker and containerd data as one that never stopped,
// and none of its copies.
func TestShimSeedStops(t *testing.T) {
	t.Parallel()
	stopCase(t).whole(t)
	seed := fakeLayer{key: "dddddddddddd", at: 0, size: 2, files: map[string]string{
		"meta/seed/docker/image/db": "new", "meta/seed/docker/.hidden": "x", "meta/seed/containerd/c/f": "ctr",
	}}
	layers := []fakeLayer{{key: "eeeeeeeeeeee", at: 2, size: 1}, seed}
	bash := slimBash(t)
	data := func(d disk) string { return d.under("docker").String() + "\n" + d.under("containerd").String() }
	whole, out, booted, _ := newMachine(t, rootKey, layers, false).boot(t, bash, disk{})
	if !booted || data(whole) != data(disk{"docker/image/db": "new", "docker/.hidden": "x", "containerd/c/f": "ctr"}) {
		t.Fatalf("a boot that never stopped booted %v, with the disk\n%s\n%s", booted, whole, out)
	}
	machine := newMachine(t, rootKey, layers, true)
	// The seed's steps are a first boot's, after the last of a move's.
	must(t, os.WriteFile(filepath.Join(machine.dir, "snaps.all"), nil, 0o600))
	seen := map[string]bool{disk{}.String(): true}
	for todo := []disk{{}}; len(todo) > 0; todo = todo[1:] {
		after, out, booted, stops := machine.boot(t, bash, todo[0])
		if !booted || data(after) != data(whole) {
			t.Fatalf("from the disk\n%s\nbooted %v, with the data\n%s\nwant\n%s\n%s", todo[0], booted, data(after), data(whole), out)
		}
		for _, left := range []string{"docker.seed.tmp", "containerd.seed.tmp", "seed.copied"} {
			if _, err := os.Lstat(filepath.Join(machine.root, stackDisk, left)); err == nil {
				t.Fatalf("from the disk\n%s\nit left %s", todo[0], left)
			}
		}
		for _, s := range stops {
			if k := s.String(); !seen[k] {
				seen[k] = true
				todo = append(todo, s)
			}
		}
	}
	if len(seen) < 4 {
		t.Errorf("only %d disks, want a stop before each step", len(seen))
	}
	t.Logf("%d disks", len(seen))
}

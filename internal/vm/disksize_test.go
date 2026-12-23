package vm

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/project"
	"github.com/devvmhq/devvm/internal/state"
)

// A new VM's disk: the default, 20 GiB, unless set; a default below the
// image's disk is raised to it, saying so, where a --disk below it, or a
// default below the smallest any VM has, is refused before the VM is
// made. The image's disk is its layout's before it's built, then the
// backend's (ImageDisk), such as a layer's.
func TestNewVMDisk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		o      Options
		config string             // config.toml
		layer  string             // the mine layer's script, used when set
		disks  map[string]float64 // ImageDisk's answers, for every image key
		want   string             // the disk the VM gets, "" when refused
		said   []string           // what's said about its disk
		err    string
	}{
		{name: "the default", want: "20"},
		{name: "a default of the image's", config: "[size]\ndisk = 20\n", want: "20"},
		{name: "--disk", o: Options{Size: Size{Disk: "64"}}, want: "64"},
		{name: "--disk below any VM's", o: Options{Size: Size{Disk: "3"}}, err: `disk_too_small flag=--disk min=4 value="3"`},
		{name: "a default below any VM's", config: "[size]\ndisk = 2\n", err: `disk_too_small flag=size.disk min=4 value="2"`},
		{name: "a layer whose image's disk is the default", layer: "#!/bin/bash\n", disks: map[string]float64{"*": 20}, want: "20"},
		{
			name: "a layer's larger disk raises the default", layer: "#!/bin/bash\n", disks: map[string]float64{"*": 100}, want: "100",
			said: []string{"disk_raised disk=100 image=mine vm=$VM want=20"},
		},
		{
			name: "an older image's disk raises the default", disks: map[string]float64{"*": 100}, want: "100",
			said: []string{"disk_raised disk=100 image=base vm=$VM want=20"},
		},
		{name: "an older image's disk refuses --disk", disks: map[string]float64{"*": 100}, o: Options{Size: Size{Disk: "50"}}, err: "disk_below_image min=100 want=50"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, _ := upEnv(t, allNative())
			var said msg.Recorder
			fake(e).OnInfo = said.Add
			if tc.config != "" {
				writeFile(t, e.Dirs.ConfigFile(), tc.config)
			}
			if tc.layer != "" {
				if err := os.MkdirAll(e.Dirs.Layers(), 0o700); err != nil {
					t.Fatal(err)
				}
				writeFile(t, filepath.Join(e.Dirs.Layers(), "mine.sh"), tc.layer)
				tc.o.Layers = &[]string{"mine"}
			}
			if tc.disks != nil {
				f.ImageDisks = map[string]float64{}
				f.BuildErr = func(s backend.ImageSpec) error {
					f.ImageDisks[s.Key] = tc.disks["*"]
					return nil
				}
			}
			tc.o.Network = "open"
			err := (Launch{e}).Up(t.Context(), tc.o)
			if tc.err != "" {
				if msg.NamesOf(err) != tc.err || slices.Contains(f.Methods(), "CreateVM") {
					t.Fatalf("Up = %s, calls %q; want %s and no VM", msg.NamesOf(err), f.Methods(), tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			vm := vmName(t, e)
			st, err := state.ReadVM(e.Dirs, vm)
			if err != nil {
				t.Fatal(err)
			}
			if got := get(st, KeyDisk); got != tc.want {
				t.Errorf("state's disk %q, want %q", got, tc.want)
			}
			if got := call(f, "CreateVM").Args[1].(backend.VMSpec).Size.DiskGiB; gibValue(got) != tc.want {
				t.Errorf("made with %g GiB, want %s", got, tc.want)
			}
			var disks, want []string
			for _, s := range said.Names() {
				if strings.HasPrefix(s, "disk_raised ") {
					disks = append(disks, s)
				}
			}
			for _, s := range tc.said {
				want = append(want, strings.ReplaceAll(s, "$VM", vm.String()))
			}
			if !slices.Equal(disks, want) {
				t.Errorf("said %q, want %q", disks, want)
			}
		})
	}
}

// A VM made again keeps its disk: where it kept its image's, as a VM
// made before devvm stored new VMs' default did, the disk it has, not
// the smaller default; and it grows, saying so and storing it, to a new
// image's larger disk, as growing is always safe.
func TestRemakeKeepsDisk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		stored string  // the VM's state's disk
		image  float64 // the new image's disk; 0 for none known
		want   float64 // the disk it's made again with
		raised bool
	}{
		{name: "the image disk it had", want: 100},
		{name: "asked for", stored: "64", want: 64},
		{name: "a larger new image", stored: "64", image: 80, want: 80, raised: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, st, _ := remakeEnv(t)
			vm := st.Name()
			if err := set(t, st, keyDisk, tc.stored); err != nil {
				t.Fatal(err)
			}
			in := f.Instances[vm]
			in.Size.DiskGiB = 100
			if tc.stored != "" {
				in.Size.DiskGiB, _ = backendGiB(tc.stored)
			}
			f.Instances[vm] = in
			if tc.image > 0 {
				f.ImageDisks = map[string]float64{}
				f.BuildErr = func(s backend.ImageSpec) error {
					f.ImageDisks[s.Key] = tc.image
					return nil
				}
			}
			var said msg.Recorder
			fake(e).OnInfo = said.Add
			if err := (Lifecycle{e}).AddLayers(t.Context(), "devvm layer add docker", []string{"docker"}, RemakeOptions{Force: true}); err != nil {
				t.Fatal(msg.NamesOf(err))
			}
			if got := call(f, "CreateVM").Args[1].(backend.VMSpec).Size.DiskGiB; got != tc.want {
				t.Errorf("made again with %g GiB, want %g", got, tc.want)
			}
			raised := slices.ContainsFunc(said.Names(), func(s string) bool { return strings.HasPrefix(s, "disk_grown ") })
			after, err := state.ReadVM(e.Dirs, vm)
			if err != nil {
				t.Fatal(err)
			}
			if raised != tc.raised || tc.raised && get(after, keyDisk) != gibValue(tc.want) {
				t.Errorf("raised %v, stored %q; want %v", raised, get(after, keyDisk), tc.raised)
			}
		})
	}
}

// A disk given (--disk or typed) below its built image's is refused; one
// as large, one left to the image's and one of an image that's gone
// aren't.
func TestRefuseGivenDisk(t *testing.T) {
	_, f, _ := upEnv(t, allNative())
	const key = "0123456789ab"
	f.ImageKeys, f.ImageDisks = []string{key}, map[string]float64{key: 7}
	for _, tc := range []struct {
		key  string
		want float64
		err  string
	}{{key, 6, "disk_below_image min=7 want=6"}, {key, 7, ""}, {key, 0, ""}, {"ffffffffffff", 6, ""}} {
		if err := refuseGivenDisk(t.Context(), f, tc.key, tc.want); msg.NamesOf(err) != tc.err {
			t.Errorf("%s, %g GiB: %q, want %q", tc.key, tc.want, msg.NamesOf(err), tc.err)
		}
	}
}

// Fitted to its image's larger disk, a new VM's default is raised and a VM
// made again grown, each said and stored; a disk as large, or one left to
// the image's, is left.
func TestFitImageDisk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		want  float64
		again bool
		err   string
		said  string
		after float64
	}{
		{name: "a default", want: 20, said: "disk_raised disk=100 image=base vm=$VM want=20", after: 100},
		{name: "made again", want: 64, again: true, said: "disk_grown disk=100 had=64 image=base vm=$VM", after: 100},
		{name: "as large", want: 120, after: 120},
		{name: "the image's", after: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, _ := upEnv(t, allNative())
			st := existingVM(t, e, Options{Network: "open"})
			key := f.ImageKeys[0]
			f.ImageDisks = map[string]float64{key: 100}
			var said msg.Recorder
			fake(e).OnInfo = said.Add
			spec := backend.VMSpec{Want: backend.Want{Size: backend.Size{DiskGiB: tc.want}}}
			err := fitImageDisk(t.Context(), e.Reporter, f, st, "base", key, &spec, tc.again)
			if msg.NamesOf(err) != tc.err || spec.Size.DiskGiB != tc.after {
				t.Errorf("%s, %g GiB; want %q, %g", msg.NamesOf(err), spec.Size.DiskGiB, tc.err, tc.after)
			}
			want := strings.ReplaceAll(tc.said, "$VM", st.Name().String())
			if got := strings.Join(said.Names(), ","); got != want {
				t.Errorf("said %q, want %q", got, want)
			}
		})
	}
}

// A VM that kept its image's disk records the disk it has before it's
// made again, so a remake that resumes without its old machine keeps it;
// a disk it asked for stays as asked.
func TestKeepDisk(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	st := existingVM(t, e, Options{Network: "open"})
	for _, tc := range []struct{ stored, want string }{{"", "100"}, {"64", "64"}} {
		if err := set(t, st, keyDisk, tc.stored); err != nil {
			t.Fatal(err)
		}
		in := f.Instances[st.Name()]
		in.Size.DiskGiB = 100
		if err := keepDisk(t.Context(), &target{st: st, in: in}); err != nil {
			t.Fatal(err)
		}
		if got := get(st, keyDisk); got != tc.want {
			t.Errorf("stored %q: %q, want %q", tc.stored, got, tc.want)
		}
	}
}

// A remake that resumes with no old machine to read (it was set aside or
// is gone) and no disk stored, as a VM an older devvm made, is made again
// at the disk that devvm gave it, 100 GiB, never new VMs' default.
func TestRemakeSpecWithoutMachine(t *testing.T) {
	e, f, _ := upEnv(t, allNative())
	st := existingVM(t, e, Options{Network: "open"})
	if err := set(t, st, keyDisk, ""); err != nil {
		t.Fatal(err)
	}
	tg := &target{e: e, st: st, b: f, f: project.Folder{Name: st.Name(), Dir: e.Dir}}
	spec, err := (remaking{e}).spec(tg, remakeInVM{})
	if err != nil || spec.Size.DiskGiB != 100 {
		t.Errorf("spec's disk %g, %v; want 100", spec.Size.DiskGiB, err)
	}
}

// On a slim layer, a disk as small as base's own template is taken before
// anything builds, and a --disk below it is refused; a default is left as
// it is, with nothing said. What the layer's Docker data needs is known
// once it's built (fitImageDisk).
func TestLayerDiskBeforeBuild(t *testing.T) {
	for _, tc := range []struct {
		name, disk, err string
	}{
		{name: "given", disk: "4"},
		{name: "given below base's", disk: "3", err: "disk_below_image min=4 want=3"},
		{name: "a default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, _ := upEnv(t, allNative())
			e.Layout = state.SlimLayout
			var said msg.Recorder
			fake(e).OnInfo = said.Add
			if err := os.MkdirAll(e.Dirs.Layers(), 0o700); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(e.Dirs.Layers(), "mine.sh"), "#!/bin/bash\n")
			n := newVM{size: Size{Disk: cmp.Or(tc.disk, "20")}, diskGiven: tc.disk != "", builder: e.Builder(f, "")}
			_, err := fitDisk(e.Reporter, "devvm-x-0123456789abcd", Parts{Layers: []string{"mine"}}, &n, false)
			if msg.NamesOf(err) != tc.err || slices.Contains(f.Methods(), "BuildImage") {
				t.Fatalf("fitDisk = %s; want %q, and no build", msg.NamesOf(err), tc.err)
			}
			if tc.err == "" && (n.size.Disk != cmp.Or(tc.disk, "20") || len(said.Names()) != 0) {
				t.Errorf("disk %q, said %q", n.size.Disk, said.Names())
			}
		})
	}
}

// A remake that grew the VM's disk to its new image's, then failed and
// was undone, leaves the disk the VM asks for as it was: also one a
// killed devvm left grown, which the next devvm makes again and undoes,
// and a VM that kept its image's disk then asks for the disk it has.
func TestUndoneRemakeKeepsDisk(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, stored string
		machine      float64
		killed       bool
		want         string
	}{
		{name: "failed", stored: "64", machine: 64, want: "64"},
		{name: "killed then failed", stored: "64", machine: 64, killed: true, want: "64"},
		{name: "its image's", machine: 120, want: "120"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, f, st, _ := remakeEnv(t)
			vm := st.Name()
			if err := set(t, st, keyDisk, tc.stored); err != nil {
				t.Fatal(err)
			}
			in := f.Instances[vm]
			in.Size.DiskGiB = tc.machine
			f.Instances[vm] = in
			f.ImageDisks = map[string]float64{}
			f.BuildErr = func(s backend.ImageSpec) error {
				f.ImageDisks[s.Key] = 80
				return nil
			}
			var undo []func(context.Context)
			fake(e).OnCleanup = func(c func(context.Context)) func() {
				i := len(undo)
				undo = append(undo, c)
				return func() { undo[i] = nil }
			}
			f.Errs = map[string]error{"CreateVM": errors.New("no room")}
			remake := func() {
				t.Helper()
				if err := (Lifecycle{e}).AddLayers(t.Context(), "devvm layer add docker", []string{"docker"}, RemakeOptions{Force: true}); err == nil {
					t.Fatal("the remake didn't fail")
				}
			}
			remake()
			if tc.killed {
				// The devvm that failed is gone before its cleanups ran, with
				// the disk grown. Its remake lock, whose release is the first
				// cleanup (remaking.hold), went with it.
				undo[0](t.Context())
				if got := get(readState(t, e.Dirs, vm), keyDisk); got != "80" {
					t.Fatalf("the disk of a remake under way: %q, want 80", got)
				}
				undo = nil
				remake()
			}
			for _, c := range slices.Backward(undo) {
				if c != nil {
					c(t.Context())
				}
			}
			after := readState(t, e.Dirs, vm)
			if got := get(after, keyDisk); got != tc.want || remakePending(after) {
				t.Errorf("the disk it asks for: %q, want %s; pending %v", got, tc.want, remakePending(after))
			}
			if got := f.Instances[vm].Size.DiskGiB; got != tc.machine {
				t.Errorf("its machine's disk: %g, want %g", got, tc.machine)
			}
		})
	}
}

// backendGiB is a stored size's GiB.
func backendGiB(v string) (float64, error) {
	b, err := Size{Disk: v}.Backend()
	return b.DiskGiB, err
}

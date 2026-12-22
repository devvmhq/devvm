package vm

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// A slim VM's start checks base's root against the one it was made on: the
// same bytes start, other bytes are refused, naming the VM, and a base
// whose record is missing or damaged isn't checked, so the start's checks
// of base's files go on and name what's wrong.
func TestOnItsRoot(t *testing.T) {
	const key = "0123456789ab"
	made, other := strings.Repeat("a", 64), strings.Repeat("b", 64)
	vm := vmname.VM("devvm-app-0123456789abcd")
	cases := []struct {
		name   string
		record func(t *testing.T, d paths.Dirs)
		want   string
	}{
		{"the same bytes", func(t *testing.T, d paths.Dirs) { writeBase(t, d, key, made) }, ""},
		{"other bytes", func(t *testing.T, d paths.Dirs) { writeBase(t, d, key, other) }, "slim_vm_root_changed vm=" + string(vm)},
		{"a record keeping none", func(t *testing.T, d paths.Dirs) { writeBase(t, d, key, "") }, ""},
		{"no record", func(*testing.T, paths.Dirs) {}, ""},
		{"a damaged record", func(t *testing.T, d paths.Dirs) {
			if err := os.MkdirAll(d.Image(key), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(d.ImageRecord(key), []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			d := paths.Dirs{Data: filepath.Join(dir, "data"), Config: filepath.Join(dir, "config")}
			c.record(t, d)
			st := &state.VM{Layout: state.SlimLayout, Chain: "base=" + key}
			if err := state.SetSection(st, rootSection, rootInVM{SHA256: made}); err != nil {
				t.Fatal(err)
			}
			if got := msg.NamesOf(onItsRoot(d, vm, st)); got != c.want {
				t.Errorf("onItsRoot: %q, want %q", got, c.want)
			}
		})
	}
}

// A slim VM records its image's layers as it's made, and its start checks
// the image's record against them: the same start, and others, as a file
// deleted by hand and built again holds, are refused, naming the image's
// file. A VM on base alone or on a layer of devvm 0.2.1's records none, and
// one whose record can't be read is the backend's to refuse.
func TestOnItsLayers(t *testing.T) {
	const base, key = "0123456789ab", "cccccccccccc"
	root, one, two := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	vm := vmname.VM("devvm-app-0123456789abcd")
	d := paths.Dirs{Data: t.TempDir()}
	writeBase(t, d, base, root)
	layer := func(sum string) {
		t.Helper()
		var stack *state.LayerStack
		if sum != "" {
			stack = &state.LayerStack{Form: state.StackImage, Layers: []state.StackLayer{{Key: key, Size: 4096, SHA256: sum}}}
		}
		rec := state.Image{Name: "docker", Chain: "base=" + base + " docker=" + key, Layout: state.SlimLayout, RootSHA256: root, Stack: stack}
		if err := state.WriteImage(d, key, rec); err != nil {
			t.Fatal(err)
		}
	}
	made := func(chain string) *state.VM {
		t.Helper()
		st := &state.VM{Layout: state.SlimLayout, Image: "docker", Chain: chain}
		if err := setRoot(d, st, chain); err != nil {
			t.Fatal(err)
		}
		return st
	}
	layer(one)
	chain := "base=" + base + " docker=" + key
	st, onBase := made(chain), made("base="+base)
	if r, err := state.Section[rootInVM](st, rootSection); err != nil || !slices.Equal(r.Layers, []string{one}) || r.SHA256 != root {
		t.Errorf("recorded %+v, %v", r, err)
	}
	if r, err := state.Section[rootInVM](onBase, rootSection); err != nil || len(r.Layers) != 0 {
		t.Errorf("a VM on base recorded %+v, %v", r, err)
	}
	if err := onItsRoot(d, vm, st); err != nil {
		t.Errorf("the same layers: %v", msg.NamesOf(err))
	}
	layer(two)
	want := "slim_vm_layers_rebuilt image=docker vm=" + vm.String()
	if got := msg.NamesOf(onItsRoot(d, vm, st)); got != want {
		t.Errorf("other layers: %q, want %q", got, want)
	}
	if err := onItsRoot(d, vm, onBase); err != nil {
		t.Errorf("a VM on base: %v", msg.NamesOf(err))
	}
	// devvm 0.2.1's layer, whose files are on the VM's disk.
	layer("")
	if err := onItsRoot(d, vm, made(chain)); err != nil {
		t.Errorf("a VM on devvm 0.2.1's layer: %v", msg.NamesOf(err))
	}
	if err := os.WriteFile(d.ImageRecord(key), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := onItsRoot(d, vm, st); err != nil {
		t.Errorf("a record that can't be read: %v", msg.NamesOf(err))
	}
}

// writeBase writes the record of a slim base keyed key whose root's
// SHA-256 is sum.
func writeBase(t *testing.T, d paths.Dirs, key, sum string) {
	t.Helper()
	rec := state.Image{Name: "base", Chain: "base=" + key, Layout: state.SlimLayout, Libc: "gnu", RootSHA256: sum}
	if err := state.WriteImage(d, key, rec); err != nil {
		t.Fatal(err)
	}
}

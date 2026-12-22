package state

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/devvmhq/devvm/internal/paths"
)

// sumOf is a made-up SHA-256, of one hex digit.
func sumOf(c string) string { return strings.Repeat(c, 64) }

// testStack is a stack of three layers, the middle one with Docker data,
// in a file cloned from its parent's.
func testStack() LayerStack {
	return LayerStack{Form: StackClone, Layers: []StackLayer{
		{Key: "aaaaaaaaaaaa", Size: mib + 4096, SHA256: sumOf("a")},
		{Key: "bbbbbbbbbbbb", Offset: 2 * mib, Size: 4096, SHA256: sumOf("b"), Seed: 7},
		{Key: "cccccccccccc", Offset: 3 * mib, Size: 3 * mib, SHA256: sumOf("c")},
	}}
}

// A stack names itself to the shim top first, each layer's place in whole
// MiB with its size rounded up; its file ends where its own layer does;
// and the Docker data a VM gets is the topmost layer's with any.
func TestLayerStack(t *testing.T) {
	s := testStack()
	if got, want := s.Cmdline(), "cccccccccccc@3+3,bbbbbbbbbbbb@2+1,aaaaaaaaaaaa@0+2"; got != want {
		t.Errorf("Cmdline %q, want %q", got, want)
	}
	if s.End() != 6*mib || s.Seed() != 7 || s.Own().Key != "cccccccccccc" {
		t.Errorf("ends at %d, a seed of %d, its own layer %s", s.End(), s.Seed(), s.Own().Key)
	}
	if got := s.Sums(); !slices.Equal(got, []string{sumOf("a"), sumOf("b"), sumOf("c")}) {
		t.Errorf("Sums %q", got)
	}
	s.Layers = s.Layers[:1]
	if s.Seed() != 0 {
		t.Errorf("a seed of %d with none", s.Seed())
	}
	for n, want := range map[int64]int64{0: 0, 1: mib, mib: mib, mib + 1: 2 * mib} {
		if got := WholeMiB(n); got != want {
			t.Errorf("WholeMiB(%d) = %d, want %d", n, got, want)
		}
	}
}

// An image's record keeps its stack, and one whose stack isn't one devvm
// makes is neither written nor read: a file whose layers were taken from
// other places than it holds them would give a VM other files.
func TestImageStackChecked(t *testing.T) {
	const key = "cccccccccccc"
	d := paths.Dirs{Data: t.TempDir()}
	good := testStack()
	img := Image{Name: "docker+foo", Chain: "base=1 docker=2 docker+foo=3", Layout: SlimLayout, Stack: &good}
	if err := WriteImage(d, key, img); err != nil {
		t.Fatal(err)
	}
	got, err := ReadImage(d, key)
	if err != nil || got.Stack == nil || got.Stack.Cmdline() != good.Cmdline() || got.Stack.Form != StackClone {
		t.Fatalf("read %+v, %v", got.Stack, err)
	}
	for name, change := range map[string]func(*LayerStack){
		"no layers":               func(s *LayerStack) { s.Layers = nil },
		"another top layer":       func(s *LayerStack) { s.Layers[2].Key = "dddddddddddd" },
		"a key that isn't one":    func(s *LayerStack) { s.Layers[0].Key = "../../etc" },
		"a layer out of place":    func(s *LayerStack) { s.Layers[1].Offset = mib },
		"an empty layer":          func(s *LayerStack) { s.Layers[2].Size = 0 },
		"a seed below none":       func(s *LayerStack) { s.Layers[1].Seed = -1 },
		"no SHA-256":              func(s *LayerStack) { s.Layers[0].SHA256 = "" },
		"an unknown form":         func(s *LayerStack) { s.Form = "link" },
		"an image alone of three": func(s *LayerStack) { s.Form = StackImage },
		"a clone with a parent":   func(s *LayerStack) { s.Parent = "bbbbbbbbbbbb" },
		"an overlay with none":    func(s *LayerStack) { s.Form = StackOverlay },
		"an overlay of another":   func(s *LayerStack) { s.Form, s.Parent = StackOverlay, "aaaaaaaaaaaa" },
		"a clone of one layer": func(s *LayerStack) {
			s.Layers = []StackLayer{{Key: key, Size: 4096, SHA256: sumOf("c")}}
		},
		"too many layers": func(s *LayerStack) {
			s.Layers = nil
			for i := range int64(MaxLayers + 1) {
				s.Layers = append(s.Layers, StackLayer{Key: key, Offset: i * mib, Size: mib, SHA256: sumOf("c")})
			}
		},
	} {
		bad := testStack()
		change(&bad)
		img.Stack = &bad
		if err := WriteImage(d, key, img); err == nil {
			t.Errorf("%s: written", name)
		}
		if err := writeJSON(d.ImageRecord(key), img); err != nil {
			t.Fatal(err)
		}
		_, err := ReadImage(d, key)
		if _, ok := errors.AsType[*CorruptError](err); !ok {
			t.Errorf("%s: read, %v", name, err)
		}
	}
	over := testStack()
	over.Form, over.Parent = StackOverlay, "bbbbbbbbbbbb"
	img.Stack = &over
	if err := WriteImage(d, key, img); err != nil {
		t.Errorf("an overlay of its parent's: %v", err)
	}
}

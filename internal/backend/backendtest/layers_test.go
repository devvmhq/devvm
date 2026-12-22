package backendtest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/state"
)

const (
	lowerKey = "0123456789ab"
	upperKey = "ba9876543210"
)

// takes is a Layer that keeps what each pack wrote in outs, and says its
// image is of size with seed.
func takes(outs *[][]byte, size, seed int64) *backend.Layer {
	return &backend.Layer{Take: func(r io.Reader) (backend.LayerImage, error) {
		b, err := io.ReadAll(r)
		*outs = append(*outs, b)
		return backend.LayerImage{Size: size, SHA256: fmt.Sprintf("sum%d", len(*outs)), Seed: seed}, err
	}}
}

// A slim layer's build gives its Layer the pack's line and image, and its
// stack is its image on its parent's layers, each at a whole MiB; two
// builds of one key write other bytes, and the parent's own stack stays as
// it was.
func TestFakeStacksLayers(t *testing.T) {
	f := New("fake", nil)
	var outs [][]byte
	lower, err := f.BuildImage(t.Context(), backend.ImageSpec{Key: lowerKey, Layer: takes(&outs, 8192, 5)})
	if err != nil {
		t.Fatal(err)
	}
	first := state.StackLayer{Key: lowerKey, Size: 8192, SHA256: "sum1", Seed: 5}
	if st := lower.Stack; st == nil || st.Form != state.StackImage || !slices.Equal(st.Layers, []state.StackLayer{first}) {
		t.Fatalf("the first layer's stack: %+v", lower.Stack)
	}
	onLower := backend.ImageSpec{Key: upperKey, Parent: lowerKey, Layer: takes(&outs, 4096, 0)}
	upper, err := f.BuildImage(t.Context(), onLower)
	if err != nil {
		t.Fatal(err)
	}
	second := state.StackLayer{Key: upperKey, Offset: 1 << 20, Size: 4096, SHA256: "sum2"}
	if st := upper.Stack; st == nil || st.Form != state.StackClone || !slices.Equal(st.Layers, []state.StackLayer{first, second}) {
		t.Fatalf("the second layer's stack: %+v", upper.Stack)
	}
	if !slices.Equal(lower.Stack.Layers, []state.StackLayer{first}) {
		t.Errorf("the parent's stack changed: %+v", lower.Stack)
	}
	// Deep enough that an append to a parent's layers could reuse its array,
	// two children of one parent each keep their own top layer.
	third, err := f.BuildImage(t.Context(), backend.ImageSpec{Key: "aaaaaaaaaaaa", Parent: upperKey, Layer: takes(&outs, 4096, 0)})
	if err != nil {
		t.Fatal(err)
	}
	var kids []backend.Built
	for _, key := range []string{"bbbbbbbbbbbb", "cccccccccccc"} {
		kid, err := f.BuildImage(t.Context(), backend.ImageSpec{Key: key, Parent: "aaaaaaaaaaaa", Layer: takes(&outs, 4096, 0)})
		if err != nil {
			t.Fatal(err)
		}
		kids = append(kids, kid)
	}
	if top := kids[0].Stack.Layers[len(kids[0].Stack.Layers)-1]; top.Key != "bbbbbbbbbbbb" || len(third.Stack.Layers) != 3 {
		t.Errorf("a sibling's build changed another's stack: %+v, its parent's %+v", kids[0].Stack, third.Stack)
	}
	if _, err := f.BuildImage(t.Context(), onLower); err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(outs[1], outs[2]) {
		t.Error("two builds of a layer wrote the same bytes")
	}
	uuid := image.LayerUUID(lowerKey)
	line, img, _ := bytes.Cut(outs[0], []byte("\n"))
	if string(line) != "devvm-layer "+lowerKey+" 8192 0" || len(img) != 8192 || !bytes.Equal(img[1024+48:][:16], uuid[:]) {
		t.Errorf("the pack wrote %q and %d bytes", line, len(img))
	}
}

// LayerOut, when set, is what a pack writes, and a pack that its Layer
// refuses fails the build and leaves no image.
func TestFakeLayerRefused(t *testing.T) {
	f := New("fake", nil)
	f.LayerOut = func(key string) []byte { return []byte("not a layer: " + key) }
	boom := errors.New("boom")
	var got []byte
	refuses := &backend.Layer{Take: func(r io.Reader) (backend.LayerImage, error) {
		got, _ = io.ReadAll(r)
		return backend.LayerImage{}, boom
	}}
	if _, err := f.BuildImage(t.Context(), backend.ImageSpec{Key: lowerKey, Layer: refuses}); !errors.Is(err, boom) {
		t.Errorf("BuildImage: %v, want %v", err, boom)
	}
	if string(got) != "not a layer: "+lowerKey {
		t.Errorf("the pack wrote %q", got)
	}
	if len(f.ImageKeys) != 0 {
		t.Errorf("a refused layer left %q", f.ImageKeys)
	}
}

// BuildTools writes each tool's image and its glibc file, or its preset
// error and nothing.
func TestFakeBuildTools(t *testing.T) {
	f := New("fake", nil)
	f.ToolGlibc = map[string]string{"node": "2.39"}
	spec := backend.ToolsSpec{Out: t.TempDir(), Args: []string{"node", "24", "node.img", "go", "1.27", "go.img"}}
	if err := f.BuildTools(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	for file, want := range map[string]string{
		"node.img": string(ToolImage("node.img")), "node.img.glibc": "2.39\n",
		"go.img": string(ToolImage("go.img")), "go.img.glibc": "",
	} {
		b, err := os.ReadFile(filepath.Join(spec.Out, file)) //nolint:gosec // the test's own folder
		if err != nil || string(b) != want {
			t.Errorf("%s: %q, %v", file, b, err)
		}
	}
	boom := errors.New("boom")
	f.Errs = map[string]error{"BuildTools": boom}
	spec.Out = t.TempDir()
	if err := f.BuildTools(t.Context(), spec); !errors.Is(err, boom) {
		t.Errorf("BuildTools: %v, want %v", err, boom)
	}
	if left, err := os.ReadDir(spec.Out); err != nil || len(left) != 0 {
		t.Errorf("a build that failed wrote %v, %v", left, err)
	}
}

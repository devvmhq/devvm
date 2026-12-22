package build

import (
	"errors"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
)

// tryImageLock tries the lock of the image with key as another devvm does,
// and lets it go: false while it's held.
func tryImageLock(t *testing.T, b *Env, key string) bool {
	t.Helper()
	path, err := state.ImageLock(b.Dirs, key)
	if err != nil {
		t.Fatal(err)
	}
	unlock, ok, err := platform.TryLockFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		unlock()
	}
	return ok
}

// The run's cleanup deletes what a build left only under the image's lock,
// which each build's spec holds again for it (Hold): with the build, when
// it hasn't returned, and once it has, unless another devvm that waited
// for the lock is building the image, or has built it.
func TestBuildHoldsLockForCleanup(t *testing.T) {
	st := newSlimTest(t)
	b, f := st.b, st.f
	f.SlimOut = st.s.Out(st.out)
	var spec backend.ImageSpec
	f.BuildErr = func(s backend.ImageSpec) error {
		spec = s
		if s.Parent == "" {
			return nil
		}
		// An interrupt's cleanup, while the build hasn't returned.
		release, ok := s.Hold(t.Context())
		if !ok {
			t.Fatal("Hold while its own build has the lock = false")
		}
		release()
		if tryImageLock(t, b, s.Key) {
			t.Error("the cleanup let go of the build's lock")
		}
		return errors.New("the build failed")
	}
	if err := (Builds{b}).Build(t.Context(), "foo"); err == nil {
		t.Fatal("Build: no error, want the build's")
	}
	key := spec.Key
	release, ok := spec.Hold(t.Context())
	if !ok || tryImageLock(t, b, key) {
		t.Fatalf("Hold once the build let go = %v, or the lock is free", ok)
	}
	release()

	other, err := Builds{b}.lockBuild(t.Context(), "foo", key)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := spec.Hold(t.Context()); ok {
		t.Error("Hold while another devvm builds the image = true")
	}
	other.unlock()

	hold := spec.Hold
	f.BuildErr = nil
	if err := (Builds{b}).Build(t.Context(), "foo"); err != nil {
		t.Fatal(err)
	}
	if _, ok := hold(t.Context()); ok {
		t.Error("Hold once another devvm has built the image = true")
	}
	if !tryImageLock(t, b, key) {
		t.Error("a Hold refused keeps the lock")
	}
}

// An interrupted run keeps the image's lock once its build has returned,
// until its process ends, so a devvm that waits for it never builds beside
// what the run's cleanup deletes, and the cleanup always gets it.
func TestInterruptedKeepsLock(t *testing.T) {
	st := newSlimTest(t)
	var spec backend.ImageSpec
	st.f.BuildErr = func(s backend.ImageSpec) error {
		spec = s
		fake(st.b).Interrupt = true
		return errors.New("interrupted")
	}
	if err := (Builds{st.b}).Build(t.Context(), "base"); err == nil {
		t.Fatal("Build: no error, want the build's")
	}
	if tryImageLock(t, st.b, spec.Key) {
		t.Error("another devvm gets the lock before the cleanup")
	}
	release, ok := spec.Hold(t.Context())
	if !ok {
		t.Fatal("Hold in an interrupted run = false")
	}
	release()
	if tryImageLock(t, st.b, spec.Key) {
		t.Error("another devvm gets the lock before the run ends")
	}
}

// A base's build and a kernel bundle's hold their lock for the cleanup
// too, as every image's instance is named by its key.
func TestEveryBuildHolds(t *testing.T) {
	st := newSlimTest(t)
	kinds := map[string]bool{}
	st.f.BuildErr = func(s backend.ImageSpec) error {
		kinds[s.Image] = s.Hold != nil
		return errors.New("the build failed")
	}
	_ = Builds{st.b}.Build(t.Context(), "base")
	_, _ = Builds{st.b}.Kernel(t.Context(), st.s.At, false)
	if !kinds["base"] || !kinds[bundleImage] {
		t.Errorf("builds with a Hold: %v", kinds)
	}
}

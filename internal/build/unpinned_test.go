package build

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/baseindex"
	"github.com/devvmhq/devvm/internal/build/buildtest"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/state"
)

// limaPins is the fake backend with what base starts from pinned as Lima
// pins it: base's origin names the cloud image pinned, none until
// PinOrigin pins one, and a build of base whose origin names none fails
// (errNoPinned), as Lima's does. The pin is on this machine, so it stays
// from one run to the next.
type limaPins struct {
	*backendtest.Fake
	mu     sync.Mutex
	pinned string
	// status is the run's Reporter, and shown the status line it showed
	// as each PinOrigin pinned, "" for none: Lima's pin reads Ubuntu's
	// releases over the network.
	status *msg.Fake
	shown  []string
}

// limaRelease is the cloud image limaPins pins.
const limaRelease = "release-20261016"

// errNoPinned is limaPins' build of base with no cloud image pinned.
var errNoPinned = errors.New("no Ubuntu cloud image is pinned for base")

// Origin is the fake's steps after the pin, which only a slim base's
// build VM uses.
func (l *limaPins) Origin(f *backend.From, layout state.ImageLayout) ([]image.Step, error) {
	steps, err := l.Fake.Origin(f, layout)
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]image.Step{{Name: "ubuntu", Args: []string{l.pinned}, BuildVM: true}}, steps...), err
}

// PinOrigin records the call and pins limaRelease, unless PinFirst finds
// one pinned.
func (l *limaPins) PinOrigin(ctx context.Context, f *backend.From, how backend.Pin) (string, error) {
	if _, err := l.Fake.PinOrigin(ctx, f, how); err != nil {
		return "", err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if how == backend.PinFirst && l.pinned != "" {
		return "", nil
	}
	m, _ := l.status.Showing()
	l.shown = append(l.shown, m.Names())
	l.pinned = limaRelease
	return l.pinned, nil
}

// BuildImage refuses base from an origin that names no cloud image, then
// builds as the fake does.
func (l *limaPins) BuildImage(ctx context.Context, spec backend.ImageSpec) (backend.Built, error) {
	if spec.Image == image.Base && (len(spec.Recipe.Origin) == 0 || spec.Recipe.Origin[0].Args[0] == "") {
		return backend.Built{}, errNoPinned
	}
	return l.Fake.BuildImage(ctx, spec)
}

// checkingBase is the status line a build of base shows as it looks
// (checking_image), by its names.
const checkingBase = "checking_image image=base"

// onLima is d with limaPins for its backend.
func onLima(d *dlTest) *dlTest {
	d.b.Backend = &limaPins{Fake: d.f, status: fake(d.b)}
	return d
}

// pinShown is the status line shown as d's backend pinned, each time.
func (d *dlTest) pinShown() []string {
	l := d.b.Backend.(*limaPins)
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.shown)
}

// nextRun has d's Env start again, as the next run of devvm does.
func (d *dlTest) nextRun() {
	d.b.looked = false
	d.b.originPinned.Store(false)
}

// originPins is how the fake was asked to pin base's origin, in order.
func originPins(f *backendtest.Fake) []backend.Pin {
	var out []backend.Pin
	for _, c := range f.Calls() {
		if c.Method == "PinOrigin" {
			out = append(out, c.Args[1].(backend.Pin))
		}
	}
	return out
}

// methodCount is how many times f's method was called.
func methodCount(f *backendtest.Fake, method string) int {
	n := 0
	for _, m := range f.Methods() {
		if m == method {
			n++
		}
	}
	return n
}

// A run that finds base downloaded already pins nothing for its build
// VM, and when another devvm deletes base before the run builds on it
// (devvm images rm base), the run makes base as its first run did: it
// downloads it again, or, where it can't, pins the cloud image and
// builds it, its recipe naming that pin.
func TestBaseDeletedAfterLookUp(t *testing.T) {
	for _, c := range []struct {
		name  string
		off   bool // base-download is false by the time it's deleted
		pins  []backend.Pin
		built bool
	}{
		{"downloaded again", false, nil, false},
		{"built", true, []backend.Pin{backend.PinFirst}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := onLima(newDLTest(t))
			d.publish(t, d.root, nil)
			if err := d.build(t); err != nil {
				t.Fatal(err)
			}
			d.nextRun()
			ctx := t.Context()
			if err := (Builds{d.b}).lookUp(ctx); err != nil {
				t.Fatal(err)
			}
			if err := (Images{d.b}).Delete(ctx, []string{image.Base}); err != nil {
				t.Fatal(err)
			}
			if c.off {
				write(t, d.b.Dirs.ConfigFile(), "base-download = false\n")
			}
			if err := d.build(t); err != nil {
				t.Fatalf("base deleted after lookUp: %v", err)
			}
			if got := originPins(d.f); !slices.Equal(got, c.pins) {
				t.Errorf("pinned %v, want %v", got, c.pins)
			}
			if got := d.pinShown(); c.built && !slices.Equal(got, []string{checkingBase}) {
				t.Errorf("pinned under %q, want %q", got, checkingBase)
			}
			key, built := d.imported()
			if built != c.built || methodCount(d.f, "ImportBase") != map[bool]int{false: 2, true: 1}[c.built] {
				t.Errorf("built %v, want %v: %q", built, c.built, d.f.Methods())
			}
			if c.built {
				if o := lastSpec(t, d.f).Recipe.Origin; o[0].Args[0] != limaRelease {
					t.Errorf("built from the origin %+v, want the pin %s", o[0], limaRelease)
				}
				key = lastSpec(t, d.f).Key
			}
			if _, err := state.ReadImage(d.b.Dirs, key); err != nil {
				t.Errorf("base's record: %v", err)
			}
		})
	}
}

// A run that finds base downloaded already pins nothing for its build
// VM. When another devvm's download of a newer published base, which
// moves the snapshot pinned and so base's key, ends before it writes its
// record, the run's build of base at the new key finds it unfinished, and
// downloads it again, never building it.
func TestBaseDownloadCutShortAfterLookUp(t *testing.T) {
	d := onLima(newDLTest(t))
	const older, olderSerial = "20261127T000000Z", 20261127030000
	newer := d.s.At
	d.at(t, older)
	root, err := (BaseBuild{d.b}).RootKey(older)
	if err != nil {
		t.Fatal(err)
	}
	d.publishSerial(t, olderSerial, root)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	d.at(t, newer)
	d.publishSerial(t, dlSerial, d.root)
	d.nextRun()
	ctx := t.Context()
	if err := (Builds{d.b}).lookUp(ctx); err != nil {
		t.Fatal(err)
	}
	// The other devvm's download, cut short before its record: its image
	// and its mark are there, and the snapshot it pinned.
	other := Builds{withReporter(d.b, &msg.Fake{})}
	p, err := (downloads{other}).newest(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := (downloads{other}).download(ctx, p); err != nil {
		t.Fatal(err)
	}
	key, err := d.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.RemoveImageRecord(d.b.Dirs, key); err != nil {
		t.Fatal(err)
	}
	if err := (imageMarks{d.b}).begin(ctx, key, false); err != nil {
		t.Fatal(err)
	}
	if err := d.build(t); err != nil {
		t.Fatalf("a download cut short after lookUp: %v", err)
	}
	if got, built := d.imported(); got != key || built || methodCount(d.f, "ImportBase") != 3 {
		t.Errorf("imported %s, built %v, want %s downloaded again: %q", got, built, key, d.f.Methods())
	}
	if got := originPins(d.f); len(got) != 0 {
		t.Errorf("pinned %v", got)
	}
	if _, err := state.ReadImage(d.b.Dirs, key); err != nil {
		t.Errorf("base's record: %v", err)
	}
}

// A run that finds base downloaded already pins nothing for its build
// VM. When another devvm's devvm rebuild base --local pins a newer
// snapshot and ends before base is built at it, the run's build of base
// at the new key looks again: the published base it would download is
// the one it has, so it pins the cloud image and builds base, its recipe
// naming that pin.
func TestBaseRebuildCutShortAfterLookUp(t *testing.T) {
	d := onLima(newDLTest(t))
	d.publish(t, d.root, nil)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	d.nextRun()
	ctx := t.Context()
	if err := (Builds{d.b}).lookUp(ctx); err != nil {
		t.Fatal(err)
	}
	d.at(t, "20261129T000000Z")
	if err := state.WriteSnapshotPin(d.b.Dirs, d.snaps.pin); err != nil {
		t.Fatal(err)
	}
	key, err := d.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.build(t); err != nil {
		t.Fatalf("a rebuild cut short after lookUp: %v", err)
	}
	if got := originPins(d.f); !slices.Equal(got, []backend.Pin{backend.PinFirst}) {
		t.Errorf("pinned %v, want one PinFirst", got)
	}
	if !slices.ContainsFunc(d.said.Names(), func(s string) bool { return strings.HasPrefix(s, "base_download_older ") }) {
		t.Errorf("said %q, want base_download_older", d.said.Names())
	}
	spec := lastSpec(t, d.f)
	if spec.Key != key || spec.Recipe.Origin[0].Args[0] != limaRelease || methodCount(d.f, "ImportBase") != 1 {
		t.Errorf("built %s from %+v, want %s from the pin %s: %q", spec.Key, spec.Recipe.Origin[0], key, limaRelease, d.f.Methods())
	}
	if _, err := state.ReadImage(d.b.Dirs, key); err != nil {
		t.Errorf("base's record: %v", err)
	}
}

// When base still isn't built after the run's second look downloaded it,
// as another devvm pinned a newer snapshot in between, the run looks no
// more: it pins the cloud image and builds base at the new key, and
// returns.
func TestBaseChangedAgainAfterLookUp(t *testing.T) {
	d := onLima(newDLTest(t))
	d.publish(t, d.root, nil)
	if err := d.build(t); err != nil {
		t.Fatal(err)
	}
	d.nextRun()
	ctx := t.Context()
	if err := (Builds{d.b}).lookUp(ctx); err != nil {
		t.Fatal(err)
	}
	if err := (Images{d.b}).Delete(ctx, []string{image.Base}); err != nil {
		t.Fatal(err)
	}
	// The snapshot the build at the new key is made from, which the other
	// devvm pins once the run's download is done.
	d.at(t, "20261129T000000Z")
	newer := d.snaps.pin
	moved := false
	fake(d.b).OnInfo = func(m msg.M) {
		if m.ID() == "base_downloaded" && !moved {
			moved = true
			if err := state.WriteSnapshotPin(d.b.Dirs, newer); err != nil {
				t.Error(err)
			}
		}
	}
	if err := d.build(t); err != nil {
		t.Fatalf("base changed again after lookUp: %v", err)
	}
	key, err := d.b.Key(image.Base)
	if err != nil {
		t.Fatal(err)
	}
	if got := originPins(d.f); !moved || !slices.Equal(got, []backend.Pin{backend.PinFirst}) {
		t.Errorf("moved %v, pinned %v, want one PinFirst", moved, got)
	}
	if got := d.pinShown(); !slices.Equal(got, []string{checkingBase}) {
		t.Errorf("pinned under %q, want %q", got, checkingBase)
	}
	spec := lastSpec(t, d.f)
	if spec.Key != key || spec.Recipe.Origin[0].Args[0] != limaRelease || methodCount(d.f, "ImportBase") != 2 {
		t.Errorf("built %s from %+v, want %s from the pin %s: %q", spec.Key, spec.Recipe.Origin[0], key, limaRelease, d.f.Methods())
	}
	if slices.ContainsFunc(d.said.Names(), func(s string) bool { return strings.HasPrefix(s, "base_download_older ") }) {
		t.Errorf("looked for the published base a third time: %q", d.said.Names())
	}
}

// publishSerial publishes a base of root at d's snapshot as the latest
// release, as publish does, with its own serial.
func (d *dlTest) publishSerial(t *testing.T, serial uint64, root string) buildtest.Publication {
	t.Helper()
	tag := baseindex.Tag(serial)
	p, err := d.s.Publish(root, tag, nil)
	if err != nil {
		t.Fatal(err)
	}
	d.srv.Publish(tag, d.keys.Release(d.s.Index(serial, dlExpires, p), []buildtest.Publication{p}))
	return p
}

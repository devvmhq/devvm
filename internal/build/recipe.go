package build

import (
	"errors"
	"fmt"
	"io/fs"
	"slices"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/from"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/state"
)

// inputs is what images' recipes and keys are made of, read once: what
// base starts from, its features as chosen and the rebuild counters.
type inputs struct {
	from     *backend.From // nil for the backend's own Ubuntu
	features []string      // those chosen, in that order: a legacy or --from base's, and a slim base warns of those without a script
	rebuilds state.Rebuilds
	// snapshot is the time of the snapshot a slim base's packages come
	// from (state.SnapshotPin); "" for another layout, or none pinned.
	// pin is that snapshot's pin, which its build checks against.
	snapshot string
	pin      *state.SnapshotPin
}

// inputs reads them as they are now: From with its digest as last
// recorded.
func (b *Env) inputs() (inputs, error) {
	var in inputs
	var err error
	if in.from, err = b.fromAsRecorded(b.From); err != nil {
		return inputs{}, err
	}
	if in.features, err = b.ChosenFeatures(); err != nil {
		return inputs{}, err
	}
	if in.rebuilds, err = state.ReadRebuilds(b.Dirs); err != nil {
		return inputs{}, err
	}
	if in.layout(b.Layout) == state.SlimLayout {
		p, err := state.ReadSnapshotPin(b.Dirs)
		switch {
		case err == nil:
			in.snapshot, in.pin = p.Time, &p
		case !errors.Is(err, fs.ErrNotExist):
			return inputs{}, err
		}
	}
	return in, nil
}

// fromAsRecorded is ref (--from) with its digest as last recorded; nil for
// "", the backend's own Ubuntu.
func (b *Env) fromAsRecorded(ref string) (*backend.From, error) {
	if ref == "" {
		return nil, nil
	}
	digest, err := from.Recorded(b.Dirs, ref)
	if err != nil {
		return nil, err
	}
	return &backend.From{Ref: ref, Digest: digest}, nil
}

// planned is an image as it's built: what its key hashes, its recipe
// among it, which its build is given as it is.
type planned struct {
	image.Input
	from *backend.From // base only: what it starts from; nil for Ubuntu
	// unknown is base's chosen features without a script: its recipe
	// skips them.
	unknown []string
}

// plan returns name's plan and that of every image it's built on, base
// first, each keyed on its parent's key: a changed key anywhere in it
// changes every key above.
func (b *Env) plan(in inputs, name image.Name) ([]planned, error) {
	if err := name.Check(); err != nil {
		return nil, err
	}
	layers := name.Layers()
	if b.Backend.Name() == "" {
		return nil, errors.New("image keys need a backend")
	}
	base, err := b.basePlan(in)
	if err != nil {
		return nil, err
	}
	plans := []planned{base}
	apt, err := image.OwnScript(b.Assets, "layers/apt.sh")
	if err != nil && len(layers) > 0 {
		return nil, err
	}
	// Each layer's script runs with package lists, which images keep none
	// of (packages.go), and then the layer's own package list is written.
	lists := image.Step{Name: "apt.sh", Data: apt, Args: []string{"lists"}, Root: true}
	closing := image.Step{Name: "apt.sh", Data: apt, Args: []string{"close"}, Root: true}
	// A slim layer's ends with the check that it left nothing of the
	// kernel's in the image (assets/slim/layer-check.sh), then the pack of
	// what it changed (assets/slim/build.sh pack-layer).
	end := func(image.Name) []image.Step { return nil }
	if in.layout(b.Layout) == state.SlimLayout && len(layers) > 0 {
		data, err := image.OwnScript(b.Assets, backend.SlimLayerCheck)
		if err != nil {
			return nil, err
		}
		pack, err := image.OwnScript(b.Assets, backend.SlimBuildScript)
		if err != nil {
			return nil, err
		}
		end = func(img image.Name) []image.Step {
			return []image.Step{{Name: backend.SlimLayerCheck, Data: data, Root: true}, backend.LayerPackStep(pack, packedName(img), in.snapshot)}
		}
	}
	for i, img := range name.Under() {
		layer := layers[i]
		p := planned{Input: image.Input{Image: img, Parent: plans[i].Key()}}
		data, err := b.LayerData(layer)
		switch {
		case errors.Is(err, fs.ErrNotExist) && !image.IsBuiltin(layer):
			p.Missing = layer + ".sh"
		case err != nil:
			return nil, fmt.Errorf("reading the %s layer's script: %w", layer, err)
		default:
			p.Recipe.Steps = slices.Concat([]image.Step{lists, {Name: layer + ".sh", Data: data}, closing}, end(img))
		}
		plans = append(plans, b.keyed(in, p))
	}
	return plans, nil
}

// basePlan is base's: the backend's own steps (Origin), then apt.sh begin
// as root, base.sh and its chosen features' scripts, in order, and apt.sh
// end as root (base's packages, packages.go).
func (b *Env) basePlan(in inputs) (planned, error) {
	p := planned{Input: image.Input{Image: image.Base}, from: in.from}
	if in.from != nil {
		p.From, p.FromDigest = in.from.Ref, in.from.Digest
	}
	var err error
	layout := in.layout(b.Layout)
	if p.Recipe.Origin, err = b.Backend.Origin(in.from, layout); err != nil {
		return planned{}, err
	}
	if layout == state.SlimLayout {
		if p, err = (slimRecipe{b}).plan(p, in); err != nil {
			return planned{}, err
		}
		return b.keyed(in, p), nil
	}
	data, err := image.OwnScript(b.Assets, "layers/base.sh")
	if err != nil {
		return planned{}, err
	}
	apt, err := image.OwnScript(b.Assets, "layers/apt.sh")
	if err != nil {
		return planned{}, err
	}
	p.Recipe.Steps = []image.Step{{Name: "apt.sh", Data: apt, Args: []string{"begin"}, Root: true}, {Name: "base.sh", Data: data}}
	for _, f := range in.features {
		if !image.FeatureName(f) {
			return planned{}, fmt.Errorf("invalid feature name %q", f)
		}
		s, err := b.featureStep(f)
		if errors.Is(err, fs.ErrNotExist) {
			p.unknown = append(p.unknown, f)
			continue
		}
		if err != nil {
			return planned{}, err
		}
		p.Recipe.Steps = append(p.Recipe.Steps, s)
	}
	p.Recipe.Steps = append(p.Recipe.Steps, image.Step{Name: "apt.sh", Data: apt, Args: []string{"end"}, Root: true})
	return b.keyed(in, p), nil
}

// keyed is p on this backend, with its rebuild counter and its base's
// layout. A slim base (its Root set) has no counter: devvm rebuild base
// pins a newer snapshot, which moves its root's key.
func (b *Env) keyed(in inputs, p planned) planned {
	p.Backend = b.Backend.Name()
	if p.Root == "" {
		p.Rebuild = in.rebuilds.Counter(p.Backend, in.ref(), p.Image.String())
	}
	p.Layout = string(in.layout(b.Layout))
	// A layer that devvm 0.2.1 built is a disk and not an image to stack,
	// so none has the key of one built now.
	if p.Layout == string(state.SlimLayout) && p.Parent != "" {
		p.Layout = slimLayerLayout
	}
	return p
}

// slimLayerLayout is what a slim layer's key hashes for its layout: the
// slim layout, its image one that VMs stack.
const slimLayerLayout = "slim-layer-2"

// ref is what base starts from as --from gives it; "" for the backend's
// own Ubuntu.
func (in inputs) ref() string {
	if in.from == nil {
		return ""
	}
	return in.from.Ref
}

// layout is the layout of the images built on in's base, when new
// images get layout (layoutOn).
func (in inputs) layout(layout state.ImageLayout) state.ImageLayout {
	return layoutOn(layout, in.ref())
}

// chainOf is plans' chain: each image's name and key.
func chainOf(plans []planned) image.Chain {
	c := make(image.Chain, len(plans))
	for i, p := range plans {
		c[i] = image.Link{Name: p.Image.String(), Key: p.Key()}
	}
	return c
}

// chain is name's chain as in has it.
func (b *Env) chain(in inputs, name image.Name) (image.Chain, error) {
	plans, err := b.plan(in, name)
	if err != nil {
		return nil, err
	}
	return chainOf(plans), nil
}

// outdated returns the images in chain, base first, whose key in has
// changed since it was made: an edited script, other features, a rebuild.
func (b *Env) outdated(in inputs, chain image.Chain) ([]string, error) {
	var changed []string
	for _, l := range chain {
		now, err := b.chain(in, image.Name(l.Name))
		if err != nil {
			return nil, err
		}
		if now.Key() != l.Key {
			changed = append(changed, l.Name)
		}
	}
	return changed, nil
}

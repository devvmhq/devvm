package vm

import (
	"errors"
	"io/fs"
	"slices"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/paths"
	"github.com/devvmhq/devvm/internal/state"
	"github.com/devvmhq/devvm/internal/vmname"
)

// rootInVM is a slim VM's root section: the SHA-256 of its base's root
// (root.erofs) when it was made, from its base's record. Its own disk is
// made over those bytes, and a base of the same key may come back with
// others (built again after it was deleted, or downloaded), so a start
// checks it (onItsRoot). A VM made before devvm kept it has none. Layers
// are the same of its image's layers, the bottom one's first, which no two
// builds give the same bytes: none for a VM on base alone, or on a layer
// that devvm 0.2.1 built, whose files are on the VM's own disk.
type rootInVM struct {
	SHA256 string   `json:"sha256,omitempty"`
	Layers []string `json:"layers,omitempty"`
}

// baseRoot is the SHA-256 of the root of the slim base under chain, as
// its record has it: "" for any other chain, or a base whose record
// keeps none.
func baseRoot(d paths.Dirs, chain string) (string, error) {
	c := image.ParseChain(chain)
	if len(c) == 0 {
		return "", nil
	}
	rec, err := state.ReadImage(d, c[0].Key)
	if err != nil || rec.Layout != state.SlimLayout {
		return "", err
	}
	return rec.RootSHA256, nil
}

// layerSums are the SHA-256s of the layers of the slim image at the top
// of chain, as its record has them: none for base, or for a layer that
// devvm 0.2.1 built.
func layerSums(d paths.Dirs, chain string) ([]string, error) {
	rec, err := state.ReadImage(d, image.ParseChain(chain).Key())
	if err != nil || rec.Stack == nil {
		return nil, err
	}
	return rec.Stack.Sums(), nil
}

// setRoot records in st, a slim VM made or remade on chain, its base's
// root and its image's layers as they are now: inside st.Update or before
// its creation. Nothing for another layout.
func setRoot(d paths.Dirs, st *state.VM, chain string) error {
	if st.Layout != state.SlimLayout {
		return nil
	}
	sum, err := baseRoot(d, chain)
	if err != nil {
		return err
	}
	layers, err := layerSums(d, chain)
	if err != nil {
		return err
	}
	return state.SetSection(st, rootSection, rootInVM{SHA256: sum, Layers: layers})
}

// onItsRoot refuses vm, a slim VM with state st, whose base's root has
// other bytes than it was made on (slim_vm_root_changed): its own disk,
// made over those, can't go on another root. A VM or base that keeps no
// SHA-256 isn't checked, and nor is one whose base's record is missing or
// damaged: the start's checks of base's files go on, and name what's
// wrong with them, as the record's error alone wouldn't say what to do.
func onItsRoot(d paths.Dirs, vm vmname.VM, st *state.VM) error {
	if st.Layout != state.SlimLayout {
		return nil
	}
	made, err := state.Section[rootInVM](st, rootSection)
	if err != nil {
		return err
	}
	if err := onItsLayers(d, vm, st, made.Layers); err != nil || made.SHA256 == "" {
		return err
	}
	now, err := baseRoot(d, st.Chain)
	if _, corrupt := errors.AsType[*state.CorruptError](err); corrupt || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || now == "" || now == made.SHA256 {
		return err
	}
	return msg.SlimVMRootChanged(vm)
}

// onItsLayers refuses vm, a slim VM with state st made on the layers made,
// whose image's file holds others (slim_vm_layers_rebuilt): devvm never
// builds a layer again under the key of one a VM boots, so only a file or
// a record lost outside devvm, and built again, gets here. The old file
// alone doesn't bring it back, as the new one's record and VMs are on the
// new one. One whose
// record can't be read is the start's own checks' to name.
func onItsLayers(d paths.Dirs, vm vmname.VM, st *state.VM, made []string) error {
	if len(made) == 0 {
		return nil
	}
	now, err := layerSums(d, st.Chain)
	if err != nil || slices.Equal(now, made) {
		return nil //nolint:nilerr // the start's checks name what's wrong with the record
	}
	return msg.SlimVMLayersRebuilt(st.Image, vm)
}

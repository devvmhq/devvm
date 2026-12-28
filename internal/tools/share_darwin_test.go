package tools

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/backend/backendtest"
	"github.com/devvmhq/devvm/internal/msg"
)

// On macOS a process a build left in its sandbox can hold the image it
// wrote open: a write through that descriptor once the image has moved in
// doesn't reach the share's image, whose hash is still its record's.
func TestMoveInKeepsChecked(t *testing.T) {
	e := newEnv(t)
	e.locked(t, fixture(t))
	var held *os.File
	f := fake()
	f.ToolsBuild = func(_ context.Context, spec backend.ToolsSpec) error {
		file := filepath.Join(spec.Out, spec.Args[2])
		write(t, file, backendtest.ToolImage(spec.Args[2]))
		write(t, file+".glibc", nil)
		var err error
		held, err = os.OpenFile(file, os.O_WRONLY, 0) //nolint:gosec // the test's own file
		return err
	}
	node := e.files(t, "node")
	if err := e.Build(t.Context(), backend.Review{}, f, baseKey, gnuT, node); err != nil {
		t.Fatal(msg.NamesOf(err))
	}
	defer func() { _ = held.Close() }()
	if _, err := held.WriteAt([]byte("changed after its hash"), 0); err != nil {
		t.Fatal(err)
	}
	e.checkHashes(t, node)
	e.noLeftovers(t)
}

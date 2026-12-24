package stubtest

import (
	"slices"
	"testing"
)

// A test's process reads as having its arguments, the ones Set gave it
// last, until it has ended, and then as another program; a pid that none
// of the test's had, or one forgotten, reads as none.
func TestProcs(t *testing.T) {
	var p Procs
	if _, err := p.Args(7); err == nil {
		t.Error("a pid none of the test's processes had has arguments")
	}
	done := make(chan struct{})
	p.Add(7, []string{"/devvm", "_proxy"}, done)
	p.Add(8, []string{"/devvm", "_ports"}, nil)
	p.Set(7, []string{"/devvm", "_links"})
	for pid, want := range map[int][]string{7: {"/devvm", "_links"}, 8: {"/devvm", "_ports"}} {
		if got, err := p.Args(pid); err != nil || !slices.Equal(got, want) {
			t.Errorf("running, %d: %q, %v; want %q", pid, got, err, want)
		}
	}
	close(done)
	if got, err := p.Args(7); err != nil || !slices.Equal(got, []string{OtherProgram}) {
		t.Errorf("ended: %q, %v", got, err)
	}
	if got := p.Of(7); !slices.Equal(got, []string{"/devvm", "_links"}) {
		t.Errorf("what it was given: %q", got)
	}
	p.Forget(8)
	if _, err := p.Args(8); err == nil {
		t.Error("a forgotten pid has arguments")
	}
}

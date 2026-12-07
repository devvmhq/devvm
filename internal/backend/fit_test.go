package backend

import "testing"

func TestFitCPUs(t *testing.T) {
	for _, c := range []struct{ want, host, fitted int }{
		{4, 16, 4},
		{4, 4, 4},
		{4, 2, 2},
		{4, 1, 1},
		{4, 0, 4}, // unknown
		{4, -1, 4},
	} {
		if got := FitCPUs(c.want, c.host); got != c.fitted {
			t.Errorf("FitCPUs(%d, %d) = %d, want %d", c.want, c.host, got, c.fitted)
		}
	}
}

// Base's own size is 4 CPUs, 8 GiB of memory and a 4 GiB disk.
func TestBaseSize(t *testing.T) {
	if got := (Size{CPUs: BaseCPUs, MemoryGiB: BaseMemoryGiB, DiskGiB: BaseDiskGiB}); got != (Size{CPUs: 4, MemoryGiB: 8, DiskGiB: 4}) {
		t.Errorf("base's size: %+v", got)
	}
}

// base's memory: its own, or half the host's whole GiB when that
// leaves it less than 2 GiB.
func TestFitMemory(t *testing.T) {
	for _, c := range []struct {
		want      float64
		hostBytes uint64
		fitted    float64
	}{
		{8, 16*gib + gib/2, 8},
		{8, 10*gib + gib/2, 8},
		{8, 10 * gib, 8},
		{8, 9*gib + gib/2, 4.5},
		{8, 8*gib + gib/2, 4},
		{8, 7*gib + gib/2, 3.5},
		{2, 4 * gib, 2},
		{8, 0, 0},
	} {
		if got := FitMemory(c.want, c.hostBytes); got != c.fitted {
			t.Errorf("FitMemory(%v, %d) = %v, want %v", c.want, c.hostBytes, got, c.fitted)
		}
	}
}

// The most a VM may ask for: the host's whole GiB less 2, or half of them
// on a host of 4 GiB or less. Whatever FitMemory gives is allowed.
func TestMaxMemory(t *testing.T) {
	for _, c := range []struct {
		hostBytes uint64
		max       float64
	}{
		{32 * gib, 30},
		{8*gib + gib/2, 6},
		{8 * gib, 6},
		{5 * gib, 3},
		{4 * gib, 2},
		{3 * gib, 1.5},
		{1 * gib, 0.5},
		{0, 0},
	} {
		if got := MaxMemory(c.hostBytes); got != c.max {
			t.Errorf("MaxMemory(%d) = %v, want %v", c.hostBytes, got, c.max)
		}
		for _, want := range []float64{0.5, 1, 2, 3.5, 6, 8, 64} {
			if fit := FitMemory(want, c.hostBytes); fit > MaxMemory(c.hostBytes) {
				t.Errorf("FitMemory(%v, %d) = %v, more than MaxMemory's %v", want, c.hostBytes, fit, MaxMemory(c.hostBytes))
			}
		}
	}
}

// What a build reports as fitted: the CPUs and memory base got when
// either is less than base's own, never its disk; nothing otherwise.
func TestFitted(t *testing.T) {
	want := Size{CPUs: 4, MemoryGiB: 8, DiskGiB: 4}
	for _, c := range []struct {
		got, fitted Size
	}{
		{want, Size{}},
		{Size{CPUs: 4, MemoryGiB: 8}, Size{}},
		{Size{CPUs: 2, MemoryGiB: 8, DiskGiB: 4}, Size{CPUs: 2, MemoryGiB: 8}},
		{Size{CPUs: 4, MemoryGiB: 4, DiskGiB: 4}, Size{CPUs: 4, MemoryGiB: 4}},
		{Size{CPUs: 2, MemoryGiB: 3.5}, Size{CPUs: 2, MemoryGiB: 3.5}},
	} {
		if got := Fitted(want, c.got); got != c.fitted {
			t.Errorf("Fitted(%+v, %+v) = %+v, want %+v", want, c.got, got, c.fitted)
		}
	}
}

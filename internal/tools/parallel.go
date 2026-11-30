package tools

import (
	"context"
	"sync"

	"github.com/devvmhq/devvm/internal/backend"
	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
)

// Side by side, each build VM gets toolCPUs and toolMemoryGiB. The host
// keeps reserveGiB of its memory and reserveCPUs for itself, and the
// memory devvm's running VMs have for them. A tool's build is mostly its
// download and packing its image, which need neither much memory nor
// many CPUs.
const (
	toolCPUs      = 2
	toolMemoryGiB = 2
	reserveGiB    = 6
	reserveCPUs   = 2
)

// slots is how many of n tool images build side by side, and each build
// VM's size: as many as the host's memory, less running (what devvm's
// running VMs have, in bytes), and its CPUs give a build VM of
// toolMemoryGiB and toolCPUs each beyond what it keeps, at most
// backend.MaxToolSlots. One at a time gets base's size, as builds had
// before they ran side by side.
func (t Share) slots(n int, running uint64) (int, backend.Size) {
	if t.Memory == nil || t.CPUs == nil || n < 2 {
		return 1, backend.Size{}
	}
	mem, err := t.Memory()
	if err != nil || mem < running {
		return 1, backend.Size{}
	}
	most := backend.MaxToolSlots
	if t.MaxSlots > 0 {
		most = min(most, t.MaxSlots)
	}
	byMemory := (int((mem-running)>>30) - reserveGiB) / toolMemoryGiB
	byCPUs := (t.CPUs() - reserveCPUs) / toolCPUs
	if s := min(n, most, byMemory, byCPUs); s > 1 {
		return s, backend.Size{CPUs: toolCPUs, MemoryGiB: toolMemoryGiB}
	}
	return 1, backend.Size{}
}

// plan is how many of the n tool images label names build side by side
// in b, and each build VM's size (slots), as many as b's disks have room
// for, each build VM counted, and at least the one the build needs:
// disk_low when b's disks lack even that. A backend that can't say what
// its running VMs have builds one at a time.
func (t Share) plan(ctx context.Context, b backend.Backend, label string, n int) (int, backend.Size, error) {
	slots, size := 1, backend.Size{}
	if n > 1 && t.Memory != nil {
		stop := t.Status(msg.ReadingVMs())
		running, ok := runningMemory(ctx, b)
		stop()
		if ok {
			slots, size = t.slots(n, running)
		}
	}
	space := backend.Space{Free: t.FreeSpace}
	need := func(s int) func(backend.Floors) uint64 {
		return func(f backend.Floors) uint64 { return f.ForTools(s, n) }
	}
	for ; slots > 1; slots-- {
		if space.Check(b, label, need(slots)) == nil {
			return slots, size, nil
		}
	}
	return 1, backend.Size{}, space.Check(b, label, need(1))
}

// runningMemory is the memory b's running VMs have, in bytes; false when
// b can't say.
func runningMemory(ctx context.Context, b backend.Backend) (uint64, bool) {
	ins, err := b.List(ctx)
	if err != nil {
		return 0, false
	}
	var n uint64
	for _, in := range ins {
		if in.Status == backend.StatusRunning && in.Size.MemoryGiB > 0 {
			n += uint64(in.Size.MemoryGiB * (1 << 30)) // a VM of 7.5 GiB has all of it
		}
	}
	return n, true
}

// buildAll builds these tool images in n slots side by side, of size,
// each slot's builds one after another in its own build VM. Side by side,
// one status line covers them, and each build's lines in the run log are
// named for its tool (msg.WithLogTag). The first failure stops the
// others, which are cancelled, and is what it returns, named for its
// tool's lines, so the end of the log shown is its own.
func (t Share) buildAll(ctx context.Context, b backend.Backend, base string, tg Target, lock Lock, files []string, n int, size backend.Size) error {
	if n == 1 {
		for _, f := range files {
			if err := t.buildOne(ctx, b, base, tg, lock, f, slot{n: 1}); err != nil {
				return err
			}
		}
		return nil
	}
	defer t.Status(msg.BuildingToolsTogether(Label(files)))()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu    sync.Mutex
		first error
		wg    sync.WaitGroup
	)
	todo := make(chan string)
	for s := range n {
		wg.Go(func() {
			for f := range todo {
				tool, _, _ := image.ParseToolFile(f)
				err := t.buildOne(msg.WithLogTag(ctx, tool), b, base, tg, lock, f, slot{s, n, size})
				if err == nil {
					continue
				}
				mu.Lock()
				if first == nil {
					first = backend.LoggedIn(err, tool)
				}
				mu.Unlock()
				cancel()
			}
		})
	}
feed:
	for _, f := range files {
		select {
		case todo <- f:
		case <-ctx.Done():
			break feed
		}
	}
	close(todo)
	wg.Wait()
	if first == nil {
		return ctx.Err()
	}
	return first
}

// slot is where a tool image builds: the slot of n side by side (buildAll)
// whose build VM it has, of size.
type slot struct {
	at, n int
	size  backend.Size
}

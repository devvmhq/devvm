package build

import (
	"context"
	"sync"

	"github.com/devvmhq/devvm/internal/image"
	"github.com/devvmhq/devvm/internal/msg"
	"github.com/devvmhq/devvm/internal/platform"
	"github.com/devvmhq/devvm/internal/state"
)

// buildLock is the lock of the image with key, held while this run builds
// it (lockBuild), and again while the run's cleanup deletes what the build
// left (hold). The system lets go of it when its devvm ends, however it
// ends.
type buildLock struct {
	b     Builds
	key   string
	mu    sync.Mutex // guards letGo, and is held while a cleanup deletes
	letGo func()     // nil once let go
}

// lockBuild holds the lock of the image with key, named name, while it's
// built, waiting for another devvm that holds it under a status line
// (image_build_waiting).
func (b Builds) lockBuild(ctx context.Context, name image.Name, key string) (*buildLock, error) {
	path, err := state.ImageLock(b.Dirs, key)
	if err != nil {
		return nil, err
	}
	letGo, err := platform.LockFile(ctx, path, msg.Waiting(b.Status, msg.ImageBuildWaiting(name.String())))
	if err != nil {
		return nil, err
	}
	return &buildLock{b: b, key: key, letGo: letGo}, nil
}

// unlock lets go of the lock, once a cleanup that holds it is done. An
// interrupted run keeps it until its process ends, which is once its
// cleanups have deleted what the build left, so no other devvm builds the
// image before then.
func (l *buildLock) unlock() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.b.Interrupted() {
		return
	}
	l.letGo()
	l.letGo = nil
}

// hold holds the lock for the run's cleanup that deletes what the build
// left (backend.ImageSpec.Hold). A run interrupted while it builds has the
// lock still. After a failure the build has let go of it, so a devvm that
// waited may be building the image, or have built it: false then, and when
// it can't tell.
func (l *buildLock) hold(ctx context.Context) (release func(), ok bool) {
	l.mu.Lock()
	if l.letGo != nil {
		return l.mu.Unlock, true
	}
	l.mu.Unlock()
	letGo, err := l.b.lockFree(l.key)
	if err != nil {
		return nil, false
	}
	if done, _, err := l.b.built(ctx, l.key); err != nil || done {
		letGo()
		return nil, false
	}
	return letGo, true
}

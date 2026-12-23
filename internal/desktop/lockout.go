package desktop

import (
	"context"
	"slices"
	"sync"
	"time"
)

// lockout is the relay's limit on password checks: one at a time, in the
// order their viewers sent them, and none before a wrong one's delay has
// passed. Its lock is held only while a check runs, never while one waits
// for its turn, so a check that waits ends with its viewer's handshake,
// or the relay. Its zero value is ready.
type lockout struct {
	mu sync.Mutex
	// next is when the next check may run: a wrong one's delay after it.
	next time.Time
	// queue is the checks waiting, in the order they came: the first is
	// the next to run, and each is told on its channel when it becomes
	// the first.
	queue []chan struct{}
}

// check runs try in its turn, once next has passed, and returns what it
// said; a wrong answer (false) holds the next check until delay has
// passed. It returns ctx's error, without running try, when ctx ends
// first.
func (l *lockout) check(ctx context.Context, delay time.Duration, try func() bool) (bool, error) {
	me := make(chan struct{}, 1)
	l.mu.Lock()
	l.queue = append(l.queue, me)
	for {
		var timer *time.Timer
		var due <-chan time.Time
		if l.queue[0] == me {
			wait := time.Until(l.next)
			if wait <= 0 {
				break
			}
			timer = time.NewTimer(wait)
			due = timer.C
		}
		l.mu.Unlock()
		var err error
		select {
		case <-me:
		case <-due:
		case <-ctx.Done():
			err = ctx.Err()
		}
		if timer != nil {
			timer.Stop()
		}
		l.mu.Lock()
		if err != nil {
			l.leave(me)
			l.mu.Unlock()
			return false, err
		}
	}
	ok := try()
	if !ok {
		l.next = time.Now().Add(delay)
	}
	l.leave(me)
	l.mu.Unlock()
	return ok, nil
}

// leave takes me out of the queue, and tells the check that's first now,
// if me was. l.mu is held.
func (l *lockout) leave(me chan struct{}) {
	i := slices.Index(l.queue, me)
	l.queue = slices.Delete(l.queue, i, i+1)
	if i == 0 && len(l.queue) > 0 {
		select {
		case l.queue[0] <- struct{}{}:
		default: // told already, and not yet looked
		}
	}
}

// sleep waits for d, or until ctx ends: false then.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

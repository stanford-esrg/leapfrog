package jsengine

import "context"

// ExecutionSlots bounds how many page sessions hold a runtime (and its JS
// heap) and how many of those are running JavaScript at once.
//
// A session takes a runtime permit, and only then builds its runtime, when it
// starts running scripts; it returns the permit before its completion
// callback. It holds a running slot while its JS runs, but not while waiting
// on fetches of scripts the page injected. A fetch made from a script keeps
// the slot, since re-acquiring it would count against the script's timeout.
//
// A nil *ExecutionSlots does not bound anything.
type ExecutionSlots struct {
	runtimes chan struct{}
	running  chan struct{}
}

// NewExecutionSlots lets at most running sessions run JS at once, out of at
// most runtimes sessions holding a runtime (raised to running if smaller). It
// returns nil, which bounds nothing, when running is not positive.
func NewExecutionSlots(running, runtimes int) *ExecutionSlots {
	if running <= 0 {
		return nil
	}
	if runtimes < running {
		runtimes = running
	}
	return &ExecutionSlots{
		runtimes: make(chan struct{}, runtimes),
		running:  make(chan struct{}, running),
	}
}

// acquireSlot blocks until slots has room or ctx is done, and reports
// whether it took a slot.
func acquireSlot(ctx context.Context, slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *ExecutionSlots) acquireRuntime(ctx context.Context) bool {
	return e == nil || acquireSlot(ctx, e.runtimes)
}

func (e *ExecutionSlots) releaseRuntime() {
	if e != nil {
		<-e.runtimes
	}
}

func (e *ExecutionSlots) acquireRunning(ctx context.Context) bool {
	return e == nil || acquireSlot(ctx, e.running)
}

func (e *ExecutionSlots) releaseRunning() {
	if e != nil {
		<-e.running
	}
}

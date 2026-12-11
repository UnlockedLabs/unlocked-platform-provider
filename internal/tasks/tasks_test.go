package tasks

import (
	"context"
	"sync"
	"testing"
	"time"
)

type fakeJobs struct {
	mu                   sync.Mutex
	sweeps, ticks, calls int
	queued               int
}

func (f *fakeJobs) Sweep(context.Context) { f.mu.Lock(); f.sweeps++; f.mu.Unlock() }

func (f *fakeJobs) ProcessOne(context.Context) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.queued == 0 {
		f.ticks++
		return false
	}
	f.queued--
	return true
}

// TestWorkSchedule checks the first tick sweeps once and applies at most
// perTick operations, and that the next ticks don't sweep
// again within sweepInterval.
func TestWorkSchedule(t *testing.T) {
	tick, sweepInterval = 10*time.Millisecond, time.Hour
	jobs := &fakeJobs{queued: perTick + 5}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Work(ctx, jobs); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		jobs.mu.Lock()
		ticks := jobs.ticks
		jobs.mu.Unlock()
		if ticks >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if jobs.sweeps != 1 {
		t.Fatalf("sweeps = %d, want 1 within the sweep interval", jobs.sweeps)
	}
	if jobs.queued != 0 {
		t.Fatalf("%d operations left, want all applied over the ticks", jobs.queued)
	}
	// The first tick stopped at perTick; the second applied the rest and
	// found the queue empty.
	if jobs.calls < perTick+6 {
		t.Fatalf("ProcessOne calls = %d, want at least %d", jobs.calls, perTick+6)
	}
}

// TestWorkStopsOnCancel checks Work returns once ctx is canceled.
func TestWorkStopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() { Work(ctx, &fakeJobs{}); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Work kept running after cancel")
	}
}

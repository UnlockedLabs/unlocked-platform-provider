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
	checks, queued       int
	departed             int
	hang, hangDeparted   bool
}

func (f *fakeJobs) Sweep(context.Context) { f.mu.Lock(); f.sweeps++; f.mu.Unlock() }

// CheckPlatforms blocks while hang is set, like a platform that doesn't
// answer, until ctx ends.
func (f *fakeJobs) CheckPlatforms(ctx context.Context) {
	f.mu.Lock()
	f.checks++
	hang := f.hang
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
	}
}

// EndDepartedAccess blocks while hangDeparted is set, like a platform that
// doesn't answer, until ctx ends.
func (f *fakeJobs) EndDepartedAccess(ctx context.Context) {
	f.mu.Lock()
	f.departed++
	hang := f.hangDeparted
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
	}
}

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
// perTick operations, that the next ticks don't sweep again within
// sweepInterval, and that due platform checks run each tick.
func TestWorkSchedule(t *testing.T) {
	tick, sweepInterval = 10*time.Millisecond, time.Hour
	jobs := &fakeJobs{queued: perTick + 5}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Work(ctx, jobs); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		jobs.mu.Lock()
		ticks, checks := jobs.ticks, jobs.checks
		jobs.mu.Unlock()
		if ticks >= 3 && checks >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if jobs.sweeps != 1 {
		t.Fatalf("sweeps = %d, want 1 within the sweep interval", jobs.sweeps)
	}
	if jobs.checks < 3 {
		t.Fatalf("checks = %d, want one each tick", jobs.checks)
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

// TestHungCheckDoesNotStallWork checks a connection test that doesn't
// return leaves queued operations running, and Work
// still stops on cancel.
func TestHungCheckDoesNotStallWork(t *testing.T) {
	tick, sweepInterval = 10*time.Millisecond, time.Hour
	jobs := &fakeJobs{hang: true}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Work(ctx, jobs); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		jobs.mu.Lock()
		ticks, checks := jobs.ticks, jobs.checks
		jobs.mu.Unlock()
		if ticks >= 3 && checks == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("ticks, checks = %d, %d: a hung check stalled the worker", ticks, checks)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Work kept running after cancel")
	}
}

// TestHungDepartedSweepDoesNotStallWork checks ending a departed resident's
// access on a platform that doesn't answer leaves queued operations running.
func TestHungDepartedSweepDoesNotStallWork(t *testing.T) {
	tick, sweepInterval = 10*time.Millisecond, time.Hour
	jobs := &fakeJobs{hangDeparted: true, queued: 3}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Work(ctx, jobs); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		jobs.mu.Lock()
		queued, departed := jobs.queued, jobs.departed
		jobs.mu.Unlock()
		if queued == 0 && departed == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("queued, departed = %d, %d: a hung departed sweep stalled the worker", queued, departed)
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Work kept running after cancel")
	}
}

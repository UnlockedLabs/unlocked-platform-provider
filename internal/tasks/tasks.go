// Package tasks is the platform provider's worker (`app worker`): it runs
// handlers.Worker's jobs on their schedule.
package tasks

import (
	"context"
	"sync"
	"time"
)

// Jobs is the work the worker runs. handlers.Worker does it.
type Jobs interface {
	// Sweep recovers interrupted operations and runs the minute's checks.
	Sweep(context.Context)
	// CheckPlatforms runs the platform connection tests that are due.
	CheckPlatforms(context.Context)
	// EndDepartedAccess ends platform access for deleted and moved
	// residents.
	EndDepartedAccess(context.Context)
	// ProcessOne applies one queued operation and reports whether there was
	// one.
	ProcessOne(context.Context) bool
}

// The schedule. Tests shorten it.
var (
	tick          = 5 * time.Second
	sweepInterval = time.Minute
	// perTick caps the operations applied each tick.
	perTick = 10
)

// Work runs jobs until ctx is canceled: each tick it sweeps if a minute has
// passed since the last sweep and applies up to perTick queued operations.
// Platform connection tests run on their own tick beside it, and ending
// departed residents' access each sweepInterval, so a platform slow to
// answer either doesn't hold up queued operations.
func Work(ctx context.Context, jobs Jobs) {
	var wg sync.WaitGroup
	defer wg.Wait()
	wg.Add(2)
	go func() {
		defer wg.Done()
		checkPlatforms(ctx, jobs)
	}()
	go func() {
		defer wg.Done()
		endDepartedAccess(ctx, jobs)
	}()
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	lastSweep := time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if time.Since(lastSweep) > sweepInterval {
				jobs.Sweep(ctx)
				lastSweep = time.Now()
			}
			for n := 0; n < perTick; n++ {
				if !jobs.ProcessOne(ctx) {
					break
				}
			}
		}
	}
}

// checkPlatforms runs due platform connection tests each tick until ctx is
// canceled, so a test asked for by a save runs within seconds.
func checkPlatforms(ctx context.Context, jobs Jobs) {
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			jobs.CheckPlatforms(ctx)
		}
	}
}

// endDepartedAccess ends departed residents' access at once, then each
// sweepInterval until ctx is canceled.
func endDepartedAccess(ctx context.Context, jobs Jobs) {
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		jobs.EndDepartedAccess(ctx)
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
}

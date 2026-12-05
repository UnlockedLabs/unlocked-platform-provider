// Package tasks is the platform provider's worker (`app worker`): it runs
// handlers.Worker's jobs on their schedule.
package tasks

import (
	"context"
	"time"
)

// Jobs is the work the worker runs. handlers.Worker does it.
type Jobs interface {
	// Sweep recovers interrupted operations and runs the minute's checks.
	Sweep(context.Context)
	// RotateSignIns replaces Kolibri sign-in passwords that are due.
	RotateSignIns(context.Context)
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
// passed since the last sweep, replaces due sign-in passwords, and applies up
// to perTick queued operations.
func Work(ctx context.Context, jobs Jobs) {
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
			// A launch's sign-in password is replaced within seconds of
			// being due, not at the next minute's sweep.
			jobs.RotateSignIns(ctx)
			for n := 0; n < perTick; n++ {
				if !jobs.ProcessOne(ctx) {
					break
				}
			}
		}
	}
}

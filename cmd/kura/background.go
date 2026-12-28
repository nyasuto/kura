package main

import (
	"context"
	"sync"
	"time"
)

// startTasks runs the tasks at the same time. They end with ctx, or when stop is
// called, which waits for that.
func startTasks(ctx context.Context, tasks ...func(context.Context)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	for _, task := range tasks {
		running.Go(func() { task(ctx) })
	}
	return func() {
		cancel()
		running.Wait()
	}
}

// every returns a task that calls do after each interval.
func every(interval time.Duration, do func(context.Context)) func(context.Context) {
	return func(ctx context.Context) {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				do(ctx)
			}
		}
	}
}

// nowAndEvery returns a task that calls do at once and after each interval.
func nowAndEvery(interval time.Duration, do func(context.Context)) func(context.Context) {
	return func(ctx context.Context) {
		do(ctx)
		every(interval, do)(ctx)
	}
}

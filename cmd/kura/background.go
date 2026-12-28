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

// every returns a task that calls do at once, and then again after each interval.
func every(interval time.Duration, do func(context.Context)) func(context.Context) {
	return func(ctx context.Context) {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for ctx.Err() == nil {
			do(ctx)
			select {
			case <-ctx.Done():
			case <-ticker.C:
			}
		}
	}
}

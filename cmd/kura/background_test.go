package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestStopWaitsForTasks(t *testing.T) {
	var ended atomic.Int32
	task := func(ctx context.Context) {
		<-ctx.Done()
		time.Sleep(20 * time.Millisecond)
		ended.Add(1)
	}
	stop := startTasks(t.Context(), task, task)
	stop()
	if got := ended.Load(); got != 2 {
		t.Errorf("%d tasks have ended", got)
	}
}

func TestNowAndEveryStartsAtOnce(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), testTimeout)
	defer stop()
	nowAndEvery(time.Hour, func(context.Context) { stop() })(ctx)
	if ctx.Err() != context.Canceled {
		t.Error("nothing was done within", testTimeout)
	}
}

func TestEveryWaitsFirst(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	const interval = 20 * time.Millisecond
	start := time.Now()
	calls := 0
	every(interval, func(context.Context) {
		if calls++; calls == 2 {
			stop()
		}
	})(ctx)
	if passed := time.Since(start); calls != 2 || passed < 2*interval {
		t.Errorf("%d calls after %v", calls, passed)
	}
}

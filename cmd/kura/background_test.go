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

func TestEveryStartsAtOnce(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), testTimeout)
	defer stop()
	every(time.Hour, func(context.Context) { stop() })(ctx)
	if ctx.Err() != context.Canceled {
		t.Error("nothing was done within", testTimeout)
	}
}

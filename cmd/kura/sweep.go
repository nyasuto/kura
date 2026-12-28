package main

import (
	"context"
	"log"

	"github.com/nyasuto/kura/internal/store"
)

// logSweep removes unused contents and logs what it did.
func logSweep(ctx context.Context, sweep func(context.Context) (store.Swept, error), logger *log.Logger) {
	swept, err := sweep(ctx)
	if swept.Contents > 0 {
		logger.Printf("removed %d unused contents (%d bytes)", swept.Contents, swept.Bytes)
	}
	if err != nil && ctx.Err() == nil { // Otherwise shutting down
		logger.Printf("failed to remove unused contents: %v", err)
	}
}

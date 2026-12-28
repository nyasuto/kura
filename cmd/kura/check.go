package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

// runCheck reports damage in a store. It fails if it finds any, or if ctx is done
// before it has looked at everything.
func runCheck(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	dataDir, err := parseCheckConfig(args, stdout)
	if err != nil {
		return err
	}
	report, err := store.CheckDir(ctx, dataDir, func(problem string) { _, _ = fmt.Fprintln(stdout, problem) })
	if err != nil {
		return fmt.Errorf("failed to check the store: %w", err)
	}
	_, _ = fmt.Fprintln(stderr, summarize(report))
	if problems := report.Problems(); problems > 0 {
		return fmt.Errorf("found %d problems", problems)
	}
	return nil
}

func summarize(report store.Report) string {
	return fmt.Sprintf("checked %d records and %d contents (%d bytes): %d problems; %d contents (%d bytes) belong to no object",
		report.Records, report.Contents, report.ContentBytes, report.Problems(), report.Unused, report.UnusedBytes)
}

// checkRegularly checks an open store now and then at every interval until ctx is
// done.
func checkRegularly(ctx context.Context, objects *store.Store, interval time.Duration, logger *log.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		report, err := objects.Check(ctx, func(problem string) { logger.Printf("check: %s", problem) })
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			logger.Printf("failed to check the store: %v", err)
		default:
			logger.Print(summarize(report))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

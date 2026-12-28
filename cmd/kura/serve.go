package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/nyasuto/kura/internal/server"
	"github.com/nyasuto/kura/internal/store"
)

const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 2 * time.Minute
	shutdownTimeout   = 10 * time.Second
	stallTimeout      = time.Minute // Without any progress in the request body
)

// runServe serves the store until ctx is done or the server fails.
func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) (err error) {
	config, err := parseServeConfig(args, stdout)
	if err != nil {
		return err
	}
	logger := log.New(stderr, "", log.LstdFlags)

	objects, err := store.Open(config.dataDir)
	if err != nil {
		return fmt.Errorf("failed to open store: %w", err)
	}
	defer func() {
		if closeErr := objects.Close(); err == nil {
			err = closeErr
		}
	}()
	if objects.IsNew() { // Unexpected if the disk with the objects is not mounted
		logger.Printf("the data directory was empty, starting a new store: %s", config.dataDir)
	}
	if damage := objects.Damage(); damage != nil {
		logger.Printf("WARNING: some objects cannot be used:\n%v", damage)
	}

	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", config.addr)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	logger.Printf("listening on %s", listener.Addr())

	stopTasks := startTasks(ctx,
		nowAndEvery(config.checkInterval, func(ctx context.Context) { logCheck(ctx, objects.Check, logger) }),
		// Not at once: if records were lost while the server was down, there is some
		// time to stop it and to bring them back
		every(config.sweepInterval, func(ctx context.Context) { logSweep(ctx, objects.Sweep, logger) }),
	)
	defer stopTasks() // Before the store is closed

	handler := server.New(objects, server.Config{
		Key: config.key, MaxObject: config.maxObject, StallTimeout: stallTimeout, Logger: logger,
	})
	return serveUntilDone(ctx, listener, handler, objects.Failed(), logger)
}

// serveUntilDone answers requests until ctx is done, and then gives the running
// ones shutdownTimeout to finish. If the store fails, it stops at once. No handler
// is running any more when it returns, so the caller can release what handlers use.
func serveUntilDone(
	ctx context.Context, listener net.Listener, handler http.Handler, storeFailed <-chan struct{}, logger *log.Logger,
) error {
	// No limit for a whole request: a large object may take long on a slow line
	var running sync.WaitGroup // Shutdown and Close do not always wait for handlers
	httpServer := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			running.Add(1)
			defer running.Done()
			handler.ServeHTTP(w, r)
		}),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          logger,
	}
	failed := make(chan error, 1)
	go func() { failed <- httpServer.Serve(listener) }()

	var err error
	select {
	case err = <-failed:
		err = fmt.Errorf("server failed: %w", err)
	case <-storeFailed:
	case <-ctx.Done():
		err = shutDown(httpServer, logger)
	}
	_ = httpServer.Close()
	running.Wait()

	select {
	case <-storeFailed: // Maybe only while shutting down
		// Only a new process can tell from the disk what was stored
		return store.ErrFailed
	default:
		return err
	}
}

// shutDown stops accepting requests and waits for the running ones, but not for
// longer than shutdownTimeout.
func shutDown(httpServer *http.Server, logger *log.Logger) error {
	logger.Print("shutting down")
	deadline, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := httpServer.Shutdown(deadline)
	if errors.Is(err, context.DeadlineExceeded) {
		logger.Print("cutting off requests that are still running")
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to shut down: %w", err)
	}
	return nil
}

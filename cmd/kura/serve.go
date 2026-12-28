package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"time"
)

const (
	readHeaderTimeout = 10 * time.Second
	idleTimeout       = 2 * time.Minute
	shutdownTimeout   = 10 * time.Second
)

// runServe serves the store until ctx is done or the server fails.
func runServe(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	config, err := parseServeConfig(args, stdout)
	if err != nil {
		return err
	}
	logger := log.New(stderr, "", log.LstdFlags)

	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "kura cannot store objects yet", http.StatusNotImplemented)
	})

	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", config.addr)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	logger.Printf("listening on %s", listener.Addr())
	return serveUntilDone(ctx, listener, handler, logger)
}

// serveUntilDone answers requests until ctx is done, and then gives the running
// ones shutdownTimeout to finish.
func serveUntilDone(ctx context.Context, listener net.Listener, handler http.Handler, logger *log.Logger) error {
	// No limit for a whole request: a large object may take long on a slow line
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       idleTimeout,
		ErrorLog:          logger,
	}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()

	select {
	case err := <-failed:
		return fmt.Errorf("server failed: %w", err)
	case <-ctx.Done():
	}
	logger.Print("shutting down")
	deadline, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := server.Shutdown(deadline)
	if errors.Is(err, context.DeadlineExceeded) {
		logger.Print("cutting off requests that are still running")
		err = server.Close()
	}
	if err != nil {
		return fmt.Errorf("failed to shut down: %w", err)
	}
	return nil
}

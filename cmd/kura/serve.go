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
	if damage := objects.Damage(); damage != nil {
		logger.Printf("WARNING: some objects cannot be used:\n%v", damage)
	}

	listener, err := new(net.ListenConfig).Listen(ctx, "tcp", config.addr)
	if err != nil {
		return fmt.Errorf("failed to listen: %w", err)
	}
	logger.Printf("listening on %s", listener.Addr())
	handler := server.New(objects, server.Config{Key: config.key, MaxObject: config.maxObject, Logger: logger})
	return serveUntilDone(ctx, listener, limitStalls(handler, stallTimeout), objects.Failed(), logger)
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

	select {
	case err := <-failed:
		return fmt.Errorf("server failed: %w", err)
	case <-storeFailed:
		// Only a new process can tell from the disk what was stored
		_ = httpServer.Close()
		running.Wait()
		return store.ErrFailed
	case <-ctx.Done():
	}
	logger.Print("shutting down")
	deadline, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	err := httpServer.Shutdown(deadline)
	if errors.Is(err, context.DeadlineExceeded) {
		logger.Print("cutting off requests that are still running")
		err = httpServer.Close()
	}
	running.Wait()
	if err != nil {
		return fmt.Errorf("failed to shut down: %w", err)
	}
	return nil
}

// limitStalls cuts off a client that sends nothing of its request body for the
// given time. Without it such a client holds its connection forever, even if the
// handler does not read the body: net/http reads the rest before it answers.
func limitStalls(handler http.Handler, timeout time.Duration) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body != nil && r.Body != http.NoBody {
			body := &stallingBody{ReadCloser: r.Body, conn: http.NewResponseController(w), timeout: timeout}
			if err := body.extend(); err != nil {
				http.Error(w, "failed to limit the time of the request", http.StatusInternalServerError)
				return
			}
			r.Body = body
		}
		handler.ServeHTTP(w, r)
	})
}

type stallingBody struct {
	io.ReadCloser
	conn    *http.ResponseController
	timeout time.Duration
}

func (b *stallingBody) extend() error {
	return b.conn.SetReadDeadline(time.Now().Add(b.timeout))
}

func (b *stallingBody) Read(p []byte) (int, error) {
	if err := b.extend(); err != nil {
		return 0, err
	}
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		// The handler may take its time now
		if err := b.conn.SetReadDeadline(time.Time{}); err != nil {
			return n, err
		}
	}
	return n, err
}

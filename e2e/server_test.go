package e2e

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// patience is far longer than anything here takes, even on a slow machine.
const patience = time.Minute

// server runs "kura serve" again and again with the same data.
type server struct {
	binary, dataDir, keyFile string
	quiet                    bool // Leave it to the clients to notice mistakes
	fail                     func(format string, args ...any)

	command *exec.Cmd
	logFile *os.File
	logRead chan struct{} // Closed when the log of the command has ended

	mu          sync.Mutex
	addr        string
	runs        int        // Number of starts so far
	interrupted int        // The last run that got a signal
	gaveUp      bool       // There will be no more runs
	changed     *sync.Cond // Signals a change of the above
	swept       int
	checks      int
}

func newServer(binary, dir, key string, fail func(string, ...any)) (*server, error) {
	s := &server{binary: binary, dataDir: filepath.Join(dir, "data"), keyFile: filepath.Join(dir, "key"), fail: fail}
	s.changed = sync.NewCond(&s.mu)
	if err := os.Mkdir(s.dataDir, 0o700); err != nil {
		return nil, err
	}
	var err error
	if s.logFile, err = os.Create(filepath.Join(dir, "log")); err != nil {
		return nil, err
	}
	return s, os.WriteFile(s.keyFile, []byte(key), 0o600)
}

// start returns when the server accepts requests.
func (s *server) start() error {
	listening, err := s.launch()
	if err != nil {
		return err
	}
	select {
	case addr := <-listening:
		s.mu.Lock()
		defer s.mu.Unlock()
		s.addr = addr
		s.runs++
		s.changed.Broadcast()
		return nil
	case <-s.logRead:
		return fmt.Errorf("the server ended at once: %w", s.command.Wait())
	case <-time.After(patience):
		return errors.New("the server does not start")
	}
}

// startAndKill kills the server while it starts, or soon after. No client gets to
// know its address.
func (s *server) startAndKill(after time.Duration) error {
	if _, err := s.launch(); err != nil {
		return err
	}
	time.Sleep(after)
	return s.stop(syscall.SIGKILL)
}

// launch starts the process. The channel gets the address as soon as the server
// listens.
func (s *server) launch() (listening <-chan string, err error) {
	// The intervals are short, so that sweeps and checks meet many changes
	checkInterval := "50ms"
	if s.quiet {
		checkInterval = "24h"
	}
	s.command = exec.Command(s.binary, "serve", "-data", s.dataDir, "-key-file", s.keyFile, "-addr", "127.0.0.1:0",
		"-sweep-interval", "3ms", "-check-interval", checkInterval)
	log, err := s.command.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := s.command.Start(); err != nil {
		return nil, err
	}
	s.logRead = make(chan struct{})
	addr := make(chan string, 1)
	go s.readLog(log, addr)
	return addr, nil
}

var (
	removedLine = regexp.MustCompile(`removed (\d+) unused contents`)
	badLine     = regexp.MustCompile(`check: |WARNING|failed|panic|fatal error`)
)

func (s *server) readLog(log io.Reader, listening chan<- string) {
	defer close(s.logRead)
	for lines := bufio.NewScanner(log); lines.Scan(); {
		line := lines.Text()
		_, _ = fmt.Fprintln(s.logFile, line) // Only for people
		if _, addr, ok := strings.Cut(line, "listening on "); ok {
			listening <- addr
		}
		if !s.quiet && badLine.MatchString(line) {
			s.fail("the server logged: %s", line)
		}
		s.mu.Lock()
		if match := removedLine.FindStringSubmatch(line); match != nil {
			count, _ := strconv.Atoi(match[1])
			s.swept += count
		}
		if strings.Contains(line, " 0 problems; ") {
			s.checks++
		}
		s.mu.Unlock()
	}
}

// stop sends the signal and waits for the end of the process.
func (s *server) stop(signal syscall.Signal) error {
	s.mu.Lock()
	s.interrupted = s.runs
	s.mu.Unlock()
	if s.command == nil || s.command.Process == nil { // It has never started
		return nil
	}
	if err := s.command.Process.Signal(signal); err != nil {
		return err
	}
	<-s.logRead
	err := s.command.Wait()
	if signal == syscall.SIGKILL {
		return nil
	}
	return err
}

// address returns where the server listens, and the number of its run.
func (s *server) address() (addr string, run int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr, s.runs
}

// giveUp tells the clients that the server will not start again.
func (s *server) giveUp() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gaveUp = true
	s.changed.Broadcast()
}

// noAnswer is called by a client that got no answer from a run of the server. It
// returns when that run is over, so that the request can have no effect any more.
func (s *server) noAnswer(run int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.interrupted < run {
		s.fail("there was no answer although the server was running")
		return // Nobody starts another run after a failure
	}
	for s.runs <= run && !s.gaveUp {
		s.changed.Wait()
	}
}

func (s *server) wasInterrupted(run int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.interrupted >= run
}

// check runs "kura check", for which the server must have stopped.
func (s *server) check() error {
	if s.quiet {
		return nil
	}
	output, err := exec.Command(s.binary, "check", "-data", s.dataDir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("kura check: %w: %s", err, bytes.TrimSpace(output))
	}
	return nil
}

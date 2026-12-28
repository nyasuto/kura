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
	logRead chan struct{} // Closed when the log of the command has ended

	mu      sync.Mutex
	addr    string
	started *sync.Cond // Signals a new addr
	runs    int        // Number of starts so far
	swept   int
	checks  int
}

func newServer(binary, dir, key string, fail func(string, ...any)) (*server, error) {
	s := &server{binary: binary, dataDir: filepath.Join(dir, "data"), keyFile: filepath.Join(dir, "key"), fail: fail}
	s.started = sync.NewCond(&s.mu)
	if err := os.Mkdir(s.dataDir, 0o700); err != nil {
		return nil, err
	}
	return s, os.WriteFile(s.keyFile, []byte(key), 0o600)
}

// start returns when the server accepts requests.
func (s *server) start() error {
	// The intervals are short, so that sweeps and checks meet many changes
	checkInterval := "50ms"
	if s.quiet {
		checkInterval = "24h"
	}
	s.command = exec.Command(s.binary, "serve", "-data", s.dataDir, "-key-file", s.keyFile, "-addr", "127.0.0.1:0",
		"-sweep-interval", "3ms", "-check-interval", checkInterval)
	log, err := s.command.StderrPipe()
	if err != nil {
		return err
	}
	if err := s.command.Start(); err != nil {
		return err
	}
	s.logRead = make(chan struct{})
	listening := make(chan string, 1)
	go s.readLog(log, listening)

	select {
	case addr := <-listening:
		s.mu.Lock()
		defer s.mu.Unlock()
		s.addr = addr
		s.runs++
		s.started.Broadcast()
		return nil
	case <-s.logRead:
		return fmt.Errorf("the server ended at once: %w", s.command.Wait())
	case <-time.After(patience):
		return errors.New("the server does not start")
	}
}

var (
	removedLine = regexp.MustCompile(`removed (\d+) unused contents`)
	badLine     = regexp.MustCompile(`check: |WARNING|failed|panic|fatal error`)
)

func (s *server) readLog(log io.Reader, listening chan<- string) {
	defer close(s.logRead)
	for lines := bufio.NewScanner(log); lines.Scan(); {
		line := lines.Text()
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

// waitAfter returns when a later run than the given one has started. Nothing that
// was sent to earlier ones can have an effect any more.
func (s *server) waitAfter(run int) bool {
	timeout := time.AfterFunc(patience, s.started.Broadcast)
	defer timeout.Stop()
	begin := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for s.runs <= run {
		if time.Since(begin) >= patience {
			return false
		}
		s.started.Wait()
	}
	return true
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

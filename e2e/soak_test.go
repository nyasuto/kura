// Package e2e tests the kura program as a whole: clients change objects all the
// time, while the server is killed again and again. In the end, everything that the
// server has confirmed must be there.
//
// A killed process leaves what it has written to the kernel, so a missing sync does
// not show here. The crash tests of package store look for that.
package e2e

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var (
	seedFlag  = flag.Uint64("seed", 0, "seed for the random choices; 0 takes another one each time")
	killsFlag = flag.Int("kills", 15, "how often to kill the server at least")
)

// stats counts what makes a soak meaningful.
type stats struct {
	kills, stops        int
	early               int          // Kills while the server started
	confirmed           atomic.Int64 // Changes with an answer
	unanswered          atomic.Int64 // Changes without one
	happened, forgotten atomic.Int64 // What the clients found out later about unanswered changes of their own objects
	conflicts           atomic.Int64 // Changes refused because another client was faster
	swept, checks       int
}

func (s *stats) foundOut(happened bool) {
	if happened {
		s.happened.Add(1)
	} else {
		s.forgotten.Add(1)
	}
}

// weakness tells what has not happened often enough for a meaningful result.
func (s *stats) weakness(kills int) string {
	var missing []string
	for _, count := range []struct {
		name      string
		got, want int
	}{
		{"kills", s.kills, kills},
		{"kills while starting", s.early, kills / 5},
		{"unanswered changes", int(s.unanswered.Load()), kills},
		{"unanswered changes that happened", int(s.happened.Load()), 2},
		{"unanswered changes that did not happen", int(s.forgotten.Load()), 2},
		{"confirmed changes", int(s.confirmed.Load()), 10 * kills},
		{"conflicts", int(s.conflicts.Load()), kills},
		{"swept contents", s.swept, kills},
		{"checks", s.checks, kills},
	} {
		if count.got < count.want {
			missing = append(missing, fmt.Sprintf("%d of %d %s", count.got, count.want, count.name))
		}
	}
	return strings.Join(missing, ", ")
}

func (s *stats) String() string {
	return fmt.Sprintf("%d kills, %d while starting, %d stops, %d confirmed and %d unanswered changes (%d happened, %d did not), %d conflicts, %d swept contents, %d checks",
		s.kills, s.early, s.stops, s.confirmed.Load(), s.unanswered.Load(), s.happened.Load(), s.forgotten.Load(), s.conflicts.Load(), s.swept, s.checks)
}

// failures collects what is wrong. The first one ends a soak.
type failures struct {
	mu    sync.Mutex
	found []string
	first chan struct{} // Closed with the first one
}

func (f *failures) add(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.found) == 0 {
		close(f.first)
	}
	f.found = append(f.found, fmt.Sprintf(format, args...))
}

func (f *failures) list() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.found)
}

// soak runs the program until it was killed often enough, something is wrong, or
// too much time has passed. If quiet is set, only the clients look for mistakes, and
// not the checks of the program itself.
func soak(t *testing.T, binary string, quiet bool, seed uint64, kills int) (*stats, []string) {
	t.Helper()
	random := func(stream uint64) *rand.Rand { return rand.New(rand.NewPCG(seed, stream)) }
	stats := &stats{}
	failures := &failures{first: make(chan struct{})}
	key := fmt.Sprintf("key-%x", random(0).Uint64()) // Another server on the same port must not accept it
	dir, err := os.MkdirTemp("", "kura-soak-")
	if err != nil {
		t.Fatal(err)
	}
	server, err := newServer(binary, dir, key, failures.add)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = server.stop(syscall.SIGKILL) // Does nothing after a regular end
		_ = server.logFile.Close()
		if (t.Failed() || len(failures.list()) > 0) && !quiet {
			t.Logf("the data and the log are left in %s; the log ends with\n%s", dir, tail(server.logFile.Name(), 20))
		} else if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	}()
	server.quiet = quiet
	if err := server.start(); err != nil {
		t.Fatal(err)
	}
	// Without any record, the server would complain that it cannot sweep
	if got := newConnection(server, key).put("first", nil); got.status != http.StatusCreated {
		t.Fatalf("the first change got status %d", got.status)
	}

	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var own []*ownClient
	var shared []*sharedClient
	sharedObjects := newSharedObjects()
	var running sync.WaitGroup
	start := func(step func(context.Context)) {
		running.Go(func() {
			for ctx.Err() == nil {
				step(ctx)
			}
		})
	}
	for i := range 4 {
		client := newOwnClient(newConnection(server, key), i, random(uint64(100+i)), stats, failures.add)
		own = append(own, client)
		start(func(context.Context) { client.step() })
	}
	for i := range 3 {
		client := newSharedClient(newConnection(server, key), i, random(uint64(200+i)), sharedObjects, stats, failures.add)
		shared = append(shared, client)
		start(client.step)
	}

	interrupt(server, random(1), stats, kills, failures)
	stop()
	running.Wait() // The server is running or was given up, so that no client waits
	if len(failures.list()) > 0 {
		return stats, failures.list()
	}

	verify(server, own, shared, sharedObjects, failures)
	if err := server.stop(syscall.SIGTERM); err != nil {
		failures.add("the server ended with %v", err)
	} else if err := server.check(); err != nil {
		failures.add("%v", err)
	}
	return stats, failures.list()
}

func tail(path string, lines int) string {
	content, err := os.ReadFile(path)
	if err != nil {
		return err.Error()
	}
	all := strings.SplitAfter(string(content), "\n")
	return strings.Join(all[max(0, len(all)-lines-1):], "")
}

// interrupt kills the server and starts it again, until that has happened often
// enough. The server is running when it returns, unless it does not start any more.
func interrupt(server *server, random *rand.Rand, stats *stats, kills int, failures *failures) {
	timeout := time.After(patience + time.Duration(kills)*2*time.Second)
	for round := 1; stats.weakness(kills) != ""; round++ {
		select {
		case <-failures.first:
			return
		case <-timeout:
			return
		case <-time.After(time.Duration(20+random.IntN(300)) * time.Millisecond):
		}
		signal := syscall.SIGKILL
		if round%8 == 0 {
			signal = syscall.SIGTERM
			stats.stops++
		} else {
			stats.kills++
		}
		if err := server.stop(signal); err != nil {
			failures.add("the server ended with %v", err)
		}
		if round%4 == 0 {
			if err := server.check(); err != nil {
				failures.add("%v", err)
			}
		}
		if round%3 == 0 { // A start takes some ten milliseconds, or longer on a slow disk
			stats.early++
			if err := server.startAndKill(time.Duration(random.IntN(60)) * time.Millisecond); err != nil {
				failures.add("%v", err)
			}
		}
		if err := server.start(); err != nil {
			failures.add("%v", err)
			server.giveUp()
			return
		}
		server.mu.Lock()
		stats.swept, stats.checks = server.swept, server.checks
		server.mu.Unlock()
	}
}

// verify compares all objects with what the clients know.
func verify(server *server, own []*ownClient, shared []*sharedClient, objects *sharedObjects, failures *failures) {
	want := map[string]string{"first": etagOf(nil)} // The ETag of every object
	for _, client := range own {
		for _, object := range client.objects {
			client.read(object)
			if object.unknown || len(object.possible) != 1 {
				failures.add("%s cannot be read", object.name)
			} else if content := object.possible[0]; content != gone {
				want[object.name] = etags[content]
			}
		}
	}
	for _, name := range objects.names {
		last, etag, _ := shared[0].read(name)
		if last != "" {
			want[name] = etag
		}
		objects.verify(name, last, shared, failures.add)
	}

	got := shared[0].send(http.MethodGet, "/v1/objects", nil)
	var list struct {
		Objects []struct{ Name, ETag string }
		Next    string
	}
	if err := json.Unmarshal(got.body, &list); err != nil || list.Next != "" {
		failures.add("list got status %d: %v in %s", got.status, err, got.body)
		return
	}
	listed := make(map[string]string)
	for _, object := range list.Objects {
		listed[object.Name] = object.ETag
	}
	if !maps.Equal(listed, want) {
		failures.add("the list has %v, want %v", listed, want)
	}
}

// build compiles the program. The overlay replaces source files, see "go help
// build".
func build(t *testing.T, args ...string) (binary string) {
	t.Helper()
	binary = filepath.Join(t.TempDir(), "kura")
	command := exec.Command("go", append(append([]string{"build", "-o", binary}, args...), "../cmd/kura")...)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, output)
	}
	return binary
}

func seed(t *testing.T) uint64 {
	t.Helper()
	seed := *seedFlag
	if seed == 0 {
		seed = rand.Uint64()
	}
	// The same seed makes the same choices, but the timing is always different
	t.Logf("-seed %d", seed)
	return seed
}

func TestConfirmedChangesSurviveKills(t *testing.T) {
	t.Parallel()
	stats, failures := soak(t, build(t), false, seed(t), *killsFlag)
	t.Log(stats)
	for _, failure := range failures {
		t.Error(failure)
	}
	if weakness := stats.weakness(*killsFlag); weakness != "" && len(failures) == 0 {
		t.Errorf("too weak to tell anything: only %s", weakness)
	}
}

func TestSoakEndsIfTheServerDoesNotStart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
echo >> %[1]s/starts
[ $(wc -l < %[1]s/starts) -gt 3 ] && exit 1
exec %[2]s "$@"
`, dir, build(t))
	binary := filepath.Join(dir, "kura")
	if err := os.WriteFile(binary, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	_, failures := soak(t, binary, true, seed(t), *killsFlag)
	if len(failures) == 0 || !strings.Contains(failures[0], "the server ended at once") {
		t.Errorf("got %q", failures)
	}
	if passed := time.Since(begin); passed > patience/2 {
		t.Errorf("it took %v", passed)
	}
}

func TestSoakWithoutInterruptionsIsTooWeak(t *testing.T) {
	enough := func() *stats {
		s := &stats{kills: 15, early: 3, swept: 15, checks: 15}
		s.confirmed.Store(150)
		s.unanswered.Store(15)
		s.happened.Store(2)
		s.forgotten.Store(2)
		s.conflicts.Store(15)
		return s
	}
	if weakness := enough().weakness(15); weakness != "" {
		t.Errorf("too strict: %s", weakness)
	}
	for name, reduce := range map[string]func(*stats){
		"kills":                       func(s *stats) { s.kills-- },
		"kills while starting":        func(s *stats) { s.early-- },
		"unanswered changes":          func(s *stats) { s.unanswered.Add(-1) },
		"changes that happened":       func(s *stats) { s.happened.Add(-1) },
		"changes that did not happen": func(s *stats) { s.forgotten.Add(-1) },
		"confirmed changes":           func(s *stats) { s.confirmed.Add(-1) },
		"conflicts":                   func(s *stats) { s.conflicts.Add(-1) },
		"swept contents":              func(s *stats) { s.swept-- },
		"checks":                      func(s *stats) { s.checks-- },
	} {
		s := enough()
		reduce(s)
		if weakness := s.weakness(15); !strings.HasSuffix(weakness, name) || strings.Contains(weakness, ", ") {
			t.Errorf("without enough %s: got %q", name, weakness)
		}
	}
}

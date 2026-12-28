package e2e

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// sharedObjects are changed by all clients, always under the condition that nobody
// else was faster. Every content names the one that it replaces, so that the last
// one leads back to all others.
type sharedObjects struct {
	names []string

	mu         sync.Mutex
	writes     map[string]*write // By the name of the content
	successors map[write]string  // The confirmed write for each replaced content
}

type write struct {
	object   string
	previous string // Name of the replaced content, or empty
	result   writeResult
}

// A write whose answer was lost stays unanswered, unless a repeated request tells
// more.

type writeResult string

const (
	unknown   writeResult = "unanswered"
	confirmed writeResult = "confirmed"
	refused   writeResult = "refused"
)

func newSharedObjects() *sharedObjects {
	return &sharedObjects{names: []string{"shared/0", "shared/1"}, writes: make(map[string]*write), successors: make(map[write]string)}
}

func (s *sharedObjects) set(content string, w write, fail func(string, ...any)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writes[content] = &w
	if w.result != confirmed {
		return
	}
	if other, ok := s.successors[w]; ok {
		fail("%s: both %s and %s have replaced %q", w.object, other, content, w.previous)
	}
	s.successors[w] = content
}

// sharedClient changes the shared objects.
type sharedClient struct {
	connection
	number  int
	writes  int // Number of writes so far
	random  *rand.Rand
	objects *sharedObjects
	seen    map[string][]string // For each object the contents that were there, in this order
	version map[string]int      // The latest one of each object that the client has seen
	stats   *stats
	fail    func(format string, args ...any)
}

func newSharedClient(
	c connection, number int, random *rand.Rand, objects *sharedObjects, stats *stats, fail func(string, ...any),
) *sharedClient {
	return &sharedClient{
		connection: c, number: number, random: random, objects: objects,
		seen: make(map[string][]string), version: make(map[string]int), stats: stats, fail: fail,
	}
}

// step makes a change, and repeats it until there is an answer or ctx is done.
func (c *sharedClient) step(ctx context.Context) {
	object := c.objects.names[c.random.IntN(len(c.objects.names))]
	previous, etag, ok := c.read(object)
	if !ok || c.random.IntN(3) > 0 { // Often only watch what the others do
		return
	}
	condition := []string{"If-None-Match", "*"}
	if previous != "" {
		condition = []string{"If-Match", etag}
	}
	c.writes++
	name := fmt.Sprintf("%d-%d", c.number, c.writes)
	content := fmt.Appendf(nil, "%s\n%s\n%s", name, previous, strings.Repeat("x", c.random.IntN(50_000)))
	c.objects.set(name, write{object, previous, unknown}, c.fail)

	for lost := false; ctx.Err() == nil; {
		got := c.put(object, content, condition...)
		c.noteVersion(object, got)
		switch {
		case got.refused:
			continue
		case got.status == 0:
			lost = true
			c.stats.unanswered.Add(1)
			continue // The same request tells what has happened
		case got.status == http.StatusOK, got.status == http.StatusCreated,
			got.status == http.StatusPreconditionFailed && lost && got.etag == etagOf(content): // An earlier try did it
			c.stats.confirmed.Add(1)
			if lost {
				c.stats.foundOut(got.status == http.StatusPreconditionFailed)
			}
			c.objects.set(name, write{object, previous, confirmed}, c.fail)
			c.seen[object] = append(c.seen[object], name)
		case got.status == http.StatusPreconditionFailed:
			c.stats.conflicts.Add(1)
			if !lost { // Otherwise it may have been stored and replaced since
				c.objects.set(name, write{object, previous, refused}, c.fail)
			}
		default:
			c.fail("%s: store got status %d: %s", object, got.status, got.body)
		}
		return
	}
}

// noteVersion looks at the version that every answer about an object has. Going
// back means that something was visible before it was stored for good.
func (c *sharedClient) noteVersion(object string, got answer) {
	if got.version != 0 && got.version < c.version[object] {
		c.fail("%s: version %d came after version %d", object, got.version, c.version[object])
	}
	c.version[object] = max(c.version[object], got.version)
}

// read returns the name of the content in the object, which is empty if there is
// none.
func (c *sharedClient) read(object string) (content, etag string, ok bool) {
	got := c.get(object)
	c.noteVersion(object, got)
	switch got.status {
	case 0:
		return "", "", false
	case http.StatusNotFound:
		if len(c.seen[object]) > 0 {
			c.fail("%s is gone after %s", object, c.seen[object][len(c.seen[object])-1])
		}
		return "", "", true
	case http.StatusOK:
		name, _, _ := bytes.Cut(got.body, []byte("\n"))
		if got.etag != etagOf(got.body) {
			c.fail("%s: %d bytes of %s do not match the ETag %s", object, len(got.body), name, got.etag)
		}
		c.seen[object] = append(c.seen[object], string(name))
		return string(name), got.etag, true
	default:
		c.fail("%s: read got status %d: %s", object, got.status, got.body)
		return "", "", false
	}
}

// verify compares the last content of an object, and all that it leads back to,
// with what the clients have written and seen.
func (s *sharedObjects) verify(object, last string, clients []*sharedClient, fail func(string, ...any)) {
	var history []string
	for name := last; name != ""; name = s.writes[name].previous {
		if s.writes[name] == nil || s.writes[name].object != object {
			fail("%s: nobody has written %q", object, name)
			return
		}
		history = append(history, name)
	}
	slices.Reverse(history)
	position := make(map[string]int, len(history))
	for i, name := range history {
		position[name] = i
	}

	for _, name := range slices.Sorted(maps.Keys(s.writes)) {
		write := s.writes[name]
		_, found := position[name]
		if write.object == object && (write.result == confirmed && !found || write.result == refused && found) {
			fail("%s: the %s write %s after %q, found in the history: %v", object, write.result, name, write.previous, found)
		}
	}
	for _, client := range clients {
		latest := 0
		for _, name := range client.seen[object] {
			i, found := position[name]
			if !found || i < latest {
				fail("%s: client %d saw %s, but not in the order of the history", object, client.number, name)
				break
			}
			latest = i
		}
	}
}

package e2e

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"net/http"
	"slices"
)

// gone stands for no object in the place of the number of a content.
const gone = -1

// contents are what objects are made of. There are only a few, so that objects
// often share them, and that they are often swept and stored again.
var contents = func() [][]byte {
	contents := [][]byte{{}}
	for i, size := range []int{1, 2, 100, 5_000, 5_001, 40_000, 70_000, 300_000} {
		contents = append(contents, bytes.Repeat([]byte{'a' + byte(i)}, size))
	}
	return contents
}()

var etags = func() (etags []string) {
	for _, content := range contents {
		etags = append(etags, etagOf(content))
	}
	return etags
}()

// ownObject is an object that only one client changes. So the client knows what is
// in it, except after a change without an answer.
type ownObject struct {
	name     string
	possible []int // Numbers of the contents that it may have
	pending  int   // The last one, if it is there because of a change without an answer
	unknown  bool  // Whether there was one
	version  int   // The latest one that the client has seen
}

// ownClient changes objects of its own, and compares all answers with what it
// knows.
type ownClient struct {
	connection
	random  *rand.Rand
	objects []*ownObject
	stats   *stats
	fail    func(format string, args ...any)
}

func newOwnClient(c connection, number int, random *rand.Rand, stats *stats, fail func(string, ...any)) *ownClient {
	client := &ownClient{connection: c, random: random, stats: stats, fail: fail}
	for i := range 4 {
		client.objects = append(client.objects, &ownObject{name: fmt.Sprintf("own %d/%d", number, i), possible: []int{gone}})
	}
	return client
}

func (c *ownClient) step() {
	object := c.objects[c.random.IntN(len(c.objects))]
	content := c.random.IntN(len(contents))
	switch c.random.IntN(10) {
	case 0, 1:
		c.read(object)
	case 2:
		c.delete(object)
	case 3: // The start of a content that nobody stores
		c.abort(object.name, bytes.Repeat([]byte{'z'}, 1+c.random.IntN(100_000)))
	case 4, 5:
		c.create(object, content)
	case 6, 7:
		c.replace(object, content)
	default:
		c.store(object, content)
	}
}

// read may be called at any time, because the server that got the last change is
// either still running or gone.
func (c *ownClient) read(o *ownObject) {
	got := c.get(o.name)
	switch got.status {
	case 0:
	case http.StatusNotFound:
		c.learn(o, "read", gone, got)
	case http.StatusOK:
		content := slices.Index(etags, got.etag)
		if content < 0 || !bytes.Equal(got.body, contents[content]) {
			c.fail("%s: read %d bytes with ETag %s, which nobody has stored", o.name, len(got.body), got.etag)
			return
		}
		c.learn(o, "read", content, got)
	default:
		c.unexpected(o, "read", got)
	}
}

func (c *ownClient) store(o *ownObject, content int) {
	got := c.put(o.name, contents[content])
	switch got.status {
	case 0:
		c.lost(o, content, got)
	case http.StatusOK, http.StatusCreated:
		wasGone := got.status == http.StatusCreated
		if !slices.ContainsFunc(o.possible, func(old int) bool { return (old == gone) == wasGone }) {
			c.fail("%s: stored with status %d, but it was %v", o.name, got.status, o.possible)
		}
		c.changed(o, content, got)
	default:
		c.unexpected(o, "store", got)
	}
}

func (c *ownClient) create(o *ownObject, content int) {
	got := c.put(o.name, contents[content], "If-None-Match", "*")
	switch got.status {
	case 0:
		c.lost(o, content, got)
	case http.StatusCreated:
		c.learn(o, "create", gone, answer{})
		c.changed(o, content, got)
	case http.StatusPreconditionFailed:
		if got.etag == "" {
			c.fail("%s: not created, although there is nothing", o.name)
		}
		c.learn(o, "create", slices.Index(etags, got.etag), got)
	default:
		c.unexpected(o, "create", got)
	}
}

func (c *ownClient) replace(o *ownObject, content int) {
	expected := o.possible[c.random.IntN(len(o.possible))]
	if expected == gone {
		expected = 0
	}
	got := c.put(o.name, contents[content], "If-Match", etags[expected])
	switch got.status {
	case 0:
		c.lost(o, content, got)
	case http.StatusOK:
		c.learn(o, "replace", expected, answer{})
		c.changed(o, content, got)
	case http.StatusPreconditionFailed:
		if got.etag == etags[expected] {
			c.fail("%s: not replaced, although the condition is met", o.name)
		}
		current := gone
		if got.etag != "" {
			current = slices.Index(etags, got.etag)
		}
		c.learn(o, "replace", current, got)
	default:
		c.unexpected(o, "replace", got)
	}
}

func (c *ownClient) delete(o *ownObject) {
	got := c.send(http.MethodDelete, objectPath(o.name), nil)
	switch got.status {
	case 0:
		c.lost(o, gone, got)
	case http.StatusNoContent:
		c.changed(o, gone, got)
	default:
		c.unexpected(o, "delete", got)
	}
}

// learn is called when the server has told what is in the object.
func (c *ownClient) learn(o *ownObject, when string, content int, got answer) {
	if !slices.Contains(o.possible, content) {
		c.fail("%s: %s found content %d (ETag %s), but it can only be one of %v (%d is none)", o.name, when, content, got.etag, o.possible, gone)
	}
	if got.version != 0 && got.version < o.version {
		c.fail("%s: %s found version %d after version %d", o.name, when, got.version, o.version)
	}
	o.version = max(o.version, got.version)
	if o.unknown {
		c.stats.foundOut(content == o.pending)
	}
	o.possible, o.unknown = []int{content}, false
}

// changed is called when the server has confirmed a change.
func (c *ownClient) changed(o *ownObject, content int, got answer) {
	if content != gone && (got.etag != etags[content] || got.version <= o.version) {
		c.fail("%s: stored content %d as version %d with ETag %s after version %d", o.name, content, got.version, got.etag, o.version)
	}
	o.version = max(o.version, got.version)
	o.possible, o.unknown = []int{content}, false
	c.stats.confirmed.Add(1)
}

// lost is called when there was no answer to a change.
func (c *ownClient) lost(o *ownObject, content int, got answer) {
	if got.refused {
		return
	}
	if !slices.Contains(o.possible, content) {
		o.possible = append(o.possible, content)
		o.pending, o.unknown = content, true
	}
	c.stats.unanswered.Add(1)
	if !c.server.waitAfter(got.run) {
		c.fail("%s: no answer from a server that is running", o.name)
	}
}

func (c *ownClient) unexpected(o *ownObject, when string, got answer) {
	c.fail("%s: %s got status %d: %s", o.name, when, got.status, got.body)
}

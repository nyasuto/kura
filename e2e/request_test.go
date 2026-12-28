package e2e

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"syscall"
	"time"
)

// answer is what a client knows after a request.
type answer struct {
	status  int // 0 if there was no answer
	etag    string
	version int
	body    []byte

	refused bool // The server did not even get the request
}

// connection sends the requests of one client.
type connection struct {
	server *server
	key    string
	http   *http.Client
}

func newConnection(server *server, key string) connection {
	return connection{server, key, &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: patience}}
}

// send sends a request to the current run of the server. Conditions are pairs of a
// header and its value. If there is no answer, it returns once the next run has
// started, so that the request can have no effect any more.
func (c connection) send(method, path string, body io.Reader, conditions ...string) answer {
	addr, run := c.server.address()
	request, err := http.NewRequest(method, "http://"+addr+path, body)
	if err != nil {
		panic(err) // A mistake in the test
	}
	request.Header.Set("Authorization", "Bearer "+c.key)
	for i := 0; i < len(conditions); i += 2 {
		request.Header.Set(conditions[i], conditions[i+1])
	}
	response, err := c.http.Do(request)
	if err != nil {
		c.server.noAnswer(run)
		return answer{refused: errors.Is(err, syscall.ECONNREFUSED)}
	}
	defer func() { _ = response.Body.Close() }()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		c.server.noAnswer(run)
		return answer{}
	}
	if response.StatusCode == http.StatusUnauthorized && c.server.wasInterrupted(run) {
		c.server.noAnswer(run) // The server of another test has got the port
		return answer{refused: true}
	}
	result := answer{status: response.StatusCode, etag: response.Header.Get("ETag"), body: content}
	_, _ = fmt.Sscan(response.Header.Get("Kura-Version"), &result.version) // Not every answer has one
	return result
}

func (c connection) get(name string) answer {
	return c.send(http.MethodGet, objectPath(name), nil)
}

func (c connection) put(name string, content []byte, conditions ...string) answer {
	return c.send(http.MethodPut, objectPath(name), bytes.NewReader(content), conditions...)
}

// abort begins to store content, but breaks the connection before its end.
func (c connection) abort(name string, content []byte) {
	addr, _ := c.server.address()
	body := io.MultiReader(bytes.NewReader(content), brokenReader{})
	request, err := http.NewRequest(http.MethodPut, "http://"+addr+objectPath(name), body)
	if err != nil {
		panic(err) // A mistake in the test
	}
	request.Header.Set("Authorization", "Bearer "+c.key)
	if len(content)%2 == 0 { // Otherwise the server does not know the length
		request.ContentLength = int64(len(content)) + 1
	}
	if response, err := c.http.Do(request); err == nil {
		_ = response.Body.Close()
	}
}

type brokenReader struct{}

func (brokenReader) Read([]byte) (int, error) {
	time.Sleep(time.Millisecond) // Let the server get what was sent so far
	return 0, errors.New("the connection breaks here")
}

func objectPath(name string) string { return "/v1/objects/" + (&url.URL{Path: name}).EscapedPath() }

func etagOf(content []byte) string { return fmt.Sprintf(`"%x"`, sha256.Sum256(content)) }

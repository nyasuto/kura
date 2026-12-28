package server

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/nyasuto/kura/internal/store"
)

const (
	testKey     = "secret"
	testTimeout = 30 * time.Second // Only reached if something is wrong
	// Reached on purpose, but must not be in the way of a slow computer
	testStallTimeout = 2 * time.Second
)

// testServer is a running server with an empty store.
type testServer struct {
	*httptest.Server
	transport http.RoundTripper // Does not follow redirects, which must not happen
	t         *testing.T
	data      string
	logged    *lockedBuffer
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func newTestServer(t *testing.T, maxObject int64) testServer {
	t.Helper()
	data := t.TempDir()
	s, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	logged := new(lockedBuffer)
	server := httptest.NewServer(New(s, Config{
		Key: testKey, MaxObject: maxObject, StallTimeout: testStallTimeout, Logger: log.New(logged, "", 0),
	}))
	t.Cleanup(server.Close)
	return testServer{Server: server, transport: server.Client().Transport, t: t, data: data, logged: logged}
}

type answer struct {
	status int
	header http.Header
	body   string
}

// do sends a request with the key. Headers are pairs of a name and a value.
func (s testServer) do(method, path string, body io.Reader, headers ...string) answer {
	s.t.Helper()
	request, err := http.NewRequest(method, s.URL+path, body)
	if err != nil {
		s.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+testKey)
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := s.transport.RoundTrip(request)
	if err != nil {
		s.t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	content, err := io.ReadAll(response.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return answer{response.StatusCode, response.Header, string(content)}
}

func (s testServer) put(name, content string, headers ...string) answer {
	s.t.Helper()
	return s.do(http.MethodPut, objectsPath+name, strings.NewReader(content), headers...)
}

func (s testServer) get(name string, headers ...string) answer {
	s.t.Helper()
	return s.do(http.MethodGet, objectsPath+name, nil, headers...)
}

func (a answer) expect(t *testing.T, step string, status int) {
	t.Helper()
	if a.status != status {
		t.Errorf("%s: got status %d (%s), want %d", step, a.status, strings.TrimSpace(a.body), status)
	}
}

// files returns the paths of all files in one of the store's folders.
func (s testServer) files(folder string) []string {
	s.t.Helper()
	var files []string
	err := filepath.WalkDir(filepath.Join(s.data, folder), func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, path)
		}
		return err
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return files
}

const (
	etagOfFirst  = `"a7937b64b8caa58f03721bb6bacf5c78cb235febe0e70b1b84cd99541461a08e"`
	etagOfSecond = `"16367aacb67a4a017c8da8ab95682ccb390863780f7114dda0a0e0c55644c7c4"`
)

func TestLifeOfAnObject(t *testing.T) {
	s := newTestServer(t, 1000)
	const name = "backup/%E8%8D%B7%E7%89%A9%201%3F" // "backup/荷物 1?"

	s.get(name).expect(t, "get before put", http.StatusNotFound)

	created := s.put(name, "first", "Content-Type", "text/plain")
	created.expect(t, "first put", http.StatusCreated)
	if created.header.Get("ETag") != etagOfFirst || created.header.Get("Kura-Version") != "1" {
		t.Errorf("first put: unexpected headers %v", created.header)
	}
	replaced := s.put(name, "second", "Content-Type", "text/plain")
	replaced.expect(t, "second put", http.StatusOK)
	if replaced.header.Get("ETag") != etagOfSecond || replaced.header.Get("Kura-Version") != "2" {
		t.Errorf("second put: unexpected headers %v", replaced.header)
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		got := s.do(method, objectsPath+name, nil)
		got.expect(t, method, http.StatusOK)
		want := map[string]string{
			"ETag": etagOfSecond, "Kura-Version": "2", "Content-Type": "text/plain", "Content-Length": "6",
			"X-Content-Type-Options": "nosniff",
		}
		for header, value := range want {
			if got.header.Get(header) != value {
				t.Errorf("%s: header %s is %q, want %q", method, header, got.header.Get(header), value)
			}
		}
		if method == http.MethodGet && got.body != "second" {
			t.Errorf("got body %q", got.body)
		}
	}

	s.get(name, "If-None-Match", etagOfSecond).expect(t, "get of a known content", http.StatusNotModified)
	s.get(name, "If-None-Match", etagOfFirst).expect(t, "get of a new content", http.StatusOK)

	part := s.get(name, "Range", "bytes=1-3")
	part.expect(t, "get of a part", http.StatusPartialContent)
	if part.body != "eco" || part.header.Get("Content-Range") != "bytes 1-3/6" {
		t.Errorf("got part %q with headers %v", part.body, part.header)
	}

	for range 2 {
		s.do(http.MethodDelete, objectsPath+name, nil).expect(t, "delete", http.StatusNoContent)
	}
	s.get(name).expect(t, "get after delete", http.StatusNotFound)
	s.put(name, "first").expect(t, "put after delete", http.StatusCreated)
	if got := s.get(name); got.header.Get("Kura-Version") != "4" || got.header.Get("Content-Type") != defaultType {
		t.Errorf("after coming back: unexpected headers %v", got.header)
	}
}

func TestConditions(t *testing.T) {
	const absent = `"0000000000000000000000000000000000000000000000000000000000000000"`
	tests := []struct {
		name          string
		method        string
		header, value string
		want          int
	}{
		{"create existing", http.MethodPut, "If-None-Match", "*", http.StatusPreconditionFailed},
		{"replace expected", http.MethodPut, "If-Match", etagOfFirst, http.StatusOK},
		{"replace something else", http.MethodPut, "If-Match", absent, http.StatusPreconditionFailed},
		{"delete expected", http.MethodDelete, "If-Match", etagOfFirst, http.StatusNoContent},
		{"delete something else", http.MethodDelete, "If-Match", absent, http.StatusPreconditionFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, 1000)
			s.put("a", "first").expect(t, "preparation", http.StatusCreated)

			got := s.do(tt.method, objectsPath+"a", strings.NewReader("second"), tt.header, tt.value)
			got.expect(t, tt.name, tt.want)
			if tt.want != http.StatusPreconditionFailed {
				return
			}
			if got.header.Get("ETag") != etagOfFirst || got.header.Get("Kura-Version") != "1" {
				t.Errorf("the refusal does not tell what is there: %v", got.header)
			}
			if now := s.get("a"); now.body != "first" {
				t.Errorf("changed to %q", now.body)
			}
		})
	}
}

func TestConditionOnMissingObject(t *testing.T) {
	s := newTestServer(t, 1000)
	got := s.put("a", "first", "If-Match", etagOfFirst)
	got.expect(t, "replace", http.StatusPreconditionFailed)
	if got.header.Get("ETag") != "" {
		t.Errorf("the refusal claims that something is there: %v", got.header)
	}
	s.put("a", "first", "If-None-Match", "*").expect(t, "create", http.StatusCreated)
	// The answer was lost, and the client asks again
	got = s.put("a", "first", "If-None-Match", "*")
	got.expect(t, "repeated create", http.StatusPreconditionFailed)
	if got.header.Get("ETag") != etagOfFirst {
		t.Errorf("the client cannot tell that its content is there: %v", got.header)
	}
}

func TestOnlyOneConcurrentCreationSucceeds(t *testing.T) {
	s := newTestServer(t, 1000)
	const writers = 40
	results := make([]answer, writers)
	var group sync.WaitGroup
	for i := range writers {
		group.Go(func() { results[i] = s.put("a", fmt.Sprint(i), "If-None-Match", "*") })
	}
	group.Wait()

	created := 0
	for i, result := range results {
		if result.status == http.StatusCreated {
			created++
			if got := s.get("a"); got.body != fmt.Sprint(i) {
				t.Errorf("writer %d succeeded, but the content is %q", i, got.body)
			}
			continue
		}
		result.expect(t, fmt.Sprintf("writer %d", i), http.StatusPreconditionFailed)
	}
	if created != 1 {
		t.Errorf("%d creations succeeded", created)
	}
}

func TestRefusedHeaders(t *testing.T) {
	const digestOfFirst = "sha-256=:p5N7ZLjKpY8Dchu2us9ceMsjX+vg5wsbhM2ZVBRhoI4=:"
	tests := []struct {
		name          string
		header, value string
		want          int
	}{
		{"right digest", "Content-Digest", digestOfFirst, http.StatusCreated},
		{"right digest among others", "Content-Digest", "sha-512=:AAAA:, " + digestOfFirst, http.StatusCreated},
		{"wrong digest", "Content-Digest", "sha-256=:AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=:", http.StatusBadRequest},
		{"digest that cannot be checked", "Content-Digest", "sha-512=:AAAA:", http.StatusBadRequest},
		{"malformed digest", "Content-Digest", "sha-256=" + strings.Trim(etagOfFirst, `"`), http.StatusBadRequest},
		{"creation condition with ETag", "If-None-Match", etagOfFirst, http.StatusBadRequest},
		{"weak ETag", "If-Match", "W/" + etagOfFirst, http.StatusBadRequest},
		{"ETag without quotation marks", "If-Match", strings.Trim(etagOfFirst, `"`), http.StatusBadRequest},
		{"list of ETags", "If-Match", etagOfFirst + ", " + etagOfSecond, http.StatusBadRequest},
		{"date condition", "If-Unmodified-Since", "Mon, 28 Dec 2026 00:00:00 GMT", http.StatusBadRequest},
		{"part of an object", "Content-Range", "bytes 0-4/10", http.StatusBadRequest},
		{"compressed", "Content-Encoding", "gzip", http.StatusUnsupportedMediaType},
		{"not compressed", "Content-Encoding", "identity", http.StatusCreated},
		{"digest under another name", "Repr-Digest", digestOfFirst, http.StatusBadRequest},
		{"type that is not ASCII", "Content-Type", "text/荷物", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, 1000)
			s.put("a", "first", tt.header, tt.value).expect(t, tt.name, tt.want)
			if tt.want != http.StatusCreated {
				s.get("a").expect(t, "get after refusal", http.StatusNotFound)
			}
		})
	}
	s := newTestServer(t, 1000)
	s.put("a", "first", "If-Match", etagOfFirst, "If-None-Match", "*").expect(t, "two conditions", http.StatusBadRequest)
	s.do(http.MethodDelete, objectsPath+"a", nil, "If-None-Match", "*").expect(t, "delete if absent", http.StatusBadRequest)
}

// The client of net/http does not send these.
func TestRefusedRawRequests(t *testing.T) {
	tests := []struct {
		name, version, rest string
		want                int
	}{
		{"empty object", "1.1", "Content-Length: 0\r\n", http.StatusCreated},
		{"no length", "1.1", "", http.StatusLengthRequired},
		{"no length in HTTP/1.0", "1.0", "", http.StatusLengthRequired},
		{"chunks in HTTP/1.0", "1.0", "Transfer-Encoding: chunked\r\n", http.StatusLengthRequired},
		{"condition twice", "1.1", "Content-Length: 0\r\nIf-None-Match: *\r\nIf-None-Match: *\r\n", http.StatusBadRequest},
		{"coding in the second line", "1.1",
			"Content-Length: 0\r\nContent-Encoding: identity\r\nContent-Encoding: gzip\r\n", http.StatusUnsupportedMediaType},
		{"range in the second line", "1.1",
			"Content-Length: 0\r\nContent-Range:\r\nContent-Range: bytes 0-4/10\r\n", http.StatusBadRequest},
		{"digest after the content", "1.1",
			"Expect: 100-continue\r\nTransfer-Encoding: chunked\r\nTrailer: Content-Digest\r\n", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestServer(t, 1000)
			if got := s.raw("PUT " + objectsPath + "a HTTP/" + tt.version + "\r\n" + tt.rest); got != tt.want {
				t.Errorf("got status %d, want %d", got, tt.want)
			}
		})
	}
}

func TestServerWithoutKeyRefusesEverything(t *testing.T) {
	request := httptest.NewRequest(http.MethodGet, objectsPath+"a", nil)
	request.Header.Set("Authorization", "Bearer ")
	recorder := httptest.NewRecorder()
	New(nil, Config{}).ServeHTTP(recorder, request)
	if recorder.Code != http.StatusUnauthorized {
		t.Errorf("got status %d", recorder.Code)
	}
}

func TestKeyIsRequired(t *testing.T) {
	s := newTestServer(t, 1000)
	s.put("a", "first").expect(t, "put", http.StatusCreated)
	for _, value := range []string{"", testKey, "Bearer", "Bearer ", "Bearer wrong", "Bearer " + testKey + "x", "Basic " + testKey} {
		for _, path := range []string{"/", objectsPath + "a", objectsPath + "a//b"} {
			for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
				got := s.do(method, path, nil, "Authorization", value)
				got.expect(t, fmt.Sprintf("%s %s with %q", method, path, value), http.StatusUnauthorized)
			}
		}
	}
	if got := s.get("a", "Authorization", "bearer "+testKey); got.body != "first" {
		t.Errorf("after requests without the key: got %d, %q", got.status, got.body)
	}
}

func TestUnusableNames(t *testing.T) {
	s := newTestServer(t, 1000)
	names := []string{
		"", "a//b", "a%2F%2Fb", "/a", "a/", "a%2F",
		".", "%2E", "a/./b", "a/%2e/b", "..", "%2E%2E", "a/../b", "a/%2E./b", "a%2F..%2Fb",
		"a%00b", "a%0Ab", "a%7Fb", "a%C2%85b", "a%FFb",
		strings.Repeat("x", 1025), strings.Repeat("%E3%81%82", 342),
		"a?b", "a?",
	}
	for _, name := range names {
		for _, method := range []string{http.MethodPut, http.MethodGet, http.MethodHead, http.MethodDelete} {
			// Not the client of net/http, which might tidy up the path
			if got := s.raw(method + " " + objectsPath + name + " HTTP/1.1\r\nContent-Length: 0\r\n"); got != http.StatusBadRequest {
				t.Errorf("%s %.40q: got status %d, want 400", method, name, got)
			}
		}
	}
	if files := s.files("names"); len(files) > 0 {
		t.Errorf("something was stored: %q", files)
	}
}

// raw sends the start of a request as it is, the key and the whole body, and then
// returns the status of the answer.
func (s testServer) raw(start string, body ...byte) int {
	s.t.Helper()
	conn := s.dial()
	defer func() { _ = conn.Close() }()
	request := start + "Host: kura\r\nAuthorization: Bearer " + testKey + "\r\n\r\n"
	if _, err := conn.Write(append([]byte(request), body...)); err != nil {
		s.t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return response.StatusCode // Leaving the body, which HEAD does not have
}

func (s testServer) dial() net.Conn {
	s.t.Helper()
	conn, err := net.Dial("tcp", s.Listener.Addr().String())
	if err != nil {
		s.t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(testTimeout))
	return conn
}

func TestOtherPathsAndMethods(t *testing.T) {
	s := newTestServer(t, 1000)
	for _, path := range []string{"/", "/v1/objects", "/v1", "/v2/objects/a", "//v1/objects/a", "/x/../v1/objects/a"} {
		s.do(http.MethodPut, path, nil).expect(t, path, http.StatusNotFound)
	}
	got := s.do(http.MethodPost, objectsPath+"a", nil)
	got.expect(t, "POST", http.StatusMethodNotAllowed)
	if got.header.Get("Allow") != "GET, HEAD, PUT, DELETE" {
		t.Errorf("Allow is %q", got.header.Get("Allow"))
	}
}

func TestSizeLimit(t *testing.T) {
	s := newTestServer(t, 5)
	s.put("a", "12345").expect(t, "at the limit", http.StatusCreated)
	s.put("a", "123456").expect(t, "above the limit", http.StatusRequestEntityTooLarge)
	// Sent in chunks, so that the size is not announced
	unannounced := io.MultiReader(strings.NewReader("123"), strings.NewReader("456"))
	s.do(http.MethodPut, objectsPath+"a", unannounced).expect(t, "above the limit, in chunks", http.StatusRequestEntityTooLarge)
	if got := s.get("a"); got.body != "12345" {
		t.Errorf("got %q", got.body)
	}
	if left := s.files("tmp"); len(left) > 0 {
		t.Errorf("unfinished files: %q", left)
	}
}

func TestRefusedPutDoesNotAskForTheContent(t *testing.T) {
	s := newTestServer(t, 1000)
	s.put("a", "first").expect(t, "preparation", http.StatusCreated)
	tests := []struct {
		name, header string
		length       int
		want         int
	}{
		{"condition", "If-None-Match: *\r\n", 100, http.StatusPreconditionFailed},
		{"size", "", 1001, http.StatusRequestEntityTooLarge},
		{"accepted", "", 6, http.StatusContinue},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := fmt.Sprintf("PUT %sa HTTP/1.1\r\nExpect: 100-continue\r\nContent-Length: %d\r\n%s", objectsPath, tt.length, tt.header)
			if got := s.raw(start); got != tt.want {
				t.Errorf("got status %d, want %d", got, tt.want)
			}
		})
	}
}

func TestRefusalReachesClientsThatSendEverythingFirst(t *testing.T) {
	const size = 10 << 20 // More than fits into the buffers of the connection
	s := newTestServer(t, size)
	s.put("a", "first").expect(t, "preparation", http.StatusCreated)
	tests := []struct {
		name, target, header string
		want                 int
	}{
		{"condition", "a", "If-None-Match: *\r\n", http.StatusPreconditionFailed},
		{"header", "a", "Content-Encoding: gzip\r\n", http.StatusUnsupportedMediaType},
		{"name", "a//b", "", http.StatusBadRequest},
		{"query", "a?b", "", http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := fmt.Sprintf("PUT %s%s HTTP/1.1\r\nContent-Length: %d\r\n%s", objectsPath, tt.target, size, tt.header)
			if got := s.raw(start, make([]byte, size)...); got != tt.want {
				t.Errorf("got status %d, want %d", got, tt.want)
			}
		})
	}
}

func TestCutOffUploadLeavesNothing(t *testing.T) {
	s := newTestServer(t, 1<<20)
	for name, start := range map[string]string{
		"announced size": "Content-Length: 1000\r\n\r\npart of it",
		"chunked":        "Transfer-Encoding: chunked\r\n\r\n5\r\nfirst\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			conn := s.dial()
			_, _ = io.WriteString(conn, "PUT "+objectsPath+"a HTTP/1.1\r\nHost: kura\r\nAuthorization: Bearer "+testKey+"\r\n"+start)
			waitFor(t, "the upload to start", func() bool { return len(s.files("tmp")) == 1 })
			_ = conn.Close()
			waitFor(t, "the unfinished file to go", func() bool { return len(s.files("tmp")) == 0 })
			s.get("a").expect(t, "get", http.StatusNotFound)
		})
	}
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(testTimeout); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain for %s", what)
		}
	}
}

func TestMemoryDoesNotGrowWithTheObject(t *testing.T) {
	const size, limit = 128 << 20, 16 << 20
	s := newTestServer(t, size)
	runtime.GC() // Do not count what other tests have left behind

	ctx, stop := context.WithCancel(t.Context())
	peak := make(chan uint64)
	go func() {
		var highest uint64
		for ctx.Err() == nil {
			var stats runtime.MemStats
			runtime.ReadMemStats(&stats)
			highest = max(highest, stats.HeapAlloc)
			time.Sleep(time.Millisecond)
		}
		peak <- highest
	}()

	request, err := http.NewRequest(http.MethodPut, s.URL+objectsPath+"a", io.LimitReader(zeros{}, size))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+testKey)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	request.Method, request.Body = http.MethodGet, nil
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	received, err := io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if received != size || err != nil {
		t.Errorf("received %d bytes, %v", received, err)
	}

	stop()
	if highest := <-peak; highest > limit {
		t.Errorf("the heap grew to %d MiB", highest>>20)
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestDescribeError(t *testing.T) {
	secret := errors.New("/data/names/ab/abcd")
	tests := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: %w", store.ErrNoSpace, syscall.ENOSPC), http.StatusInsufficientStorage},
		{fmt.Errorf("%w: %w", store.ErrDamaged, secret), http.StatusInternalServerError},
		{fmt.Errorf("%w: %w", store.ErrFailed, secret), http.StatusInternalServerError},
		{fmt.Errorf("%w: %w", store.ErrBody, os.ErrDeadlineExceeded), http.StatusRequestTimeout},
		{secret, http.StatusInternalServerError},
	}
	for _, tt := range tests {
		status, message := describeError(tt.err)
		if status != tt.want || message == "" || strings.Contains(message, "/data") {
			t.Errorf("%v: got %d, %q, want %d without details", tt.err, status, message, tt.want)
		}
	}
}

func TestServerErrorsAreLogged(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var logged bytes.Buffer
	handler := &server{store: s, config: Config{Logger: log.New(&logged, "", 0)}}
	request := httptest.NewRequest(http.MethodGet, objectsPath+"a%0Ab", nil)

	handler.answerError(httptest.NewRecorder(), request, store.ErrNotFound)
	if logged.Len() > 0 {
		t.Errorf("logged a mistake of the client: %s", logged.String())
	}
	handler.answerError(httptest.NewRecorder(), request, errors.New("disk trouble"))
	if got := logged.String(); !strings.Contains(got, "disk trouble") || strings.Count(got, "\n") != 1 {
		t.Errorf("logged %q", got)
	}
}

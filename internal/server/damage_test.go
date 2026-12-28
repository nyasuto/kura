package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// damage changes one byte in the middle of the only content in the store.
func (s testServer) damage() {
	s.t.Helper()
	files := s.files("blobs")
	if len(files) != 1 {
		s.t.Fatalf("got contents %q, want one", files)
	}
	content, err := os.ReadFile(files[0])
	if err != nil {
		s.t.Fatal(err)
	}
	content[len(content)/2] ^= 1
	if err := os.WriteFile(files[0], content, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

// receive gets the object "a", which may break off, and returns the status and the
// number of bytes received. It fails if that is less than announced.
func (s testServer) receive(headers ...string) (status int, received int64, err error) {
	s.t.Helper()
	request, err := http.NewRequest(http.MethodGet, s.URL+objectsPath+"a", nil)
	if err != nil {
		s.t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+testKey)
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := s.transport.RoundTrip(request)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = response.Body.Close() }()
	received, err = io.Copy(io.Discard, response.Body)
	return response.StatusCode, received, err
}

func TestDamagedContentIsNotDelivered(t *testing.T) {
	for _, size := range []int{1, 5000, 1 << 20} {
		s := newTestServer(t, 1<<20)
		s.put("a", strings.Repeat("x", size)).expect(t, "put", http.StatusCreated)
		s.damage()
		whole := map[string][]string{
			"plain":              nil,
			"range of all":       {"Range", "bytes=0-"},
			"range to the end":   {"Range", fmt.Sprintf("bytes=0-%d", size-1)},
			"outdated condition": {"Range", "bytes=0-0", "If-Range", etagOfFirst},
			"several ranges":     {"Range", "bytes=1-,0-0"},
		}
		for name, headers := range whole {
			if status, received, err := s.receive(headers...); err == nil || received >= int64(size) {
				t.Errorf("%d bytes, %s: received %d bytes with status %d", size, name, received, status)
			}
		}
	}
}

// Clients like wget do this on their own after a broken connection.
func TestContinuedDownloadOfDamagedContentFails(t *testing.T) {
	const size = 1 << 20
	s := newTestServer(t, size)
	s.put("a", strings.Repeat("x", size)).expect(t, "put", http.StatusCreated)
	s.damage()
	_, received, err := s.receive()
	for range 3 {
		if err == nil {
			t.Fatal("the download is complete")
		}
		var more int64
		_, more, err = s.receive("Range", fmt.Sprintf("bytes=%d-", received))
		received += more
	}
	if received >= size {
		t.Errorf("received %d of %d bytes", received, size)
	}
	if logged := s.logged.String(); strings.Count(logged, "does not match its hash") != 4 {
		t.Errorf("logged %q", logged)
	}
}

func TestSeveralRangesGetTheWholeObject(t *testing.T) {
	s := newTestServer(t, 1000)
	s.put("a", "first").expect(t, "put", http.StatusCreated)
	if got := s.get("a", "Range", "bytes=1-,0-0"); got.status != http.StatusOK || got.body != "first" {
		t.Errorf("got status %d, %q", got.status, got.body)
	}
}

// This is a known limit, which the README mentions.
func TestPartOfDamagedContentIsDelivered(t *testing.T) {
	s := newTestServer(t, 1000)
	s.put("a", "0123456789").expect(t, "put", http.StatusCreated)
	s.damage()
	if status, received, err := s.receive("Range", "bytes=0-2"); status != http.StatusPartialContent || received != 3 {
		t.Errorf("got status %d and %d bytes, %v", status, received, err)
	}
}

func TestMissingContentIsAServerError(t *testing.T) {
	s := newTestServer(t, 1000)
	s.put("a", "first").expect(t, "put", http.StatusCreated)
	if err := os.Remove(s.files("blobs")[0]); err != nil {
		t.Fatal(err)
	}
	s.get("a").expect(t, "GET", http.StatusInternalServerError)
	s.do(http.MethodHead, objectsPath+"a", nil).expect(t, "HEAD", http.StatusInternalServerError)
	s.put("a", "first").expect(t, "repair", http.StatusOK)
	s.get("a").expect(t, "GET after the repair", http.StatusOK)
}

// TestBehindNginx checks that the promises also hold for clients of a proxy.
func TestBehindNginx(t *testing.T) {
	path, err := exec.LookPath("nginx")
	if err != nil {
		if os.Getenv("KURA_REQUIRE_NGINX") != "" {
			t.Fatal(err)
		}
		t.Skip("nginx is not installed")
	}
	for _, buffering := range []string{"on", "off"} {
		t.Run("buffering "+buffering, func(t *testing.T) {
			const size = 3 << 20 // More than nginx keeps in memory
			s := newTestServer(t, size)
			direct := s
			s.transport = startNginx(t, path, s.URL, buffering)

			content := strings.Repeat("x", size)
			created := s.put("a", content, "If-None-Match", "*")
			created.expect(t, "put", http.StatusCreated)
			again := s.put("a", content, "If-None-Match", "*")
			again.expect(t, "repeated put", http.StatusPreconditionFailed)
			if etag := again.header.Get("ETag"); etag == "" || etag != created.header.Get("ETag") {
				t.Errorf("the refusal has the ETag %q instead of %q", etag, created.header.Get("ETag"))
			}
			if got := s.get("a"); got.body != content {
				t.Errorf("received %d different bytes", len(got.body))
			}
			s.put("b%2F%2Fc", "x").expect(t, "unusable name", http.StatusBadRequest)
			s.put("b//c", "x").expect(t, "unusable name that nginx could tidy up", http.StatusBadRequest)

			s.damage()
			status, received, err := s.receive()
			if err == nil && status < 500 || received >= size {
				t.Errorf("received %d bytes of a damaged content with status %d, %v", received, status, err)
			}
			if _, _, err := direct.receive(); err == nil {
				t.Error("the content is not damaged, so the test shows nothing")
			}
		})
	}
}

// startNginx starts a proxy with the settings that the README recommends, and
// returns the way to it. It listens on a socket, because a port could be taken.
func startNginx(t *testing.T, path, upstream, buffering string) http.RoundTripper {
	t.Helper()
	dir := t.TempDir()
	socket := filepath.Join(dir, "socket")
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, location, _ := strings.Cut(string(readme), "```nginx\n")
	location, _, _ = strings.Cut(location, "```")
	for old, replacement := range map[string]string{
		"http://127.0.0.1:8090;": upstream + ";",
		"proxy_buffering off;":   "proxy_buffering " + buffering + ";",
	} {
		if !strings.Contains(location, old) {
			t.Fatalf("the nginx settings in the README do not contain %q", old)
		}
		location = strings.Replace(location, old, replacement, 1)
	}
	config := fmt.Sprintf(`
daemon off;
master_process off;
pid %[1]s/pid;
error_log stderr;
events {}
http {
	access_log off;
	client_body_temp_path %[1]s/body;
	proxy_temp_path %[1]s/proxy;
	fastcgi_temp_path %[1]s/fastcgi;
	uwsgi_temp_path %[1]s/uwsgi;
	scgi_temp_path %[1]s/scgi;
	server {
		listen unix:%[2]s;
		%[3]s
	}
}
`, dir, socket, location)
	file := filepath.Join(dir, "nginx.conf")
	if err := os.WriteFile(file, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	command := exec.Command(path, "-e", "stderr", "-p", dir, "-c", file)
	command.Stderr = &log
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = command.Wait()
		if t.Failed() {
			t.Logf("nginx: %s", log.String())
		}
	})
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}
	waitFor(t, "nginx to listen", func() bool {
		conn, err := dial(t.Context(), "", "")
		if err == nil {
			_ = conn.Close()
		}
		return err == nil
	})
	transport := &http.Transport{DialContext: dial}
	t.Cleanup(transport.CloseIdleConnections)
	return transport
}

func TestReadingEndsWhenTheClientIsGone(t *testing.T) {
	s := newTestServer(t, 1000)
	s.put("a", "first").expect(t, "put", http.StatusCreated)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, objectsPath+"a", nil)
	request.Header.Set("Authorization", "Bearer "+testKey)
	response := httptest.NewRecorder()
	defer func() {
		if err, _ := recover().(error); !errors.Is(err, http.ErrAbortHandler) || response.Body.Len() > 0 || s.logged.String() != "" {
			t.Errorf("got %q, logged %q", response.Body, s.logged)
		}
	}()
	s.Config.Handler.ServeHTTP(response, request)
}

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testServer(t *testing.T, cfg Config) *server {
	t.Helper()
	off := false
	cfg.AccessLog = &off
	s, err := newServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestFileServer(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".secret"), []byte("no"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, Config{Root: root})

	for _, tc := range []struct {
		path string
		want int
	}{
		{"/hello.txt", http.StatusOK},
		{"/.secret", http.StatusNotFound},
		{"/../hello.txt", http.StatusOK}, // cleaned to /hello.txt
		{"/missing", http.StatusNotFound},
		{"/", http.StatusNotFound}, // no index.html, browse off
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.want)
		}
	}
}

func TestReverseProxyStripPrefix(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Upstream-Path", r.URL.Path)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer upstream.Close()

	s := testServer(t, Config{Routes: []Route{
		{Path: "/api/", Proxy: upstream.URL, StripPrefix: true},
	}})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/things", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusTeapot)
	}
	if got := rec.Header().Get("X-Upstream-Path"); got != "/things" {
		t.Errorf("upstream path = %q, want /things", got)
	}
}

func TestBasicAuth(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("s3cret"))
	s := testServer(t, Config{
		Root: root,
		BasicAuth: &BasicAuth{
			Username: "alice",
			Password: "sha256:" + hex.EncodeToString(digest[:]),
		},
	})

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no credentials: status = %d, want 401", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") == "" {
		t.Error("missing WWW-Authenticate header")
	}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetBasicAuth("alice", "wrong")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password: status = %d, want 401", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.SetBasicAuth("alice", "s3cret")
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("correct password: status = %d, want 200", rec.Code)
	}
}

// The README / CI smoke-test combination: -root plus -proxy plus
// -auth must serve files at "/" as well as proxying the prefix.
func TestProxyFlagKeepsFileServer(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("upstream:" + r.URL.Path))
	}))
	defer upstream.Close()

	proxyRoute, err := parseProxyFlag("/api/=" + upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg := ensureDefaultFileRoute(Config{
		Root:      root,
		BasicAuth: &BasicAuth{Username: "alice", Password: "s3cret"},
		Routes:    []Route{proxyRoute},
	})
	s := testServer(t, cfg)

	for _, tc := range []struct{ path, wantBody string }{
		{"/", "hello"},
		{"/api/index.html", "upstream:/index.html"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.SetBasicAuth("alice", "s3cret")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != tc.wantBody {
			t.Errorf("GET %s = %d %q, want 200 %q", tc.path, rec.Code, rec.Body.String(), tc.wantBody)
		}
	}

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET / without credentials = %d, want 401", rec.Code)
	}
}

// A directory requested without a trailing slash must redirect to
// the slash form, or relative links in index.html and listings
// resolve against the parent directory.
func TestDirectoryRedirect(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "index.html"), []byte("sub"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := testServer(t, Config{Root: root})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub", nil))
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/sub/" {
		t.Errorf("GET /sub = %d Location %q, want 301 /sub/", rec.Code, rec.Header().Get("Location"))
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sub/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "sub" {
		t.Errorf("GET /sub/ = %d %q, want 200 sub", rec.Code, rec.Body.String())
	}

	// With strip_prefix, the redirect must keep the route prefix.
	s = testServer(t, Config{Routes: []Route{
		{Path: "/files/", Root: root, StripPrefix: true},
	}})
	for _, tc := range []struct{ path, want string }{
		{"/files", "/files/"},
		{"/files/sub", "/files/sub/"},
	} {
		rec = httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != tc.want {
			t.Errorf("GET %s = %d Location %q, want 301 %s", tc.path, rec.Code, rec.Header().Get("Location"), tc.want)
		}
	}
}

// An empty password must be a startup error, not a credential anyone
// can guess: {"username": "alice"} with no password field would
// otherwise accept alice with an empty password.
func TestBasicAuthRequiresPassword(t *testing.T) {
	off := false
	for _, cfg := range []Config{
		{AccessLog: &off, BasicAuth: &BasicAuth{Username: "alice"}},
		{AccessLog: &off, Routes: []Route{
			{Path: "/", BasicAuth: &BasicAuth{Username: "alice"}},
		}},
	} {
		if _, err := newServer(cfg); err == nil {
			t.Errorf("newServer(%+v) succeeded, want error", cfg)
		}
	}
	if err := run([]string{"-auth", "alice:"}); err == nil {
		t.Error("run(-auth alice:) succeeded, want error")
	}
}

// Config that can never work must fail at startup, not silently:
// a non-3xx redirect status panics in WriteHeader (or serves a 200
// browsers won't follow), a basic-auth username containing ':' can
// never be presented by a client, and a route host with a port
// never matches because incoming Host ports are stripped.
func TestConfigValidation(t *testing.T) {
	off := false
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []Config{
		{AccessLog: &off, Routes: []Route{{Path: "/old/", Redirect: "/new", Status: 200}}},
		{AccessLog: &off, Routes: []Route{{Path: "/old/", Redirect: "/new", Status: 9999}}},
		{AccessLog: &off, Root: root, BasicAuth: &BasicAuth{Username: "a:b", Password: "pw"}},
		{AccessLog: &off, Routes: []Route{{Host: "https://example.com", Path: "/", Root: root}}},
	} {
		if _, err := newServer(cfg); err == nil {
			t.Errorf("newServer(%+v) succeeded, want error", cfg)
		}
	}

	s := testServer(t, Config{Routes: []Route{
		{Host: "example.com:8080", Path: "/", Root: root},
		{Path: "/old/", Redirect: "/new", Status: 308},
	}})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com:8080/", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("host with port in config: GET example.com:8080 = %d, want 200", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://other.example/old/page", nil))
	if rec.Code != http.StatusPermanentRedirect {
		t.Errorf("redirect status 308: GET /old/page = %d, want 308", rec.Code)
	}
}

// Startup mistakes must fail loudly instead of serving the wrong
// thing: a positional argument makes the flag package ignore every
// flag after it (including -auth), trailing data after the JSON
// config was silently dropped, and a nonexistent document root
// started up and 404ed everything.
func TestStartupValidation(t *testing.T) {
	off := false
	if _, err := newServer(Config{AccessLog: &off, Root: filepath.Join(t.TempDir(), "nope")}); err == nil {
		t.Error("newServer with nonexistent root succeeded, want error")
	}
	fileRoot := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(fileRoot, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := newServer(Config{AccessLog: &off, Root: fileRoot}); err == nil {
		t.Error("newServer with root that is a file succeeded, want error")
	}

	for _, args := range [][]string{
		{"myconfig.json"},
		{"myconfig.json", "-auth", "alice:pw"},
		{"-listen", "127.0.0.1:0", "extra"},
	} {
		if err := run(args); err == nil {
			t.Errorf("run(%q) succeeded, want error", args)
		}
	}

	for _, contents := range []string{
		"{\"listen\":\"127.0.0.1:0\"} {}",
		"{\"listen\":\"127.0.0.1:0\"} GARBAGE",
	} {
		cfgPath := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(cfgPath, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := run([]string{"-config", cfgPath}); err == nil {
			t.Errorf("run(-config %q) succeeded, want error", contents)
		}
	}
}

func TestPathMatches(t *testing.T) {
	for _, tc := range []struct {
		prefix, path string
		want         bool
	}{
		{"/", "/anything", true},
		{"/api", "/api", true},
		{"/api", "/api/x", true},
		{"/api/", "/api/x", true},
		{"/api", "/apix", false},
	} {
		if got := pathMatches(tc.prefix, tc.path); got != tc.want {
			t.Errorf("pathMatches(%q, %q) = %v, want %v", tc.prefix, tc.path, got, tc.want)
		}
	}
}

// An explicit -browse=false must override "browse": true in the
// config; the flag's value alone cannot distinguish "not given"
// from "given as false".
func TestBrowseFlagExplicitFalse(t *testing.T) {
	for _, args := range [][]string{{}, {"-browse"}, {"-browse=false"}} {
		fs := flag.NewFlagSet("test", flag.ContinueOnError)
		fs.Bool("browse", false, "")
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		if got, want := flagWasSet(fs, "browse"), len(args) > 0; got != want {
			t.Errorf("flagWasSet(%q) = %v, want %v", args, got, want)
		}
	}
}

// Host matching must treat equivalent spellings alike: a config
// host with a port, a trailing root dot on either side, and an
// IPv6 Host with or without brackets/port all name the same host.
func TestHostMatchingNormalization(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ cfgHost, url string }{
		{"example.com:8080", "http://example.com/"},
		{"example.com.", "http://example.com/"},
		{"example.com", "http://example.com./"},
		{"[::1]", "http://[::1]/"},
		{"::1", "http://[::1]/"},
		{"[::1]", "http://[::1]:8080/"},
	} {
		s := testServer(t, Config{Routes: []Route{{Host: tc.cfgHost, Path: "/", Root: root}}})
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.url, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("config host %q, GET %s = %d, want 200", tc.cfgHost, tc.url, rec.Code)
		}
	}
}

func TestRunHelp(t *testing.T) {
	for _, arg := range []string{"-h", "-help"} {
		if err := run([]string{arg}); err != nil {
			t.Errorf("run(%q) = %v, want nil", arg, err)
		}
	}
}

func TestServeWaitsForInFlight(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		io.WriteString(w, "12345")
		w.(http.Flusher).Flush()
		close(started)
		<-release
		io.WriteString(w, "67890")
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveErr := make(chan error, 1)
	go func() { serveErr <- serve(&http.Server{Handler: handler}, ln, ctx) }()

	type result struct {
		body string
		err  error
	}
	resCh := make(chan result, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/")
		if err != nil {
			resCh <- result{err: err}
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		resCh <- result{body: string(b), err: err}
	}()

	<-started
	cancel() // SIGTERM equivalent, mid-response
	select {
	case err := <-serveErr:
		t.Fatalf("serve returned %v before in-flight request finished", err)
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	if res := <-resCh; res.err != nil || res.body != "1234567890" {
		t.Errorf("response = %q, err %v; want full body", res.body, res.err)
	}
	if err := <-serveErr; err != nil {
		t.Errorf("serve = %v, want nil", err)
	}
}

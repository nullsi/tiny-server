package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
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

// Route matching must use the cleaned path: "/./private/secret"
// and "/x/../private/secret" name the same file as
// "/private/secret", so they must hit the "/private/" route and
// its basic_auth instead of falling through to a catch-all file
// route that serves the file unauthenticated.
func TestDotSegmentAuthBypass(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "public"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "private", "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "public", "index.html"), []byte("public"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, Config{Routes: []Route{
		{Path: "/private/", Root: root, BasicAuth: &BasicAuth{Username: "alice", Password: "pw"}},
		{Path: "/", Root: root},
	}})

	for _, p := range []string{
		"/private/secret.txt",
		"/./private/secret.txt",
		"//private/secret.txt",
		"/public/../private/secret.txt",
		"/%2e/private/secret.txt",
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("GET %s without credentials = %d %q, want 401", p, rec.Code, rec.Body.String())
		}
		req := httptest.NewRequest(http.MethodGet, p, nil)
		req.SetBasicAuth("alice", "pw")
		rec = httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Body.String() != "secret" {
			t.Errorf("GET %s with credentials = %d %q, want 200 secret", p, rec.Code, rec.Body.String())
		}
	}

	// Cleaning must not break ordinary paths: a trailing slash
	// stays (no redirect loop), and a directory without one
	// still redirects to the slash form.
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/public/", http.StatusOK},
		{"/./public/", http.StatusOK},
		{"/public", http.StatusMovedPermanently},
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if rec.Code != tc.want {
			t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.want)
		}
	}
}

func TestNormalizeRequestPath(t *testing.T) {
	for _, tc := range []struct {
		path    string
		windows bool
		want    string
	}{
		{"/a/b", false, "/a/b"},
		{"/a/b/", false, "/a/b/"},
		{"/", false, "/"},
		{"/./a", false, "/a"},
		{"//a//b", false, "/a/b"},
		{"/x/../a", false, "/a"},
		{"/a/./", false, "/a/"},
		{"*", false, "*"},
		{`/private\secret.txt`, false, `/private\secret.txt`},
		{`/private\secret.txt`, true, "/private/secret.txt"},
		{"/private./secret.txt", true, "/private/secret.txt"},
		{"/private /secret.txt", true, "/private/secret.txt"},
		{"/.env.", true, "/.env"},
		{"/a/../b", true, "/b"},
	} {
		if got := normalizeRequestPath(tc.path, tc.windows); got != tc.want {
			t.Errorf("normalizeRequestPath(%q, %v) = %q, want %q", tc.path, tc.windows, got, tc.want)
		}
	}

	// On Windows, route matching folds case like the filesystem.
	if !pathMatchesFold("/private", "/PRIVATE/secret.txt", true) {
		t.Error("pathMatchesFold(/private, /PRIVATE/secret.txt, true) = false, want true")
	}
	if pathMatchesFold("/private", "/PRIVATEX/secret.txt", true) {
		t.Error("pathMatchesFold(/private, /PRIVATEX/secret.txt, true) = true, want false")
	}
	if got := stripPrefix("/api", "/API/things"); got != "/things" {
		t.Errorf("stripPrefix(/api, /API/things) = %q, want /things", got)
	}
}

// The config file can hold passwords, and the natural layout
// (config.json in the working directory, default root ".") puts
// it inside the document root. File routes must never serve it —
// directly, through a symlink, or in a directory listing — or
// basic_auth's credentials are downloadable without any auth.
func TestConfigFileNotServed(t *testing.T) {
	root := t.TempDir()
	cfgPath := filepath.Join(root, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"basic_auth":{"username":"bob","password":"hunter2"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	linked := os.Symlink(cfgPath, filepath.Join(root, "link.json")) == nil

	s := testServer(t, Config{Root: root, Browse: true, configPath: cfgPath})
	for _, p := range []string{"/config.json", "/hello.txt"} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		want := http.StatusOK
		if p == "/config.json" {
			want = http.StatusNotFound
		}
		if rec.Code != want {
			t.Errorf("GET %s = %d, want %d", p, rec.Code, want)
		}
		if strings.Contains(rec.Body.String(), "hunter2") {
			t.Errorf("GET %s leaked the config contents", p)
		}
	}
	if linked {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/link.json", nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET /link.json (symlink to config) = %d, want 404", rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / (listing) = %d, want 200", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "config.json") || strings.Contains(rec.Body.String(), "link.json") {
		t.Errorf("listing names the config file: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hello.txt") {
		t.Errorf("listing missing hello.txt: %s", rec.Body.String())
	}

	// A config outside the root, linked into it, is protected too.
	outside := filepath.Join(t.TempDir(), "elsewhere.json")
	if err := os.WriteFile(outside, []byte(`{"basic_auth":{"username":"bob","password":"hunter2"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	root2 := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root2, "settings.json")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	s = testServer(t, Config{Root: root2, configPath: outside})
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/settings.json", nil))
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "hunter2") {
		t.Errorf("GET /settings.json (symlink to outside config) = %d %q, want 404", rec.Code, rec.Body.String())
	}
}

// Credentials checked by tiny-server's basic_auth belong to
// tiny-server: they must not be forwarded to a proxy upstream,
// which would receive (and may log) the password. Upstream basic
// auth set via the proxy URL's userinfo is sent instead, and a
// route without basic_auth passes Authorization through for
// upstreams that authenticate clients themselves.
func TestBasicAuthNotForwardedToProxy(t *testing.T) {
	var seen string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	withUserinfo := strings.Replace(upstream.URL, "http://", "http://svc:upstreampw@", 1)

	s := testServer(t, Config{Routes: []Route{
		{Path: "/admin/", Proxy: upstream.URL, StripPrefix: true,
			BasicAuth: &BasicAuth{Username: "bob", Password: "hunter2"}},
		{Path: "/svc/", Proxy: withUserinfo, StripPrefix: true,
			BasicAuth: &BasicAuth{Username: "bob", Password: "hunter2"}},
		{Path: "/open/", Proxy: upstream.URL, StripPrefix: true},
	}})

	req := httptest.NewRequest(http.MethodGet, "/admin/", nil)
	req.SetBasicAuth("bob", "hunter2")
	s.ServeHTTP(httptest.NewRecorder(), req)
	if seen != "" {
		t.Errorf("upstream saw tiny-server credentials %q, want none", seen)
	}

	req = httptest.NewRequest(http.MethodGet, "/svc/", nil)
	req.SetBasicAuth("bob", "hunter2")
	s.ServeHTTP(httptest.NewRecorder(), req)
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("svc:upstreampw"))
	if seen != want {
		t.Errorf("upstream Authorization = %q, want proxy-URL userinfo %q", seen, want)
	}

	req = httptest.NewRequest(http.MethodGet, "/open/", nil)
	req.SetBasicAuth("carol", "for-the-upstream")
	s.ServeHTTP(httptest.NewRecorder(), req)
	want = "Basic " + base64.StdEncoding.EncodeToString([]byte("carol:for-the-upstream"))
	if seen != want {
		t.Errorf("no-auth route: upstream Authorization = %q, want passthrough %q", seen, want)
	}
}

// A proxy URL may carry a password in its userinfo; startup
// errors must not echo it.
func TestProxyErrorRedactsPassword(t *testing.T) {
	for _, proxy := range []string{
		"ftp://svc:s3cretpw@127.0.0.1:9000", // wrong scheme
		"http://svc:s3cretpw@exa mple.com",  // unparseable
	} {
		_, err := newServer(Config{Routes: []Route{{Path: "/api/", Proxy: proxy}}})
		if err == nil {
			t.Errorf("proxy %q: newServer succeeded, want error", proxy)
			continue
		}
		if strings.Contains(err.Error(), "s3cretpw") {
			t.Errorf("proxy %q: error leaks the password: %v", proxy, err)
		}
	}
	if _, err := parseProxyFlag("http://svc:s3cretpw@127.0.0.1:9000"); err == nil ||
		strings.Contains(err.Error(), "s3cretpw") {
		t.Errorf("parseProxyFlag without path: err = %v, want redacted error", err)
	}
}

// Config that can never take effect must fail at startup instead of
// silently doing nothing (or something else): a wildcard host never
// matches, an invalid header name is dropped when the response is
// written, a CR/LF in a header value is mangled to spaces, header
// names differing only in case race, a proxy URL fragment is never
// sent upstream, and "-proxy /api/=" used to become a file route
// serving the document root under /api/.
func TestDeadConfigRejected(t *testing.T) {
	off := false
	root := t.TempDir()
	for _, cfg := range []Config{
		{AccessLog: &off, Routes: []Route{{Host: "*.example.com", Path: "/", Root: root}}},
		{AccessLog: &off, Routes: []Route{{Host: "example.com:abc", Path: "/", Root: root}}},
		{AccessLog: &off, Routes: []Route{{Host: "example.com:99999", Path: "/", Root: root}}},
		{AccessLog: &off, Routes: []Route{{Host: "user@example.com", Path: "/", Root: root}}},
		{AccessLog: &off, Routes: []Route{{Host: "example..com", Path: "/", Root: root}}},
		{AccessLog: &off, Routes: []Route{{Path: "/", Root: root, Headers: map[string]string{"X-Bad Header": "v"}}}},
		{AccessLog: &off, Routes: []Route{{Path: "/", Root: root, Headers: map[string]string{"X-Inject": "a\r\nX-Evil: 1"}}}},
		{AccessLog: &off, Routes: []Route{{Path: "/", Root: root, Headers: map[string]string{"X-Foo": "1", "x-foo": "2"}}}},
		{AccessLog: &off, Routes: []Route{{Path: "/api/", Proxy: "http://127.0.0.1:9000/base#s3cretfrag"}}},
	} {
		_, err := newServer(cfg)
		if err == nil {
			t.Errorf("newServer(%+v) succeeded, want error", cfg.Routes[0])
		} else if strings.Contains(err.Error(), "s3cretfrag") {
			t.Errorf("newServer(%+v): error echoes the fragment: %v", cfg.Routes[0], err)
		}
	}
	for _, v := range []string{"/api/=", "="} {
		if _, err := parseProxyFlag(v); err == nil {
			t.Errorf("parseProxyFlag(%q) succeeded, want error", v)
		}
	}
	// Equivalent-but-valid spellings must still be accepted.
	testServer(t, Config{Routes: []Route{
		{Host: "my_host.local:8080", Path: "/", Root: root,
			Headers: map[string]string{"X-Frame-Options": "DENY"}},
		{Host: "[::1]", Path: "/v6/", Root: root},
	}})
}

// The proxy error log must not let a client forge log lines: the
// request path is decoded, so /api/foo%0aFAKE used to write a
// newline and a fake entry into the log.
func TestProxyErrorLogInjection(t *testing.T) {
	s := testServer(t, Config{Routes: []Route{
		{Path: "/api/", Proxy: "http://127.0.0.1:1", StripPrefix: true},
	}})
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"http://example.com/api/foo%0aFAKELOG-injected", nil))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("GET /api/foo%%0aFAKELOG-injected = %d, want 502", rec.Code)
	}
	if strings.Contains(buf.String(), "\nFAKELOG") {
		t.Errorf("proxy error log contains a forged line:\n%s", buf.String())
	}
	if !strings.Contains(buf.String(), "%0AFAKELOG-injected") {
		t.Errorf("proxy error log missing escaped path:\n%s", buf.String())
	}
}

// A route that can never be reached, or a field that does not apply
// to the route's kind, must be a startup error: a second "/admin"
// route carrying basic_auth used to be silently dead behind a public
// "/admin/" route, a proxy route's root/browse/status were ignored,
// and a redirect status of 304 sent a Location clients ignore.
func TestAmbiguousConfigRejected(t *testing.T) {
	off := false
	on := true
	root := t.TempDir()
	auth := &BasicAuth{Username: "a", Password: "p"}
	for _, cfg := range []Config{
		{AccessLog: &off, Routes: []Route{
			{Path: "/admin/", Root: root},
			{Path: "/admin", Root: root, BasicAuth: auth},
		}},
		{AccessLog: &off, Routes: []Route{
			{Host: "Example.com", Path: "/", Root: root},
			{Host: "example.com.", Path: "/", Root: root},
		}},
		{AccessLog: &off, Routes: []Route{
			{Path: "/old/", Redirect: "/new", Proxy: "http://127.0.0.1:9000"},
		}},
		{AccessLog: &off, Routes: []Route{
			{Path: "/api/", Proxy: "http://127.0.0.1:9000", Root: root},
		}},
		{AccessLog: &off, Routes: []Route{
			{Path: "/api/", Proxy: "http://127.0.0.1:9000", Browse: &on},
		}},
		{AccessLog: &off, Routes: []Route{
			{Path: "/", Root: root, Status: 301},
		}},
		{AccessLog: &off, Routes: []Route{
			{Path: "/", Root: root, PreserveHost: &on},
		}},
		{AccessLog: &off, Routes: []Route{
			{Path: "/old/", Redirect: "/new", Status: 304},
		}},
		{AccessLog: &off, Routes: []Route{
			{Path: "/old/", Redirect: "/new", Status: 305},
		}},
	} {
		if _, err := newServer(cfg); err == nil {
			t.Errorf("newServer(%+v) succeeded, want error", cfg.Routes)
		}
	}
	// A -proxy flag route still shadows the config route it
	// duplicates, as documented; that config route is dropped.
	flagRoute, err := parseProxyFlag("/api/=http://127.0.0.1:9000")
	if err != nil {
		t.Fatal(err)
	}
	s := testServer(t, Config{Routes: []Route{
		flagRoute,
		{Path: "/api/", Root: root, BasicAuth: auth},
	}})
	if len(s.routes) != 1 || s.routes[0].route.Proxy == "" {
		t.Errorf("flag route shadowing: routes = %+v, want only the proxy route", s.routes)
	}
	// The same path on different hosts is not a duplicate.
	testServer(t, Config{Routes: []Route{
		{Host: "a.example.com", Path: "/", Root: root},
		{Host: "b.example.com", Path: "/", Root: root},
		{Path: "/", Root: root},
	}})
}

// Custom headers belong on every response from the route: a 401
// used to miss them, and a proxy upstream's same-named header used
// to be sent alongside the configured one instead of replaced by it.
func TestRouteHeadersOnEveryResponse(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, Config{Routes: []Route{
		{Path: "/", Root: root,
			Headers:   map[string]string{"X-Frame-Options": "DENY"},
			BasicAuth: &BasicAuth{Username: "a", Password: "p"}},
	}})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/hello.txt", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET without credentials = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("401 X-Frame-Options = %q, want DENY", got)
	}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public")
		w.Write([]byte("up"))
	}))
	defer upstream.Close()
	s = testServer(t, Config{Routes: []Route{
		{Path: "/api/", Proxy: upstream.URL,
			Headers: map[string]string{"Cache-Control": "no-store"}},
	}})
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://example.com/api/x", nil))
	if got := rec.Header().Values("Cache-Control"); len(got) != 1 || got[0] != "no-store" {
		t.Errorf("proxy Cache-Control = %q, want [no-store] only", got)
	}
}

// A host catch-all must not shadow a longer generic route: with
// host-first ordering, {"host":"example.com","path":"/"} served
// /private/secret.txt unauthenticated even though the generic
// /private/ route carries basic_auth.
func TestHostCatchAllDoesNotShadowAuthRoute(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "private"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "private", "secret.txt"), []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := testServer(t, Config{Routes: []Route{
		{Host: "example.com", Path: "/", Root: root},
		{Path: "/private/", Root: root,
			BasicAuth: &BasicAuth{Username: "a", Password: "pw"}},
	}})
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
		"http://example.com/private/secret.txt", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("GET /private/secret.txt on example.com = %d, want 401", rec.Code)
	}
}

// The proxy transport must not honor HTTP_PROXY/HTTPS_PROXY from
// the environment (rerouting credentials), a proxy URL query must
// be rejected (it leaked into error logs), redirect substitution
// must use the escaped path in a single pass, and framing headers
// must not be settable via custom headers.
func TestProxyRedirectHeaderHardening(t *testing.T) {
	if _, err := newServer(Config{Routes: []Route{
		{Path: "/api/", Proxy: "http://127.0.0.1:9000/base?api_key=x"},
	}}); err == nil {
		t.Error("proxy URL with ?query accepted, want startup error")
	}
	for _, target := range []string{
		"https://example.com/a b", "https://example.com{paths}",
		"https://example.com{path",
	} {
		if _, err := newServer(Config{Routes: []Route{
			{Path: "/old/", Redirect: target},
		}}); err == nil {
			t.Errorf("redirect target %q accepted, want startup error", target)
		}
	}
	root := t.TempDir()
	for _, headers := range []map[string]string{
		{"Content-Length": "5"}, {"Transfer-Encoding": "chunked"},
		{"Host": "evil.example"}, {"Proxy-Authorization": "x"},
		{"X-Test": " padded "},
	} {
		if _, err := newServer(Config{Routes: []Route{
			{Path: "/", Root: root, Headers: headers},
		}}); err == nil {
			t.Errorf("headers %v accepted, want startup error", headers)
		}
	}

	s := testServer(t, Config{Routes: []Route{
		{Path: "/old/", Redirect: "https://example.com/new{path}", StripPrefix: true},
	}})
	for reqPath, want := range map[string]string{
		"/old/page%3Fadmin=1": "https://example.com/new/page%3Fadmin=1",
		"/old/a%20b":          "https://example.com/new/a%20b",
		"/old/%7Buri%7D?x=1":  "https://example.com/new/%7Buri%7D",
	} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"http://example.com"+reqPath, nil))
		if got := rec.Header().Get("Location"); got != want {
			t.Errorf("GET %s Location = %q, want %q", reqPath, got, want)
		}
	}
}

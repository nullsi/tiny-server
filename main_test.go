package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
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

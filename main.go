// tiny-server is a minimal plain-HTTP file server and reverse proxy
// built only on the Go standard library, so the binary stays small
// (under 10 MB uncompressed). It supports redirects, custom response
// headers, and HTTP Basic authentication.
//
// Configuration is a small JSON file and/or command-line flags;
// see README.md.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

type Config struct {
	Listen       string     `json:"listen"`
	Root         string     `json:"root"`
	Browse       bool       `json:"browse"`
	HideDotfiles *bool      `json:"hide_dotfiles"`
	AccessLog    *bool      `json:"access_log"`
	BasicAuth    *BasicAuth `json:"basic_auth"`
	Routes       []Route    `json:"routes"`
}

// BasicAuth protects a route (or, at the top level, every route
// without its own basic_auth) with HTTP Basic authentication.
// Password may be plaintext, or "sha256:<hex>" of the password's
// SHA-256 digest so the config file need not hold the password itself.
type BasicAuth struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Realm    string `json:"realm"`
}

type Route struct {
	Host         string            `json:"host"`
	Path         string            `json:"path"`
	Root         string            `json:"root"`
	Browse       *bool             `json:"browse"`
	Proxy        string            `json:"proxy"`
	StripPrefix  bool              `json:"strip_prefix"`
	PreserveHost *bool             `json:"preserve_host"`
	Redirect     string            `json:"redirect"`
	Status       int               `json:"status"`
	Headers      map[string]string `json:"headers"`
	BasicAuth    *BasicAuth        `json:"basic_auth"`
}

// flagWasSet reports whether the named flag was given explicitly,
// as opposed to left at its default.
func flagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

// origPathKey carries the request path before strip_prefix removed
// the route prefix, so handlers can build redirects in the original
// URL space ("/files" strips to "/", indistinguishable from "/files/").
type origPathKey struct{}

type routeHandler struct {
	route   Route
	handler http.Handler
}

type server struct {
	cfg    Config
	routes []routeHandler
}

func main() {
	log.SetFlags(log.LstdFlags)
	if err := run(os.Args[1:]); err != nil {
		log.Fatalf("%v", err)
	}
}

type proxyFlags []string

func (p *proxyFlags) String() string { return strings.Join(*p, ",") }
func (p *proxyFlags) Set(v string) error {
	*p = append(*p, v)
	return nil
}

func run(args []string) error {
	fs := flag.NewFlagSet("tiny-server", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to JSON config file (default: config.json if it exists)")
	listen := fs.String("listen", "", "listen address, e.g. :8080 (overrides config)")
	root := fs.String("root", "", "document root (overrides config)")
	browse := fs.Bool("browse", false, "enable directory listings")
	authFlag := fs.String("auth", "", "protect all routes with basic auth: user:password")
	showVersion := fs.Bool("version", false, "print version and exit")
	var proxies proxyFlags
	fs.Var(&proxies, "proxy", "reverse proxy route, repeatable: /api/=http://127.0.0.1:9000")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			// -h/-help: usage already printed; not an error.
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		// The flag package stops parsing at the first positional
		// argument, so without this check "tiny-server foo -auth
		// alice:pw" would silently start unauthenticated on the
		// defaults, ignoring every flag after "foo".
		return fmt.Errorf("unexpected argument %q (tiny-server takes flags only)", fs.Arg(0))
	}
	if *showVersion {
		fmt.Println("tiny-server", version)
		return nil
	}

	cfg := Config{Listen: ":8080", Root: "."}
	path := *configPath
	if path == "" {
		if _, err := os.Stat("config.json"); err == nil {
			path = "config.json"
		}
	}
	if path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		dec := json.NewDecoder(strings.NewReader(string(data)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		var extra any
		if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
			return fmt.Errorf("parse %s: unexpected data after the JSON config", path)
		}
		log.Printf("loaded config %s", path)
	}
	if *listen != "" {
		cfg.Listen = *listen
	}
	if *root != "" {
		cfg.Root = *root
	}
	if flagWasSet(fs, "browse") {
		// An explicit -browse=false must override "browse": true in
		// the config; checking only *browse would leave directory
		// listings on despite the flag.
		cfg.Browse = *browse
	}
	if *authFlag != "" {
		user, pass, ok := strings.Cut(*authFlag, ":")
		if !ok || user == "" || pass == "" {
			return fmt.Errorf("invalid -auth, want user:password")
		}
		cfg.BasicAuth = &BasicAuth{Username: user, Password: pass}
	}
	for _, p := range proxies {
		route, err := parseProxyFlag(p)
		if err != nil {
			return err
		}
		// Flag routes take precedence over config routes.
		cfg.Routes = append([]Route{route}, cfg.Routes...)
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8080"
	}
	if cfg.Root == "" {
		cfg.Root = "."
	}
	if len(proxies) > 0 {
		cfg = ensureDefaultFileRoute(cfg)
	}

	srv, err := newServer(cfg)
	if err != nil {
		return err
	}

	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	log.Printf("tiny-server %s listening on %s (root %s)", version, cfg.Listen, cfg.Root)
	return serve(httpSrv, ln, ctx)
}

// serve runs httpSrv until ctx is cancelled (SIGINT/SIGTERM), then
// shuts down gracefully, waiting up to 10 seconds for in-flight
// requests. Serve returns ErrServerClosed as soon as Shutdown
// closes the listener, so shutdown completion must be awaited
// explicitly or the process exits mid-response.
func serve(httpSrv *http.Server, ln net.Listener, ctx context.Context) error {
	shutdownDone := make(chan struct{})
	go func() {
		<-ctx.Done()
		defer close(shutdownDone)
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	if err := httpSrv.Serve(ln); err != nil {
		if errors.Is(err, http.ErrServerClosed) {
			<-shutdownDone
			return nil
		}
		return err
	}
	return nil
}

// ensureDefaultFileRoute adds the catch-all file-server route when
// -proxy flags are used, so combining -root with -proxy (as in the
// README) still serves files outside the proxied prefixes. Without
// it, the proxy routes suppress the default route newServer adds
// for an empty route list and "/" would 404. Config-file routes
// without -proxy flags are left exactly as written.
func ensureDefaultFileRoute(cfg Config) Config {
	for _, r := range cfg.Routes {
		if r.Host == "" && (r.Path == "" || r.Path == "/") {
			return cfg
		}
	}
	cfg.Routes = append(cfg.Routes, Route{Path: "/", Root: cfg.Root})
	return cfg
}

func parseProxyFlag(v string) (Route, error) {
	i := strings.Index(v, "=")
	if i < 0 {
		return Route{}, fmt.Errorf("invalid -proxy %q, want /path/=http://host:port", v)
	}
	p, target := v[:i], v[i+1:]
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return Route{Path: p, Proxy: target, StripPrefix: p != "/"}, nil
}

func newServer(cfg Config) (*server, error) {
	s := &server{cfg: cfg}
	routes := cfg.Routes
	if len(routes) == 0 {
		routes = []Route{{Path: "/", Root: cfg.Root}}
	}
	for _, r := range routes {
		if r.Path == "" {
			r.Path = "/"
		}
		if !strings.HasPrefix(r.Path, "/") {
			r.Path = "/" + r.Path
		}
		if strings.Contains(r.Host, "://") {
			return nil, fmt.Errorf("route %s: host %q must be a hostname, not a URL", r.Path, r.Host)
		}
		r.Host = normalizeHost(r.Host)
		h, err := s.buildHandler(r)
		if err != nil {
			return nil, err
		}
		s.routes = append(s.routes, routeHandler{route: r, handler: h})
	}
	// Most specific first: host-specific routes before generic ones,
	// longer path prefixes before shorter ones.
	sort.SliceStable(s.routes, func(i, j int) bool {
		a, b := s.routes[i].route, s.routes[j].route
		if (a.Host != "") != (b.Host != "") {
			return a.Host != ""
		}
		return len(a.Path) > len(b.Path)
	})
	return s, nil
}

func (s *server) buildHandler(r Route) (http.Handler, error) {
	var h http.Handler
	switch {
	case r.Redirect != "":
		status := r.Status
		if status == 0 {
			status = http.StatusFound
		}
		if status < 300 || status > 399 {
			return nil, fmt.Errorf("route %s: redirect status must be 3xx, got %d", r.Path, status)
		}
		target := r.Redirect
		h = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			dest := strings.ReplaceAll(target, "{path}", req.URL.Path)
			dest = strings.ReplaceAll(dest, "{uri}", req.URL.RequestURI())
			http.Redirect(w, req, dest, status)
		})
	case r.Proxy != "":
		proxy, err := newReverseProxy(r)
		if err != nil {
			return nil, err
		}
		h = proxy
	default:
		root := r.Root
		if root == "" {
			root = s.cfg.Root
		}
		if root == "" {
			root = "."
		}
		// A mistyped root would otherwise start up happily and
		// 404 every request; fail at startup instead.
		if info, err := os.Stat(root); err != nil {
			return nil, fmt.Errorf("route %s: root %q: %w", r.Path, root, err)
		} else if !info.IsDir() {
			return nil, fmt.Errorf("route %s: root %q is not a directory", r.Path, root)
		}
		browse := boolOr(r.Browse, s.cfg.Browse)
		hideDot := boolOr(s.cfg.HideDotfiles, true)
		// When the route strips its prefix, fileHandler sees only the
		// stripped path; it needs the prefix to build redirect targets
		// in the original URL space.
		prefix := ""
		if r.StripPrefix && r.Path != "/" {
			prefix = strings.TrimSuffix(r.Path, "/")
		}
		h = fileHandler(root, browse, hideDot, prefix)
	}
	if len(r.Headers) > 0 {
		headers := r.Headers
		next := h
		h = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			for k, v := range headers {
				w.Header().Set(k, v)
			}
			next.ServeHTTP(w, req)
		})
	}
	auth := r.BasicAuth
	if auth == nil {
		auth = s.cfg.BasicAuth
	}
	if auth != nil {
		if err := auth.validate(); err != nil {
			return nil, fmt.Errorf("route %s: %w", r.Path, err)
		}
		h = auth.wrap(h)
	}
	return h, nil
}

func (a *BasicAuth) validate() error {
	if a.Username == "" {
		return errors.New("basic_auth.username is required")
	}
	if strings.Contains(a.Username, ":") {
		// Basic credentials are "username:password", so a username
		// containing a colon can never be presented by a client.
		return errors.New("basic_auth.username must not contain ':'")
	}
	if a.Password == "" {
		return errors.New("basic_auth.password is required")
	}
	if strings.HasPrefix(a.Password, "sha256:") {
		digest, err := hex.DecodeString(strings.TrimPrefix(a.Password, "sha256:"))
		if err != nil || len(digest) != sha256.Size {
			return errors.New("basic_auth.password sha256: value must be 64 hex characters")
		}
	}
	return nil
}

func (a *BasicAuth) check(user, pass string) bool {
	userOK := subtle.ConstantTimeCompare([]byte(user), []byte(a.Username)) == 1
	var passOK bool
	if strings.HasPrefix(a.Password, "sha256:") {
		want, _ := hex.DecodeString(strings.TrimPrefix(a.Password, "sha256:"))
		got := sha256.Sum256([]byte(pass))
		passOK = subtle.ConstantTimeCompare(got[:], want) == 1
	} else {
		passOK = subtle.ConstantTimeCompare([]byte(pass), []byte(a.Password)) == 1
	}
	return userOK && passOK
}

func (a *BasicAuth) wrap(next http.Handler) http.Handler {
	realm := a.Realm
	if realm == "" {
		realm = "Restricted"
	}
	// Keep the realm header-safe.
	realm = strings.NewReplacer(`"`, "", "\\", "", "\r", "", "\n", "").Replace(realm)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || !a.check(user, pass) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Basic realm="%s", charset="UTF-8"`, realm))
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func newReverseProxy(r Route) (http.Handler, error) {
	target, err := url.Parse(r.Proxy)
	if err != nil {
		return nil, fmt.Errorf("route %s: invalid proxy %q: %w", r.Path, r.Proxy, err)
	}
	if (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return nil, fmt.Errorf("route %s: proxy must be http(s)://host[:port], got %q", r.Path, r.Proxy)
	}
	preserveHost := boolOr(r.PreserveHost, true)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ExpectContinueTimeout = time.Second
	transport.MaxIdleConnsPerHost = 32

	return &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1, // stream responses (SSE, chunked) immediately
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			if preserveHost {
				pr.Out.Host = pr.In.Host
			}
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			log.Printf("proxy %s %s -> %s: %v", req.Method, req.URL.Path, target, err)
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
		},
	}, nil
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	lw := &logWriter{ResponseWriter: w, status: http.StatusOK}
	defer func() {
		if boolOr(s.cfg.AccessLog, true) {
			log.Printf("%s %s %s %d %d %s", r.RemoteAddr, r.Method, r.URL.RequestURI(),
				lw.status, lw.bytes, time.Since(start).Round(time.Millisecond))
		}
	}()

	host := normalizeHost(r.Host)
	for _, rh := range s.routes {
		if rh.route.Host != "" && !strings.EqualFold(rh.route.Host, host) {
			continue
		}
		if !pathMatches(rh.route.Path, r.URL.Path) {
			continue
		}
		req := r
		if rh.route.StripPrefix && rh.route.Path != "/" {
			clone := r.Clone(context.WithValue(r.Context(), origPathKey{}, r.URL.Path))
			u := *r.URL
			u.Path = stripPrefix(rh.route.Path, r.URL.Path)
			u.RawPath = ""
			clone.URL = &u
			req = clone
		}
		rh.handler.ServeHTTP(lw, req)
		return
	}
	http.NotFound(lw, r)
}

// normalizeHost reduces a config host or an incoming Host header to
// the form used for matching: port stripped, IPv6 brackets removed,
// and a trailing root dot dropped. Without this, "example.com:8080"
// in the config, a request for "example.com." (the same name), or an
// IPv6 Host without a port ("[::1]") would never match.
func normalizeHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return strings.TrimSuffix(host, ".")
}

// pathMatches reports whether prefix matches p on a path-segment
// boundary: "/api" matches "/api" and "/api/x" but not "/apix".
func pathMatches(prefix, p string) bool {
	if prefix == "/" {
		return true
	}
	prefix = strings.TrimSuffix(prefix, "/")
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}

func stripPrefix(prefix, p string) string {
	prefix = strings.TrimSuffix(prefix, "/")
	rest := strings.TrimPrefix(p, prefix)
	if rest == "" {
		return "/"
	}
	if !strings.HasPrefix(rest, "/") {
		rest = "/" + rest
	}
	return rest
}

func fileHandler(root string, browse, hideDotfiles bool, urlPrefix string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		clean := path.Clean("/" + r.URL.Path)
		if hideDotfiles && hasDotSegment(clean) {
			http.NotFound(w, r)
			return
		}
		full := filepath.Join(root, filepath.FromSlash(clean))
		if !withinRoot(root, full) {
			http.NotFound(w, r)
			return
		}
		info, err := os.Stat(full)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if info.IsDir() {
			// Redirect /dir to /dir/ so relative links in index.html
			// and in directory listings resolve inside the directory
			// instead of its parent.
			origPath, _ := r.Context().Value(origPathKey{}).(string)
			if origPath == "" {
				origPath = urlPrefix + r.URL.Path
			}
			if !strings.HasSuffix(origPath, "/") {
				target := (&url.URL{Path: origPath + "/"}).String()
				if r.URL.RawQuery != "" {
					target += "?" + r.URL.RawQuery
				}
				http.Redirect(w, r, target, http.StatusMovedPermanently)
				return
			}
			index := filepath.Join(full, "index.html")
			if st, err := os.Stat(index); err == nil && st.Mode().IsRegular() {
				serveFile(w, r, index, st)
				return
			}
			if !browse {
				http.NotFound(w, r)
				return
			}
			serveListing(w, r, full, clean, hideDotfiles)
			return
		}
		if !info.Mode().IsRegular() {
			// FIFOs, devices and sockets are not files to serve:
			// opening a FIFO blocks until a writer appears, so a
			// single GET would hang the handler indefinitely.
			http.NotFound(w, r)
			return
		}
		serveFile(w, r, full, info)
	})
}

func hasDotSegment(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, ".") && seg != "." && seg != ".." {
			return true
		}
	}
	return false
}

func withinRoot(root, full string) bool {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absFull, err := filepath.Abs(full)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(absRoot, absFull)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func serveFile(w http.ResponseWriter, r *http.Request, name string, info os.FileInfo) {
	f, err := os.Open(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	// ServeContent handles range requests, conditional requests,
	// content type detection and HEAD.
	http.ServeContent(w, r, filepath.Base(name), info.ModTime(), f)
}

func serveListing(w http.ResponseWriter, r *http.Request, dir, urlPath string, hideDotfiles bool) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if hideDotfiles {
		visible := entries[:0]
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), ".") {
				visible = append(visible, e)
			}
		}
		entries = visible
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].IsDir() != entries[j].IsDir() {
			return entries[i].IsDir()
		}
		return entries[i].Name() < entries[j].Name()
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, "<!doctype html><title>Index of %s</title><h1>Index of %s</h1><ul>\n",
		html.EscapeString(urlPath), html.EscapeString(urlPath))
	if urlPath != "/" {
		fmt.Fprint(w, "<li><a href=\"../\">../</a></li>\n")
	}
	for _, e := range entries {
		name := e.Name()
		href := url.PathEscape(name)
		if e.IsDir() {
			name += "/"
			href += "/"
		}
		fmt.Fprintf(w, "<li><a href=\"%s\">%s</a></li>\n", href, html.EscapeString(name))
	}
	fmt.Fprint(w, "</ul>\n")
}

// logWriter records status and byte count while preserving the
// optional interfaces reverse proxying and streaming rely on.
type logWriter struct {
	http.ResponseWriter
	status      int
	bytes       int64
	wroteHeader bool
}

func (w *logWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *logWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(p)
	w.bytes += int64(n)
	return n, err
}

func (w *logWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *logWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking not supported")
	}
	return h.Hijack()
}

func (w *logWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

func (w *logWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

var _ io.Writer = (*logWriter)(nil)

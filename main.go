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
	"encoding/base64"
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
	"runtime"
	"sort"
	"strconv"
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

	// configPath is the file this config was loaded from, if any.
	// File routes never serve it: it can hold passwords, and the
	// natural layout (config.json in the working directory with
	// the default root ".") would otherwise make it downloadable,
	// handing out the very credentials basic_auth checks.
	configPath string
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

	// fromFlag marks a route built from a -proxy flag. Flag routes
	// take precedence over config routes, so a flag route may
	// shadow a config route for the same host and path; two config
	// routes (or two flag routes) for the same host and path are a
	// startup error, since one of them could never be reached.
	fromFlag bool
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
		cfg.configPath = path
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
		// Don't echo the value: a bare proxy URL here may carry
		// a password in its userinfo.
		return Route{}, fmt.Errorf("invalid -proxy, want /path/=http://host:port")
	}
	p, target := v[:i], v[i+1:]
	if target == "" {
		// An empty target would make this a file route, silently
		// serving the document root under the proxy prefix.
		return Route{}, fmt.Errorf("invalid -proxy, want /path/=http://host:port")
	}
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	return Route{Path: p, Proxy: target, StripPrefix: p != "/", fromFlag: true}, nil
}

func newServer(cfg Config) (*server, error) {
	s := &server{cfg: cfg}
	routes := cfg.Routes
	if len(routes) == 0 {
		routes = []Route{{Path: "/", Root: cfg.Root}}
	}
	seen := make(map[string]Route, len(routes))
	for _, r := range routes {
		if r.Path == "" {
			r.Path = "/"
		}
		if !strings.HasPrefix(r.Path, "/") {
			r.Path = "/" + r.Path
		}
		// Route paths get the same normalization as request paths,
		// so "/a/../b" in the config is the route it looks like.
		r.Path = normalizeRequestPath(r.Path, runtime.GOOS == "windows")
		if err := validateRouteHost(r.Host); err != nil {
			return nil, fmt.Errorf("route %s: %w", r.Path, err)
		}
		r.Host = normalizeHost(r.Host)
		// "/admin" and "/admin/" match exactly the same requests,
		// as do host spellings that normalize alike. Two such
		// routes means one is dead — and if the dead one is the
		// one carrying basic_auth, the live one serves the same
		// paths unauthenticated. Reject the ambiguity instead of
		// picking a winner by file order. A -proxy flag route is
		// the one exception: it deliberately shadows the config
		// route it duplicates, so that route is dropped.
		keyPath := strings.TrimSuffix(r.Path, "/")
		if runtime.GOOS == "windows" {
			keyPath = strings.ToLower(keyPath)
		}
		key := strings.ToLower(r.Host) + "\x00" + keyPath
		if prev, dup := seen[key]; dup {
			if prev.fromFlag && !r.fromFlag {
				continue
			}
			return nil, fmt.Errorf("route %s: duplicate route for the same host and path; only one of them could ever match", r.Path)
		}
		seen[key] = r
		h, err := s.buildHandler(r)
		if err != nil {
			return nil, err
		}
		s.routes = append(s.routes, routeHandler{route: r, handler: h})
	}
	// Most specific first: longer path prefixes before shorter
	// ones, host-specific before generic at the same path. Path
	// must outrank host: with host first, a host catch-all "/"
	// route shadowed a generic "/private/" route for that host,
	// serving its files without the basic_auth the generic route
	// carries — the duplicate-route bypass one level up.
	sort.SliceStable(s.routes, func(i, j int) bool {
		a, b := s.routes[i].route, s.routes[j].route
		la, lb := len(strings.TrimSuffix(a.Path, "/")), len(strings.TrimSuffix(b.Path, "/"))
		if la != lb {
			return la > lb
		}
		return a.Host != "" && b.Host == ""
	})
	return s, nil
}

func (s *server) buildHandler(r Route) (http.Handler, error) {
	// A field that does not apply to the route's kind would be
	// silently ignored — a proxy route with a root, a file route
	// with a redirect status, both proxy and redirect set — so
	// the config would say one thing and the server do another.
	// Reject those combinations at startup.
	kind := "file"
	switch {
	case r.Redirect != "" && r.Proxy != "":
		return nil, fmt.Errorf("route %s: set only one of proxy and redirect", r.Path)
	case r.Redirect != "":
		kind = "redirect"
	case r.Proxy != "":
		kind = "proxy"
	}
	for _, f := range []struct {
		set   bool
		name  string
		kinds string // route kinds the field applies to
	}{
		{r.Root != "", "root", "file"},
		{r.Browse != nil, "browse", "file"},
		{r.PreserveHost != nil, "preserve_host", "proxy"},
		{r.Status != 0, "status", "redirect"},
	} {
		if f.set && f.kinds != kind {
			return nil, fmt.Errorf("route %s: %s only applies to %s routes, this is a %s route", r.Path, f.name, f.kinds, kind)
		}
	}

	var h http.Handler
	switch {
	case r.Redirect != "":
		status := r.Status
		if status == 0 {
			status = http.StatusFound
		}
		switch status {
		case http.StatusMovedPermanently, http.StatusFound,
			http.StatusSeeOther, http.StatusTemporaryRedirect,
			http.StatusPermanentRedirect:
		default:
			// Other 3xx codes do not send the client to the
			// target: 304 means "your cached copy is current"
			// and the Location is ignored, 305/306 are dead.
			return nil, fmt.Errorf("route %s: redirect status must be 301, 302, 303, 307 or 308, got %d", r.Path, status)
		}
		target := r.Redirect
		if err := validateRedirectTarget(target); err != nil {
			return nil, fmt.Errorf("route %s: %w", r.Path, err)
		}
		h = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			// Substitute the escaped path, in a single pass:
			// the decoded path would let %3F/%23 in a request
			// inject a query/fragment into the target (and
			// %20 emit an invalid Location), and sequential
			// ReplaceAll would re-substitute a "{uri}" that
			// arrived inside the path itself.
			dest := strings.NewReplacer(
				"{path}", req.URL.EscapedPath(),
				"{uri}", req.URL.RequestURI(),
			).Replace(target)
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
		h = fileHandler(root, browse, hideDot, prefix, s.cfg.configPath)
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
	if len(r.Headers) > 0 {
		if err := validateHeaders(r.Headers); err != nil {
			return nil, fmt.Errorf("route %s: %w", r.Path, err)
		}
		// Headers wrap auth, not the other way round, so a 401
		// carries them too; and they are applied when the
		// response header is written (see headerWriter), so they
		// replace a same-named header from a proxy upstream
		// instead of being sent alongside it.
		headers := r.Headers
		next := h
		h = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			next.ServeHTTP(&headerWriter{ResponseWriter: w, headers: headers}, req)
		})
	}
	return h, nil
}

// headerWriter applies a route's custom headers at the moment the
// response header is written. Setting them before the handler runs
// is not enough: a reverse proxy copies the upstream's headers in
// alongside them (a route Cache-Control: no-store and an upstream
// Cache-Control: public would both be sent), and a directory
// listing overwrites Content-Type. Applying them last, with Set,
// makes the configured value the one the client sees.
type headerWriter struct {
	http.ResponseWriter
	headers     map[string]string
	wroteHeader bool
}

func (w *headerWriter) apply() {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	for k, v := range w.headers {
		w.Header().Set(k, v)
	}
}

func (w *headerWriter) WriteHeader(status int) {
	w.apply()
	w.ResponseWriter.WriteHeader(status)
}

func (w *headerWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *headerWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *headerWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	// A websocket upgrade writes its 101 response from the header
	// map after hijacking, so apply the headers before handing
	// the connection over.
	w.apply()
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("hijacking not supported")
	}
	return h.Hijack()
}

func (w *headerWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

func (w *headerWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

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
		// The credentials were presented to tiny-server, not to
		// the handler. Strip them so a proxy upstream does not
		// receive (and possibly log) the password; upstream
		// basic auth belongs in the proxy URL's userinfo, which
		// the transport then sends instead. Routes without
		// basic_auth pass Authorization through untouched, for
		// upstreams that do their own authentication.
		clone := r.Clone(r.Context())
		clone.Header = r.Header.Clone()
		clone.Header.Del("Authorization")
		next.ServeHTTP(w, clone)
	})
}

func newReverseProxy(r Route) (http.Handler, error) {
	target, err := url.Parse(r.Proxy)
	if err != nil {
		// url.Error embeds the raw URL, password included;
		// report only the underlying parse failure.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return nil, fmt.Errorf("route %s: invalid proxy URL: %w", r.Path, err)
	}
	if (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return nil, fmt.Errorf("route %s: proxy must be http(s)://host[:port], got %q", r.Path, target.Redacted())
	}
	if target.RawQuery != "" {
		// A query in the proxy URL would be merged into every
		// upstream request and printed in full in error logs
		// (Redacted only covers userinfo), so a "?api_key=..."
		// there leaks. Don't echo it.
		return nil, fmt.Errorf("route %s: proxy URL must not contain a ?query", r.Path)
	}
	if target.Fragment != "" {
		// A fragment is never sent to an upstream, so one in the
		// proxy URL is a config mistake that would be silently
		// dropped. Don't echo it: it may carry a token.
		return nil, fmt.Errorf("route %s: proxy URL must not contain a #fragment", r.Path)
	}
	preserveHost := boolOr(r.PreserveHost, true)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	// The default transport honors HTTP_PROXY/HTTPS_PROXY from the
	// environment, which would reroute upstream requests — client
	// Authorization and proxy-URL credentials included — through
	// whatever proxy the environment names. The configured
	// upstream is the destination; dial it directly.
	transport.Proxy = nil
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ExpectContinueTimeout = time.Second
	transport.MaxIdleConnsPerHost = 32

	return &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1, // stream responses (SSE, chunked) immediately
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// SetURL does not copy userinfo, and the transport
			// (unlike http.Client) does not turn URL userinfo
			// into an Authorization header, so credentials in
			// the proxy URL ("http://user:pw@host") would be
			// silently ignored and the upstream would 401 every
			// request. Send them explicitly, unless the client
			// already sent an Authorization header of its own.
			if target.User != nil && pr.Out.Header.Get("Authorization") == "" {
				password, _ := target.User.Password()
				cred := target.User.Username() + ":" + password
				pr.Out.Header.Set("Authorization",
					"Basic "+base64.StdEncoding.EncodeToString([]byte(cred)))
			}
			if preserveHost {
				pr.Out.Host = pr.In.Host
			}
			pr.SetXForwarded()
		},
		ErrorHandler: func(w http.ResponseWriter, req *http.Request, err error) {
			// Redacted: the target may carry a password in
			// its userinfo, which must not land in the log.
			// The path is logged escaped: req.URL.Path is
			// decoded, so a request for /api/foo%0aFAKE would
			// otherwise forge a second log line.
			log.Printf("proxy %s %s -> %s: %s", req.Method, req.URL.EscapedPath(),
				target.Redacted(),
				strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(err.Error()))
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

	// Route matching must see the same path the handler will act
	// on. The file handler cleans the path, so without this a
	// request for "/./private/secret" or "/x/../private/secret"
	// would skip a "/private/" route (and its basic_auth) yet
	// still be served that file by a catch-all route.
	req := r
	if cleaned := normalizeRequestPath(r.URL.Path, runtime.GOOS == "windows"); cleaned != r.URL.Path {
		clone := r.Clone(r.Context())
		u := *r.URL
		u.Path = cleaned
		u.RawPath = ""
		clone.URL = &u
		req = clone
	}

	host := normalizeHost(req.Host)
	for _, rh := range s.routes {
		if rh.route.Host != "" && !strings.EqualFold(rh.route.Host, host) {
			continue
		}
		if !pathMatchesFold(rh.route.Path, req.URL.Path, runtime.GOOS == "windows") {
			continue
		}
		if rh.route.StripPrefix && rh.route.Path != "/" {
			clone := req.Clone(context.WithValue(req.Context(), origPathKey{}, req.URL.Path))
			u := *req.URL
			u.Path = stripPrefix(rh.route.Path, req.URL.Path)
			u.RawPath = ""
			clone.URL = &u
			req = clone
		}
		rh.handler.ServeHTTP(lw, req)
		return
	}
	http.NotFound(lw, req)
}

// normalizeRequestPath reduces a request (or route) path to the
// canonical form used for matching and handling: "." and ".."
// segments and duplicate slashes are resolved, preserving a
// trailing slash. On Windows it also maps the spellings the
// filesystem treats as equivalent — backslash separators and
// trailing dots/spaces in a segment ("/private./secret" opens
// private\secret) — so they cannot alias past a route either.
func normalizeRequestPath(p string, windows bool) string {
	if p == "" || p[0] != '/' {
		return p // e.g. OPTIONS *
	}
	if windows {
		p = strings.ReplaceAll(p, "\\", "/")
		segs := strings.Split(p, "/")
		for i, seg := range segs {
			if seg != "." && seg != ".." {
				segs[i] = strings.TrimRight(seg, ". ")
			}
		}
		p = strings.Join(segs, "/")
	}
	cleaned := path.Clean(p)
	if strings.HasSuffix(p, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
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

// validateRouteHost rejects a config host that can never match an
// incoming Host header — a URL, a wildcard ("*.example.com" is not
// supported), a non-numeric port, or characters a Host header cannot
// carry. Without this the route is silently dead and every request
// for it 404s (or falls through to a catch-all route) with no hint
// that the config is wrong.
func validateRouteHost(host string) error {
	if host == "" {
		return nil
	}
	if strings.Contains(host, "://") {
		return fmt.Errorf("host %q must be a hostname, not a URL", host)
	}
	h := host
	if split, port, err := net.SplitHostPort(host); err == nil {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("host %q: port must be a number from 1 to 65535", host)
		}
		h = split
	}
	h = strings.TrimSuffix(strings.Trim(h, "[]"), ".")
	if h == "" {
		return fmt.Errorf("host %q is not a hostname", host)
	}
	if net.ParseIP(h) != nil {
		return nil
	}
	if strings.Contains(h, ":") {
		return fmt.Errorf("host %q is not a valid IP address", host)
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" {
			return fmt.Errorf("host %q is not a hostname", host)
		}
		for _, c := range label {
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' ||
				c >= '0' && c <= '9' || c == '-' || c == '_' {
				continue
			}
			return fmt.Errorf("host %q: wildcards are not supported, and a hostname may only contain letters, digits, '-' and '_'", host)
		}
	}
	return nil
}

// validateRedirectTarget rejects a redirect target that would emit
// a mangled Location: spaces/control characters (Go rewrites them),
// and placeholders other than {path}/{uri}, which would be sent
// literally — a typo like {paths} silently redirecting nowhere
// useful.
func validateRedirectTarget(target string) error {
	for i := 0; i < len(target); i++ {
		if b := target[i]; b <= ' ' || b == 0x7f {
			return fmt.Errorf("redirect target %q contains spaces or control characters", target)
		}
		if target[i] == '{' {
			end := strings.IndexByte(target[i:], '}')
			if end < 0 {
				return fmt.Errorf("redirect target %q has an unclosed placeholder", target)
			}
			switch ph := target[i : i+end+1]; ph {
			case "{path}", "{uri}":
				i += end
			default:
				return fmt.Errorf("redirect target %q: unknown placeholder %s (only {path} and {uri} are supported)", target, ph)
			}
		}
	}
	return nil
}

// validateHeaders rejects response headers Go would silently drop
// or mangle when writing the response: an invalid name (with a
// space, say) never reaches the client, a CR/LF in the value is
// rewritten to spaces, and two names differing only in case race
// each other because header names are case-insensitive and map
// iteration order is random.
func validateHeaders(headers map[string]string) error {
	names := make([]string, 0, len(headers))
	for name := range headers {
		names = append(names, name)
	}
	sort.Strings(names)
	seen := make(map[string]string, len(headers))
	for _, name := range names {
		if name == "" || strings.IndexFunc(name, func(c rune) bool {
			return !strings.ContainsRune("!#$%&'*+-.^_`|~", c) &&
				!(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9')
		}) >= 0 {
			return fmt.Errorf("invalid header name %q", name)
		}
		if prev, ok := seen[strings.ToLower(name)]; ok {
			return fmt.Errorf("headers %q and %q are the same header (names are case-insensitive)", prev, name)
		}
		seen[strings.ToLower(name)] = name
		// Framing and hop-by-hop headers are owned by the server:
		// a configured Content-Length truncates or hangs the
		// response, Transfer-Encoding/Connection rewrite its
		// framing, and Host/Proxy-* are not response headers.
		switch strings.ToLower(name) {
		case "content-length", "transfer-encoding", "connection",
			"trailer", "keep-alive", "host":
			return fmt.Errorf("header %q must not be set in headers", name)
		}
		if strings.HasPrefix(strings.ToLower(name), "proxy-") {
			return fmt.Errorf("header %q must not be set in headers", name)
		}
		if v := headers[name]; v != strings.Trim(v, " \t") {
			return fmt.Errorf("header %q: value has leading or trailing whitespace, which would be silently trimmed", name)
		}
		for i := 0; i < len(headers[name]); i++ {
			if b := headers[name][i]; b != '\t' && (b < 0x20 || b == 0x7f) {
				return fmt.Errorf("header %q: value contains control characters", name)
			}
		}
	}
	return nil
}

// pathMatches reports whether prefix matches p on a path-segment
// boundary: "/api" matches "/api" and "/api/x" but not "/apix".
func pathMatches(prefix, p string) bool {
	return pathMatchesFold(prefix, p, false)
}

// pathMatchesFold is pathMatches with optional case folding. On
// Windows the filesystem is case-insensitive, so "/PRIVATE/secret"
// is the same file as "/private/secret" and must match the same
// route (including its basic_auth).
func pathMatchesFold(prefix, p string, fold bool) bool {
	if prefix == "/" {
		return true
	}
	prefix = strings.TrimSuffix(prefix, "/")
	if fold {
		return strings.EqualFold(p, prefix) ||
			(len(p) > len(prefix) && strings.EqualFold(p[:len(prefix)], prefix) && p[len(prefix)] == '/')
	}
	return p == prefix || strings.HasPrefix(p, prefix+"/")
}

// stripPrefix removes the route prefix's segments from p. It cuts
// by segment count rather than by the prefix string, so a request
// path that matched case-insensitively ("/API/things" for route
// "/api") still strips to "/things".
func stripPrefix(prefix, p string) string {
	segments := strings.Count(strings.TrimSuffix(prefix, "/"), "/")
	rest := p
	for i := 0; i < segments; i++ {
		idx := strings.Index(rest[1:], "/")
		if idx < 0 {
			return "/"
		}
		rest = rest[1+idx:]
	}
	if rest == "" {
		return "/"
	}
	return rest
}

// configFileInfo stats the loaded config file, if any, so file
// routes can refuse to serve it. It is statted per request rather
// than cached at startup, so replacing the config file does not
// make the new file servable under the old file's identity.
func configFileInfo(configPath string) os.FileInfo {
	if configPath == "" {
		return nil
	}
	info, err := os.Stat(configPath)
	if err != nil {
		return nil
	}
	return info
}

func fileHandler(root string, browse, hideDotfiles bool, urlPrefix, configPath string) http.Handler {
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
		if cfgInfo := configFileInfo(configPath); cfgInfo != nil && os.SameFile(info, cfgInfo) {
			// Never serve the config file itself, however it
			// was reached: inside the root, through a symlink
			// or hard link, or on a case-insensitive
			// filesystem. SameFile covers all of those.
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
				if cfgInfo := configFileInfo(configPath); cfgInfo == nil || !os.SameFile(st, cfgInfo) {
					serveFile(w, r, index, st)
					return
				}
				// index.html is (or links to) the config
				// file: fall through to listing/404.
			}
			if !browse {
				http.NotFound(w, r)
				return
			}
			serveListing(w, r, full, clean, hideDotfiles, configPath)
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

func serveListing(w http.ResponseWriter, r *http.Request, dir, urlPath string, hideDotfiles bool, configPath string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	cfgInfo := configFileInfo(configPath)
	visible := entries[:0]
	for _, e := range entries {
		if hideDotfiles && strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if cfgInfo != nil {
			// Stat (not e.Info) so a symlink to the config
			// file is hidden too, not just the file itself.
			if info, err := os.Stat(filepath.Join(dir, e.Name())); err == nil && os.SameFile(info, cfgInfo) {
				continue
			}
		}
		visible = append(visible, e)
	}
	entries = visible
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

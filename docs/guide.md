# tiny-server guide

tiny-server is a plain-HTTP file server and reverse proxy in a single
binary. It serves static files, reverse-proxies to HTTP/HTTPS
upstreams, and supports redirects, custom response headers, and HTTP
Basic authentication. It is configured with command-line flags, a JSON
config file, or both.

## Contents

- [Install](#install)
- [Quick start](#quick-start)
- [Command-line flags](#command-line-flags)
- [Config file](#config-file)
- [Routes](#routes)
  - [File server routes](#file-server-routes)
  - [Reverse proxy routes](#reverse-proxy-routes)
  - [Redirect routes](#redirect-routes)
  - [Custom headers](#custom-headers)
  - [Host matching](#host-matching)
- [Basic authentication](#basic-authentication)
- [Examples](#examples)
- [Logging](#logging)
- [Running as a service](#running-as-a-service)
- [Security notes](#security-notes)
- [Building from source](#building-from-source)
- [Releases](#releases)
- [Troubleshooting](#troubleshooting)
- [Limitations](#limitations)

## Install

Download the archive for your platform from the
[Releases](../../releases) page:

| Platform      | Archive                                        |
|---------------|------------------------------------------------|
| Linux x86-64  | `tiny-server-<version>-linux-amd64.tar.gz`     |
| Linux ARM64   | `tiny-server-<version>-linux-arm64.tar.gz`     |
| Windows x64   | `tiny-server-<version>-windows-amd64.zip`      |

Each archive contains the `tiny-server` binary (`tiny-server.exe` on
Windows), the README, an example config, and the license. A `.sha256`
file next to each archive lets you verify the download:

```sh
sha256sum -c tiny-server-<version>-linux-amd64.tar.gz.sha256
tar xzf tiny-server-<version>-linux-amd64.tar.gz
./tiny-server-<version>-linux-amd64/tiny-server -version
```

There is nothing else to install: no runtime, no dependencies, no
config directory. Copy the binary anywhere and run it.

## Quick start

Serve the current directory on port 8080:

```sh
tiny-server
# 2026/12/11 19:00:00 tiny-server <version> listening on :8080 (root .)
```

Then open <http://localhost:8080/>. A directory request serves that
directory's `index.html` if one exists.

Serve a specific directory on a specific address, proxy an API, and
protect everything with a password:

```sh
tiny-server -listen :8080 -root /srv/www \
  -proxy /api/=http://127.0.0.1:9000 \
  -auth alice:s3cret
```

Requests to `/api/...` go to the upstream with the `/api` prefix
stripped; everything else is served from `/srv/www`.

## Command-line flags

| Flag       | Default | Meaning |
|------------|---------|---------|
| `-listen`  | `:8080` | Listen address, e.g. `:8080`, `127.0.0.1:8080`, `[::]:8080`. Overrides the config file. |
| `-root`    | `.`     | Document root for the file server. Overrides the config file. |
| `-browse`  | off     | Enable directory listings for directories without `index.html`. |
| `-proxy`   | —       | Reverse proxy route, repeatable: `-proxy /api/=http://127.0.0.1:9000`. The path prefix is stripped before forwarding, except for `-proxy /=...`, which proxies everything. Flag routes take precedence over config routes, and a catch-all file route for `-root` is added automatically. |
| `-auth`    | —       | Protect all routes with HTTP Basic authentication: `-auth user:password`. The password may contain `:`; the first colon separates user and password. |
| `-config`  | —       | Path to a JSON config file. If omitted, `config.json` in the working directory is loaded automatically when it exists. |
| `-version` | —       | Print the version and exit. |

Flags override the config file where they overlap (`-listen`, `-root`,
`-browse`, `-auth`); an explicit `-browse=false` turns off listings
enabled in the config file (a route with its own `browse` setting
still follows that). `-proxy` routes are added in front of config
routes. Positional arguments are rejected with an error, so
`tiny-server myconfig.json` fails instead of silently serving the
current directory (use `-config myconfig.json`).

Stop the server with Ctrl-C, or send it `SIGTERM`; it shuts down
gracefully, waiting up to 10 seconds for in-flight requests.

## Config file

The config file is JSON. Unknown fields are rejected, so typos fail
loudly at startup instead of being silently ignored; data after the
JSON object is rejected too. See
[config.example.json](../config.example.json) for a complete example.

The config file itself is never served by a file route, even when it
sits inside the document root (the natural layout with `config.json`
in the working directory and the default root `.`), is reached
through a symlink or hard link, or would appear in a directory
listing — it can contain passwords, so it returns `404` like a
dotfile.

Top-level fields:

| Field           | Type    | Default | Meaning |
|-----------------|---------|---------|---------|
| `listen`        | string  | `:8080` | Listen address. |
| `root`          | string  | `.`     | Default document root for file routes. |
| `browse`        | bool    | `false` | Directory listings on/off (default for file routes). |
| `hide_dotfiles` | bool    | `true`  | Return 404 for any path containing a segment starting with `.` (e.g. `/.git/config`, `/app/.env`). |
| `access_log`    | bool    | `true`  | Log one line per request to stderr. |
| `basic_auth`    | object  | —       | Credentials applied to every route that does not define its own. See [Basic authentication](#basic-authentication). |
| `routes`        | array   | —       | Route list. If empty, a single file route serving `root` at `/` is used. |

Example:

```json
{
  "listen": ":8080",
  "root": "/srv/www",
  "browse": false,
  "hide_dotfiles": true,
  "access_log": true,
  "routes": [
    { "path": "/api/", "proxy": "http://127.0.0.1:9000", "strip_prefix": true },
    { "path": "/", "root": "/srv/www" }
  ]
}
```

## Routes

Each route matches requests by host and path, then does exactly one
of: serve files, reverse-proxy, or redirect. A route is a file route
unless it sets `proxy` or `redirect`; setting both is a startup
error, as is a field that does not apply to the route's kind (a
`root` on a proxy route, a `status` on a file route, and so on) —
such a field would otherwise be silently ignored.

Route fields:

| Field           | Type   | Default | Meaning |
|-----------------|--------|---------|---------|
| `host`          | string | —       | Only match this `Host` (case-insensitive; port and trailing root dot ignored, IPv6 brackets optional). Empty matches any host. Wildcards are not supported; a host that could never match is a startup error. |
| `path`          | string | `/`     | Path prefix to match, on a segment boundary: `/api` matches `/api` and `/api/x`, but not `/apix`. |
| `root`          | string | top-level `root` | Document root (file routes). |
| `browse`        | bool   | top-level `browse` | Directory listings for this route. |
| `proxy`         | string | —       | Upstream URL, `http://` or `https://`, e.g. `http://127.0.0.1:9000`. Makes this a proxy route. |
| `strip_prefix`  | bool   | `false` | Remove the matched `path` prefix before handing the request to the handler. `/api/users` with path `/api/` becomes `/users`; an exact match becomes `/`. |
| `preserve_host` | bool   | `true`  | Proxy routes: forward the incoming `Host` header. Set `false` to send the upstream's host instead. |
| `redirect`      | string | —       | Redirect target. `{path}` is replaced with the request path, `{uri}` with path + query string. Makes this a redirect route. |
| `status`        | int    | `302`   | Redirect status code: `301`, `302`, `303`, `307` or `308`. Anything else is a startup error (other 3xx codes, like `304`, do not send the client to the target). |
| `headers`       | object | —       | Response headers to set on every response from this route. |
| `basic_auth`    | object | top-level `basic_auth` | Credentials for this route. |

Matching order: longer path prefixes are tried before shorter ones,
and host-specific routes before generic ones at the same path, so
route order in the
file rarely matters. The first matching route handles the request;
if none match, the response is `404 Not Found`. Two routes for the
same host and path (`/admin` and `/admin/` count as the same) are a
startup error, since only one of them could ever match; a `-proxy`
flag route is the exception, shadowing the config route it
duplicates.

The request path is cleaned before matching — `.` and `..` segments
and duplicate slashes are resolved — so `/./private/secret`,
`/x/../private/secret`, and `/private/secret` all match the same
route, including its `basic_auth`. On Windows, backslash separators,
trailing dots/spaces in a segment, and letter case are likewise
treated the way the Windows filesystem treats them.

### File server routes

- The document root must exist and be a directory at startup;
  otherwise the server exits with an error instead of 404ing
  every request.
- Only `GET` and `HEAD` are allowed; other methods get `405`.
- A directory request serves `index.html` inside it when present.
  Without one, it returns a directory listing if `browse` is on,
  otherwise `404`. A directory requested without a trailing slash
  (`/dir`) redirects to the slash form (`/dir/`) so relative links
  resolve inside the directory.
- Range requests (`Range: bytes=...`), conditional requests
  (`If-Modified-Since`, `If-None-Match`), and content-type detection
  are handled, so resumable downloads and browser caching work.
- Paths are cleaned and confined to the document root: `..` cannot
  escape it. Symlinks inside the root are followed, including ones
  pointing outside it — only create such symlinks deliberately.
- Dotfiles are hidden by default (`hide_dotfiles`).
- Only regular files are served; FIFOs, devices and sockets in the
  root return `404` instead of being opened.

### Reverse proxy routes

- The upstream may be `http://` or `https://`, and may include a base
  path: `"proxy": "http://127.0.0.1:9000/base"` forwards `/x` to
  `/base/x`.
- Basic auth for the upstream can be put in the proxy URL's userinfo:
  `"proxy": "http://user:password@127.0.0.1:9000"` sends those
  credentials to the upstream (unless the client sent its own
  `Authorization` header to a route without `basic_auth`). The
  password is redacted from error messages and logs.
- `X-Forwarded-For`, `X-Forwarded-Host`, and `X-Forwarded-Proto` are
  set for the upstream.
- Responses are streamed without buffering, so server-sent events,
  chunked responses, and large downloads pass through as they arrive.
  WebSocket upgrades are supported.
- A `#fragment` in the proxy URL is a startup error: fragments are
  never sent to an upstream, so one there is a config mistake. A
  `?query` is likewise a startup error, so credentials in it cannot
  leak into error logs.
- `HTTP_PROXY`/`HTTPS_PROXY` in the environment are ignored: the
  configured upstream is always dialed directly.
- If the upstream cannot be reached, the client gets
  `502 Bad Gateway` and the error is logged.
- Dial and TLS handshake timeouts are 10 seconds. There is no response
  timeout, so long-lived streams are not cut off.

### Redirect routes

```json
{ "path": "/old/", "redirect": "/new{path}", "status": 301 }
```

`GET /old/page` redirects to `/new/old/page`. Use `strip_prefix` if
the prefix should not be carried over:

```json
{ "path": "/old/", "redirect": "https://example.com{path}",
  "strip_prefix": true, "status": 308 }
```

`GET /old/page?x=1` redirects to `https://example.com/page`. Use
`{uri}` instead of `{path}` to keep the query string. The substituted
path stays percent-escaped, so a request for `/old/page%3Fadmin=1`
cannot inject a query into the target. A target containing spaces or
an unknown placeholder like `{paths}` is a startup error.

### Custom headers

```json
{
  "path": "/",
  "root": "/srv/www",
  "headers": {
    "X-Content-Type-Options": "nosniff",
    "Cache-Control": "public, max-age=3600"
  }
}
```

Headers are set on every response from the route, including a `401`
from basic auth and errors generated by the handler, and they
replace a same-named header from a proxy upstream rather than being
sent alongside it. An invalid header name, a
value containing control characters, or two names that differ only in
case is a startup error, rather than being silently dropped or
mangled when the response is written. Framing and hop-by-hop headers
(`Content-Length`, `Transfer-Encoding`, `Connection`, `Trailer`,
`Keep-Alive`, `Host`, `Proxy-*`) cannot be set this way.

### Host matching

Serve different content per hostname on the same port:

```json
{
  "listen": ":8080",
  "routes": [
    { "host": "files.example.com", "path": "/", "root": "/srv/files", "browse": true },
    { "host": "app.example.com",   "path": "/", "proxy": "http://127.0.0.1:9000" },
    { "path": "/", "root": "/srv/default" }
  ]
}
```

## Basic authentication

Protect everything from the command line:

```sh
tiny-server -auth alice:s3cret
```

Or in the config, globally and/or per route. A route's own
`basic_auth` replaces the global one for that route:

```json
{
  "basic_auth": { "username": "alice", "password": "s3cret" },
  "routes": [
    { "path": "/admin/", "proxy": "http://127.0.0.1:9001",
      "basic_auth": { "username": "bob", "password": "hunter2", "realm": "admin" } },
    { "path": "/", "root": "/srv/www" }
  ]
}
```

Fields: `username` and `password` (both required; an empty password
is a startup error, and the username must not contain `:`), and
`realm` (the label
browsers show in the login prompt; default `Restricted`).

Requests without valid credentials get `401 Unauthorized` with a
`WWW-Authenticate: Basic` challenge. Username and password are
compared in constant time.

Credentials checked by tiny-server are not forwarded to a proxy
upstream — they were presented to tiny-server, and the upstream
should not receive (or log) the password. If the upstream needs its
own basic auth, put it in the proxy URL's userinfo instead (see
[Reverse proxy routes](#reverse-proxy-routes)). A route without
`basic_auth` passes the client's `Authorization` header through
untouched, for upstreams that authenticate clients themselves.

### Keeping the password out of the config

The password may be stored as `sha256:<hex>` — the SHA-256 digest of
the password — so the config file does not contain the password
itself:

```sh
printf %s 's3cret' | sha256sum
# <hex digest>  -
```

```json
"basic_auth": { "username": "alice", "password": "sha256:<hex digest>" }
```

Note this only hides the password from someone reading the file; a
leaked digest can still be brute-forced offline, so use a strong
password and keep the config file's permissions tight.

## Examples

### Static site with an API backend

```json
{
  "listen": ":8080",
  "root": "/srv/www",
  "routes": [
    { "path": "/api/", "proxy": "http://127.0.0.1:9000", "strip_prefix": true },
    { "path": "/ws/",  "proxy": "http://127.0.0.1:9000", "strip_prefix": true },
    { "path": "/", "root": "/srv/www",
      "headers": { "X-Content-Type-Options": "nosniff" } }
  ]
}
```

### Password-protected file sharing with listings

```sh
tiny-server -listen :8080 -root /srv/shared -browse -auth alice:s3cret
```

### Several backends behind one port

```sh
tiny-server -listen :8080 \
  -proxy /grafana/=http://127.0.0.1:3000 \
  -proxy /api/=http://127.0.0.1:9000 \
  -root /srv/www
```

Note some web apps assume they are served from `/` and break under a
path prefix unless they have a "base path" setting; check the app's
own configuration if links or assets 404 through the proxy.

### Local development

```sh
# Serve a build output directory on localhost only
tiny-server -listen 127.0.0.1:5173 -root ./dist
```

## Logging

Startup, config loading, proxy errors, and (unless `access_log` is
off) one line per request go to stderr:

```text
2026/12/11 19:00:00 tiny-server <version> listening on :8080 (root /srv/www)
2026/12/11 19:00:05 203.0.113.7:51234 GET /index.html 200 4213 2ms
2026/12/11 19:00:06 203.0.113.7:51235 GET /api/users 200 183 14ms
2026/12/11 19:00:07 proxy GET /users -> http://127.0.0.1:9000: dial tcp 127.0.0.1:9000: connect: connection refused
```

Access log fields: client address, method, request URI, status,
response bytes, duration.

## Running as a service

Linux with systemd — `/etc/systemd/system/tiny-server.service`:

```ini
[Unit]
Description=tiny-server
After=network.target

[Service]
ExecStart=/usr/local/bin/tiny-server -config /etc/tiny-server/config.json
Restart=on-failure
DynamicUser=yes
ProtectSystem=strict
ReadOnlyPaths=/srv/www

[Install]
WantedBy=multi-user.target
```

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now tiny-server
journalctl -u tiny-server -f
```

Adjust `ReadOnlyPaths` to your document roots, and drop `DynamicUser`
if the server must read files owned by a specific user. Binding to
ports below 1024 as a non-root user requires
`AmbientCapabilities=CAP_NET_BIND_SERVICE` in the unit, or listen on a
high port and forward to it.

On Windows, run `tiny-server.exe` from a terminal, or register it
with your preferred service wrapper.

## Security notes

- tiny-server speaks **plain HTTP only**. Basic auth credentials and
  all traffic are visible to anyone who can observe the network. Use
  it on a trusted LAN/VPN, or behind a TLS-terminating proxy, before
  exposing it to the internet.
- Directory listings (`browse`) reveal file names and sizes; enable
  them only where that is acceptable.
- Dotfiles are hidden by default; turning `hide_dotfiles` off can
  expose files like `.env` or `.git/` inside the document root.
- Per-route `basic_auth` applies to the cleaned request path, so
  dot-segment spellings of a protected path cannot slip past it
  to a catch-all route.
- The config file is never served, even from inside the document
  root, and credentials checked by `basic_auth` are not forwarded
  to proxy upstreams.
- Symlinks inside the document root are followed, even to targets
  outside it.
- Keep config files containing passwords readable only by the user
  running the server (`chmod 600 config.json`).

## Building from source

Requires Go 1.23 or newer. There are no third-party dependencies.

```sh
git clone https://github.com/nullsi/tiny-server.git
cd tiny-server
go test ./...
go build -trimpath -ldflags "-s -w -buildid=" -o tiny-server .
./tiny-server -version
```

Cross-compile by setting `GOOS`/`GOARCH`, e.g.
`GOOS=windows GOARCH=amd64 go build ...`.

## Releases

Pushing to `main` builds, smoke-tests, and publishes a GitHub Release
named after the short commit id, with archives for linux/amd64,
linux/arm64, and windows/amd64 plus SHA-256 checksums. Running the
**Build** workflow manually with a version input publishes that
version instead.

## Troubleshooting

**`address already in use`** — another process is listening on the
port. Pick a different `-listen` address or stop the other process.

**Everything returns 404** — check that `root` points at the directory
you expect (relative paths are relative to the working directory, not
the binary), and that a directory request has an `index.html` or
`browse` enabled. With config routes, remember there is no automatic
catch-all: add a `{ "path": "/", ... }` route if you want one.

**Proxy returns 502** — the upstream is unreachable; the log line
shows the exact dial error. Check the upstream is running and the
`proxy` URL's host and port are right.

**Proxy works but the app's links/assets break** — the app probably
assumes it lives at `/`. Either proxy it at `/` (with host matching
if needed), keep the prefix (`strip_prefix: false`) if the app is
mounted under that prefix, or set the app's base-path option.

**401 even with the right password** — check for a route-level
`basic_auth` overriding the global one, and that a `sha256:` password
is the digest of the password with no trailing newline
(`printf %s`, not `echo`).

**Config rejected at startup** — unknown fields are errors by design;
the message names the field. Also check for trailing commas, which
JSON does not allow.

## Limitations

- Plain HTTP only; no TLS termination.
- One username/password pair per route (or globally); no user
  database, sessions, or other auth schemes.
- No virtual-host TLS, HTTP/2 push, caching layer, rate limiting, or
  request rewriting beyond prefix stripping and redirects.
- No SPA fallback routing: unknown paths return 404 rather than
  `index.html`.
- Config changes require a restart; there is no reload.

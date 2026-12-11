# tiny-server

A minimal plain-HTTP **file server + reverse proxy** in a single small
binary, written in Go using only the standard library. It serves static
files, reverse-proxies to HTTP/HTTPS upstreams, and supports redirects,
custom response headers, and HTTP Basic authentication, configured by
flags or a JSON config file.

Builds are published for `linux/amd64`, `linux/arm64`, and
`windows/amd64`.

Full documentation: [docs/guide.md](docs/guide.md).

## Usage

Serve the current directory on port 8080:

```sh
tiny-server
```

With flags:

```sh
tiny-server -listen :8080 -root /srv/www \
  -proxy /api/=http://127.0.0.1:9000 \
  -auth alice:s3cret
```

`-proxy` is repeatable; the path prefix is stripped before forwarding
unless it is `/`. `-auth user:password` protects all routes with HTTP
Basic authentication.

Or with a JSON config file (see
[config.example.json](config.example.json)); if `config.json` exists
in the working directory it is loaded automatically:

```sh
tiny-server -config config.json
```

## Config

Top-level fields: `listen`, `root`, `browse` (directory listings,
default off), `hide_dotfiles` (default on), `access_log` (default
on), `basic_auth` (applies to every route without its own), and
`routes`.

Each route matches by optional `host` and longest `path` prefix
(on a path-segment boundary), and does one of:

- **File server** — `root` (defaults to the top-level root), optional
  per-route `browse`. Serves `index.html` for directories, supports
  range and conditional requests.
- **Reverse proxy** — `proxy: "http://host:port"` (https upstreams
  work too), optional `strip_prefix`, `preserve_host` (default on).
  Sets `X-Forwarded-For/Host/Proto`, streams responses, supports
  WebSocket upgrades.
- **Redirect** — `redirect: "/new{path}"`, optional `status`
  (default 302). `{path}` and `{uri}` are substituted.

Any route can also set response `headers` and `basic_auth`:

```json
"basic_auth": {"username": "alice", "password": "s3cret", "realm": "api"}
```

The password may instead be `"sha256:<hex digest>"` so the config
file does not contain the password itself, e.g. generated with
`printf %s 's3cret' | sha256sum`. Note Basic auth over plain HTTP is
only as safe as the network it runs on — put it behind a TLS
terminator or a trusted LAN/VPN.

## Releases

Pushing to `main` builds, smoke-tests, and publishes a GitHub Release
named after the short commit id, with archives plus SHA-256 checksums.
To publish a different version, run the **Build** workflow manually
with a version input.

## Build locally

```sh
go build -trimpath -ldflags "-s -w -buildid=" -o tiny-server .
./tiny-server -version
```

# Tomato Live web frontend

The customer app at `/` and the admin console at `/admin`, served by one Go
binary, `frontend/cmd/web`, on port **8081**. Server-rendered `html/template`
+ HTMX + Alpine.js for small UI state + Leaflet for maps + Server-Sent Events
for live updates. No Node, no SPA framework, no build step: templates,
styles, scripts, fonts and images are embedded with `go:embed` and vendored
under `frontend/static`.

Phase status: **frontend-1-foundation** — research (`DESIGN.md`), the `web`
binary, layouts, assets, Docker and compose, sign up / sign in / sign out,
the admin sign-in and role gate. Customer screens (catalog, cart, checkout,
tracking, support) arrive in patch 2; the admin dashboard in patch 3.

## Run it

```sh
make web            # plain-http localhost, Secure cookie off
# or
docker compose --profile web up -d web   # 127.0.0.1:8081
```

The binary uses the same `DATABASE_URL`, `REDIS_ADDR`, `JWT_SECRET`,
`ADMIN_EMAIL`/`ADMIN_PASSWORD`, rate-limit and proxy env as the API, plus
its own:

| Variable | Default | Meaning |
|---|---|---|
| `WEB_ADDR` | `:8081` | listen address |
| `WEB_COOKIE_SECURE` | `true` | Secure flag on the session cookie; turn off for plain-http localhost |

## Reverse proxy

The web app is served at the root of `app.roop-dev.space` (customer at `/`,
admin at `/admin`); the JSON API stays on its own host. Two rules matter:

1. **No buffering for SSE.** Every live page streams `text/event-stream`;
   a buffering proxy would hold events until its buffer fills. Disable
   buffering for the whole app or at least for the event routes.
2. **Forward the real client IP** only if this proxy is the direct peer:
   set `TRUSTED_PROXIES` to the proxy's address so rate limits count the
   real clients, not the proxy.

nginx:

```nginx
server {
    listen 443 ssl;
    server_name app.roop-dev.space;

    location / {
        proxy_pass http://web:8081;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;

        # SSE: no buffering, no request buffering, long read timeout
        proxy_buffering off;
        proxy_request_buffering off;
        proxy_cache off;
        proxy_read_timeout 3600s;
        proxy_http_version 1.1;
        proxy_set_header Connection "";
        add_header X-Accel-Buffering no;
    }
}
```

Caddy (equivalent):

```caddy
app.roop-dev.space {
    reverse_proxy web:8081 {
        header_up Host {host}
        header_up X-Forwarded-For {remote_host}
        flush_interval -1
    }
}
```

With `TRUSTED_PROXIES` set to the proxy's IP or CIDR, the web app reads the
rightmost non-trusted hop from `X-Forwarded-For` for its login and register
windows — the same rule the API applies (DECISIONS 80).

## Security posture

- Sessions are JWTs from the shared `internal/auth` service, stored in an
  `HttpOnly`, `Secure` (configurable), `SameSite=Lax`, **host-only** cookie:
  no `Domain` attribute, so it never leaks to sibling subdomains.
- Every state-changing request passes Go's `http.CrossOriginProtection`:
  non-GET cross-origin posts are rejected with 403.
- Login and register rate-limit per IP (plus email for login) over Redis,
  honouring `TRUSTED_PROXIES` — the same windows as the API.
- Registration creates **customer** accounts only; admins sign in at
  `/admin/login` with the seeded `ADMIN_EMAIL` / `ADMIN_PASSWORD` account.
- Every admin page re-checks the role server-side; anonymous visitors are
  redirected to the admin login, non-admins get 403.

## Credits

The Go gopher was designed by Renée French and is used under the
[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/) license.
The gopher mascots (chef, delivery, support, takeout) are original
illustrations in the gopher style; the design tokens and UI patterns are
documented with their sources in `DESIGN.md`.

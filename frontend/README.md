# Tomato Live web frontend

The customer app at `/` and the admin console at `/admin`, served by one Go
binary, `frontend/cmd/web`, on port **8081**. Server-rendered `html/template`
+ HTMX + Alpine.js for small UI state + Leaflet for maps + Server-Sent Events
for live updates. No Node, no SPA framework, no build step: templates,
styles, scripts, fonts and images are embedded with `go:embed` and vendored
under `frontend/static`.

Phase status: **frontend-3-admin** — the customer screens shipped in
patch 2 (design record: `DESIGN.md`'s patch-2 section), and the admin
console is now live (patch-3 section): the operations overview, the
orders table and order detail, the riders list, the live fleet map and
the delays & surge page, all read-only, all behind the admin role gate
with one shared SSE stream at `/admin/stream`.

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
| `WEB_MOCK_PAY` | `true` | the Pay button runs the mock payment in-process through the payments service; the webhook secret never reaches the browser |
| `WEB_DEMO_AUTOPILOT` | `false` | catalog restaurants accept and ready paid orders, demo riders ping, accept, move and deliver — never on while graders or the simulator share the server |
| `WEB_CATALOG_SEED` | `true` | idempotently seed the demo catalog at boot |
| `WEB_CATALOG_RESTAURANTS` | `6` | how many demo restaurants to seed (1–24) |
| `WEB_CITY_LAT` / `WEB_CITY_LNG` | `DEFAULT_LAT` / `DEFAULT_LNG` | the city centre the catalog seeds around and the maps open on |

The customer screens in this patch: restaurant list at `/`, menu with
quantity steppers at `/restaurants/{id}`, basket at `/cart`, one-page
checkout at `/checkout` (map drop-off pick, idempotent Pay), history at
`/orders`, live tracking at `/orders/{id}` (timeline, map, ETA, cancel
from PLACED) and support chat at `/support`. The basket holds item ids
and quantities in the browser only; every price and total it shows is
rendered server-side from the catalog (`POST /cart/summary`). With the
demo autopilot on, orders you place progress by themselves; with it off
they rest at PLACED until a restaurant and rider act, exactly as the
API's contract says.
The admin console at `/admin` (desktop, read-only): the overview with
its KPI band, late-order alert strip and dispatch pulse; the orders
table whose whole view state lives in the URL (`/admin/orders?status=&
q=&page=&per=`) with live per-status counts and windowed pagination;
the order detail with its event log and offer history; the riders
screen with presence, load versus capacity and last seen; the live
fleet map over the same stream (riders, restaurants, drop-offs); and
the delays & surge page joining the support classifier's reasons with
the surge measurement and the waiting queue. Redis going down degrades
every screen to calm sentences, never error pages.

## Reverse proxy

The web app is served at the root of `app.roop-dev.space` (customer at `/`,
admin at `/admin`); the JSON API stays on its own host. Two rules matter:

1. **No buffering for SSE.** Every live page streams `text/event-stream`;
   a buffering proxy would hold events until its buffer fills. Disable
   buffering for the whole app or at least for the event routes.
2. **Forward the real client IP** only if this proxy is the direct peer:
   set `TRUSTED_PROXIES` to the proxy's address so rate limits count the
   real clients, not the proxy. With the site's compose network pinned
   to 172.30.0.0/24, a proxy on the Docker host is `172.30.0.1` — with
   it unset every visitor shares the proxy's address and the per-IP
   login and register windows protect nobody.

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

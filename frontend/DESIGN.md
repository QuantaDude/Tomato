# Tomato Live frontend design

Research-backed UI/UX direction for the web frontend. Eleven parallel research
agents surveyed primary sources (NN/g, Baymard, Carbon, GDS, USWDS, Material,
Apple HIG, Leaflet, MDN, web.dev, Maister); every pattern below cites where it
came from. Ideas only — no other product's code, images, text or brand.

## Sources

| Angle | Primary sources |
|---|---|
| Sign-up / sign-in | nngroup.com/articles/checklist-registration-login, nngroup.com/articles/password-creation, nngroup.com/articles/errors-forms-design-guidelines, baymard.com/research-articles/current-state-accounts-selfservice, m3.material.io/components/text-fields/guidelines, W3C WCAG 2.2 SC 2.5.5 |
| Restaurant browsing | nngroup.com/articles/cards-component, nngroup.com/articles/mobile-list-thumbnail, baymard.com/research-articles/list-item-design-ecommerce, baymard.com/research-articles/food-delivery-and-takeout-quantitative-ux-insights-2026, nngroup.com/articles/sticky-headers, web.dev/articles/browser-level-image-lazy-loading |
| Cart & checkout | baymard.com/checkout-usability, nngroup.com/articles/mobile-checkout-ux, nngroup.com/articles/shopping-cart, smashingmagazine.com/2017/05/better-form-design-one-thing-per-page, docs.stripe.com/api/idempotent_requests, design-system.service.gov.uk/components/error-summary |
| Live tracking | carbondesignsystem.com/components/progress-indicator/usage, designsystem.digital.gov/components/step-indicator, leafletjs.com/examples/mobile, leafletjs.com/reference.html, developer.mozilla.org/en-US/docs/Web/API/Server-sent_events, davidmaister.com/articles/the-psychology-of-waiting-lines |
| Support chat | nngroup.com/articles/chatbots, nngroup.com/articles/progress-indicators, smashingmagazine.com/2026/11/making-immersive-llm-chat-experiences-more-accessible, MDN ARIA live regions, tetralogical.com/blog/2024/05/01/why-are-my-live-regions-not-working |
| Ops dashboard | nngroup.com/articles/dashboards-preattentive, smashingmagazine.com/2025/09/ux-strategies-real-time-dashboards, grafana.com/docs/grafana/latest/visualizations/dashboards/build-dashboards/best-practices, service-manual.nhs.uk/design-system/components/tag, nngroup.com/articles/progressive-disclosure |
| Fleet map | leafletjs.com/reference.html, github.com/Leaflet/Leaflet.markercluster, github.com/ewoken/Leaflet.MovingMarker, github.com/CartoDB/basemap-styles, smashingmagazine.com/2016/04/improve-user-experience-real-time-features, developer.apple.com/design/human-interface-guidelines/maps |
| Tables & filtering | nngroup.com/articles/data-tables, nngroup.com/articles/applying-filters, nngroup.com/articles/alternatives-pagination-listing-pages, nngroup.com/articles/status-tracker-progress-update, carbondesignsystem.com (data table guidelines), design-system.service.gov.uk (table, tag, pagination), patternfly.org/components/table, baymard.com/blog/ecommerce-filter-ui |
| Typography & motion | Material web typography/animation tokens (github.com/material-components/material-components-web), web.dev/learn/design/typography, web.dev/articles/prefers-reduced-motion, MDN font-variant-numeric, htmx.org/docs, lukew.com/ff/entry.asp?1797 |
| Accessibility | W3C WCAG 2.2 Understanding docs (1.4.3, 2.4.7, 2.4.11, 2.5.8, 4.1.3), WAI-ARIA APG, MDN ARIA live regions, GOV.UK error summary, web.dev prefers-reduced-motion |
| Loading / empty / error | nngroup.com/articles/skeleton-screens, nngroup.com/articles/error-message-guidelines, design-system.service.gov.uk/components/error-summary, carbondesignsystem.com/patterns/empty-states-pattern, htmx.org/attributes/hx-disabled-elt, htmx.org/attributes/hx-indicator |

## Design tokens

Colour — the asset pack's palette, contrast-corrected for AA (WCAG 1.4.3;
ratios computed with the relative-luminance formula):

| Token | Value | Use |
|---|---|---|
| `--ink` | `#18313B` | primary text (13.62:1 on white — AAA) |
| `--paper` | `#FAFAF8` | page background |
| `--surface` | `#FFFFFF` | cards |
| `--line` | `#E8ECE8` | borders |
| `--tomato` | `#E53935` | brand: logotype, icons, large text (24px+); 4.23:1 on white — never normal-size text |
| `--tomato-bright` | `#C62828` | interactive red: buttons with white labels (5.62:1), links |
| `--tomato-dark` | `#A91F27` | pressed/hover states |
| `--leaf` | `#278A45` | success fills, large accents (4.37:1 — not normal text) |
| `--leaf-deep` | `#1E7A38` | success text and text-on-light (5.39:1) |
| `--gopher-blue` | `#55C5DF` | decorative, illustration ties, data-viz secondary |
| `--amber` | `#B8791D` | warning text on light backgrounds |
| `--muted` | `#5C6B63` | secondary text (5.7:1) |

Rules: red is reserved for "act now" and brand; status tags are adjectives on
soft tints, never colour alone (NHS tag guidance); tomato-on-leaf or
leaf-on-tomato are forbidden (1.03:1).

Type — one variable font: **Manrope** (latin + latin-ext subsets, wght 200–800,
tabular figures available; measured — DM Sans has no `tnum`, needs two files).
Scale (Material web tokens, 16px root, unitless line-heights):

| Token | Size / line | Weight | Tracking |
|---|---|---|---|
| `--fs-hero` | 2.125rem / 1.18 | 700 | -0.008em |
| `--fs-title` | 1.25rem / 1.6 | 600 | +0.0125em |
| `--fs-body` | 1rem / 1.5 | 400 | — |
| `--fs-secondary` | 0.875rem / 1.43 | 500 | +0.007em |
| `--fs-caption` | 0.75rem / 1.67 | 500 | +0.033em |
| `--fs-eyebrow` | 0.75rem / 1.67 | 700 | +0.17em, uppercase |

`font-variant-numeric: tabular-nums` on prices, ETAs, timers, order numbers,
page counters — every live-updating number.

Motion — tokens written once, only `transform`/`opacity` animate (MDN):

| Token | Value |
|---|---|
| `--dur-tap` | 75ms |
| `--dur-enter` | 200ms `cubic-bezier(0, 0, 0.2, 1)` (decelerate) |
| `--dur-exit` | 150ms `cubic-bezier(0.4, 0, 1, 1)` (accelerate) |
| `--dur-swap` | 300ms `cubic-bezier(0.4, 0, 0.2, 1)` |

Everything animated is authored inside `@media (prefers-reduced-motion:
no-preference)` — motion is opt-in, including SSE-driven pulses (vestibular
safety per web.dev).

Touch & focus — targets at least 44×44px with 8px gaps (WCAG 2.5.5 AAA; the
prompt's own floor); `:focus-visible { outline: 2px solid var(--ink);
outline-offset: 2px }`; `scroll-padding-bottom` sized to the sticky bottom nav
so focus is never obscured (WCAG 2.4.11).

Space — 4px base grid: 8/12/16/24/32 gutters; 360–430px layouts use 16px page
padding; the admin shell uses a 12px grid with 24px panel padding.

## Chosen patterns

Auth (NN/g checklist, Baymard, Material, WCAG): two-field single-column
forms; email keyboard (`type`/`inputmode`); no confirm-password field; show
password toggles (visible-by-default on sign-up, masked on sign-in); rules
visible while the password field is focused; validate on blur except the
password (live); errors replace helper text under the field, red + icon,
never colour alone; error summary at top with identical wording, focus moved
to it, "Error: " prefixed to `<title>` (GDS); full-width primary CTA ≥44px;
signed-out browsing never blocked; after auth, return the user to where they
were (`?next=` validated as a local path); admin signs in on a separate
`/admin` screen at desktop width, masked by default.

Browsing & menus (NN/g, Baymard, web.dev): restaurant list is a single-column
list of full-row links — thumbnail in a fixed aspect-ratio box on the left
(background colour doubles as placeholder), name, cuisine, one meta line
(rating · delivery time as a resolved estimate like "25–35 min" · price
band) with an identical attribute set on every row; one long menu page with
a thin, opaque sticky category bar and in-page anchors; item rows carry qty
steppers ≥44px; images get explicit width/height + `loading="lazy"` +
`decoding="async"`, hero gets `fetchpriority="high"`; a small catalog renders
whole — no pagination, no "load more".

Cart & checkout (Baymard, NN/g, Stripe, GDS): steppers apply immediately, no
"Update" button; per-row Remove link; order summary expanded at the top of
the checkout; fees surfaced before payment; the map pick uses a large centred
pin and typed-address fallback, never tiny markers; the pay button is
full-width, amount in the label ("Pay ₹425.00"), a visible busy state with a
spinner and a label swap ("Placing your order…") and `hx-disabled-elt` for
exactly the in-flight window; the idempotency key is minted when the
checkout page renders and reused across retries, regenerated only after the
order changes; rupee amounts format with Indian digit grouping, computed and
formatted server-side only.

Tracking (Carbon, USWDS, Leaflet, MDN, Maister): a vertical five-step
timeline (PLACED → ACCEPTED → READY → PICKED_UP → DELIVERED) with filled
connectors to the current step, `aria-current`, sr-only "completed/not
completed" labels and human words ("Order placed", "Food ready") — never raw
state names; CANCELLED replaces the track with a terminal error panel, and
the cancel action sits behind a confirm dialog; the map is a fixed-height
Leaflet block, `fitBounds([restaurant, drop])` with padding on load,
`panInside` follow mode that yields to any user pan and returns via a
recentre control; ETA shows a padded absolute time plus minutes ("Arriving
~7:45 PM · 8 min"), eases between values, and carries a "last updated Xs
ago" staleness line that ages when the stream is quiet; SSE uses
EventSource's own reconnect plus a visible Live / Reconnecting chip; the
rider card is a two-line list row with actions in a consistent place.

Support chat (NN/g, Smashing, MDN, TetraLogical): user messages right,
assistant left, bubbles ≤80% width, timestamps on group heads; each message
is an `<article>` with an sr-only "You said / Assistant said" heading
(`aria-label` verbatim, `tabindex="-1"`); the log is `role="log"` with a
redundant `aria-live="polite"`; one dedicated empty announcer div at the end
of the DOM that swaps update in place; the composer form stays outside
swapped regions so focus and keyboard survive; typing dots appear instantly,
escalate to visible status text ~5s in (8s budget), and the completed answer
announces once; the first message discloses it is an automated assistant and
lists what it can do, followed by 3–4 suggested-question chips as real
buttons; template fallbacks are honest failures ending with an escape hatch
(link to tracking page, retry).

Admin dashboard (NN/g, Grafana, Smashing, NHS): a KPI band of ~6 cards
(label + big number + delta with shape and colour + end-dotted sparkline)
always visible at 1440 and 1024; two-level hierarchy only — glance then
drill-down with strong scent; one SSE stream of pre-aggregated counters with
a freshness widget (Live / Stale + last-updated + manual refresh), stale
snapshots labelled "as of HH:MM"; red reserved for needs-attention (late
orders, surge active); a "4 orders late > 10 min" alert strip with a
200–400ms count-up on change and sub-300ms list reorders; sidebar nav with
an active-item marker, short labels, `aria-label` on the nav.

Fleet map (Leaflet, markercluster, CARTO, Apple HIG): three-tier marker
grammar — riders are filled rotating arrow badges (the scooter top-down SVG
inside a circular badge, rotation snapped to 5–15° steps), restaurants are
static muted squares, drop-offs are small hollow circles; every marker has a
`title`/`alt` label; CARTO Positron `light_nolabels` base with a separate
`light_only_labels` layer so markers sit above labels; `fitBounds` once on
load then hands-off, a follow/recentre toggle resumes; rider movement
interpolates from fix to fix over the snapshot interval with
requestAnimationFrame (not CSS transitions, which break under zoom);
~100 riders + the small catalog need no clustering or canvas rendering; a
rider dims to "stale" ~30s after its last fix and fades out at 60s — the
online rule made visible.

Tables & filters (NN/g, Carbon, GDS, Baymard, PatternFly): 40px rows (32px
compact), sticky header, zebra for 5+ columns, 19px→16px floor text, numeric
columns right-aligned with tabular numerals; status cells are non-clickable
adjective tags with a bounded palette; search submits on Enter (Esc clears),
result count always shown including zero; filters are one-select status with
per-status counts, applied filters surface as removable chips above the
table with "Clear all"; every view state lives in the URL (status, q, page,
per) so Back and middle-click work — rows are real links; advanced
pagination sits under the table: "Viewing 1–25 of 3,482", page-size selector,
prev/next as real links with `aria-current="page"`; loading dims the table
region and never renders "No records" while still working; the detail page
leads with the latest status, then a dated vertical event log (most recent
first, plain language) and the dispatch offers as a compact tag table.

States (NN/g, Carbon, GDS, htmx): skeleton shimmer only for full-page loads
(sub-second swaps get nothing; >10s would need progress); every empty state
is a gopher illustration + one plain sentence + one action, replacing the
element it stands for (table headers dropped); all POST buttons use
`hx-disabled-elt="this"` plus a busy spinner and label swap — never a
"don't click twice" warning; form failures re-render with inputs preserved,
inline messages plus a GDS error summary; 404s and unknown orders show a
plain-language page with a next step and the code in small print; SSE drops
show an amber "Reconnecting — updates may be delayed" chip while the last
known data stays visible.

## Screen list

Customer (mobile-first portrait, 360–430px, port 8081 at `/`):

1. Home / browsing — restaurant list (patch 2; patch 1 ships the signed-out
   landing with sign-in / sign-up CTAs and the signed-in stub)
2. Sign up — email, name, password, show toggle, live rules
3. Sign in — email, password, masked input, show toggle, `?next=` return
4. Sign out — POST, clears the session cookie
5. Menu — one page, sticky categories, item rows with steppers (patch 2)
6. Cart — rows, steppers, totals, checkout CTA (patch 2)
7. Checkout — map location pick, summary, idempotent Pay (patch 2)
8. Order history — list with status tags (patch 2)
9. Order tracking — timeline, live map, ETA, cancel, support entry (patch 2)
10. Support chat — bubbles, chips, announcer (patch 2)

Admin (desktop, 1440px designed, usable at 1024, at `/admin`, read-only):

1. Admin sign in — desktop-width form, admin role only (patch 1)
2. Overview — KPI band, alert strip, dispatch pulse (patch 3)
3. Orders — table, search, status filter, pagination (patch 3)
4. Order detail — status events, offer history (patch 3)
5. Riders — online/offline, load vs capacity, last seen (patch 3)
6. Live map — fleet, restaurants, drop-offs over SSE (patch 3)
7. Delays & surge — delay reasons, surge state (patch 3)

## Patch 2 research (ten parallel UX agents, 2026-12)

A second swarm ran before the customer screens were built, one agent per
screen family. Every URL below was fetched and verified during the run;
ideas only, nothing copied.

| Angle | Verified sources |
|---|---|
| Restaurant list & menu | nngroup.com/articles/mobile-list-thumbnail, nngroup.com/articles/alphabetical-sorting-must-mostly-die, nngroup.com/articles/sticky-headers, nngroup.com/articles/cart-feedback, nngroup.com/articles/saving-scroll-position, nngroup.com/articles/confirmation-dialog, web.dev/articles/browser-level-image-lazy-loading |
| Cart & steppers | nngroup.com/articles/input-steppers, nngroup.com/articles/touch-target-size, nngroup.com/articles/mobile-checkout-ux, nngroup.com/articles/shopping-cart, nngroup.com/articles/wishlist-or-cart, nngroup.com/articles/ecommerce-taxes-fees, web.dev/articles/storage-for-the-web |
| Checkout & map pick | baymard.com/blog/one-page-vs-multi-step-checkout, leafletjs.com/reference.html#map-dragend, developers.google.com/maps/documentation/geocoding/requests-reverse-geocoding, baymard.com/blog/hidden-costs, nngroup.com/articles/progress-indicators, nngroup.com/articles/error-message-guidelines |
| Live tracking | nngroup.com/articles/status-tracker-progress-update, docs.mapbox.com/mapbox-gl-js/api/markers/#geolocatecontrol, careersatdoordash.com/blog/how-doordash-uses-uncertainty-to-build-better-eta-windows, nngroup.com/articles/progressive-disclosure, nngroup.com/articles/confirmation-dialog, nngroup.com/articles/skeleton-screens |
| SSE & reconnection | developer.mozilla.org/en-US/docs/Web/API/EventSource, web.dev/articles/eventsource-basics, developer.mozilla.org/en-US/docs/Web/API/Document/visibilitychange_event, github.com/ewoken/Leaflet.MovingMarker, web.dev/articles/prefers-reduced-motion |
| Support chat | nngroup.com/articles/chat-ux, nngroup.com/articles/ai-chatbots-design-guidelines, garden.zendesk.com/patterns/loaders, primer.style/product/components/textarea, intercom.com/blog/messenger-accessibility, nngroup.com/articles/empty-state-interface-design |
| Motion | nngroup.com/articles/cart-feedback, nngroup.com/articles/microinteractions, baymard.com/checkout-usability, nngroup.com/articles/response-times-3-important-limits, nngroup.com/articles/animation-purpose-ux, docs.mapbox.com/mapbox-gl-js/example/animate-marker |
| Loading / empty / error | nngroup.com/articles/skeleton-screens, nngroup.com/articles/response-times-3-important-limits, lukew.com/ff/1797, nngroup.com/articles/empty-state-interface-design, nngroup.com/articles/search-no-results-serp, smashingmagazine.com/2016/09/how-to-design-error-states-for-mobile-apps, htmx.org/attributes/hx-indicator |
| Accessibility | tetralogical.com/blog/2024/05/01/why-are-my-live-regions-not-working, github.com/Leaflet/Leaflet/issues/9898, leafletjs.com/reference-1.9.4.html, w3.org/WAI-ARIA/apg/patterns/dialog-modal, design-system.service.gov.uk/components/error-summary, htmx.org/docs/#swapping |
| History & tags | design-system.service.gov.uk/components/summary-list, carbondesignsystem.com/components/tag/usage, design-system.service.gov.uk/components/tag, gov.uk/guidance/style-guide/a-to-z-of-gov-uk-style, nngroup.com/articles/status-tracker-progress-update, nngroup.com/articles/empty-state-interface-design |

Decisions folded into the patch-2 screens (all traced above):

- **List rows are text-forward**: name, cuisine, rating, resolved ETA
  window ("25–35 min"), price band; a flat colour tile stands in for the
  photo our catalog does not have; whole row is one link.
- **Menu**: sticky category chip bar with in-page anchors; item rows
  carry the stepper, price server-rendered; "Add" morphs into a
  − qty + stepper (44px targets), immediate apply, no Update button.
- **Cart**: localStorage `item ids + qty` only, wrapped defensively;
  every price and every total the browser ever shows comes from a
  server-rendered fragment (`POST /cart/summary`); switching
  restaurants with a non-empty cart asks first; empty cart = gopher +
  one sentence + one action.
- **Checkout**: one scrolling page — summary, map pick, total, Pay;
  the pin is fixed at centre and the *map* is dragged (dragend), with
  a "type coordinates" fallback (no geocoder exists, so no address
  entry); fees-then-total directly above a disabled-busy Pay button
  ("Placing your order…"), idempotency key minted at render and reused
  across retries.
- **Tracking**: vertical five-step timeline with human words; follow
  mode that yields to any user pan + recentre control; ETA as padded
  absolute time + minutes with a "last updated Xs ago" line; one
  pre-mounted `role="status"` region carries polite announcements
  (status changes only, never location ticks); tristate
  Live/Reconnecting chip mapped to EventSource readyState; terminal
  DELIVERED closes the stream and settles into a receipt; CANCELLED
  replaces the track with a terminal panel; cancel sits behind a
  native `<dialog>` confirm; no-JS still gets the full server-rendered
  page, just without live updates.
- **Support chat**: bubbles ≤80% width, right/left; first assistant
  message discloses automation + suggested-question chips as real
  buttons; typing dots escalate to visible status text; the composer
  lives outside swapped regions; answers announce once via the shared
  status region; failures end with retry/track-order escapes.
- **History**: active order pinned above the chronological list;
  GDS-style tag vocabulary (grey PLACED, teal ACCEPTED, yellow READY,
  purple PICKED_UP, green DELIVERED, red CANCELLED — adjective text
  always present, never colour alone); whole row links to the order;
  past order detail leads with the receipt, timeline collapsed under
  `<details>`.
- **Motion**: nothing under 1s; add-to-cart is the badge pop + stepper
  morph (no fly-to-cart); timeline connectors animate fill; money and
  status text never animate; everything moves inside
  `prefers-reduced-motion: no-preference` only.

## Patch 3 decisions (the admin console, 2026-12)

Four parallel implementation agents built the console slices from this
document's admin rows; the decisions below are what the run folded in:

- **One stream, many pages.** A single `GET /admin/stream` EventSource
  serves the whole console: a `snapshot` frame, forwarded `rider:*`
  pubsub pings, a `counters` frame every 5 s and 15 s heartbeats, capped
  at 32 open consoles. The overview and the fleet map each open their
  own connection and listen to the event names they need.
- **Server-side history only.** The KPI deltas ("▲ 3 in 15 min") and the
  end-dotted sparklines are computed in the browser from a 15-minute
  ring buffer of counters frames; the server never keeps per-connection
  history it would have to clean up.
- **Count-up with restraint.** The KPI numbers animate 200–400 ms on
  change and the alert strip counts up, both inside
  `prefers-reduced-motion: no-preference` only; the numbers themselves
  always land instantly for reduced-motion users.
- **Marker grammar as drawn.** Riders are circular badges carrying the
  scooter SVG, rotated in 5° steps from fix-to-fix bearings, moved with
  requestAnimationFrame interpolation capped at 1 s; restaurants are
  muted squares, drop-offs hollow rings; CARTO Positron `light_nolabels`
  with a separate `light_only_labels` layer keeps markers above labels;
  `fitBounds` once, then an explicit Recentre button and Follow toggle
  that any manual pan switches off; a rider dims at 30 s without a fix
  and fades out at 60 s — the online rule, made visible.
- **URL-carried tables.** The orders table keeps every view state in the
  URL (status, q, page, per) so Back and middle-click work; a page past
  the end clamps to the last page with a notice; the riders screen
  filters on `?online=1` with the presence dot shape carrying the state
  (filled vs hollow), never colour alone.
- **24-hour hours.** "As of 15:04", "Last update 15:04" and the
  promised/ready columns all read 24-hour in the display zone, matching
  `formatWhen`'s clock rather than the ETA's 12-hour phrasing.
- **Degrade, never die.** Redis down lists every rider offline with a
  calm notice and keeps the stream ticking counters; a nil support
  service renders "Delay analysis is unavailable right now."; a surge
  without the dispatch service answers off with an honest dash radius.
- **Tag vocabulary duplicated, not shared.** Admin pages load admin.css
  alone, so the customer pages' status-tag block was copied into it
  verbatim; the canonical admin copy lives in admin.css.

## Gopher credit

The Go gopher was designed by Renée French and is used under the
CC BY 4.0 license — credited in the customer layout footer, the admin shell
and this repository's READMEs.

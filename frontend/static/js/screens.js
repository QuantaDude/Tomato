/* Tomato Live patch-2 screen script: cart state, steppers, map pick,
 * live tracking and chat wiring. Merged from the slice patches; plain
 * vanilla JS, no modules, pages degrade without it where they can.
 */
// Tomato Live cart slice: the TomatoCart basket store, the basket screen
// and the checkout wiring. Plain vanilla JS, one IIFE, no modules, no
// build step. The basket holds ids and quantities only; every price the
// browser ever shows arrives from the server-priced summary fragment.

(function () {
  "use strict";

  var STORE_KEY = "tomato_cart_v1";
  var MAX_QTY = 100;
  var SUMMARY_URL = "/cart/summary";

  // ---- basket store -------------------------------------------------

  function emptyBasket() {
    return { restaurant: null, items: {} };
  }

  // localStorage can throw (private mode, quota, corrupted entry); the
  // basket then lives for the tab's lifetime, which is still usable
  function loadBasket() {
    try {
      var raw = window.localStorage.getItem(STORE_KEY);
      if (!raw) return emptyBasket();
      var parsed = JSON.parse(raw);
      if (!parsed || typeof parsed !== "object") return emptyBasket();
      var basket = emptyBasket();
      if (parsed.restaurant && typeof parsed.restaurant.id === "string") {
        basket.restaurant = {
          id: parsed.restaurant.id,
          name: String(parsed.restaurant.name || "")
        };
      }
      Object.keys(parsed.items || {}).forEach(function (id) {
        var qty = parseInt(parsed.items[id], 10);
        if (qty >= 1 && qty <= MAX_QTY) basket.items[id] = qty;
      });
      return basket;
    } catch (e) {
      return emptyBasket();
    }
  }

  var basket = loadBasket();

  function persist() {
    try {
      window.localStorage.setItem(STORE_KEY, JSON.stringify(basket));
    } catch (e) {
      // see loadBasket: persistence is a nicety, never a hard dependency
    }
  }

  function count() {
    var total = 0;
    Object.keys(basket.items).forEach(function (id) {
      total += basket.items[id];
    });
    return total;
  }

  function syncBadge() {
    var badge = document.getElementById("cart-badge");
    if (!badge) return;
    var n = count();
    badge.textContent = String(n);
    if (n > 0) badge.removeAttribute("hidden");
    else badge.setAttribute("hidden", "");
  }

  function emit() {
    persist();
    syncBadge();
    document.dispatchEvent(new window.CustomEvent("tomato:cart"));
  }

  function setQty(id, n) {
    n = Math.max(0, Math.min(MAX_QTY, n));
    if (n === 0) delete basket.items[id];
    else basket.items[id] = n;
    emit();
  }

  window.TomatoCart = {
    restaurant: function () {
      return basket.restaurant
        ? { id: basket.restaurant.id, name: basket.restaurant.name }
        : null;
    },
    qty: function (id) { return basket.items[id] || 0; },
    count: function () { return count(); },
    items: function () {
      return Object.keys(basket.items).map(function (id) {
        return { id: id, qty: basket.items[id] };
      });
    },
    json: function () {
      if (!basket.restaurant || count() === 0) return "";
      return JSON.stringify({ restaurant: basket.restaurant.id, items: basket.items });
    },
    add: function (item) {
      if (!item || !item.id) return;
      var rest = null;
      if (item.restaurantId) {
        rest = { id: String(item.restaurantId), name: String(item.restaurantName || "") };
      }
      if (rest && (!basket.restaurant || basket.restaurant.id === rest.id || count() === 0)) {
        basket.restaurant = rest;
      } else if (rest) {
        // a different kitchen with a non-empty basket: ask before wiping it
        var start = window.confirm("Start a new basket at " + rest.name +
          "? Your current basket will be emptied.");
        if (!start) return;
        basket.restaurant = rest;
        basket.items = {};
      }
      setQty(String(item.id), (basket.items[item.id] || 0) + 1);
    },
    sub: function (id) {
      setQty(String(id), (basket.items[id] || 0) - 1);
    },
    remove: function (id) {
      delete basket.items[id];
      emit();
    },
    setQty: function (id, n) {
      setQty(String(id), parseInt(n, 10) || 0);
    }
  };

  // any page that loads mid-session shows the true count immediately
  syncBadge();

  // ---- shared helpers -----------------------------------------------

  function announce(message) {
    var status = document.getElementById("status");
    if (!status) return;
    status.textContent = message;
    window.setTimeout(function () {
      if (status.textContent === message) status.textContent = "";
    }, 6000);
  }

  function fetchSummary() {
    var payload = window.TomatoCart.json();
    if (!payload) return Promise.resolve(null);
    var body = new window.FormData();
    body.append("cart", payload);
    return window.fetch(SUMMARY_URL, { method: "POST", body: body })
      .then(function (res) { return res.text(); });
  }

  function parseFragment(html) {
    return new window.DOMParser().parseFromString(html, "text/html");
  }

  // the basket screen keeps ids only, so re-adding needs the restaurant
  // from the store rather than from the row's markup
  function itemFor(id) {
    var rest = window.TomatoCart.restaurant() || {};
    return { restaurantId: rest.id, restaurantName: rest.name, id: id, name: "" };
  }

  // ---- basket screen ------------------------------------------------

  function buildCartRow(fragmentRow) {
    var id = fragmentRow.getAttribute("data-item") || "";
    var name = (fragmentRow.querySelector(".sumrows__name") || {}).textContent || "";
    var unit = (fragmentRow.querySelector(".sumrows__unit") || {}).textContent || "";
    var line = (fragmentRow.querySelector(".sumrows__line") || {}).textContent || "";
    var qty = window.TomatoCart.qty(id) || parseInt(fragmentRow.getAttribute("data-qty"), 10) || 0;

    var row = document.createElement("div");
    row.className = "crow";
    row.setAttribute("data-item", id);

    var main = document.createElement("div");
    main.className = "crow__main";
    var nameP = document.createElement("p");
    nameP.className = "crow__name";
    nameP.textContent = name;
    var unitP = document.createElement("p");
    unitP.className = "crow__unit numeric";
    unitP.textContent = unit + " each";
    main.appendChild(nameP);
    main.appendChild(unitP);
    row.appendChild(main);

    var stepper = document.createElement("div");
    stepper.className = "crow__stepper";
    var minus = document.createElement("button");
    minus.type = "button";
    minus.className = "crow__btn";
    minus.setAttribute("data-sub", id);
    minus.setAttribute("aria-label", "Remove one " + name);
    minus.textContent = "−";
    var qtySpan = document.createElement("span");
    qtySpan.className = "crow__qty numeric";
    qtySpan.textContent = String(qty);
    var plus = document.createElement("button");
    plus.type = "button";
    plus.className = "crow__btn";
    plus.setAttribute("data-add", id);
    plus.setAttribute("aria-label", "Add one " + name);
    plus.textContent = "+";
    stepper.appendChild(minus);
    stepper.appendChild(qtySpan);
    stepper.appendChild(plus);
    row.appendChild(stepper);

    var lineP = document.createElement("p");
    lineP.className = "crow__line numeric";
    lineP.textContent = line;
    row.appendChild(lineP);

    var remove = document.createElement("button");
    remove.type = "button";
    remove.className = "crow__remove link";
    remove.setAttribute("data-remove", id);
    remove.setAttribute("aria-label", "Remove " + name + " from the basket");
    remove.textContent = "Remove";
    row.appendChild(remove);

    return row;
  }

  function renderCartPage(doc) {
    var rows = document.getElementById("cart-rows");
    var total = document.getElementById("cart-total");
    var checkout = document.getElementById("cart-checkout");
    var empty = document.getElementById("cart-empty");
    var rest = document.getElementById("cart-rest");
    if (!rows) return;

    if (window.TomatoCart.count() === 0) {
      rows.innerHTML = "";
      if (total) total.setAttribute("hidden", "");
      if (checkout) checkout.setAttribute("hidden", "");
      if (rest) rest.setAttribute("hidden", "");
      if (empty) empty.removeAttribute("hidden");
      return;
    }
    if (empty) empty.setAttribute("hidden", "");

    var summary = doc && doc.querySelector(".sumrows");
    if (!summary) {
      // unpriceable basket: keep the screen calm and say what happened
      rows.innerHTML = "";
      if (total) total.setAttribute("hidden", "");
      if (checkout) checkout.setAttribute("hidden", "");
      if (rest) rest.setAttribute("hidden", "");
      var error = doc && doc.querySelector(".sumrows__error");
      if (error) announce(error.textContent.trim());
      return;
    }

    if (rest) {
      var restLine = summary.querySelector(".sumrows__rest");
      rest.textContent = restLine ? restLine.textContent : "";
      rest.removeAttribute("hidden");
    }
    rows.innerHTML = "";
    summary.querySelectorAll(".sumrows__row").forEach(function (fragmentRow) {
      rows.appendChild(buildCartRow(fragmentRow));
    });
    var totalLine = summary.querySelector(".sumrows__total");
    if (total && totalLine) {
      total.textContent = totalLine.textContent;
      total.removeAttribute("hidden");
    }
    if (checkout) checkout.removeAttribute("hidden");
  }

  function refreshCartPage() {
    if (!document.getElementById("cart-rows")) return;
    fetchSummary().then(function (html) {
      renderCartPage(html === null ? null : parseFragment(html));
    });
  }

  function initCartPage() {
    var rows = document.getElementById("cart-rows");
    if (!rows) return;
    document.addEventListener("tomato:cart", refreshCartPage);
    refreshCartPage();
    rows.addEventListener("click", function (ev) {
      var target = ev.target.closest("button");
      if (!target) return;
      if (target.hasAttribute("data-sub")) {
        window.TomatoCart.sub(target.getAttribute("data-sub"));
      } else if (target.hasAttribute("data-add")) {
        window.TomatoCart.add(itemFor(target.getAttribute("data-add")));
      } else if (target.hasAttribute("data-remove")) {
        window.TomatoCart.remove(target.getAttribute("data-remove"));
      }
    });
  }

  // ---- checkout ------------------------------------------------------

  function readCheckoutData() {
    var node = document.getElementById("checkout-data");
    if (!node) return { centreLat: 0, centreLng: 0, mockPay: false };
    try {
      return JSON.parse(node.textContent);
    } catch (e) {
      return { centreLat: 0, centreLng: 0, mockPay: false };
    }
  }

  function initCheckout() {
    var form = document.getElementById("co-form");
    if (!form) return;
    var cfg = readCheckoutData();
    var map = null;
    var locked = false;

    var latField = document.getElementById("co-lat");
    var lngField = document.getElementById("co-lng");
    var readout = document.getElementById("co-readout");
    var payBtn = document.getElementById("co-pay");
    var payLabel = payBtn ? payBtn.textContent : "";
    var summaryEl = document.getElementById("co-summary");

    function fmt(v) { return v.toFixed(2); }

    function applyCoords(lat, lng, mirror) {
      latField.value = String(lat);
      lngField.value = String(lng);
      readout.textContent = "Deliver to " + fmt(lat) + ", " + fmt(lng);
      if (mirror) {
        var latInput = document.getElementById("drop_lat");
        var lngInput = document.getElementById("drop_lng");
        if (latInput) latInput.value = fmt(lat);
        if (lngInput) lngInput.value = fmt(lng);
      }
    }

    // start from a failed submit's echoed coordinates, else the centre
    var lat0 = parseFloat(latField.value);
    var lng0 = parseFloat(lngField.value);
    if (!isFinite(lat0) || !isFinite(lng0)) {
      lat0 = cfg.centreLat;
      lng0 = cfg.centreLng;
    }
    applyCoords(lat0, lng0, true);

    function syncFromMap() {
      if (!map) return;
      var c = map.getCenter();
      applyCoords(c.lat, c.lng, true);
    }

    if (window.L && document.getElementById("co-map")) {
      map = window.L.map("co-map", { zoomControl: false });
      map.setView([lat0, lng0], 15);
      map.on({ dragend: syncFromMap, moveend: syncFromMap });
    }

    var latInput = document.getElementById("drop_lat");
    var lngInput = document.getElementById("drop_lng");
    function syncFromInputs() {
      var lat = parseFloat(latInput.value);
      var lng = parseFloat(lngInput.value);
      if (!isFinite(lat) || !isFinite(lng)) return;
      applyCoords(lat, lng, false);
      if (map && !locked) map.panTo([lat, lng]);
    }
    if (latInput) latInput.addEventListener("input", syncFromInputs);
    if (lngInput) lngInput.addEventListener("input", syncFromInputs);

    var lock = document.getElementById("co-lock");
    if (lock) {
      lock.addEventListener("click", function () {
        locked = !locked;
        lock.setAttribute("aria-pressed", locked ? "true" : "false");
        lock.classList.toggle("is-locked", locked);
        if (map) {
          if (locked) map.dragging.disable();
          else map.dragging.enable();
        }
        if (locked) {
          var c = map ? map.getCenter() : { lat: parseFloat(latField.value), lng: parseFloat(lngField.value) };
          applyCoords(c.lat, c.lng, true);
        }
      });
    }

    var toggle = document.getElementById("co-coords-toggle");
    var coords = document.getElementById("co-coords");
    if (toggle && coords) {
      toggle.addEventListener("click", function () {
        var open = coords.hasAttribute("hidden");
        if (open) coords.removeAttribute("hidden");
        else coords.setAttribute("hidden", "");
        toggle.setAttribute("aria-expanded", open ? "true" : "false");
      });
    }

    function refreshSummary() {
      if (payBtn) payBtn.disabled = false;
      fetchSummary().then(function (html) {
        if (html === null) {
          if (summaryEl) {
            summaryEl.innerHTML = "<p class=\"sumrows__error\">Your basket is empty — add something from a restaurant menu first.</p>";
          }
          if (payBtn) payBtn.disabled = true;
          return;
        }
        if (summaryEl) summaryEl.innerHTML = html;
        var doc = parseFragment(html);
        var totalNode = doc.querySelector(".sumrows__total");
        if (totalNode && cfg.mockPay && payBtn) {
          payBtn.textContent = "Pay " + totalNode.getAttribute("data-total");
        }
      });
    }
    refreshSummary();

    form.addEventListener("submit", function (ev) {
      ev.preventDefault();
      var cartField = document.getElementById("co-cart-field");
      var payload = window.TomatoCart.json();
      if (!payload) {
        announce("Your basket is empty — add something from a menu first.");
        return;
      }
      cartField.value = payload;
      if (payBtn) {
        payBtn.disabled = true;
        payBtn.classList.add("is-busy");
        payBtn.textContent = "Placing your order…";
      }
      // the guard warns about leaving mid-placement, not about the order
      window.onbeforeunload = function () {
        return "Your order is still being placed.";
      };
      window.fetch(form.action, {
        method: "POST",
        body: new window.FormData(form)
      }).then(function (res) {
        if (res.redirected) {
          window.onbeforeunload = null;
          window.location.replace(res.url);
          return;
        }
        return res.text().then(function (html) {
          // a re-render replaces the whole document so the error summary,
          // echoed basket and same idempotency key come back intact
          window.onbeforeunload = null;
          document.open();
          document.write(html);
          document.close();
        });
      }).catch(function () {
        window.onbeforeunload = null;
        if (payBtn) {
          payBtn.disabled = false;
          payBtn.classList.remove("is-busy");
          payBtn.textContent = payLabel;
        }
        announce("We could not reach the kitchen — try again.");
      });
    });
  }

  function boot() {
    initCartPage();
    initCheckout();
  }

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", boot);
  } else {
    boot();
  }
})();
// Tomato Live menu screen: delegated add/sub wiring into the shared
// TomatoCart core (slice I2 owns it); this file only reads the cart.

(function () {
  "use strict";

  var menuEl = document.querySelector("[data-restaurant]");
  if (!menuEl) {
    return;
  }

  var restaurant = {
    id: menuEl.getAttribute("data-restaurant") || "",
    name: menuEl.getAttribute("data-restaurant-name") || ""
  };

  function cart() {
    return window.TomatoCart || null;
  }

  // one delegated listener drives every stepper control on the page
  document.addEventListener("click", function (event) {
    var button = event.target.closest("[data-add], [data-sub]");
    if (!button || !menuEl.contains(button)) {
      return;
    }
    var api = cart();
    if (!api) {
      return;
    }
    var id = button.getAttribute("data-add") || button.getAttribute("data-sub");
    if (button.hasAttribute("data-add")) {
      var row = button.closest(".mitem");
      api.add({
        restaurantId: restaurant.id,
        restaurantName: restaurant.name,
        id: id,
        name: row ? row.getAttribute("data-name") || "" : ""
      });
    } else {
      api.sub(id);
    }
  });

  // Add shows at qty 0, the stepper takes over above it
  function syncRow(row, api) {
    var id = row.getAttribute("data-item");
    var qty = api.qty(id);
    var addBtn = row.querySelector(".stepper__btn--add");
    var stepper = row.querySelector(".stepper");
    var qtyEl = row.querySelector("[data-qty]");
    if (addBtn) {
      addBtn.hidden = qty !== 0;
    }
    if (stepper) {
      stepper.hidden = qty === 0;
    }
    if (qtyEl) {
      qtyEl.textContent = String(qty);
    }
  }

  function syncAll() {
    var api = cart();
    if (!api) {
      return;
    }
    menuEl.querySelectorAll(".mitem").forEach(function (row) {
      syncRow(row, api);
    });
  }

  // the cart core announces every change; each event re-syncs the rows
  document.addEventListener("tomato:cart", syncAll);
  // deferred scripts all run before DOMContentLoaded, so the cart core
  // exists however the merge orders the slices inside screens.js
  document.addEventListener("DOMContentLoaded", syncAll);
  syncAll();
})();
// Patch 2, slice orders: the live order page — SSE stream, Leaflet map,
// timeline, ETA aging and the cancel dialog. Pages work without it.
(function () {
  "use strict";

  var bridge = document.getElementById("track-data");
  if (!bridge) {
    return;
  }
  var cfg;
  try {
    cfg = JSON.parse(bridge.textContent || "");
  } catch (err) {
    return;
  }
  if (!cfg || cfg.terminal) {
    // terminal orders render fully server-side: no map, no stream
    return;
  }

  var $ = function (id) { return document.getElementById(id); };
  var chipEl = $("live-chip");
  var noteEl = $("track-note");
  var etaWhenEl = $("eta-when");
  var etaSubEl = $("eta-sub");
  var etaAgeEl = $("eta-age");
  var tagEl = $("order-tag");
  var stepEls = document.querySelectorAll("#timeline .tstep");
  var STEP_LABELS = ["Placed", "Accepted", "Getting ready", "On the way", "Delivered"];
  var STATUS_STEPS = { PLACED: 0, ACCEPTED: 1, READY: 2, PICKED_UP: 3, DELIVERED: 4 };
  var STATUS_WORDS = {
    PLACED: "Placed", ACCEPTED: "Accepted", READY: "Getting ready",
    PICKED_UP: "On the way", DELIVERED: "Delivered", CANCELLED: "Cancelled"
  };

  // the polite status region the base layout carries
  function announce(text) {
    var region = $("status");
    if (region) {
      region.textContent = text;
    }
  }

  function chip(text, state) {
    if (!chipEl) {
      return;
    }
    chipEl.textContent = text;
    chipEl.className = "livechip livechip--" + state;
  }

  function note(text) {
    if (!noteEl) {
      return;
    }
    noteEl.hidden = !text;
    noteEl.textContent = text || "";
  }

  /* ---- timeline and tag ---- */

  function applyStatus(status) {
    var idx = STATUS_STEPS[status];
    if (typeof idx !== "number") {
      return;
    }
    for (var i = 0; i < stepEls.length; i++) {
      var step = stepEls[i];
      var state;
      if (status === "DELIVERED") {
        state = "done";
      } else if (i < idx) {
        state = "done";
      } else if (i === idx) {
        state = "current";
      } else {
        state = "todo";
      }
      step.className = "tstep tstep--" + state;
      if (state === "current") {
        step.setAttribute("aria-current", "step");
      } else {
        step.removeAttribute("aria-current");
      }
      var label = step.querySelector(".tstep__label");
      if (label) {
        label.innerHTML = STEP_LABELS[i] +
          (state === "done" ? ' <span class="sr-only">(completed)</span>' : "");
      }
    }
    if (tagEl) {
      tagEl.textContent = STATUS_WORDS[status] || status;
      tagEl.className = "tag tag--" + status.toLowerCase();
    }
  }

  /* ---- ETA: the server's triple rendered and aged client-side ---- */

  var etaAt = null;
  var etaMinutes = 0;
  var etaUpdated = 0;

  function applyEta(data) {
    if (data.eta) {
      etaAt = new Date(data.eta);
    }
    if (typeof data.eta_minutes === "number") {
      etaMinutes = data.eta_minutes;
    }
    etaUpdated = Date.now();
    renderEta();
  }

  function renderEta() {
    if (etaWhenEl && etaAt && !isNaN(etaAt.getTime())) {
      etaWhenEl.textContent = "Arriving ~" + clock(etaAt);
    }
    if (etaSubEl) {
      etaSubEl.textContent = etaMinutes > 0 ? etaMinutes + " min" : "Almost there";
    }
    if (etaAgeEl) {
      etaAgeEl.hidden = false;
      etaAgeEl.textContent = " · updated " + ageWords(etaUpdated);
    }
  }

  // the bridge carries the server's display zone: browser clock and
  // server-rendered times must never disagree (DECISIONS 75)
  function clock(d) {
    var opts = { hour: "numeric", minute: "2-digit", hour12: true };
    if (cfg.zone) {
      opts.timeZone = cfg.zone;
    }
    try {
      return new Intl.DateTimeFormat("en-IN", opts).format(d);
    } catch (e) {
      var h = d.getHours();
      var m = d.getMinutes();
      var ampm = h < 12 ? "am" : "pm";
      h = h % 12;
      if (h === 0) {
        h = 12;
      }
      return h + ":" + (m < 10 ? "0" + m : m) + " " + ampm;
    }
  }

  function ageWords(when) {
    var secs = Math.max(0, Math.round((Date.now() - when) / 1000));
    if (secs < 10) {
      return "just now";
    }
    if (secs < 60) {
      return secs + "s ago";
    }
    return Math.floor(secs / 60) + "m ago";
  }

  setInterval(renderEta, 5000);

  /* ---- Leaflet map: restaurant, drop-off and the scooter rider ---- */

  var map = null;
  var riderMarker = null;
  var follow = true;
  var reducedMotion = window.matchMedia &&
    window.matchMedia("(prefers-reduced-motion: reduce)").matches;

  function pinIcon(kind) {
    return window.L.divIcon({
      className: "pin-wrap",
      html: '<span class="pin pin--' + kind + '"></span>',
      iconSize: [24, 24],
      iconAnchor: [12, 12]
    });
  }

  function riderIcon() {
    return window.L.icon({
      iconUrl: "/static/assets/tomato-live-gopher-scooter-topdown.svg",
      iconSize: [40, 40],
      iconAnchor: [20, 20],
      className: "rider-marker"
    });
  }

  function focusPoint() {
    if (riderMarker) {
      return riderMarker.getLatLng();
    }
    return [cfg.drop.lat, cfg.drop.lng];
  }

  function panToFocus() {
    if (map && follow) {
      map.panTo(focusPoint());
    }
  }

  function setFollow(on) {
    follow = on;
    var button = $("tmap-recentre");
    if (button) {
      button.hidden = on;
    }
    if (on) {
      panToFocus();
    }
  }

  function ensureRider(lat, lng) {
    if (!map) {
      return;
    }
    if (!riderMarker) {
      riderMarker = window.L.marker([lat, lng], { title: "Rider", icon: riderIcon() }).addTo(map);
    } else {
      riderMarker.setLatLng([lat, lng]);
    }
  }

  // interpolate between the last two pings so the scooter glides instead
  // of teleporting; reduced-motion users get the jump
  var animFrame = 0;
  function moveRider(lat, lng) {
    ensureRider(lat, lng);
    if (!riderMarker) {
      return;
    }
    var from = riderMarker.getLatLng();
    var to = [lat, lng];
    if (reducedMotion) {
      riderMarker.setLatLng(to);
      panToFocus();
      return;
    }
    cancelAnimationFrame(animFrame);
    var start = 0;
    var duration = 1600;
    var step = function (now) {
      if (!start) {
        start = now;
      }
      var k = Math.min(1, (now - start) / duration);
      var eased = 0.5 - 0.5 * Math.cos(Math.PI * k);
      riderMarker.setLatLng([
        from.lat + (to[0] - from.lat) * eased,
        from.lng + (to[1] - from.lng) * eased
      ]);
      if (k < 1) {
        animFrame = requestAnimationFrame(step);
      } else {
        riderMarker.setLatLng(to);
      }
    };
    animFrame = requestAnimationFrame(step);
    panToFocus();
  }

  if (window.L && $("tmap")) {
    map = window.L.map("tmap");
    map.on("dragstart", function () { setFollow(false); });
    var recentre = $("tmap-recentre");
    if (recentre) {
      recentre.addEventListener("click", function () { setFollow(true); });
    }
    // no tile server exists: the drawn grid keeps the map honest offline,
    // the same stand-in the checkout map uses
    window.L.marker([cfg.restaurant.lat, cfg.restaurant.lng], {
      title: cfg.restaurant.name, icon: pinIcon("restaurant")
    }).addTo(map);
    window.L.marker([cfg.drop.lat, cfg.drop.lng], {
      title: "Delivery address", icon: pinIcon("drop")
    }).addTo(map);
    if (cfg.rider && cfg.rider.has) {
      ensureRider(cfg.rider.lat, cfg.rider.lng);
    }
    var bounds = [[cfg.restaurant.lat, cfg.restaurant.lng], [cfg.drop.lat, cfg.drop.lng]];
    if (riderMarker) {
      bounds.push(riderMarker.getLatLng());
    }
    map.fitBounds(bounds, { padding: [24, 24] });
  }

  /* ---- the SSE stream ---- */

  var source = new EventSource("/orders/" + cfg.orderID + "/stream");
  source.onopen = function () { chip("Live", "live"); };
  source.onerror = function () { chip("Reconnecting", "reconnecting"); };

  function payload(event) {
    try {
      return JSON.parse(event.data);
    } catch (err) {
      return null;
    }
  }

  function finish(status) {
    source.close();
    chip("Closed", "closed");
    announce("Order " + (STATUS_WORDS[status] || status).toLowerCase() + ".");
    // the terminal state is fully server-rendered; reload shows it once
    setTimeout(function () { window.location.reload(); }, 900);
  }

  source.addEventListener("snapshot", function (event) {
    var data = payload(event);
    if (!data) {
      return;
    }
    if (data.rider && typeof data.rider.lat === "number") {
      moveRider(data.rider.lat, data.rider.lng);
    }
    if (data.status) {
      applyStatus(data.status);
    }
    applyEta(data);
  });

  source.addEventListener("status", function (event) {
    var data = payload(event);
    if (!data) {
      return;
    }
    if (data.status === "DELIVERED" || data.status === "CANCELLED") {
      applyStatus(data.status);
      finish(data.status);
      return;
    }
    applyStatus(data.status);
    applyEta(data);
  });

  source.addEventListener("assigned", function (event) {
    var data = payload(event);
    if (!data) {
      return;
    }
    note("A rider has been assigned to your order.");
    announce("A rider has been assigned to your order.");
    applyEta(data);
  });

  source.addEventListener("location", function (event) {
    var data = payload(event);
    if (!data) {
      return;
    }
    if (typeof data.lat === "number") {
      moveRider(data.lat, data.lng);
    }
    applyEta(data);
  });

  /* ---- cancel dialog: the form inside posts as a plain form ---- */

  var openBtn = $("cancel-open");
  var dlg = $("cancel-dlg");
  var keepBtn = $("cancel-keep");
  if (openBtn && dlg && typeof dlg.showModal === "function") {
    openBtn.addEventListener("click", function () { dlg.showModal(); });
  }
  if (keepBtn && dlg && typeof dlg.close === "function") {
    keepBtn.addEventListener("click", function () { dlg.close(); });
  }
})();
/* Tomato Live support chat wiring: chip prefill, composer clearing,
 * typing dots with a 5s escalation, and announcements through the
 * global #status div so the log itself stays a plain role=log. */
(function () {
  "use strict";

  var ESCALATE_AFTER_MS = 5000;

  // the shared live region carries what the log shows visually
  function announce(text) {
    var live = document.getElementById("status");
    if (live) {
      live.textContent = text || "";
    }
  }

  function addTyping(log) {
    var node = document.createElement("div");
    node.className = "chat-typing";
    node.setAttribute("aria-hidden", "true");
    for (var i = 0; i < 3; i++) {
      var dot = document.createElement("span");
      dot.className = "chat-typing__dot";
      node.appendChild(dot);
    }
    log.appendChild(node);
    // after 5s the dots alone stop being honest: say what is happening
    var escalate = setTimeout(function () {
      node.classList.add("chat-typing--long");
      node.textContent = "Still looking for your answer…";
    }, ESCALATE_AFTER_MS);
    return {
      remove: function () {
        clearTimeout(escalate);
        node.remove();
      }
    };
  }

  document.addEventListener("DOMContentLoaded", function () {
    var log = document.getElementById("chat-log");
    var form = document.getElementById("chat-form");
    var ta = document.getElementById("chat-ta");
    var send = form ? form.querySelector(".chat__send") : null;
    if (!log || !form) {
      return;
    }

    // suggested questions only prefill the composer, never submit it
    Array.prototype.forEach.call(
      document.querySelectorAll("[data-fill]"),
      function (chip) {
        chip.addEventListener("click", function () {
          if (ta) {
            ta.value = chip.getAttribute("data-fill");
            ta.focus();
          }
        });
      }
    );

    var typing = null;

    // htmx has already gathered the parameters when this fires, so
    // emptying the composer here cannot blank the outgoing question
    form.addEventListener("htmx:configRequest", function () {
      if (!ta || ta.value.trim() === "") {
        return;
      }
      typing = addTyping(log);
      ta.value = "";
      if (send) {
        send.disabled = true;
      }
      form.setAttribute("aria-busy", "true");
      log.scrollTop = log.scrollHeight;
    });

    form.addEventListener("htmx:afterRequest", function (evt) {
      if (typing) {
        typing.remove();
        typing = null;
      }
      if (send) {
        send.disabled = false;
      }
      form.removeAttribute("aria-busy");

      var xhr = evt.detail ? evt.detail.xhr : null;
      if (evt.detail && evt.detail.successful) {
        announce("Answer received.");
      } else if (xhr && xhr.responseText) {
        // htmx leaves 4xx/5xx bodies unswapped: the error bubble joins the log
        log.insertAdjacentHTML("beforeend", xhr.responseText);
        announce("The assistant could not answer that one — try again.");
      } else {
        announce("The chat could not reach the server — try again.");
      }
      log.scrollTop = log.scrollHeight;
      if (ta) {
        ta.focus();
      }
    });
  });
})();

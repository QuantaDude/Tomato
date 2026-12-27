// admin.js — the patch-3 console script, merged from the slices.

// overview
(function () {
  "use strict";

  var bridge = document.getElementById("ov-data");
  if (!bridge) {
    return;
  }
  var cfg;
  try {
    cfg = JSON.parse(bridge.textContent || "");
  } catch (err) {
    return;
  }
  if (!cfg || typeof cfg.ts !== "number") {
    return;
  }

  // the count-up is the only animation here; the media query is read
  // live so a mid-session setting change is honoured immediately
  var motionQuery = window.matchMedia &&
    window.matchMedia("(prefers-reduced-motion: no-preference)");

  // the six KPI cards in the page's fixed order
  var KPIS = [
    { key: "active", pick: function (c) { return c.active; } },
    { key: "late", pick: function (c) { return c.late; } },
    { key: "ready", pick: function (c) { return c.readyWaiting; } },
    { key: "online", pick: function (c) { return c.ridersOnline; } },
    { key: "busy", pick: function (c) { return c.ridersBusy; } },
    { key: "delivered", pick: function (c) { return c.delivered24h; } }
  ];

  var WINDOW_MS = 15 * 60 * 1000;
  var SAMPLE_CAP = 400;
  var samples = [];
  var lastTickMs = cfg.ts * 1000;
  var retrying = false;
  var source = null;

  var $ = function (id) { return document.getElementById(id); };

  /* ---- ring buffer: the deltas and sparklines share one history ---- */

  function record(ts, counters) {
    if (typeof ts !== "number" || !counters) {
      return;
    }
    samples.push({ t: ts * 1000, c: counters });
    var newest = samples[samples.length - 1].t;
    while (samples.length > 1 && samples[0].t < newest - WINDOW_MS) {
      samples.shift();
    }
    if (samples.length > SAMPLE_CAP) {
      samples.splice(0, samples.length - SAMPLE_CAP);
    }
  }

  // the sample closest to fifteen minutes ago, or the oldest kept
  function baseline() {
    if (samples.length < 2) {
      return null;
    }
    var want = samples[samples.length - 1].t - WINDOW_MS;
    var idx = 0;
    for (var i = 1; i < samples.length; i++) {
      if (samples[i].t <= want) {
        idx = i;
      } else {
        break;
      }
    }
    if (idx + 1 < samples.length &&
      samples[idx + 1].t - want < want - samples[idx].t) {
      idx = idx + 1;
    }
    return samples[idx];
  }

  /* ---- numbers: a short count-up only when motion is welcome ---- */

  function setNumber(el, value) {
    if (!el || typeof value !== "number") {
      return;
    }
    if (!motionQuery || !motionQuery.matches) {
      el.textContent = String(value);
      return;
    }
    var from = parseInt(el.textContent, 10);
    if (isNaN(from) || from === value) {
      el.textContent = String(value);
      return;
    }
    if (el._frame) {
      cancelAnimationFrame(el._frame);
    }
    var duration = 300;
    var start = null;
    var step = function (now) {
      if (start === null) {
        start = now;
      }
      var k = Math.min(1, (now - start) / duration);
      var eased = 1 - (1 - k) * (1 - k);
      el.textContent = String(Math.round(from + (value - from) * eased));
      if (k < 1) {
        el._frame = requestAnimationFrame(step);
      } else {
        el.textContent = String(value);
        el._frame = 0;
      }
    };
    el._frame = requestAnimationFrame(step);
  }

  function setDelta(k, c) {
    var el = $("kpi-" + k.key + "-delta");
    if (!el) {
      return;
    }
    var text = "no change";
    var base = baseline();
    if (base) {
      var d = k.pick(c) - k.pick(base.c);
      if (d > 0) {
        text = "▲ " + d + " in 15 min";
      } else if (d < 0) {
        text = "▼ " + (-d) + " in 15 min";
      }
    }
    el.textContent = text;
  }

  /* ---- sparklines: at most twenty points across the kept window ---- */

  function sparkPoints(k) {
    if (samples.length < 2) {
      return [];
    }
    var stride = Math.ceil(samples.length / 20);
    var values = [];
    for (var i = 0; i < samples.length - 1; i += stride) {
      values.push(k.pick(samples[i].c));
    }
    values.push(k.pick(samples[samples.length - 1].c));
    var min = Math.min.apply(null, values);
    var max = Math.max.apply(null, values);
    if (max === min) {
      max = min + 1;
    }
    var pts = [];
    for (var j = 0; j < values.length; j++) {
      var x = (j / (values.length - 1)) * 100;
      var y = 27 - ((values[j] - min) / (max - min)) * 26;
      pts.push([x, y]);
    }
    return pts;
  }

  function placeDot(dot, point) {
    dot.setAttribute("cx", point[0].toFixed(1));
    dot.setAttribute("cy", point[1].toFixed(1));
    dot.setAttribute("visibility", "visible");
  }

  function drawSpark(k) {
    var line = $("spark-" + k.key);
    if (!line) {
      return;
    }
    var pts = sparkPoints(k);
    var a = $("spark-" + k.key + "-a");
    var b = $("spark-" + k.key + "-b");
    if (pts.length < 2) {
      line.setAttribute("points", "");
      if (a) { a.setAttribute("visibility", "hidden"); }
      if (b) { b.setAttribute("visibility", "hidden"); }
      return;
    }
    var joined = [];
    for (var i = 0; i < pts.length; i++) {
      joined.push(pts[i][0].toFixed(1) + "," + pts[i][1].toFixed(1));
    }
    line.setAttribute("points", joined.join(" "));
    if (a) { placeDot(a, pts[0]); }
    if (b) { placeDot(b, pts[pts.length - 1]); }
  }

  /* ---- the alert strip and the late badge ---- */

  function applyLate(count, late) {
    if (typeof count !== "number") {
      return;
    }
    var strip = $("alert-strip");
    if (strip) {
      strip.classList.toggle("alert-strip--late", count > 0);
    }
    var head = $("alert-head");
    if (head) {
      if (count === 1) {
        head.textContent = "1 order is running late";
      } else if (count > 1) {
        head.textContent = count + " orders are running late";
      } else {
        head.textContent = "No orders are late";
      }
    }
    var rows = $("alert-rows");
    if (rows) {
      while (rows.firstChild) {
        rows.removeChild(rows.firstChild);
      }
      for (var i = 0; i < Math.min((late || []).length, 8); i++) {
        var stub = late[i];
        var li = document.createElement("li");
        li.className = "alert-row";
        var link = document.createElement("a");
        link.className = "alert-link";
        link.href = "/admin/orders/" + stub.id;
        link.textContent = String(stub.id || "").slice(0, 8);
        var mins = document.createElement("span");
        mins.className = "alert-min";
        mins.textContent = stub.minutes + " min";
        li.appendChild(link);
        li.appendChild(mins);
        rows.appendChild(li);
      }
    }
    var num = $("kpi-late");
    if (num) {
      num.classList.toggle("kpi-num--late", count > 0);
    }
  }

  /* ---- the surge card ---- */

  function applySurge(surge) {
    if (!surge) {
      return;
    }
    var state = $("surge-state");
    if (state) {
      state.textContent = surge.surge ? "Surge is on" : "Surge is off";
      state.classList.toggle("pulse-surge-state--on", !!surge.surge);
    }
    setPlain($("surge-waiting"), surge.waiting);
    setPlain($("surge-slots"), surge.freeSlots);
    var radius = $("surge-radius");
    if (radius) {
      radius.textContent = Number(surge.radiusKm || 0).toFixed(1) + " km";
    }
  }

  function setPlain(el, value) {
    if (el && typeof value === "number") {
      el.textContent = String(value);
    }
  }

  /* ---- freshness: the tristate chip and the "as of" clock ---- */

  function clock(ms) {
    var opts = { hour: "2-digit", minute: "2-digit", hour12: false };
    if (cfg.zone) {
      opts.timeZone = cfg.zone;
    }
    try {
      return new Intl.DateTimeFormat("en-IN", opts).format(new Date(ms));
    } catch (e) {
      var d = new Date(ms);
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

  function renderFresh() {
    var chip = $("fresh-chip");
    var when = $("fresh-when");
    var closed = source && source.readyState === 2;
    if (chip) {
      var state = "live";
      if (retrying || closed) {
        state = "reconnecting";
      } else if (Date.now() - lastTickMs > 30000) {
        state = "stale";
      }
      chip.textContent = state === "live" ? "Live" :
        state === "stale" ? "Stale" : "Reconnecting";
      chip.className = "fresh-chip fresh-chip--" + state;
    }
    if (when) {
      when.textContent = "as of " + clock(lastTickMs);
    }
  }

  /* ---- one frame of numbers, from snapshot or counters alike ---- */

  function applyFrame(data) {
    var c = data.counters;
    if (!c) {
      return;
    }
    record(data.ts, c);
    for (var i = 0; i < KPIS.length; i++) {
      var k = KPIS[i];
      setNumber($("kpi-" + k.key), k.pick(c));
      setDelta(k, c);
      drawSpark(k);
    }
    applyLate(c.late, data.late);
    applySurge(data.surge);
    if (typeof data.ts === "number") {
      lastTickMs = data.ts * 1000;
      retrying = false;
    }
    renderFresh();
  }

  /* ---- the stream: one EventSource, reopened by the refresh button ---- */

  function openStream() {
    if (source) {
      source.onopen = null;
      source.onerror = null;
      source.close();
    }
    source = new EventSource("/admin/stream");
    source.onopen = function () {
      retrying = false;
      renderFresh();
    };
    source.onerror = function () {
      retrying = true;
      renderFresh();
    };
    source.addEventListener("snapshot", function (event) {
      var data = payload(event);
      if (data) {
        applyFrame(data);
      }
    });
    source.addEventListener("counters", function (event) {
      var data = payload(event);
      if (data) {
        applyFrame(data);
      }
    });
  }

  function payload(event) {
    try {
      return JSON.parse(event.data);
    } catch (err) {
      return null;
    }
  }

  var refresh = $("fresh-refresh");
  if (refresh) {
    refresh.addEventListener("click", function () {
      retrying = false;
      openStream();
    });
  }

  record(cfg.ts, cfg.counters);
  openStream();
  setInterval(renderFresh, 1000);
})();
// a2
(function () {
  "use strict";
  var search = document.getElementById("tbl-q");
  if (search) {
    search.addEventListener("keydown", function (event) {
      if (event.key === "Escape") {
        search.value = "";
      }
    });
  }
  var filter = document.getElementById("tbl-filter");
  if (filter) {
    filter.addEventListener("change", function (event) {
      if (event.target && event.target.id === "tbl-status") {
        filter.submit();
      }
    });
  }
})();
// A3 riders + fleet map
(function () {
  "use strict";

  var bridge = document.getElementById("map-data");
  if (!bridge) {
    return;
  }
  var cfg;
  try {
    cfg = JSON.parse(bridge.textContent || "");
  } catch (err) {
    return;
  }
  var mapEl = document.getElementById("fmap");
  if (!mapEl || !window.L) {
    // no Leaflet: the server-rendered rider list below is the answer
    return;
  }

  var $ = function (id) { return document.getElementById(id); };
  var chipEl = $("fmap-chip");
  var updatedEl = $("fmap-updated");
  var recentreBtn = $("fmap-recentre");
  var followBtn = $("fmap-follow");

  var reducedMotion = window.matchMedia &&
    window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  var SCOOTER = "/static/assets/tomato-live-gopher-scooter-topdown.svg";
  var SNAP_DEG = 5;
  var STALE_S = 30;
  var GONE_S = 60;
  var ANIM_MAX_MS = 1000;
  var STALE_EVENT_MS = 30000;

  // drop-off titles speak adjectives, never the machine status
  var STATUS_WORDS = {
    PLACED: "Placed", ACCEPTED: "Accepted", READY: "Getting ready",
    PICKED_UP: "On the way", DELIVERED: "Delivered", CANCELLED: "Cancelled"
  };

  function statusWord(status) {
    return STATUS_WORDS[status] || status;
  }

  function shortID(id) {
    return String(id || "").slice(0, 8);
  }

  /* ---- the map over CARTO's light pair ---- */

  var map = window.L.map("fmap");
  window.L.tileLayer("https://{s}.basemaps.cartocdn.com/light_nolabels/{z}/{x}/{y}{r}.png?key=cb1_5vt0_1_97afd4585125cbe68599abd2", {
    attribution: "© OpenStreetMap contributors © CARTO"
  }).addTo(map);
  window.L.tileLayer("https://{s}.basemaps.cartocdn.com/light_only_labels/{z}/{x}/{y}{r}.png?key=cb1_5vt0_1_97afd4585125cbe68599abd2")
    .addTo(map);

  var restLayer = window.L.layerGroup().addTo(map);
  var dropLayer = window.L.layerGroup().addTo(map);
  var riders = {};
  var follow = false;

  /* ---- marker grammar: rider badge, restaurant square, drop ring ---- */

  function divIcon(html, size) {
    return window.L.divIcon({
      className: "fmap-marker",
      html: html,
      iconSize: size,
      iconAnchor: [size[0] / 2, size[1] / 2]
    });
  }

  function restIcon() {
    return divIcon('<span class="fmap-rest"></span>', [18, 18]);
  }

  function dropIcon() {
    return divIcon('<span class="fmap-drop"></span>', [12, 12]);
  }

  function riderIcon(short, deg) {
    return divIcon(
      '<span class="fmap-badge"><img class="fmap-scoot" src="' + SCOOTER +
      '" alt="Rider ' + short +
      '" style="transform:rotate(' + deg + 'deg)"></span>',
      [30, 30]);
  }

  function buildRestaurants(rests) {
    restLayer.clearLayers();
    (rests || []).forEach(function (r) {
      if (!r || typeof r.lat !== "number") {
        return;
      }
      window.L.marker([r.lat, r.lng], {
        title: "Restaurant: " + r.name,
        icon: restIcon()
      }).addTo(restLayer);
    });
  }

  function buildDrops(drops) {
    dropLayer.clearLayers();
    (drops || []).forEach(function (d) {
      if (!d || typeof d.lat !== "number") {
        return;
      }
      window.L.marker([d.lat, d.lng], {
        title: "Drop-off: " + statusWord(d.status),
        icon: dropIcon()
      }).addTo(dropLayer);
    });
  }

  /* ---- rider markers: rotation, movement, staleness ---- */

  function ensureRider(id) {
    var state = riders[id];
    if (state) {
      return state;
    }
    var short = shortID(id);
    var marker = window.L.marker([0, 0], {
      title: "Rider " + short,
      alt: "Rider " + short,
      icon: riderIcon(short, 0)
    }).addTo(map);
    state = riders[id] = { marker: marker, lat: 0, lng: 0, ts: 0, raf: 0, fade: 0 };
    return state;
  }

  function removeRider(id) {
    var state = riders[id];
    if (!state) {
      return;
    }
    cancelAnimationFrame(state.raf);
    clearTimeout(state.fade);
    map.removeLayer(state.marker);
    delete riders[id];
  }

  // the scooter art faces north, so the compass bearing is the rotation
  function bearingDeg(lat1, lng1, lat2, lng2) {
    var rad = Math.PI / 180;
    var p1 = lat1 * rad, p2 = lat2 * rad, dl = (lng2 - lng1) * rad;
    var y = Math.sin(dl) * Math.cos(p2);
    var x = Math.cos(p1) * Math.sin(p2) - Math.sin(p1) * Math.cos(p2) * Math.cos(dl);
    return (Math.atan2(y, x) * 180 / Math.PI + 360) % 360;
  }

  function snapDeg(deg, step) {
    return Math.round(deg / step) * step % 360;
  }

  function setRotation(state, deg) {
    var el = state.marker.getElement();
    var img = el && el.querySelector(".fmap-scoot");
    if (img) {
      img.style.transform = "rotate(" + deg + "deg)";
    }
  }

  function unmarkStale(state) {
    var el = state.marker.getElement();
    if (el) {
      el.classList.remove("fmap-stale", "fmap-gone");
    }
    clearTimeout(state.fade);
    state.removing = false;
  }

  // a snapshot frame lands markers in place, never animated
  function seedRider(fix) {
    var state = ensureRider(fix.id);
    state.ts = fix.ts || 0;
    state.lat = fix.lat;
    state.lng = fix.lng;
    state.marker.setLatLng([fix.lat, fix.lng]);
    unmarkStale(state);
  }

  function moveRider(fix) {
    var state = ensureRider(fix.id);
    unmarkStale(state);
    var fromLat = state.lat, fromLng = state.lng;
    var placed = state.ts > 0;
    state.ts = fix.ts || Math.floor(Date.now() / 1000);
    if (placed && (fix.lat !== fromLat || fix.lng !== fromLng)) {
      setRotation(state, snapDeg(bearingDeg(fromLat, fromLng, fix.lat, fix.lng), SNAP_DEG));
    }
    if (!placed || reducedMotion) {
      state.marker.setLatLng([fix.lat, fix.lng]);
      state.lat = fix.lat;
      state.lng = fix.lng;
    } else {
      animateRider(state, fromLat, fromLng, fix.lat, fix.lng, fix.ts);
    }
    if (follow) {
      fitAll();
    }
  }

  // glide over min(1s, fix age) so an old fix never lags behind reality
  function animateRider(state, fromLat, fromLng, toLat, toLng, tsSec) {
    cancelAnimationFrame(state.raf);
    var ageMs = Date.now() - tsSec * 1000;
    var duration = Math.min(ANIM_MAX_MS, Math.max(0, ageMs)) || 1;
    var start = 0;
    function step(now) {
      if (!start) {
        start = now;
      }
      var k = Math.min(1, (now - start) / duration);
      var eased = 1 - (1 - k) * (1 - k);
      state.marker.setLatLng([
        fromLat + (toLat - fromLat) * eased,
        fromLng + (toLng - fromLng) * eased
      ]);
      if (k < 1) {
        state.raf = requestAnimationFrame(step);
      } else {
        state.lat = toLat;
        state.lng = toLng;
      }
    }
    state.raf = requestAnimationFrame(step);
  }

  function sweepStale() {
    var nowMs = Date.now();
    Object.keys(riders).forEach(function (id) {
      var state = riders[id];
      if (!state.ts || state.removing) {
        return;
      }
      var el = state.marker.getElement();
      if (!el) {
        return;
      }
      var ageS = (nowMs - state.ts * 1000) / 1000;
      if (ageS > GONE_S) {
        el.classList.add("fmap-gone");
        state.removing = true;
        clearTimeout(state.fade);
        state.fade = setTimeout(function () { removeRider(id); }, 700);
      } else if (ageS > STALE_S) {
        el.classList.remove("fmap-gone");
        el.classList.add("fmap-stale");
      } else {
        unmarkStale(state);
      }
    });
    refreshChip();
  }
  setInterval(sweepStale, 1000);

  /* ---- fitting: once on load, then hands-off ---- */

  function fitAll() {
    var pts = [];
    Object.keys(riders).forEach(function (id) {
      pts.push(riders[id].marker.getLatLng());
    });
    restLayer.eachLayer(function (m) { pts.push(m.getLatLng()); });
    dropLayer.eachLayer(function (m) { pts.push(m.getLatLng()); });
    if (!pts.length) {
      map.setView([cfg.cityLat, cfg.cityLng], 13);
      return;
    }
    map.fitBounds(window.L.latLngBounds(pts), { padding: [24, 24], maxZoom: 16 });
  }

  function setFollow(on) {
    follow = on;
    if (followBtn) {
      followBtn.setAttribute("aria-pressed", on ? "true" : "false");
    }
    if (on) {
      fitAll();
    }
  }

  if (followBtn) {
    followBtn.addEventListener("click", function () { setFollow(!follow); });
  }
  if (recentreBtn) {
    recentreBtn.addEventListener("click", fitAll);
  }
  map.on("dragstart", function () {
    if (follow) {
      setFollow(false);
    }
  });

  /* ---- the live chip and last-update line ---- */

  var source = null;
  var lastEventAt = 0;

  function chip(text, state) {
    if (!chipEl) {
      return;
    }
    chipEl.textContent = text;
    chipEl.className = "fmap-chip fmap-chip--" + state;
  }

  function refreshChip() {
    if (source && source.readyState === 2) {
      chip("Reconnecting", "reconnecting");
    } else if (lastEventAt && Date.now() - lastEventAt > STALE_EVENT_MS) {
      chip("Stale", "stale");
    } else {
      chip("Live", "live");
    }
  }

  function clockTime(ms) {
    // 24-hour like the server's "Last update 15:04" line it replaces
    var opts = { hour: "2-digit", minute: "2-digit", hour12: false };
    if (cfg.zone) {
      opts.timeZone = cfg.zone;
    }
    try {
      return new Intl.DateTimeFormat("en-IN", opts).format(new Date(ms));
    } catch (e) {
      var d = new Date(ms);
      var h = d.getHours(), m = d.getMinutes();
      return (h < 10 ? "0" + h : h) + ":" + (m < 10 ? "0" + m : m);
    }
  }

  function markUpdated(tsSec) {
    lastEventAt = Date.now();
    if (!updatedEl) {
      return;
    }
    var ms = tsSec > 0 ? tsSec * 1000 : Date.now();
    updatedEl.textContent = "Last update " + clockTime(ms);
  }

  /* ---- the console stream: snapshot first, then rider pings ---- */

  function payload(event) {
    try {
      return JSON.parse(event.data);
    } catch (err) {
      return null;
    }
  }

  source = new EventSource("/admin/stream");
  source.onopen = function () { chip("Live", "live"); };
  source.onerror = function () { chip("Reconnecting", "reconnecting"); };

  source.addEventListener("snapshot", function (event) {
    var data = payload(event);
    if (!data) {
      return;
    }
    buildRestaurants(data.restaurants);
    buildDrops(data.drops);
    var seen = {};
    (data.riders || []).forEach(function (fix) {
      if (!fix || typeof fix.lat !== "number") {
        return;
      }
      seen[fix.id] = true;
      seedRider(fix);
    });
    Object.keys(riders).forEach(function (id) {
      if (!seen[id]) {
        removeRider(id);
      }
    });
    markUpdated(data.ts);
  });

  source.addEventListener("rider", function (event) {
    var fix = payload(event);
    if (!fix || typeof fix.lat !== "number") {
      return;
    }
    moveRider(fix);
    markUpdated(fix.ts);
  });

  /* ---- first paint from the bridge, one fit, then live ---- */

  buildRestaurants(cfg.restaurants);
  buildDrops(cfg.drops);
  (cfg.riders || []).forEach(function (fix) {
    if (!fix || typeof fix.lat !== "number") {
      return;
    }
    seedRider(fix);
  });
  fitAll();
})();
// a4
// Server-rendered only: the overview's stream already feeds the console's
// live numbers, so the delays page ships no script of its own.

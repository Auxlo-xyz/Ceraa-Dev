// Ceraa wake splash logic. Drop into the splash page, style it however.
//
// Menu button URL shape:
//   https://<splash-host>/?tag=<per-install-tag>&origin=https://miniapp.<id>.opentunnel.xyz&relays=wss://relay.damus.io,wss://nos.lol
//
// The page plays its loading animation (8s placeholder in index.html,
// replace with the real one), publishes a signed ephemeral Nostr wake
// event to each relay 2.5s in, probes the tunnel origin, and redirects
// into the mini app when the daemon answers, normally well before the
// animation ends. No account, no backend: public relays forward the
// event to the daemon's idle subscription. Wake is not access: this
// only starts the tunnel, mini app auth is unchanged.
//
// Usage:
//   <script src="ceraa-nostr.js"></script>
//   <script src="ceraa-wake-splash.js"></script>
//   <script>
//     document.documentElement.dataset.theme = CeraaWake.theme();
//     CeraaWake.start({
//       onStatus: (s) => { statusEl.textContent = s; },
//       onTimeout: () => { retryBtn.hidden = false; },
//     });
//   </script>

(function (global) {
  "use strict";

  // Host suffixes a splash may redirect to. Add your own relay domain
  // here when it exists. Anything else is refused, so a crafted splash
  // link cannot bounce a tapper to an arbitrary site.
  var ALLOWED_ORIGIN_SUFFIXES = [".opentunnel.xyz"];

  var TAG_RE = /^ceraa-wake-[0-9a-f]{36}$/;
  var WAKE_KIND = 24134; // ephemeral: relays forward, never store
  var PUBLISH_AT_MS = 2500; // 2 to 3 seconds into the animation
  var REPUBLISH_AT_MS = 5500;
  var PROBE_INTERVAL_MS = 700;
  var TIMEOUT_MS = 20000;

  function validOrigin(raw) {
    var url;
    try {
      url = new URL(raw);
    } catch (e) {
      return null;
    }
    if (url.protocol !== "https:" || url.username || url.password) return null;
    if (url.port && url.port !== "443") return null;
    var ok = ALLOWED_ORIGIN_SUFFIXES.some(function (suffix) {
      return url.hostname.length > suffix.length && url.hostname.endsWith(suffix);
    });
    if (!ok) return null;
    // Opentunnel origins are miniapp.<id>.opentunnel.xyz, nothing else.
    if (url.hostname.endsWith(".opentunnel.xyz") &&
        !/^miniapp\.[a-z0-9-]+\.opentunnel\.xyz$/.test(url.hostname)) {
      return null;
    }
    return url.origin;
  }

  function validRelays(raw) {
    var relays = [];
    String(raw || "").split(",").forEach(function (part) {
      try {
        var url = new URL(part.trim());
        if (url.protocol === "wss:" && !url.username && !url.password) {
          relays.push(url.toString().replace(/\/+$/, ""));
        }
      } catch (e) { /* skip malformed relay */ }
    });
    return relays.slice(0, 8);
  }

  // "dark" or "light", from Telegram theme params in the URL fragment
  // when present, else the OS preference. No Telegram SDK script needed,
  // so the splash loads no third-party code.
  function theme() {
    try {
      var hash = new URLSearchParams(global.location.hash.replace(/^#/, ""));
      var raw = hash.get("tgWebAppThemeParams");
      if (raw) {
        var bg = JSON.parse(raw).bg_color;
        var m = /^#([0-9a-f]{6})$/i.exec(bg || "");
        if (m) {
          var n = parseInt(m[1], 16);
          var lum = 0.2126 * ((n >> 16) & 255) + 0.7152 * ((n >> 8) & 255) + 0.0722 * (n & 255);
          return lum < 128 ? "dark" : "light";
        }
      }
    } catch (e) { /* fall through */ }
    return global.matchMedia && global.matchMedia("(prefers-color-scheme: dark)").matches
      ? "dark" : "light";
  }

  function start(options) {
    options = options || {};
    var onStatus = options.onStatus || function () {};
    var onTimeout = options.onTimeout || function () {};
    var publishAt = options.publishAtMs != null ? options.publishAtMs : PUBLISH_AT_MS;
    var republishAt = options.republishAtMs != null ? options.republishAtMs : REPUBLISH_AT_MS;
    var timeoutMs = options.timeoutMs != null ? options.timeoutMs : TIMEOUT_MS;
    var params = new URLSearchParams(global.location.search);
    var tag = params.get("tag") || "";
    var origin = validOrigin(params.get("origin") || "");
    var relays = validRelays(params.get("relays") || "");

    if (!TAG_RE.test(tag) || !origin || relays.length === 0 || !global.CeraaNostr) {
      onStatus("This Ceraa link is incomplete.");
      onTimeout();
      return;
    }

    var done = false;
    var startedAt = Date.now();
    var published = false;
    var republished = false;

    function publish() {
      // One fresh signed event per publish, fanned out to every relay:
      // any single relay delivering it wakes the daemon.
      var event;
      try {
        event = global.CeraaNostr.signWakeEvent(tag, WAKE_KIND, Math.floor(Date.now() / 1000));
      } catch (e) {
        return;
      }
      var frame = JSON.stringify(["EVENT", event]);
      relays.forEach(function (relay) {
        try {
          var ws = new global.WebSocket(relay);
          var closeTimer = setTimeout(function () { try { ws.close(); } catch (e) {} }, 4000);
          if (closeTimer.unref) closeTimer.unref();
          ws.onopen = function () { ws.send(frame); };
          ws.onmessage = function () {
            // Relay OK (or a rejection): either way this socket is done.
            clearTimeout(closeTimer);
            try { ws.close(); } catch (e) {}
          };
          ws.onerror = function () { clearTimeout(closeTimer); };
        } catch (e) { /* probe loop decides, not this */ }
      });
    }

    function probe() {
      if (done) return;
      var elapsed = Date.now() - startedAt;
      if (elapsed > timeoutMs) {
        done = true;
        onStatus("Ceraa is unreachable right now.");
        onTimeout();
        return;
      }
      if (!published && elapsed >= publishAt) {
        published = true;
        publish();
      }
      if (!republished && elapsed >= republishAt) {
        republished = true;
        publish();
      }
      // mascot.svg is a shell asset the mini app serves without a
      // credential, so it loads only when the daemon itself is
      // answering. A relay error page while the tunnel sleeps is HTML,
      // which fails to decode as an image. A plain fetch poll cannot
      // tell those apart: cross-origin it resolves opaque for any HTTP
      // status, 401 and 502 included.
      var img = new global.Image();
      img.onload = function () {
        if (done) return;
        done = true;
        onStatus("Opening Ceraa...");
        // Preserve the fragment verbatim: Telegram delivers initData in
        // tgWebAppData there, and the mini app cannot sign in without it.
        global.location.replace(origin + "/" + global.location.hash);
      };
      img.onerror = function () {
        // Wake up in time for the next publish milestone, else probe
        // at the steady interval.
        var now = Date.now() - startedAt;
        var delay = PROBE_INTERVAL_MS;
        [publishAt, republishAt].forEach(function (at) {
          if (at > now) delay = Math.min(delay, Math.max(50, at - now));
        });
        setTimeout(probe, delay);
      };
      img.src = origin + "/mascot.svg?probe=" + Date.now();
    }

    onStatus("Waking Ceraa...");
    probe();
  }

  var api = { start: start, theme: theme, validOrigin: validOrigin, validRelays: validRelays };
  global.CeraaWake = api;
  if (typeof module !== "undefined" && module.exports) module.exports = api;
})(typeof window !== "undefined" ? window : globalThis);

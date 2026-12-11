// Service worker: makes the dashboard installable and lets it open without
// a network connection (it then shows that dscd is unreachable).
//
// The app shell is fetched network-first, so a new dscd's dashboard shows
// up on the next load; the cache is only a fallback. The API (state,
// commands, the event stream) is never cached or intercepted: stale alarm
// state is worse than none.

const CACHE = "dscd-shell-v1";
const SHELL = ["./", "app.css", "app.js", "icon.svg", "manifest.webmanifest", "icon-192.png"];

const scope = new URL(self.registration.scope);
const isAPI = (url) => url.pathname.startsWith(scope.pathname + "api/");

self.addEventListener("install", (event) => {
  event.waitUntil(caches.open(CACHE)
    .then((c) => c.addAll(SHELL.map((p) => new Request(new URL(p, scope), { credentials: "same-origin" }))))
    .catch(() => {}) // installing must not fail just because a file did
    .then(() => self.skipWaiting()));
});

self.addEventListener("activate", (event) => {
  event.waitUntil(caches.keys()
    .then((keys) => Promise.all(keys.filter((k) => k.startsWith("dscd-") && k !== CACHE).map((k) => caches.delete(k))))
    .then(() => self.clients.claim()));
});

self.addEventListener("fetch", (event) => {
  const req = event.request;
  const url = new URL(req.url);
  if (req.method !== "GET" || url.origin !== scope.origin || !url.pathname.startsWith(scope.pathname) || isAPI(url)) {
    return; // the browser handles it as if there were no service worker
  }
  event.respondWith(fetch(req).then((res) => {
    if (res.ok) {
      const copy = res.clone();
      caches.open(CACHE).then((c) => c.put(req, copy));
    }
    return res;
  }).catch(async () => (await caches.match(req, { ignoreSearch: true })) ||
    (req.mode === "navigate" && await caches.match(new URL("./", scope).href)) ||
    Response.error()));
});

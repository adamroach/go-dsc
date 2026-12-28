// dscd dashboard: live panel state over Server-Sent Events, commands over
// the JSON API. No dependencies, no build step. All text from the panel or
// configuration goes into the DOM as text, never as HTML.

const $ = (id) => document.getElementById(id);
const store = {
  get: (k, d) => { try { const v = localStorage.getItem("dscd." + k); return v === null ? d : JSON.parse(v); } catch { return d; } },
  set: (k, v) => { try { localStorage.setItem("dscd." + k, JSON.stringify(v)); } catch { /* private mode */ } },
};

const ui = {
  state: null,          // State from the server
  activity: [],         // newest first
  stream: "connecting", // connecting, open, retrying
  zoneFilter: "all",
  showUnnamed: store.get("showUnnamed", false),
  activityFilter: store.get("activityFilter", "all"),
  activityZone: null,
  notify: store.get("notify", false) && "Notification" in window && Notification.permission === "granted",
  muted: store.get("muted", false),
  authRequired: false,
};
let source = null;
let reconnectTimer = 0;

// DOM helpers.

function h(tag, attrs = {}, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === false || v == null) continue;
    if (k === "class") el.className = v;
    else if (k === "dataset") Object.assign(el.dataset, v);
    else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
    else el.setAttribute(k, v === true ? "" : v);
  }
  for (const c of children.flat()) {
    if (c == null || c === false) continue;
    el.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return el;
}

const ICONS = {
  battery: "M3 7h15a2 2 0 0 1 2 2v6a2 2 0 0 1-2 2H3zM22 11v2M7 10v4",
  alert: "M12 9v4M12 17h.01M10.3 3.9 1.8 18a2 2 0 0 0 1.7 3h17a2 2 0 0 0 1.7-3L13.7 3.9a2 2 0 0 0-3.4 0z",
  check: "M20 6 9 17l-5-5",
  plug: "M12 22v-5M9 8V2M15 8V2M18 8v5a6 6 0 0 1-12 0V8z",
  link: "M9 17H7A5 5 0 0 1 7 7h2M15 7h2a5 5 0 1 1 0 10h-2M8 12h8",
  unlink: "M9 17H7A5 5 0 0 1 7 7M15 7h2a5 5 0 0 1 4 8M8 12h3M2 2l20 20",
  tamper: "M12 2 4 5v6c0 5 3.4 9.4 8 11 4.6-1.6 8-6 8-11V5zM12 8v4M12 16h.01",
};
function icon(name, cls) {
  const ns = "http://www.w3.org/2000/svg";
  const svg = document.createElementNS(ns, "svg");
  svg.setAttribute("viewBox", "0 0 24 24");
  svg.setAttribute("aria-hidden", "true");
  if (cls) svg.setAttribute("class", cls);
  const p = document.createElementNS(ns, "path");
  p.setAttribute("d", ICONS[name]);
  svg.append(p);
  return svg;
}

function toast(msg, kind = "") {
  const t = h("div", { class: "toast " + kind, role: kind === "error" ? "alert" : "status" }, msg);
  $("toasts").append(t);
  setTimeout(() => t.remove(), kind === "error" ? 6000 : 3500);
}

// Time.

const pad = (n) => String(n).padStart(2, "0");
function ago(t) {
  if (!t) return "";
  const s = Math.max(0, (Date.now() - new Date(t).getTime()) / 1000);
  if (s < 45) return "just now";
  if (s < 3600) return Math.round(s / 60) + " min ago";
  if (s < 86400) return Math.round(s / 3600) + " h ago";
  return Math.round(s / 86400) + " d ago";
}
function clockTime(t) {
  const d = new Date(t);
  const time = d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });
  return d.toDateString() === new Date().toDateString() ? time : d.toLocaleDateString([], { month: "short", day: "numeric" }) + " " + time;
}

// API.

class APIError extends Error {
  constructor(status, msg) { super(msg); this.status = status; }
}

async function api(path, body) {
  const opts = { credentials: "same-origin", headers: {} };
  if (body !== undefined) {
    opts.method = "POST";
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  if (res.status === 401 && path !== "api/v1/login") {
    showLogin();
    throw new APIError(401, "Sign in first");
  }
  if (!res.ok) {
    let msg = res.statusText;
    try { msg = (await res.json()).error || msg; } catch { /* not JSON */ }
    throw new APIError(res.status, msg);
  }
  return res.status === 200 ? res.json() : null;
}

// Run a command, showing progress on a button and errors as toasts.
async function command(btn, path, body, done) {
  if (btn) { btn.disabled = true; btn.classList.add("busy"); }
  try {
    await api(path, body);
    if (done) toast(done);
    return true;
  } catch (e) {
    if (e.status !== 401) toast(e.message, "error");
    return false;
  } finally {
    if (btn) { btn.disabled = false; btn.classList.remove("busy"); }
  }
}

// Session.

async function start() {
  try {
    const s = await api("api/v1/session");
    ui.authRequired = s.auth_required;
    $("logout-btn").hidden = !s.auth_required;
    if (s.auth_required && !s.authenticated) { showLogin(); return; }
  } catch (e) {
    if (e.status !== 401) {
      // dscd (or the network) is down, e.g. the installed app opened offline.
      ui.stream = "retrying";
      renderStatus();
      setTimeout(start, 3000);
    }
    return;
  }
  connect();
}

function showLogin() {
  if (source) { source.close(); source = null; }
  const d = $("login-dialog");
  if (!d.open) d.showModal();
  $("login-token").focus();
}

$("login-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const err = $("login-error");
  try {
    await api("api/v1/login", { token: $("login-token").value });
    $("login-token").value = "";
    err.hidden = true;
    $("login-dialog").close();
    start();
  } catch (e) {
    err.textContent = e.message;
    err.hidden = false;
  }
});
$("login-dialog").addEventListener("cancel", (ev) => ev.preventDefault());

$("logout-btn").addEventListener("click", async () => {
  await api("api/v1/logout", {}).catch(() => {});
  showLogin();
});

// Live updates.

async function connect() {
  try {
    ui.activity = (await api("api/v1/activity")).reverse();
  } catch (e) {
    if (e.status === 401) return; // api has asked for the login
    /* otherwise the stream may still work */
  }
  renderActivity();
  if (source) source.close();
  source = new EventSource("api/v1/events");
  const mine = source;
  mine.onopen = () => { ui.stream = "open"; renderStatus(); };
  mine.onerror = async () => {
    ui.stream = "retrying";
    renderStatus();
    // EventSource retries a lost connection by itself, but gives up for good
    // on an HTTP error, such as a proxy's 502 while dscd restarts.
    if (mine.readyState === EventSource.CLOSED) {
      clearTimeout(reconnectTimer);
      reconnectTimer = setTimeout(() => { if (source === mine) connect(); }, 5000);
    }
    // EventSource can't see a 401; ask whether we're still signed in.
    try {
      const s = await api("api/v1/session");
      if (s.auth_required && !s.authenticated && source === mine) showLogin();
    } catch { /* dscd is down; we keep retrying */ }
  };
  const on = (name, fn) => source.addEventListener(name, (ev) => fn(JSON.parse(ev.data)));
  on("state", (s) => { ui.state = s; renderAll(); });
  on("zone", (z) => {
    if (!ui.state) return;
    const old = ui.state.zones[z.number - 1];
    if (old?.seen && old.open !== z.open) pop(z.open);
    ui.state.zones[z.number - 1] = z;
    renderZones(z.number);
    renderStatus();
  });
  on("partition", (p) => {
    if (!ui.state) return;
    const ps = ui.state.partitions;
    const i = ps.findIndex((x) => x.number === p.number);
    if (i >= 0) ps[i] = p; else { ps.push(p); ps.sort((a, b) => a.number - b.number); }
    renderPartitions();
    renderStatus();
  });
  on("keypad", (k) => { if (ui.state) { ui.state.keypad = k; renderKeypad(); } });
  on("troubles", (t) => { if (ui.state) { ui.state.troubles = t; renderTroubles(); renderStatus(); } });
  on("thermostat", (t) => {
    if (!ui.state) return;
    const ts = ui.state.thermostats;
    const i = ts.findIndex((x) => x.number === t.number);
    if (i >= 0) ts[i] = t; else ts.push(t);
    renderThermostats();
  });
  on("link", (l) => { if (ui.state) { ui.state.link = l; renderStatus(); renderTroubles(); } });
  on("activity", (a) => {
    ui.activity.unshift(a);
    ui.activity.length = Math.min(ui.activity.length, 300);
    renderActivity(true);
    onActivity(a);
  });
}

function onActivity(a) {
  if (a.event === "invalid_access_code") toast("Invalid access code", "error");
  if (a.event === "fail_to_arm") toast(`${a.partition_name || "Partition"} failed to arm`, "error");
  if (a.event === "keypad_lockout") toast("Keypad locked out after too many wrong codes", "error");
  if (ui.notify && document.hidden && (a.severity === "alarm" || a.severity === "trouble")) {
    new Notification(a.severity === "alarm" ? "Alarm" : "Alarm panel trouble", { body: describe(a), tag: a.event, icon: "icon.svg" });
  }
}

// Sound: a short, quiet pop when a zone opens (higher) or closes (lower),
// synthesized so there is no file to fetch. Browsers only allow audio after
// the user has interacted with the page, so the context is created (or
// resumed) on the first click or key press.

let audio = null;
function unlockAudio() {
  if (ui.muted) return;
  try {
    audio ??= new AudioContext();
    if (audio.state === "suspended") audio.resume();
  } catch { /* no Web Audio */ }
}
for (const ev of ["pointerdown", "keydown"]) document.addEventListener(ev, unlockAudio, { passive: true });

function pop(open) {
  if (ui.muted) return;
  unlockAudio();
  if (!audio) return;
  if (audio.state === "running") { playPop(open); return; }
  // A new context takes a moment to start. If the browser still blocks it,
  // resume() settles only after a later click: too late for this pop.
  const asked = performance.now();
  audio.resume().then(() => { if (performance.now() - asked < 500) playPop(open); }, () => {});
}

function playPop(open) {
  const t = audio.currentTime;
  const osc = audio.createOscillator();
  const gain = audio.createGain();
  osc.type = "sine";
  osc.frequency.setValueAtTime(open ? 880 : 520, t);
  osc.frequency.exponentialRampToValueAtTime(open ? 440 : 260, t + 0.08);
  gain.gain.setValueAtTime(0.0001, t);
  gain.gain.exponentialRampToValueAtTime(0.12, t + 0.005);
  gain.gain.exponentialRampToValueAtTime(0.0001, t + 0.09);
  osc.connect(gain).connect(audio.destination);
  osc.start(t);
  osc.stop(t + 0.1);
}

// Rendering.

function renderAll() {
  renderStatus();
  renderPartitions();
  renderZones();
  renderTroubles();
  renderKeypad();
  renderThermostats();
  const s = ui.state;
  $("footer").textContent = s.firmware ? `IT-100 firmware ${s.firmware}` : "";
}

const STATUS_TEXT = {
  alarm: "Alarm", entry_delay: "Entry delay", exit_delay: "Exit delay",
  armed_away: "Armed away", armed_stay: "Armed stay",
  armed_zero_entry_away: "Armed away · instant", armed_zero_entry_stay: "Armed stay · instant",
  ready: "Ready", ready_to_force_arm: "Ready to force arm", not_ready: "Not ready",
};
function statusClass(status) {
  if (status === "alarm") return "s-alarm";
  if (status.endsWith("_delay")) return "s-delay";
  if (status.startsWith("armed")) return "s-armed";
  if (status === "ready") return "s-ok";
  return "s-open";
}

function openZones() {
  return ui.state ? ui.state.zones.filter((z) => z.open) : [];
}

// Header pill, trouble pill, banner and page title.
function renderStatus() {
  const pill = $("status-pill"), banner = $("banner");
  const s = ui.state;
  let text, cls, bannerKind = null, bannerContent = [];

  if (!s) {
    text = ui.stream === "retrying" ? "Can't reach dscd" : "Connecting…";
    cls = ui.stream === "retrying" ? "s-offline" : "";
  } else if (!s.link.connected) {
    text = "Panel offline"; cls = "s-offline";
    bannerKind = "b-offline";
    bannerContent = [icon("unlink"), `dscd lost its connection to the IT-100${s.link.since ? " " + ago(s.link.since) : ""}${s.link.error ? " (" + s.link.error + ")" : ""}. It keeps retrying; the state below may be stale.`];
  } else {
    const ps = s.partitions;
    const alarm = ps.filter((p) => p.alarm);
    if (alarm.length) {
      text = "ALARM"; cls = "s-alarm";
      bannerKind = "b-alarm";
      const zones = s.zones.filter((z) => z.alarm).map((z) => z.name);
      bannerContent = [
        icon("alert"),
        `Alarm: ${alarm.map((p) => p.name).join(", ")}${zones.length ? " — " + zones.join(", ") : ""}`,
        h("button", { class: "btn", type: "button", onclick: () => askCode(alarm[0]) }, "Disarm"),
      ];
    } else if (ps.some((p) => p.entry_delay)) { text = "Entry delay"; cls = "s-delay"; }
    else if (ps.some((p) => p.exit_delay)) { text = "Exit delay"; cls = "s-delay"; }
    else if (ps.length && ps.every((p) => p.armed)) { text = "Armed"; cls = "s-armed"; }
    else if (ps.some((p) => p.armed)) { text = "Partly armed"; cls = "s-armed"; }
    else if (ps.length && ps.every((p) => p.ready)) { text = "Ready"; cls = "s-ok"; }
    else {
      const n = openZones().length;
      text = n ? `${n} open` : "Not ready"; cls = "s-open";
    }
  }
  if (s && ui.stream === "retrying") {
    bannerKind = "b-stream";
    bannerContent = ["Lost the live connection to dscd. Reconnecting…"];
  }

  pill.className = "pill " + (cls || "");
  pill.textContent = text;
  document.title = (cls === "s-alarm" ? "⚠ ALARM · " : text + " · ") + "Alarm";

  const troubles = s ? s.troubles.active.length + s.zones.filter((z) => z.low_battery).length + (unexplainedTrouble().length ? 1 : 0) : 0;
  $("trouble-pill").hidden = !troubles;
  $("trouble-pill").textContent = troubles === 1 ? "1 trouble" : `${troubles} troubles`;

  banner.hidden = !bannerKind;
  banner.className = "banner " + (bannerKind || "");
  banner.replaceChildren(...bannerContent);
}

function renderPartitions() {
  const s = ui.state, root = $("partitions");
  if (!s.partitions.length) {
    root.replaceChildren(h("div", { class: "card empty" }, s.link.connected ? "Waiting for the panel to report its partitions…" : "No partitions reported yet."));
    return;
  }
  root.replaceChildren(...s.partitions.map(partitionCard));
}

function partitionCard(p) {
  const armedOrBusy = p.armed || p.alarm || p.exit_delay || p.entry_delay;
  const canArm = p.ready || p.ready_to_force_arm;
  const open = openZones();
  let meta = "";
  if (p.alarm) meta = "Enter a code to silence the alarm.";
  else if (p.entry_delay) meta = "Disarm now to prevent an alarm.";
  else if (p.exit_delay) meta = "Leave now, or disarm to cancel.";
  else if (p.armed) meta = [p.last_user_name ? `by ${p.last_user_name}` : "", p.changed ? ago(p.changed) : ""].filter(Boolean).join(" · ");
  else if (!p.ready && open.length) meta = `Open: ${open.slice(0, 4).map((z) => z.name).join(", ")}${open.length > 4 ? ` +${open.length - 4}` : ""}`;
  else if (p.changed) meta = `Disarmed${p.last_user_name ? " by " + p.last_user_name : ""} ${ago(p.changed)}`;
  else if (p.ready) meta = "Disarmed · all zones closed";
  else if (p.ready_to_force_arm) meta = "Disarmed · open zones will be bypassed if you arm";

  const arm = (mode, label, title) => h("button", {
    class: "btn", type: "button", disabled: !canArm, title: canArm ? title : "Close open zones first",
    onclick: (ev) => command(ev.currentTarget, `api/v1/partitions/${p.number}/arm`, { mode }, `Arming ${p.name} (${label.toLowerCase()})…`),
  }, label);

  const actions = armedOrBusy
    ? [h("button", { class: "btn " + (p.alarm ? "btn-danger" : "btn-primary"), type: "button", onclick: () => askCode(p) }, "Disarm")]
    : [arm("stay", "Stay", "Arm with interior zones off, for when you're home"),
       arm("away", "Away", "Arm everything; the exit delay starts"),
       arm("night", "Night", "Arm stay with no entry delay")];

  const flags = [];
  if (p.trouble) flags.push(h("span", { class: "flag" }, "Trouble"));
  if (p.lockout) flags.push(h("span", { class: "flag" }, "Keypad locked out"));

  return h("article", { class: "card partition " + statusClass(p.status), "aria-label": p.name },
    h("div", { class: "partition-head" },
      h("span", { class: "partition-name" }, p.name),
      h("span", { class: "spacer" }),
      flags.length ? h("span", { class: "flags" }, flags) : null),
    h("div", { class: "partition-status" }, STATUS_TEXT[p.status] || p.status),
    h("div", { class: "partition-meta" }, meta),
    h("div", { class: "partition-actions" }, actions),
    h("details", { class: "partition-more" },
      h("summary", {}, "Command outputs"),
      h("div", { class: "outputs" }, [1, 2, 3, 4].map((o) => h("button", {
        class: "btn", type: "button",
        onclick: (ev) => command(ev.currentTarget, `api/v1/partitions/${p.number}/outputs/${o}`, {}, `Output ${o} triggered`),
      }, `Output ${o}`)))));
}

function zoneClass(z) {
  if (z.alarm) return "z-alarm";
  if (z.tamper || z.fault) return "z-trouble";
  if (z.open) return "z-open";
  if (!z.seen) return "z-unseen";
  return "";
}
function zoneStateText(z) {
  const parts = [];
  if (z.alarm) parts.push("Alarm");
  if (z.tamper) parts.push("Tamper");
  if (z.fault) parts.push("Fault");
  if (!parts.length) parts.push(!z.seen ? "Not reported" : z.open ? "Open" : "Closed");
  if (z.changed) parts.push(ago(z.changed));
  return parts.join(" · ");
}
// How recently a closed zone was open, from 1 (just now) to 0 (12 hours
// ago). It falls by equal steps for each multiple of time (log scale), so
// 1 minute, 5 minutes, 1 hour and 6 hours all look different.
const RECENT_FULL_S = 60, RECENT_GONE_S = 12 * 3600;
function zoneRecency(z) {
  if (!z.seen || z.open || !z.changed) return 0;
  const s = (Date.now() - Date.parse(z.changed)) / 1000;
  if (!(s < RECENT_GONE_S)) return 0;
  const u = Math.log(Math.max(s, RECENT_FULL_S) / RECENT_FULL_S) / Math.log(RECENT_GONE_S / RECENT_FULL_S);
  return (1 - u) ** 0.85;
}
const needsAttention = (z) => z.alarm || z.tamper || z.fault || z.low_battery;

function visibleZones() {
  const zones = ui.state.zones;
  const anyNamed = zones.some((z) => z.named);
  $("show-unnamed-wrap").hidden = !anyNamed;
  let list = anyNamed && !ui.showUnnamed
    ? zones.filter((z) => z.named || z.open || needsAttention(z))
    : zones.filter((z) => z.seen || z.named);
  if (ui.zoneFilter === "open") list = list.filter((z) => z.open || z.alarm);
  if (ui.zoneFilter === "attention") list = list.filter(needsAttention);
  return { list, anyNamed };
}

function renderZones(flashNumber) {
  if (!ui.state) return;
  const { list, anyNamed } = visibleZones();
  const all = ui.state.zones.filter((z) => z.seen || z.named);
  const open = all.filter((z) => z.open).length;
  $("zone-summary").textContent = all.length ? `${open} open of ${all.length}` : "";

  const grid = $("zones");
  grid.classList.toggle("compact", list.length > 0 && list.every((z) => !z.named));
  grid.replaceChildren(...list.map((z) => {
    const icons = [];
    if (z.low_battery) icons.push(icon("battery", "battery"));
    if (z.tamper) icons.push(icon("tamper"));
    const cls = zoneClass(z);
    const recent = cls === "" ? zoneRecency(z) : 0;
    const tile = h("button", {
      class: `zone ${cls}${recent > 0 ? " z-recent" : ""}${recent > 0.45 ? " z-recent-strong" : ""}${z.named ? "" : " compact"}${z.number === flashNumber ? " flash" : ""}`, type: "button",
      "aria-pressed": String(ui.activityZone === z.number),
      title: `Zone ${z.number}: ${zoneStateText(z)}${z.low_battery ? " · battery low" : ""}. Click to filter activity.`,
      onclick: () => { ui.activityZone = ui.activityZone === z.number ? null : z.number; renderZones(); renderActivity(); },
    },
      h("span", { class: "zone-num" }, pad(z.number)),
      z.named ? h("span", { class: "zone-name" }, z.name) : null,
      h("span", { class: "zone-state" }, zoneStateText(z)),
      icons.length ? h("span", { class: "zone-icons" }, icons) : null);
    // Through the CSSOM, which the CSP allows (a style attribute it doesn't).
    if (recent > 0) tile.style.setProperty("--r", recent.toFixed(3));
    return tile;
  }));

  const empty = $("zones-empty");
  empty.hidden = list.length > 0;
  if (!list.length) {
    empty.textContent = ui.zoneFilter === "open" ? "All zones are closed."
      : ui.zoneFilter === "attention" ? "No zones need attention."
      : "No zones reported yet.";
  }
  if (!anyNamed && all.length && ui.zoneFilter === "all") {
    empty.hidden = false;
    empty.textContent = "Tip: name your zones under panel.names.zones in dscd.yaml to show only the ones in use.";
  }
}

function renderTroubles() {
  const s = ui.state, list = $("troubles");
  const items = [];
  items.push(s.link.connected
    ? h("li", { class: "t-good" }, icon("link"), "IT-100 connected", h("span", { class: "detail" }, s.link.since ? ago(s.link.since) : ""))
    : h("li", { class: "t-down" }, icon("unlink"), "IT-100 disconnected", h("span", { class: "detail" }, s.link.since ? ago(s.link.since) : "")));
  for (const t of s.troubles.active) {
    items.push(h("li", { class: "t-bad" }, icon(t.id === "ac" ? "plug" : t.id.includes("battery") ? "battery" : "alert"), t.title));
  }
  const lowZones = s.zones.filter((z) => z.low_battery);
  if (lowZones.length) items.push(h("li", { class: "t-bad" }, icon("battery"), `Low battery: ${lowZones.map((z) => z.name).join(", ")}`));
  const unexplained = unexplainedTrouble();
  if (unexplained.length) {
    items.push(h("li", { class: "t-bad", title: "The IT-100 reports the trouble light but not every kind of trouble. Press *2 on the keypad to see the panel's trouble list." },
      icon("alert"), "Trouble light on", h("span", { class: "detail" }, unexplained.map((p) => p.name).join(", ") + " · *2 for details")));
  }
  if (!s.troubles.active.length && !lowZones.length && !unexplained.length) items.push(h("li", { class: "t-good" }, icon("check"), "No troubles"));
  list.replaceChildren(...items);
}

const LEDS = [["ready", "Ready"], ["armed", "Armed"], ["memory", "Memory"], ["bypass", "Bypass"], ["trouble", "Trouble"], ["program", "Program"], ["fire", "Fire"], ["ac", "AC"]];

function renderKeypad() {
  const k = ui.state.keypad;
  const lcd = $("lcd");
  const blank = !k.lcd[0].trim() && !k.lcd[1].trim();
  lcd.classList.toggle("off", blank);
  lcd.replaceChildren(...[0, 1].map((line) => {
    const text = (k.lcd[line] || "").padEnd(16, " ");
    if (k.cursor.type === "off" || k.cursor.line !== line) return h("span", { class: "line" }, text);
    const c = Math.min(k.cursor.column, 15);
    return h("span", { class: "line" }, text.slice(0, c), h("span", { class: "cursor-" + k.cursor.type }, text[c]), text.slice(c + 1));
  }));
  if (blank) lcd.firstChild.textContent = ui.state.link.connected ? "(keypad idle)" : "(no keypad data)";
  $("leds").replaceChildren(...LEDS.map(([id, label]) => h("span", { class: "led " + (k.leds[id] || "off"), dataset: { led: id }, title: `${label}: ${k.leds[id] || "off"}` }, label)));
}

function renderThermostats() {
  const ts = ui.state.thermostats;
  $("thermostats-card").hidden = !ts.length;
  $("thermostats").replaceChildren(...ts.map((t) => h("div", { class: "thermo" },
    h("div", { class: "muted small" }, `Thermostat ${t.number}`),
    h("div", { class: "thermo-temp" }, `${t.indoor}°`),
    h("div", { class: "muted small" }, `Outside ${t.outdoor}° · heat ${t.heat_point}° · cool ${t.cool_point}°`))));
}

// Partitions whose trouble light is on with no specific trouble reported.
function unexplainedTrouble() {
  const s = ui.state;
  if (s.troubles.active.length || s.zones.some((z) => z.low_battery || z.tamper || z.fault)) return [];
  return s.partitions.filter((p) => p.trouble);
}

// Activity.

const who = (a) => (a.user_name ? ` by ${a.user_name}` : "");
function describe(a) {
  const z = a.zone_name || (a.zone ? `Zone ${a.zone}` : "");
  const p = a.partition_name || (a.partition ? `Partition ${a.partition}` : "");
  switch (a.event) {
    case "zone_open": return `${z} opened`;
    case "zone_restored": return `${z} closed`;
    case "zone_alarm": return `Alarm: ${z}${p ? " (" + p + ")" : ""}`;
    case "zone_alarm_restore": return `${z} alarm cleared`;
    case "zone_tamper": return `${z} tampered`;
    case "zone_tamper_restore": return `${z} tamper cleared`;
    case "zone_fault": return `${z} fault`;
    case "zone_fault_restore": return `${z} fault cleared`;
    case "partition_armed": {
      const m = (a.fields?.Mode || "").replace(/-/g, " ");
      return `${p} armed${m ? " " + m : ""}`;
    }
    case "partition_disarmed": return `${p} disarmed`;
    case "partition_ready": return `${p} ready`;
    case "partition_not_ready": return `${p} not ready`;
    case "partition_in_alarm": return `ALARM: ${p}`;
    case "exit_delay_in_progress": return `${p} exit delay started`;
    case "entry_delay_in_progress": return `${p} entry delay started`;
    case "user_closing": return `${p} armed${who(a)}`;
    case "user_opening": return `${p} disarmed${who(a)}`;
    case "special_closing": return `${p} armed (special)`;
    case "special_opening": return `${p} disarmed (special)`;
    case "partial_closing": return `${p} armed with zones bypassed`;
    case "invalid_access_code": return `Invalid access code${p ? " on " + p : ""}`;
    case "zone_left_open": {
      const m = Math.round((a.fields?.OpenFor || 0) / 60);
      return `${z} left open${m ? ` ${a.fields?.SinceKnown === false ? "at least " : ""}${m < 120 ? m + " min" : Math.round(m / 60) + " h"}` : ""}`;
    }
    case "link_up": return "IT-100 connected";
    case "link_down": return `IT-100 disconnected${a.fields?.Error ? " (" + a.fields.Error + ")" : ""}`;
  }
  return [a.title, z || p].filter(Boolean).join(": ");
}

function renderActivity(isNew) {
  let list = ui.activity;
  if (ui.activityFilter === "important") list = list.filter((a) => a.severity === "alarm" || a.severity === "trouble");
  if (ui.activityZone) list = list.filter((a) => a.zone === ui.activityZone);
  const chip = $("activity-zone");
  chip.hidden = !ui.activityZone;
  if (ui.activityZone && ui.state) chip.textContent = `${ui.state.zones[ui.activityZone - 1].name} ✕`;
  for (const b of document.querySelectorAll("[data-activity]")) b.setAttribute("aria-checked", String(b.dataset.activity === ui.activityFilter));

  $("activity").replaceChildren(...list.slice(0, 200).map((a, i) => h("li", { class: `sev-${a.severity}${isNew && i === 0 && a === ui.activity[0] ? " new" : ""}` },
    h("span", { class: "dot" }),
    h("span", { class: "text" }, describe(a)),
    h("time", { datetime: a.time, title: new Date(a.time).toLocaleString() }, clockTime(a.time)))));
  $("activity-empty").hidden = list.length > 0;
  $("activity-empty").textContent = ui.activityZone ? "Nothing for this zone since dscd started." : "Nothing yet.";
}

// Controls.

for (const b of document.querySelectorAll("[data-filter]")) {
  b.addEventListener("click", () => {
    ui.zoneFilter = b.dataset.filter;
    for (const o of document.querySelectorAll("[data-filter]")) o.setAttribute("aria-checked", String(o === b));
    renderZones();
  });
}
$("show-unnamed").checked = ui.showUnnamed;
$("show-unnamed").addEventListener("change", (ev) => { ui.showUnnamed = ev.target.checked; store.set("showUnnamed", ui.showUnnamed); renderZones(); });
for (const b of document.querySelectorAll("[data-activity]")) {
  b.addEventListener("click", () => { ui.activityFilter = b.dataset.activity; store.set("activityFilter", ui.activityFilter); renderActivity(); });
}
$("activity-zone").addEventListener("click", () => { ui.activityZone = null; renderZones(); renderActivity(); });

const keypadCard = $("keypad-card");
keypadCard.open = store.get("keypadOpen", true);
keypadCard.addEventListener("toggle", () => store.set("keypadOpen", keypadCard.open));

const notifyBtn = $("notify-btn");
notifyBtn.setAttribute("aria-pressed", String(ui.notify));
notifyBtn.hidden = !("Notification" in window);
notifyBtn.addEventListener("click", async () => {
  if (!ui.notify && Notification.permission !== "granted") {
    if (await Notification.requestPermission() !== "granted") { toast("Notifications are blocked for this site", "error"); return; }
  }
  ui.notify = !ui.notify;
  store.set("notify", ui.notify);
  notifyBtn.setAttribute("aria-pressed", String(ui.notify));
  toast(ui.notify ? "You'll be notified of alarms and troubles while this tab is in the background" : "Notifications off");
});

const soundBtn = $("sound-btn");
function renderSoundBtn() {
  soundBtn.setAttribute("aria-pressed", String(!ui.muted));
  soundBtn.title = ui.muted ? "Zone sounds muted (click to unmute)" : "Zone sounds on (click to mute)";
  $("sound-on").hidden = ui.muted;
  $("sound-off").hidden = !ui.muted;
}
renderSoundBtn();
soundBtn.addEventListener("click", () => {
  ui.muted = !ui.muted;
  store.set("muted", ui.muted);
  renderSoundBtn();
  if (!ui.muted) { unlockAudio(); pop(true); }
});

// Keypad: keys go out one at a time, in order. Holding a key long-presses it.

let keyQueue = Promise.resolve();
function sendKey(key, hold) {
  keyQueue = keyQueue.then(() => api("api/v1/keypad/keys", { keys: key, hold }).catch((e) => {
    if (e.status !== 401) toast(e.message, "error");
  }));
}

const HOLD_MS = 700;
for (const b of document.querySelectorAll("#keypad [data-key]")) {
  let timer = null, held = false;
  const key = b.dataset.key, alwaysHold = b.hasAttribute("data-hold");
  b.addEventListener("pointerdown", (ev) => {
    if (ev.button !== 0) return;
    held = false;
    b.classList.add("pressed");
    timer = setTimeout(() => { held = true; b.classList.add("holding"); }, HOLD_MS);
  });
  const end = (send) => {
    if (timer === null) return;
    clearTimeout(timer); timer = null;
    b.classList.remove("pressed", "holding");
    if (send) sendKey(key, held || alwaysHold);
  };
  b.addEventListener("pointerup", () => end(true));
  b.addEventListener("pointerleave", () => end(false));
  b.addEventListener("pointercancel", () => end(false));
  b.addEventListener("contextmenu", (ev) => ev.preventDefault());
  // Keyboard activation (Enter/Space on a focused key).
  b.addEventListener("click", (ev) => { if (ev.detail === 0) sendKey(key, alwaysHold); });
}

$("keypad").addEventListener("keydown", (ev) => {
  if (ev.ctrlKey || ev.metaKey || ev.altKey) return;
  const map = { ArrowLeft: "<", ArrowRight: ">" };
  const key = map[ev.key] || ev.key;
  if (/^[0-9*#<>]$/.test(key)) {
    ev.preventDefault();
    sendKey(key, false);
    const b = document.querySelector(`#keypad [data-key="${CSS.escape(key)}"]`);
    if (b) { b.classList.add("pressed"); setTimeout(() => b.classList.remove("pressed"), 120); }
  }
});

// Panic buttons fire only after being held for 3 seconds.
for (const b of document.querySelectorAll("[data-panic]")) {
  let timer = null;
  const cancel = () => { clearTimeout(timer); timer = null; b.classList.remove("holding"); };
  b.addEventListener("pointerdown", (ev) => {
    if (ev.button !== 0) return;
    b.setPointerCapture(ev.pointerId);
    b.classList.add("holding");
    timer = setTimeout(async () => {
      cancel();
      const type = b.dataset.panic;
      await command(null, "api/v1/panic", { type }, `${b.textContent.trim()} panic alarm sent`);
    }, 3000);
  });
  for (const e of ["pointerup", "pointercancel", "lostpointercapture"]) b.addEventListener(e, cancel);
  b.addEventListener("contextmenu", (ev) => ev.preventDefault());
}

// Code entry for disarming.

const codeDialog = $("code-dialog"), codeInput = $("code-input");
let codePartition = null;

function askCode(p) {
  codePartition = p;
  codeInput.value = "";
  $("code-title").textContent = `Disarm ${p.name}`;
  renderCode();
  codeDialog.showModal();
  codeInput.focus();
}
function renderCode() {
  const n = codeInput.value.length;
  const slots = Math.max(4, n > 4 ? 6 : 4);
  $("code-dots").replaceChildren(...Array.from({ length: slots }, (_, i) => h("span", { class: i < n ? "filled" : "" })));
  $("code-submit").disabled = !(n === 4 || n === 6);
}
codeInput.addEventListener("input", () => { codeInput.value = codeInput.value.replace(/\D/g, "").slice(0, 6); renderCode(); });
for (const b of codeDialog.querySelectorAll("[data-digit]")) {
  b.addEventListener("click", () => {
    const d = b.dataset.digit;
    if (d === "clear") codeInput.value = "";
    else if (d === "back") codeInput.value = codeInput.value.slice(0, -1);
    else if (codeInput.value.length < 6) codeInput.value += d;
    renderCode();
    codeInput.focus();
  });
}
// Keep typing going to the hidden input wherever focus is in the dialog.
codeDialog.addEventListener("keydown", (ev) => {
  if (ev.target === codeInput) return;
  if (/^[0-9]$/.test(ev.key) && codeInput.value.length < 6) { codeInput.value += ev.key; renderCode(); ev.preventDefault(); }
  else if (ev.key === "Backspace") { codeInput.value = codeInput.value.slice(0, -1); renderCode(); ev.preventDefault(); }
});
$("code-cancel").addEventListener("click", () => codeDialog.close());
codeDialog.addEventListener("close", () => { codeInput.value = ""; });
$("code-form").addEventListener("submit", async (ev) => {
  ev.preventDefault();
  const code = codeInput.value;
  if (!(code.length === 4 || code.length === 6)) return;
  const p = codePartition;
  const ok = await command($("code-submit"), `api/v1/partitions/${p.number}/disarm`, { code });
  if (ok) { codeDialog.close(); toast(`Disarming ${p.name}…`); }
  else { $("code-dots").classList.add("shake"); setTimeout(() => $("code-dots").classList.remove("shake"), 400); codeInput.value = ""; renderCode(); }
});

// Clock and relative times.

function tick() {
  const now = new Date();
  $("clock").textContent = now.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  $("clock").dateTime = now.toISOString();
}
tick();
setInterval(tick, 10000);
setInterval(() => { if (ui.state) { renderPartitions(); renderZones(); renderTroubles(); renderStatus(); } }, 30000);

start();

// Installable as an app. Needs a secure context (HTTPS or localhost).
if ("serviceWorker" in navigator) navigator.serviceWorker.register("sw.js").catch(() => {});

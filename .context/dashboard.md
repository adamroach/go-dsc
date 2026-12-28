# Dashboard (`internal/httpapi/web/`)

- Vanilla HTML/CSS/JS, embedded, no build step. The CSP forbids inline script and style.
- Every URL is relative (`api/v1/...`), so it works behind a proxy prefix such as `/dsc/`.
- Partition cards with Stay/Away/Night and a Disarm pinpad. On phones, cards are reordered by urgency.
- Zone grid with All/Open/Attention filters. Unnamed zones get compact tiles; once any zone is named, the rest hide behind a
  toggle. Clicking a zone filters the activity feed.
- Orange means open. A closed zone that was open recently gets a cyan tint that fades on a log-time scale, full until 1m and
  gone at 12h (`zoneRecency`). It uses `changed`, which survives restarts only with `panel.state_file`.
- System card: when the trouble LED is on but no trouble was reported, it says so and points to `*2`.
- Keypad with LCD, LEDs, long-press, and function keys (always held). Panic buttons fire only after a 3s hold.
- `connect` opens a new EventSource when one is closed: it retries lost connections, but gives up on an HTTP error such as a
  proxy's 502.
- Optional browser notifications.
- A quiet pop on zone open (higher) and close (lower), synthesized with Web Audio (`pop`). The speaker button mutes it
  (`localStorage`, `dscd.muted`). Browsers allow audio only after a click or key press, so the `AudioContext` is created then.

PWA:
- `manifest.webmanifest` is loaded with `crossorigin="use-credentials"`, so proxy HTTP auth works. Browsers fetch icons and the
  manifest without the login when installing, so a proxy must leave them public
  or the app gets a generic letter icon.
- `sw.js` fetches the app shell network-first and falls back to its cache offline. It never touches `api/`, so panel state is
  never stale.
- PNG icons come from `icon.svg`: `convert -background none -density 768 icon.svg -resize 512x512`. The maskable and apple icons
  use the same art without the rounded corners.

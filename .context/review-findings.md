# Review findings not fixed yet

From two reviews on 2026-12-27. The serious ones are fixed; delete entries here as they are done. "Tested" means a reviewer
reproduced it; the rest are from reading.

Correctness:
- `Armed`, `Alarm` and the delays can be stale after a reconnect: needs the test in status.md. Zone `Alarm` can be too.
- gRPC fails when the LCD or a label holds a byte that isn't UTF-8 (tested with 0xDF). Unknown whether our panel sends any.
- Home Assistant can't arm away without a code: the template probably sends the text `None`.
- A reload while the link is down, or in the 30s after, can fire a passed `zone_left_open` (tested).
- Restored history can give a wrong `Changed`, and a first report of "armed" sets `Changed` to now (tested).
- Open SSE and gRPC streams outlive a token change (SSE tested).
- Webhook `retries: 0` means 3 (tested). A webhook answered with a 301/302 counts as delivered.
- `dsc arm` exits 0 when the panel doesn't confirm. `dsc` commands other than reads ignore `--json`, though the README says all
  take it.
- Dashboard: `new Notification` doesn't work in Chrome on Android; a second alarm silently replaces the first; the activity feed
  isn't refetched after an automatic reconnect; "Command outputs" closes by itself.
- `sw.js` returns a proxy's 502/503 instead of the cached page.
- `it100sim --label` help calls 120-151 users; they are command outputs.

Go idioms:
- `Load` without a path can read the `dscd` binary as its config when run from `bin/` (tested). Use `File` for the one search.
- The log key `msg` collides with the logger's message key, so JSON lines have it twice (tested).
- `OnMessage` handlers run in random order (tested). Use a slice.
- The Code Required goroutine outlives `Client.Run` (tested).
- `it100sim` doesn't build for Windows, because `quit` uses `syscall.Kill` (tested).
- Before a v1 tag: `panel.Option` should take a private struct, like `it100.Option`; `PanelTime.Month` should be `time.Month`; add
  a sentinel for argument errors in `it100`.
- Smaller: `view.Update.Value` is `any` rather than a sealed interface; refusal logic is duplicated in `cmd/dsc`; `waitFor` is
  copied into six test packages; `mqttbridge.StaleDelay` is a mutable global.

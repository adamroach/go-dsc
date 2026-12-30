# Goals and decisions

- Provide **reusable components** that other projects can import, not only a daemon. Keep exported surfaces small, documented,
  and free of application-specific assumptions (config files, logging setup, process management).
- The legacy implementation is a reference, not something to port line by line (legacy.md).
- `protocol`, `it100` and `panel` use the standard library only.
- zap in `cmd/` and `internal/`, slog in public libraries. Viper only in `internal/config`.
- Safe defaults: listeners are on loopback, a non-loopback or Tailscale listener needs a token, Tailscale is off, and commands over MQTT and MCP are off.
- Access codes, tokens and passwords are secrets: never logged, never on argv, and readable from a file or the environment.
- Disarming always needs a code from the user. Configured access codes only answer the panel's Code Required.
- MCP never exposes panic alarms or keypad keys (keys reach installer programming).
- Hooks run programs directly, never through a shell.
- The dashboard is vanilla HTML/CSS/JS with no build step, and needs no internet access.
- License: BSD 2-Clause, like the legacy implementation.

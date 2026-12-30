// Package config loads dscd's configuration with Viper: a YAML file,
// overridden by DSC_* environment variables, overridden by command-line
// flags. It is the only package that touches Viper; everything else gets a
// typed Config.
package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/protocol"
	"github.com/go-viper/mapstructure/v2"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// EnvPrefix prefixes environment variables: serial.device is read from
// DSC_SERIAL_DEVICE.
const EnvPrefix = "DSC"

// Config is dscd's configuration.
type Config struct {
	Serial Serial `mapstructure:"serial"`
	TCP    TCP    `mapstructure:"tcp"`
	Panel  Panel  `mapstructure:"panel"`
	Log    Log    `mapstructure:"log"`
	Hooks  Hooks  `mapstructure:"hooks"`
	// HTTP serves the REST API, event stream and web dashboard.
	HTTP Listener `mapstructure:"http"`
	// GRPC serves the gRPC API that the dsc command uses.
	GRPC Listener `mapstructure:"grpc"`
	// MQTT publishes state to an MQTT broker, optionally with Home
	// Assistant discovery.
	MQTT MQTT `mapstructure:"mqtt"`
	// MCP serves the Model Context Protocol at /mcp on the HTTP listener,
	// for AI assistants.
	MCP MCP `mapstructure:"mcp"`
	// Tailscale also serves the HTTP API on a Tailscale network, or on the
	// internet through Tailscale Funnel.
	Tailscale Tailscale `mapstructure:"tailscale"`
}

// Tailscale makes dscd a device of its own in a tailnet, without separate
// Tailscale software on this computer.
type Tailscale struct {
	Enabled bool `mapstructure:"enabled"`
	// Funnel publishes /api/v1 to the internet. Devices in the tailnet can
	// reach everything on the HTTP API either way.
	Funnel bool `mapstructure:"funnel"`
	// Hostname is the device's name in the tailnet, the first part of its
	// address.
	Hostname string `mapstructure:"hostname"`
	// Port is the HTTPS port; Funnel only allows 443, 8443 and 10000.
	Port int `mapstructure:"port"`
	// StateDir keeps the device's identity, including its private key.
	StateDir string `mapstructure:"state_dir"`
	// AuthKeyFile holds a Tailscale auth key, to join without opening a
	// sign-in link. It is only needed until the device has joined. OAuth
	// client secrets don't work: they need tags, which dscd doesn't set.
	AuthKeyFile string `mapstructure:"auth_key_file"`
	// LogUpload lets the Tailscale library send its diagnostic logs to
	// Tailscale, as it does by default elsewhere.
	LogUpload bool `mapstructure:"log_upload"`
}

// funnelPorts are the ports Tailscale Funnel can publish.
var funnelPorts = []int{443, 8443, 10000}

// MCP configures the Model Context Protocol endpoint.
type MCP struct {
	// Enabled serves /mcp on the HTTP listener, with http.token's
	// authentication. Assistants can then read the panel's state.
	Enabled bool `mapstructure:"enabled"`
	// Commands also lets assistants arm, disarm and trigger command
	// outputs. Panic alarms and keypad keys are never available over MCP.
	Commands bool `mapstructure:"commands"`
}

// MQTT configures the MQTT bridge.
type MQTT struct {
	// Broker is the broker's URL: mqtt://host:1883, mqtts://host:8883 (TLS),
	// ws:// or wss://. Empty turns the bridge off.
	Broker   string `mapstructure:"broker"`
	ClientID string `mapstructure:"client_id"`
	Username string `mapstructure:"username"`
	// Password is a secret: prefer PasswordFile or DSC_MQTT_PASSWORD.
	Password     string `mapstructure:"password"`
	PasswordFile string `mapstructure:"password_file"`
	// CAFile is a CA certificate to trust for TLS, instead of the system's.
	CAFile string `mapstructure:"ca_file"`
	// TopicPrefix starts every topic, e.g. dsc/zone/3.
	TopicPrefix string `mapstructure:"topic_prefix"`
	// Commands accepts arm, disarm and keypad commands over MQTT. Anyone
	// who can publish to <prefix>/.../set can then control the panel, so
	// turn it on only with broker authentication and ACLs.
	Commands      bool          `mapstructure:"commands"`
	HomeAssistant HomeAssistant `mapstructure:"homeassistant"`
}

// HomeAssistant configures Home Assistant MQTT discovery.
type HomeAssistant struct {
	Discovery bool `mapstructure:"discovery"`
	// Prefix is Home Assistant's discovery prefix.
	Prefix string `mapstructure:"prefix"`
	// NodeID identifies this panel in discovery topics and entity IDs.
	NodeID     string `mapstructure:"node_id"`
	DeviceName string `mapstructure:"device_name"`
	// Zones is "named" (zones with a configured name or non-default
	// label) or "all" (every zone the panel reports).
	Zones string `mapstructure:"zones"`
	// ZoneClasses sets zones' Home Assistant device classes (door, window,
	// motion, smoke, ...). Unset zones are guessed from their names.
	ZoneClasses map[int]string `mapstructure:"zone_classes"`
}

// HABinarySensorClasses are the device classes Home Assistant accepts for
// binary sensors.
var HABinarySensorClasses = []string{
	"battery", "battery_charging", "carbon_monoxide", "cold", "connectivity", "door",
	"garage_door", "gas", "heat", "light", "lock", "moisture", "motion", "moving",
	"occupancy", "opening", "plug", "power", "presence", "problem", "running", "safety",
	"smoke", "sound", "tamper", "update", "vibration", "window",
}

// Serial configures a directly attached IT-100.
type Serial struct {
	// Device is the serial port, e.g. /dev/serial/by-id/usb-Prolific_...
	Device string `mapstructure:"device"`
	// Baud is the speed to keep the IT-100 at.
	Baud int `mapstructure:"baud"`
}

// TCP configures an IT-100 behind a serial-to-network bridge.
type TCP struct {
	// Address is host:port. Set it instead of serial.device.
	Address string `mapstructure:"address"`
}

// Panel configures how dscd talks to the panel.
type Panel struct {
	// TimeSync is how often to set the panel clock; 0 turns it off.
	TimeSync time.Duration `mapstructure:"time_sync"`
	// VirtualKeypad turns on keypad output (LCD, LEDs) for the web keypad.
	VirtualKeypad bool `mapstructure:"virtual_keypad"`
	// StateFile keeps what the panel can't report again after a restart:
	// when zones and partitions last changed, and who last armed or
	// disarmed. Empty keeps it in memory only.
	StateFile   string      `mapstructure:"state_file"`
	AccessCodes AccessCodes `mapstructure:"access_codes"`
	Names       Names       `mapstructure:"names"`
}

// AccessCodes holds the codes dscd answers Code Required with. They are
// secrets: prefer DefaultFile or the DSC_PANEL_ACCESS_CODES_DEFAULT
// environment variable to writing them in the config file.
type AccessCodes struct {
	Default     protocol.AccessCode `mapstructure:"default"`
	DefaultFile string              `mapstructure:"default_file"`
	// Partitions overrides Default for individual partitions.
	Partitions map[int]protocol.AccessCode `mapstructure:"partitions"`
}

// For returns the access code for partition p, or "" if there is none.
func (a AccessCodes) For(p int) protocol.AccessCode {
	if c := a.Partitions[p]; c != "" {
		return c
	}
	return a.Default
}

// Names overrides the panel's labels.
type Names struct {
	Zones      map[int]string `mapstructure:"zones"`
	Partitions map[int]string `mapstructure:"partitions"`
	Users      map[int]string `mapstructure:"users"`
}

// Listener configures an API server.
type Listener struct {
	// Listen is host:port; empty turns the server off. Listening beyond
	// loopback needs a Token.
	Listen string `mapstructure:"listen"`
	// Token is the bearer token clients must present (for HTTP, also the
	// dashboard's password). It is a secret: prefer TokenFile or the
	// DSC_HTTP_TOKEN / DSC_GRPC_TOKEN variables. Empty means no
	// authentication.
	Token     string `mapstructure:"token"`
	TokenFile string `mapstructure:"token_file"`
	// CertFile and KeyFile turn on HTTPS.
	CertFile string `mapstructure:"cert_file"`
	KeyFile  string `mapstructure:"key_file"`
}

// MinTokenLength is the shortest API token Validate accepts.
const MinTokenLength = 16

// MinFunnelTokenLength is the shortest http.token accepted with
// tailscale.funnel, where the token is all that protects the panel from the
// internet.
const MinFunnelTokenLength = 24

// Log configures logging.
type Log struct {
	// Level is debug, info, warn or error.
	Level string `mapstructure:"level"`
	// Format is json or console.
	Format string `mapstructure:"format"`
}

// Hooks configures actions run on panel events.
type Hooks struct {
	Exec     []ExecHook `mapstructure:"exec"`
	Webhooks []Webhook  `mapstructure:"webhooks"`
	// MaxConcurrent limits how many hooks run at once.
	MaxConcurrent int `mapstructure:"max_concurrent"`
}

// Filter selects events. An empty field matches everything.
type Filter struct {
	// Events lists IT-100 messages by name ("zone_open", "ZoneOpen") or
	// code ("609").
	Events []string `mapstructure:"events"`
	// Zones and Partitions restrict events that carry a zone or partition.
	// Events without one pass if Events names them or they are alarms:
	// duress and panic alarms, for example, have neither.
	// ExcludeZones drops events for those zones.
	Zones        []int `mapstructure:"zones"`
	ExcludeZones []int `mapstructure:"exclude_zones"`
	Partitions   []int `mapstructure:"partitions"`
	// After and Repeat go with the event zone_left_open, which dscd raises
	// when a zone has stayed open for After, then every Repeat (if set)
	// while it stays open. zone_left_open can't be combined with other
	// events in one hook.
	After  time.Duration `mapstructure:"after"`
	Repeat time.Duration `mapstructure:"repeat"`
	// StatusReports includes messages that only restate state, as every
	// status report does after (re)connecting. Off by default, so a
	// reconnect doesn't run "zone restored" hooks for every zone.
	StatusReports bool `mapstructure:"status_reports"`
}

// ExecHook runs a program for matching events. The program gets the event
// as JSON on stdin and as DSC_* environment variables. It is run directly,
// not through a shell.
type ExecHook struct {
	Filter  `mapstructure:",squash"`
	Command []string      `mapstructure:"command"`
	Timeout time.Duration `mapstructure:"timeout"`
}

// Webhook POSTs matching events as JSON to a URL.
type Webhook struct {
	Filter  `mapstructure:",squash"`
	URL     string            `mapstructure:"url"`
	Headers map[string]string `mapstructure:"headers"`
	Timeout time.Duration     `mapstructure:"timeout"`
	// Retries is how many times to retry a failed delivery.
	Retries int `mapstructure:"retries"`
}

// defaults lists every scalar key with its default. Listing every key also
// makes Viper read it from the environment.
var defaults = map[string]any{
	"serial.device":                   "",
	"serial.baud":                     115200,
	"tcp.address":                     "",
	"panel.time_sync":                 time.Hour,
	"panel.state_file":                "",
	"panel.virtual_keypad":            true,
	"panel.access_codes.default":      "",
	"panel.access_codes.default_file": "",
	"log.level":                       "info",
	"log.format":                      "json",
	"hooks.max_concurrent":            4,
	"http.listen":                     "127.0.0.1:8080",
	"http.token":                      "",
	"http.token_file":                 "",
	"http.cert_file":                  "",
	"http.key_file":                   "",
	"grpc.listen":                     "127.0.0.1:53281",
	"grpc.token":                      "",
	"grpc.token_file":                 "",
	"grpc.cert_file":                  "",
	"grpc.key_file":                   "",
	"mqtt.broker":                     "",
	"mqtt.client_id":                  "dscd",
	"mqtt.username":                   "",
	"mqtt.password":                   "",
	"mqtt.password_file":              "",
	"mqtt.ca_file":                    "",
	"mqtt.topic_prefix":               "dsc",
	"mqtt.commands":                   false,
	"mqtt.homeassistant.discovery":    true,
	"mqtt.homeassistant.prefix":       "homeassistant",
	"mqtt.homeassistant.node_id":      "dscd",
	"mqtt.homeassistant.device_name":  "Alarm panel",
	"mqtt.homeassistant.zones":        "named",
	"mcp.enabled":                     false,
	"mcp.commands":                    false,
	"tailscale.enabled":               false,
	"tailscale.funnel":                false,
	"tailscale.hostname":              "dscd",
	"tailscale.port":                  443,
	"tailscale.state_dir":             "/var/lib/dscd/tailscale",
	"tailscale.auth_key_file":         "",
	"tailscale.log_upload":            false,
}

// Hook defaults, applied per hook.
const (
	DefaultHookTimeout    = 30 * time.Second
	DefaultWebhookTimeout = 10 * time.Second
	DefaultWebhookRetries = 3
)

// FlagKeys maps command-line flag names to config keys.
var FlagKeys = map[string]string{
	"device":      "serial.device",
	"baud":        "serial.baud",
	"address":     "tcp.address",
	"log-level":   "log.level",
	"log-format":  "log.format",
	"listen":      "http.listen",
	"grpc-listen": "grpc.listen",
}

// Load reads the configuration. If path is empty, it looks for dscd.yaml in
// the working directory, $XDG_CONFIG_HOME/dscd and /etc/dscd, and runs on
// defaults if there is none. flags may be nil; flags named in FlagKeys
// override the file when they are set.
func Load(path string, flags *pflag.FlagSet) (*Config, error) {
	v := viper.New()
	for k, d := range defaults {
		v.SetDefault(k, d)
	}
	v.SetEnvPrefix(EnvPrefix)
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	v.AutomaticEnv()

	if path != "" {
		v.SetConfigFile(path)
	} else {
		v.SetConfigName("dscd")
		v.SetConfigType("yaml")
		v.AddConfigPath(".")
		if dir, err := os.UserConfigDir(); err == nil {
			v.AddConfigPath(filepath.Join(dir, "dscd"))
		}
		v.AddConfigPath("/etc/dscd")
	}
	if err := v.ReadInConfig(); err != nil {
		if _, notFound := errors.AsType[viper.ConfigFileNotFoundError](err); !notFound || path != "" {
			return nil, fmt.Errorf("reading config: %w", err)
		}
	}

	if flags != nil {
		for name, key := range FlagKeys {
			if f := flags.Lookup(name); f != nil {
				if err := v.BindPFlag(key, f); err != nil {
					return nil, err
				}
			}
		}
	}

	var c Config
	if err := checkCodesQuoted(v); err != nil {
		return nil, err
	}
	// Exact: a mistyped key, such as hoks, must not silently do nothing.
	if err := v.UnmarshalExact(&c, viper.DecodeHook(mapstructure.ComposeDecodeHookFunc(
		mapstructure.StringToTimeDurationHookFunc(),
		mapstructure.StringToSliceHookFunc(","),
	))); err != nil {
		return nil, fmt.Errorf("parsing config: %w", err)
	}
	if err := c.finish(); err != nil {
		return nil, err
	}
	return &c, nil
}

// checkCodesQuoted refuses access codes that YAML read as numbers: an
// unquoted 012345 is octal, and would become the code 5349.
func checkCodesQuoted(v *viper.Viper) error {
	var errs []error
	check := func(key string, val any) {
		if _, ok := val.(string); !ok && val != nil {
			errs = append(errs, fmt.Errorf(`%s: put the code in quotes, or YAML may change it (e.g. "012345")`, key))
		}
	}
	const key = "panel.access_codes"
	check(key+".default", v.Get(key+".default"))
	for p, code := range v.GetStringMap(key + ".partitions") {
		check(key+".partitions."+p, code)
	}
	return errors.Join(errs...)
}

// File returns the config file Load would read, or "" if there is none.
func File(path string) string {
	if path != "" {
		return path
	}
	dirs := []string{"."}
	if dir, err := os.UserConfigDir(); err == nil {
		dirs = append(dirs, filepath.Join(dir, "dscd"))
	}
	dirs = append(dirs, "/etc/dscd")
	for _, d := range dirs {
		for _, ext := range []string{".yaml", ".yml"} {
			f := filepath.Join(d, "dscd"+ext)
			if _, err := os.Stat(f); err == nil {
				return f
			}
		}
	}
	return ""
}

// finish reads secret files, fills per-hook defaults and validates.
func (c *Config) finish() error {
	if f := c.Panel.AccessCodes.DefaultFile; f != "" && c.Panel.AccessCodes.Default == "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("reading panel.access_codes.default_file: %w", err)
		}
		c.Panel.AccessCodes.Default = protocol.AccessCode(strings.TrimSpace(string(b)))
	}
	for _, l := range []struct {
		key string
		l   *Listener
	}{{"http", &c.HTTP}, {"grpc", &c.GRPC}} {
		if f := l.l.TokenFile; f != "" && l.l.Token == "" {
			b, err := os.ReadFile(f)
			if err != nil {
				return fmt.Errorf("reading %s.token_file: %w", l.key, err)
			}
			l.l.Token = strings.TrimSpace(string(b))
		}
	}
	if f := c.MQTT.PasswordFile; f != "" && c.MQTT.Password == "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return fmt.Errorf("reading mqtt.password_file: %w", err)
		}
		c.MQTT.Password = strings.TrimSpace(string(b))
	}
	for i := range c.Hooks.Exec {
		if c.Hooks.Exec[i].Timeout == 0 {
			c.Hooks.Exec[i].Timeout = DefaultHookTimeout
		}
	}
	for i := range c.Hooks.Webhooks {
		w := &c.Hooks.Webhooks[i]
		if w.Timeout == 0 {
			w.Timeout = DefaultWebhookTimeout
		}
		if w.Retries == 0 {
			w.Retries = DefaultWebhookRetries
		}
	}
	return c.Validate()
}

// Validate checks the configuration and reports every problem it finds.
func (c *Config) Validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	switch {
	case c.Serial.Device == "" && c.TCP.Address == "":
		bad("set serial.device or tcp.address")
	case c.Serial.Device != "" && c.TCP.Address != "":
		bad("set only one of serial.device and tcp.address")
	}
	if _, err := protocol.BaudRateOf(c.Serial.Baud); err != nil {
		bad("serial.baud: %d is not one of 9600, 19200, 38400, 57600, 115200", c.Serial.Baud)
	}
	if c.Panel.TimeSync < 0 {
		bad("panel.time_sync must not be negative")
	}
	if c.MCP.Enabled && c.HTTP.Listen == "" && !c.Tailscale.Enabled {
		bad("mcp.enabled needs http.listen or tailscale.enabled: MCP is served at /mcp on the HTTP listener")
	}
	checkCode := func(key string, code protocol.AccessCode) {
		if code == "" {
			return
		}
		if len(code) != 4 && len(code) != 6 || strings.Trim(string(code), "0123456789") != "" {
			bad("%s must be 4 or 6 digits", key)
		}
	}
	checkCode("panel.access_codes.default", c.Panel.AccessCodes.Default)
	for p, code := range c.Panel.AccessCodes.Partitions {
		checkRange(&errs, "panel.access_codes.partitions", p, 8)
		checkCode(fmt.Sprintf("panel.access_codes.partitions.%d", p), code)
	}
	for z := range c.Panel.Names.Zones {
		checkRange(&errs, "panel.names.zones", z, 64)
	}
	for p := range c.Panel.Names.Partitions {
		checkRange(&errs, "panel.names.partitions", p, 8)
	}
	for u := range c.Panel.Names.Users {
		checkRange(&errs, "panel.names.users", u, 42)
	}
	switch c.Log.Level {
	case "debug", "info", "warn", "error":
	default:
		bad("log.level: %q is not debug, info, warn or error", c.Log.Level)
	}
	switch c.Log.Format {
	case "json", "console":
	default:
		bad("log.format: %q is not json or console", c.Log.Format)
	}
	if c.Hooks.MaxConcurrent < 1 {
		bad("hooks.max_concurrent must be at least 1")
	}
	for i, h := range c.Hooks.Exec {
		key := fmt.Sprintf("hooks.exec[%d]", i)
		if len(h.Command) == 0 {
			bad("%s.command is empty", key)
		}
		h.Filter.validate(&errs, key)
	}
	for i, w := range c.Hooks.Webhooks {
		key := fmt.Sprintf("hooks.webhooks[%d]", i)
		if !strings.HasPrefix(w.URL, "http://") && !strings.HasPrefix(w.URL, "https://") {
			bad("%s.url must be an http or https URL", key)
		}
		w.Filter.validate(&errs, key)
	}
	c.HTTP.validate(&errs, "http")
	c.GRPC.validate(&errs, "grpc")
	c.MQTT.validate(&errs)
	c.Tailscale.validate(&errs, c.HTTP.Token)
	return errors.Join(errs...)
}

// Public reports whether l listens beyond loopback, which needs a token.
func (l Listener) Public() bool {
	host, _, err := net.SplitHostPort(l.Listen)
	return err == nil && !IsLoopback(host)
}

func (l Listener) validate(errs *[]error, key string) {
	bad := func(format string, args ...any) { *errs = append(*errs, fmt.Errorf(key+"."+format, args...)) }
	if l.Token != "" && len(l.Token) < MinTokenLength {
		bad("token must be at least %d characters", MinTokenLength)
	}
	if (l.CertFile == "") != (l.KeyFile == "") {
		bad("cert_file and key_file: set both or neither")
	}
	if l.Listen == "" {
		return
	}
	host, _, err := net.SplitHostPort(l.Listen)
	if err != nil {
		bad("listen: %v", err)
		return
	}
	if l.Token == "" && !IsLoopback(host) {
		bad("listen: %s is reachable from the network, so %s.token is required", l.Listen, key)
	}
}

func (t Tailscale) validate(errs *[]error, token string) {
	bad := func(format string, args ...any) { *errs = append(*errs, fmt.Errorf("tailscale."+format, args...)) }
	if !t.Enabled {
		if t.Funnel {
			bad("funnel needs tailscale.enabled")
		}
		return
	}
	switch {
	case token == "":
		bad("enabled: other devices can then reach dscd, so http.token is required")
	case t.Funnel && len(token) < MinFunnelTokenLength:
		bad("funnel: http.token must be at least %d characters, as it is all that protects the panel from the internet",
			MinFunnelTokenLength)
	}
	switch {
	case t.Funnel && !slices.Contains(funnelPorts, t.Port):
		bad("port: Funnel only allows %v, not %d", funnelPorts, t.Port)
	case t.Port < 1 || t.Port > 65535:
		bad("port: %d is outside 1-65535", t.Port)
	}
	if t.Hostname == "" || len(t.Hostname) > 63 || strings.HasPrefix(t.Hostname, "-") || strings.HasSuffix(t.Hostname, "-") ||
		strings.Trim(t.Hostname, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		bad("hostname: %q may only contain lowercase letters, digits and inner hyphens", t.Hostname)
	}
	if t.StateDir == "" {
		bad("state_dir is empty")
	}
}

func (m MQTT) validate(errs *[]error) {
	bad := func(format string, args ...any) { *errs = append(*errs, fmt.Errorf("mqtt."+format, args...)) }
	if m.Broker == "" {
		return
	}
	u, err := url.Parse(m.Broker)
	switch {
	case err != nil:
		bad("broker: %v", err)
	case !slices.Contains([]string{"mqtt", "tcp", "mqtts", "ssl", "tls", "ws", "wss"}, u.Scheme):
		bad("broker: scheme %q is not mqtt, mqtts, ws or wss", u.Scheme)
	case u.Host == "":
		bad("broker: no host in %q", m.Broker)
	}
	if m.ClientID == "" {
		bad("client_id is empty")
	}
	if m.TopicPrefix == "" || strings.ContainsAny(m.TopicPrefix, "+#") ||
		strings.HasPrefix(m.TopicPrefix, "/") || strings.HasSuffix(m.TopicPrefix, "/") {
		bad("topic_prefix %q must be non-empty, without +, # or a leading or trailing /", m.TopicPrefix)
	}
	ha := m.HomeAssistant
	if ha.Discovery {
		if ha.Prefix == "" || strings.ContainsAny(ha.Prefix, "+#") {
			bad("homeassistant.prefix %q is not a valid topic prefix", ha.Prefix)
		}
		if ha.NodeID == "" || strings.Trim(ha.NodeID, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-") != "" {
			bad("homeassistant.node_id %q may only contain letters, digits, _ and -", ha.NodeID)
		}
	}
	if ha.Zones != "named" && ha.Zones != "all" {
		bad("homeassistant.zones: %q is not named or all", ha.Zones)
	}
	for z, class := range ha.ZoneClasses {
		checkRange(errs, "mqtt.homeassistant.zone_classes", z, 64)
		if !slices.Contains(HABinarySensorClasses, class) {
			bad("homeassistant.zone_classes.%d: %q is not a Home Assistant binary sensor class", z, class)
		}
	}
}

// IsLoopback reports whether host is localhost or a loopback address.
func IsLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func checkRange(errs *[]error, key string, n, max int) {
	if n < 1 || n > max {
		*errs = append(*errs, fmt.Errorf("%s: %d is outside 1-%d", key, n, max))
	}
}

func (f Filter) validate(errs *[]error, key string) {
	bad := func(format string, args ...any) {
		*errs = append(*errs, fmt.Errorf(key+"."+format, args...))
	}
	for _, e := range f.Events {
		if e == eventbus.EventZoneLeftOpen {
			continue
		}
		if _, err := protocol.ParseCode(e); err != nil {
			bad("events: %w", err)
		}
	}
	switch {
	case f.LeftOpen():
		if len(f.Events) > 1 {
			bad("events: %s can't be combined with other events", eventbus.EventZoneLeftOpen)
		}
		if f.After <= 0 {
			bad("after: %s needs a duration, e.g. 5m", eventbus.EventZoneLeftOpen)
		}
		if f.Repeat < 0 {
			bad("repeat: must not be negative")
		}
		if len(f.Partitions) > 0 {
			bad("partitions: can't be used with %s (dscd doesn't know which partition a zone is in)", eventbus.EventZoneLeftOpen)
		}
	case f.After != 0 || f.Repeat != 0:
		bad("after: only for events: [%s]", eventbus.EventZoneLeftOpen)
	}
	for _, z := range f.Zones {
		checkRange(errs, key+".zones", z, 64)
	}
	for _, z := range f.ExcludeZones {
		checkRange(errs, key+".exclude_zones", z, 64)
	}
	for _, p := range f.Partitions {
		checkRange(errs, key+".partitions", p, 8)
	}
}

// LeftOpen reports whether the filter is for zone_left_open events.
func (f Filter) LeftOpen() bool { return slices.Contains(f.Events, eventbus.EventZoneLeftOpen) }

// ZoneOK reports whether the filter's zone lists allow zone n (0 for an
// event without a zone).
func (f Filter) ZoneOK(n int) bool {
	if len(f.Zones) > 0 && !slices.Contains(f.Zones, n) {
		return false
	}
	return !slices.Contains(f.ExcludeZones, n)
}

// Codes returns the filter's events as codes, without zone_left_open.
// Validate has checked them.
func (f Filter) Codes() []protocol.Code {
	var out []protocol.Code
	for _, e := range f.Events {
		if c, err := protocol.ParseCode(e); err == nil {
			out = append(out, c)
		}
	}
	return out
}

const redacted = "<redacted>"

// SecretEnv lists the environment variables that may hold secrets. Hooks
// don't inherit them.
var SecretEnv = []string{
	"DSC_PANEL_ACCESS_CODES_DEFAULT", "DSC_HTTP_TOKEN", "DSC_GRPC_TOKEN", "DSC_MQTT_PASSWORD", "DSC_MQTT_BROKER",
	// The Tailscale library reads these itself.
	"TS_AUTHKEY", "TS_AUTH_KEY", "TS_CLIENT_SECRET", "TS_ID_TOKEN",
}

// RedactURL returns the scheme and host of a URL, for logs. The rest often
// holds a key (IFTTT and Slack webhooks) or a password.
func RedactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return redacted
	}
	out := u.Scheme + "://" + u.Host
	if u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
		out += "/" + redacted
	}
	return out
}

// Redacted returns a copy with access codes, tokens, passwords, webhook
// headers and the private parts of URLs replaced,
// safe to print or log.
func (c Config) Redacted() Config {
	r := c
	if r.Panel.AccessCodes.Default != "" {
		r.Panel.AccessCodes.Default = redacted
	}
	if len(c.Panel.AccessCodes.Partitions) > 0 {
		r.Panel.AccessCodes.Partitions = map[int]protocol.AccessCode{}
		for p := range c.Panel.AccessCodes.Partitions {
			r.Panel.AccessCodes.Partitions[p] = redacted
		}
	}
	if r.HTTP.Token != "" {
		r.HTTP.Token = redacted
	}
	if r.GRPC.Token != "" {
		r.GRPC.Token = redacted
	}
	if r.MQTT.Password != "" {
		r.MQTT.Password = redacted
	}
	if r.MQTT.Broker != "" {
		r.MQTT.Broker = RedactURL(r.MQTT.Broker)
	}
	r.Hooks.Webhooks = make([]Webhook, len(c.Hooks.Webhooks))
	for i, w := range c.Hooks.Webhooks {
		if len(w.Headers) > 0 {
			h := map[string]string{}
			for k := range w.Headers {
				h[k] = redacted
			}
			w.Headers = h
		}
		w.URL = RedactURL(w.URL)
		r.Hooks.Webhooks[i] = w
	}
	return r
}

// RestartNeeded reports which settings differ between c and next in ways
// that a reload can't apply.
func (c *Config) RestartNeeded(next *Config) []string {
	var out []string
	if c.Serial != next.Serial || c.TCP != next.TCP {
		out = append(out, "serial/tcp")
	}
	if c.Panel.TimeSync != next.Panel.TimeSync || c.Panel.VirtualKeypad != next.Panel.VirtualKeypad ||
		c.Panel.StateFile != next.Panel.StateFile {
		out = append(out, "panel.time_sync/virtual_keypad/state_file")
	}
	if c.Log.Format != next.Log.Format {
		out = append(out, "log.format")
	}
	for _, l := range []struct {
		key        string
		prev, next Listener
	}{{"http", c.HTTP, next.HTTP}, {"grpc", c.GRPC, next.GRPC}} {
		if l.prev.Listen != l.next.Listen || l.prev.CertFile != l.next.CertFile || l.prev.KeyFile != l.next.KeyFile {
			out = append(out, l.key+".listen/cert_file/key_file")
		}
	}
	if c.MCP != next.MCP {
		out = append(out, "mcp")
	}
	if c.Tailscale != next.Tailscale {
		out = append(out, "tailscale")
	}
	if !reflect.DeepEqual(c.MQTT, next.MQTT) {
		out = append(out, "mqtt")
	}
	if c.Hooks.MaxConcurrent != next.Hooks.MaxConcurrent {
		out = append(out, "hooks.max_concurrent")
	}
	return out
}

// Equal reports whether two configs are the same.
func (c *Config) Equal(o *Config) bool { return reflect.DeepEqual(c, o) }

// Map returns c as nested maps keyed like the config file, with durations
// as strings ("1h0m0s"), for printing.
func (c Config) Map() map[string]any {
	return toMap(reflect.ValueOf(c)).(map[string]any)
}

var durationType = reflect.TypeFor[time.Duration]()

func toMap(v reflect.Value) any {
	if v.Type() == durationType {
		return time.Duration(v.Int()).String()
	}
	switch v.Kind() {
	case reflect.Struct:
		m := map[string]any{}
		for i := range v.NumField() {
			tag := v.Type().Field(i).Tag.Get("mapstructure")
			if tag == ",squash" {
				maps.Copy(m, toMap(v.Field(i)).(map[string]any))
				continue
			}
			m[tag] = toMap(v.Field(i))
		}
		return m
	case reflect.Slice:
		out := make([]any, v.Len())
		for i := range out {
			out[i] = toMap(v.Index(i))
		}
		return out
	case reflect.Map:
		out := reflect.MakeMapWithSize(reflect.MapOf(v.Type().Key(), reflect.TypeFor[any]()), v.Len())
		for it := v.MapRange(); it.Next(); {
			out.SetMapIndex(it.Key(), reflect.ValueOf(toMap(it.Value())))
		}
		return out.Interface()
	}
	return v.Interface()
}

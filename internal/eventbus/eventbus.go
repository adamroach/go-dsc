// Package eventbus fans dscd's panel events out to subscribers (hooks, HTTP
// streams, MQTT). Publishing never blocks: each subscriber has a bounded
// buffer, and events that don't fit are dropped for that subscriber and
// counted, so a slow consumer can't stall the IT-100 read loop.
package eventbus

import (
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
)

// Event is one thing that happened: a message from the IT-100 (with the
// state changes it caused), or the IT-100 link going up or down.
type Event struct {
	Time time.Time
	// Message is the IT-100 message, or nil for a link event or a change
	// with no message (zones renamed by a configuration reload).
	Message protocol.Message
	// Changes are the state changes Message caused.
	Changes []panel.Change
	// Link is set for link events.
	Link *Link
	// LeftOpen is set for zone_left_open events, which dscd raises itself
	// when a zone stays open for a configured time.
	LeftOpen *LeftOpen
	// Report is true when Message only restated or first established
	// state, as the messages of a status report (requested after every
	// connect) do, rather than reporting a change.
	Report bool

	// Zone, Partition and User are taken from Message when it has them;
	// 0 otherwise. The names are resolved from configuration and labels.
	Zone, Partition, User             int
	ZoneName, PartitionName, UserName string
}

// Link reports the IT-100 connection going up or down.
type Link struct {
	Up    bool
	Error string
}

// LeftOpen describes a zone that has stayed open for a hook's "after" time
// (and, with Repeat, every Repeat after that).
type LeftOpen struct {
	// Since is when the zone opened. When SinceKnown is false, dscd didn't
	// know (the zone was already open when it started, with no saved
	// state), and Since is when dscd first saw it open.
	Since      time.Time
	SinceKnown bool
	// After and Repeat are the schedule that fired, from hook config.
	After, Repeat time.Duration
}

// EventZoneLeftOpen is the name of LeftOpen events.
const EventZoneLeftOpen = "zone_left_open"

// Code returns the message's code, or 0 for a link or zone_left_open event.
func (e Event) Code() protocol.Code {
	if e.Message == nil {
		return 0
	}
	return e.Message.Code()
}

// Fields returns the message's fields by name, with secrets redacted, e.g.
// {"Zone": 3}. It is empty for a link event.
func (e Event) Fields() map[string]any {
	out := map[string]any{}
	if l := e.LeftOpen; l != nil {
		out["OpenFor"] = int(e.Time.Sub(l.Since).Seconds())
		out["After"] = int(l.After.Seconds())
		if l.Repeat > 0 {
			out["Repeat"] = int(l.Repeat.Seconds())
		}
		out["Since"] = l.Since.Format(time.RFC3339)
		out["SinceKnown"] = l.SinceKnown
		return out
	}
	lv, ok := e.Message.(slog.LogValuer)
	if !ok {
		return out
	}
	for _, a := range lv.LogValue().Group() {
		if a.Key == "type" || a.Key == "code" {
			continue
		}
		out[a.Key] = a.Value.Resolve().Any()
	}
	return out
}

// New returns an Event for m, at t, filling Zone, Partition and User from
// the message's fields and their names from p.
func New(t time.Time, m protocol.Message, changes []panel.Change, p *panel.Panel) Event {
	e := Event{Time: t, Message: m, Changes: changes, Report: isReport(m.Code(), changes)}
	f := e.Fields()
	num := func(k string) int {
		if v, ok := f[k].(int64); ok {
			return int(v)
		}
		return 0
	}
	e.Zone, e.Partition, e.User = num("Zone"), num("Partition"), num("User")
	if z, ok := p.Zone(e.Zone); ok {
		e.ZoneName = z.Name
	}
	if pt, ok := p.Partition(e.Partition); ok {
		e.PartitionName = pt.Name
	}
	if e.User != 0 {
		e.UserName = p.UserName(e.User)
	}
	return e
}

// stateCodes are messages that describe state. The IT-100 sends them when
// the state changes and again in every status report. Alarms and faults
// (PartitionInAlarm, KeybusFault, ZoneAlarm, ...) are left out on purpose:
// one already in progress at connect time must still reach the hooks.
var stateCodes = map[protocol.Code]bool{
	protocol.CodeZoneOpen: true, protocol.CodeZoneRestored: true,
	protocol.CodePartitionReady: true, protocol.CodePartitionNotReady: true,
	protocol.CodePartitionArmed: true, protocol.CodePartitionReadyToForceArm: true,
	protocol.CodePartitionDisarmed:   true,
	protocol.CodeExitDelayInProgress: true, protocol.CodeEntryDelayInProgress: true,
	protocol.CodeTroubleLEDOn: true, protocol.CodeTroubleLEDOff: true,
	protocol.CodeKeybusFaultRestore: true,
	protocol.CodeLEDStatus:          true, protocol.CodeSoftwareVersion: true,
	protocol.CodeBroadcastLabel: true,
}

// isReport reports whether a message restated or first established state.
func isReport(c protocol.Code, changes []panel.Change) bool {
	if !stateCodes[c] {
		return false
	}
	for _, ch := range changes {
		switch ch := ch.(type) {
		case panel.ZoneChange:
			if ch.Old.Seen {
				return false
			}
		case panel.PartitionChange:
			if ch.Old.Present {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Name returns the event's snake-case name, e.g. "zone_open", "link_up"
// and "link_down" for link events, or "zone_left_open".
func (e Event) Name() string {
	if e.LeftOpen != nil {
		return EventZoneLeftOpen
	}
	if e.Link != nil {
		if e.Link.Up {
			return "link_up"
		}
		return "link_down"
	}
	return SnakeCase(e.Code().String())
}

// Title returns a title for people, e.g. "Zone Open". Link events have
// none.
func (e Event) Title() string {
	if e.LeftOpen != nil {
		return "Zone Left Open"
	}
	if e.Message == nil {
		return ""
	}
	return e.Code().Title()
}

// SnakeCase converts a Go name such as "ZoneOpen" or "TLMLine1Trouble" to
// "zone_open" or "tlm_line1_trouble".
func SnakeCase(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			// Start a word at an upper-case letter that follows a lower-case
			// letter or digit, or that begins a word after an acronym.
			if i > 0 && (isLower(s[i-1]) || isDigit(s[i-1]) ||
				(i+1 < len(s) && isLower(s[i+1]) && s[i-1] >= 'A' && s[i-1] <= 'Z')) {
				b.WriteByte('_')
			}
			c += 'a' - 'A'
		}
		b.WriteByte(c)
	}
	return b.String()
}

func isLower(c byte) bool { return c >= 'a' && c <= 'z' }
func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// Bus delivers events to subscribers.
type Bus struct {
	log    *zap.Logger
	mu     sync.RWMutex
	subs   map[*Subscription]struct{}
	closed bool
}

// NewBus returns a bus that logs dropped events to log.
func NewBus(log *zap.Logger) *Bus {
	return &Bus{log: log, subs: map[*Subscription]struct{}{}}
}

// Subscription receives events on C until Close.
type Subscription struct {
	C       <-chan Event
	c       chan Event
	name    string
	bus     *Bus
	dropped atomic.Uint64
}

// Subscribe returns a subscription that buffers up to buffer events. name
// identifies it in logs.
func (b *Bus) Subscribe(name string, buffer int) *Subscription {
	c := make(chan Event, buffer)
	s := &Subscription{C: c, c: c, name: name, bus: b}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		close(c)
		return s
	}
	b.subs[s] = struct{}{}
	return s
}

// Close unsubscribes and closes C. It is safe to call more than once.
func (s *Subscription) Close() {
	b := s.bus
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.subs[s]; ok {
		delete(b.subs, s)
		close(s.c)
	}
}

// Dropped returns how many events didn't fit in the buffer.
func (s *Subscription) Dropped() uint64 { return s.dropped.Load() }

// Publish delivers e to every subscriber with room for it. It never blocks.
func (b *Bus) Publish(e Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for s := range b.subs {
		select {
		case s.c <- e:
		default:
			// Log the first drop and every hundredth after.
			if n := s.dropped.Add(1); n%100 == 1 {
				b.log.Warn("subscriber too slow; dropping events",
					zap.String("subscriber", s.name), zap.Uint64("dropped", n))
			}
		}
	}
}

// Close closes every subscription. Later Subscribes get closed channels.
func (b *Bus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closed = true
	for s := range b.subs {
		close(s.c)
	}
	clear(b.subs)
}

package view

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/it100"
	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
	"go.uber.org/zap"
)

// Commands sends commands to the panel. *it100.Client implements it.
type Commands interface {
	Connected() bool
	ArmAway(ctx context.Context, partition int) error
	ArmStay(ctx context.Context, partition int) error
	ArmNoEntryDelay(ctx context.Context, partition int) error
	ArmWithCode(ctx context.Context, partition int, code string) error
	Disarm(ctx context.Context, partition int, code string) error
	PressKeys(ctx context.Context, keys string) error
	LongPress(ctx context.Context, key byte) error
	Panic(ctx context.Context, t protocol.PanicType) error
	CommandOutput(ctx context.Context, partition, output int) error
}

var _ Commands = (*it100.Client)(nil)

// Options configures a Service.
type Options struct {
	Panel    *panel.Panel
	Commands Commands
	Bus      *eventbus.Bus
	Log      *zap.Logger
	// HistorySize is how many activity entries to keep; default 200.
	HistorySize int
}

// Limits on commands.
const (
	// MaxKeys is the most keys one PressKeys call sends.
	MaxKeys = 32
	// KeypadKeys are the keys a client may press. The service sends the
	// break (^) after each.
	KeypadKeys = "0123456789*#FAPabcde<>="
	// CommandTimeout bounds a command. The client waits for a reconnect
	// rather than failing, so a link that drops mid-command must not hang
	// the caller.
	CommandTimeout = 15 * time.Second
	watchBuffer    = 512
)

// Service is the panel as clients see it.
type Service struct {
	opts Options
	log  *zap.Logger
	sub  *eventbus.Subscription

	mu      sync.Mutex
	link    Link
	history []Activity // ring buffer
	next    int        // where the next entry goes once history is full
}

// New returns a service. It starts recording activity at once; call Run
// soon after.
func New(opts Options) *Service {
	if opts.Log == nil {
		opts.Log = zap.NewNop()
	}
	if opts.HistorySize <= 0 {
		opts.HistorySize = 200
	}
	return &Service{
		opts: opts,
		log:  opts.Log,
		link: Link{Connected: opts.Commands.Connected()},
		sub:  opts.Bus.Subscribe("view", 256),
	}
}

// Run records the link state and activity until ctx is done or the bus
// closes.
func (s *Service) Run(ctx context.Context) error {
	defer s.sub.Close()
	for {
		select {
		case <-ctx.Done():
			return nil
		case e, ok := <-s.sub.C:
			if !ok {
				return nil
			}
			s.record(e)
		}
	}
}

func (s *Service) record(e eventbus.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e.Link != nil {
		s.link = NewLink(e.Link, e.Time)
	}
	a, ok := NewActivity(e)
	if !ok {
		return
	}
	if len(s.history) < s.opts.HistorySize {
		s.history = append(s.history, a)
		return
	}
	s.history[s.next] = a
	s.next = (s.next + 1) % len(s.history)
}

// Activity returns the recorded activity, oldest first.
func (s *Service) Activity() []Activity {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Activity, 0, len(s.history))
	out = append(out, s.history[s.next:]...)
	return append(out, s.history[:s.next]...)
}

// Link returns the state of the IT-100 connection.
func (s *Service) Link() Link {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.link
	l.Connected = s.opts.Commands.Connected()
	return l
}

// Connected reports whether the IT-100 is connected.
func (s *Service) Connected() bool { return s.opts.Commands.Connected() }

// State returns everything.
func (s *Service) State() State {
	return NewState(s.opts.Panel.Snapshot(), s.Link(), time.Now())
}

// Keypad returns the virtual keypad.
func (s *Service) Keypad() Keypad { return NewKeypad(s.opts.Panel.Snapshot().Keypad) }

// Zone returns zone n.
func (s *Service) Zone(n int) (Zone, error) {
	if n < 1 || n > panel.MaxZones {
		return Zone{}, errorf(NotFound, "zone must be 1-%d", panel.MaxZones)
	}
	z, _ := s.opts.Panel.Zone(n)
	return NewZone(z), nil
}

// Partition returns partition n, which the panel must have reported.
func (s *Service) Partition(n int) (Partition, error) {
	p, err := s.partition(n)
	return NewPartition(p), err
}

func (s *Service) partition(n int) (panel.Partition, error) {
	if n < 1 || n > panel.MaxPartitions {
		return panel.Partition{}, errorf(NotFound, "partition must be 1-%d", panel.MaxPartitions)
	}
	p, _ := s.opts.Panel.Partition(n)
	if !p.Present {
		return panel.Partition{}, errorf(NotFound, "the panel hasn't reported partition %d", n)
	}
	return p, nil
}

// Errors.

// Kind classifies an Error, for mapping to a status code.
type Kind int

// Kinds of Error.
const (
	// Invalid means the request was malformed.
	Invalid Kind = iota + 1
	// NotFound means the zone or partition doesn't exist.
	NotFound
	// Unavailable means the IT-100 isn't connected.
	Unavailable
	// Timeout means the IT-100 didn't acknowledge in time.
	Timeout
	// Rejected means the IT-100 reported a command error.
	Rejected
)

// Error is a failed request.
type Error struct {
	Kind Kind
	Msg  string
	Err  error // the cause, if any
}

func (e *Error) Error() string { return e.Msg }
func (e *Error) Unwrap() error { return e.Err }

func errorf(k Kind, format string, args ...any) error {
	return &Error{Kind: k, Msg: fmt.Sprintf(format, args...)}
}

// KindOf returns err's Kind, or 0 if it isn't an *Error.
func KindOf(err error) Kind {
	if e, ok := errors.AsType[*Error](err); ok {
		return e.Kind
	}
	return 0
}

// Commands.

// ValidCode reports whether c is a 4- or 6-digit access code.
func ValidCode(c string) bool {
	return (len(c) == 4 || len(c) == 6) && strings.Trim(c, "0123456789") == ""
}

// Arm modes.
const (
	ArmAway  = "away"
	ArmStay  = "stay"
	ArmNight = "night" // stay with no entry delay
)

// Arm arms partition p in mode away (the default for ""), stay or night.
// A code may be given only with away.
func (s *Service) Arm(ctx context.Context, p int, mode, code string) error {
	if _, err := s.partition(p); err != nil {
		return err
	}
	if code != "" && !ValidCode(code) {
		return errorf(Invalid, "code must be 4 or 6 digits")
	}
	var send func(context.Context) error
	switch mode {
	case ArmAway, "":
		mode = ArmAway
		if code != "" {
			send = func(ctx context.Context) error { return s.opts.Commands.ArmWithCode(ctx, p, code) }
		} else {
			send = func(ctx context.Context) error { return s.opts.Commands.ArmAway(ctx, p) }
		}
	case ArmStay, ArmNight:
		if code != "" {
			return errorf(Invalid, "a code can only be given with mode away")
		}
		if mode == ArmStay {
			send = func(ctx context.Context) error { return s.opts.Commands.ArmStay(ctx, p) }
		} else {
			send = func(ctx context.Context) error { return s.opts.Commands.ArmNoEntryDelay(ctx, p) }
		}
	default:
		return errorf(Invalid, "mode must be away, stay or night")
	}
	return s.run(ctx, "arm", send, zap.Int("partition", p), zap.String("mode", mode), zap.Bool("with_code", code != ""))
}

// Disarm disarms partition p with code.
func (s *Service) Disarm(ctx context.Context, p int, code string) error {
	if _, err := s.partition(p); err != nil {
		return err
	}
	if !ValidCode(code) {
		return errorf(Invalid, "code must be 4 or 6 digits")
	}
	return s.run(ctx, "disarm", func(ctx context.Context) error {
		return s.opts.Commands.Disarm(ctx, p, code)
	}, zap.Int("partition", p))
}

// TriggerOutput activates command output o (1-4) on partition p.
func (s *Service) TriggerOutput(ctx context.Context, p, o int) error {
	if _, err := s.partition(p); err != nil {
		return err
	}
	if o < 1 || o > 4 {
		return errorf(NotFound, "output must be 1-4")
	}
	return s.run(ctx, "command output", func(ctx context.Context) error {
		return s.opts.Commands.CommandOutput(ctx, p, o)
	}, zap.Int("partition", p), zap.Int("output", o))
}

// PressKeys presses keys on the virtual keypad, or holds one key if hold.
func (s *Service) PressKeys(ctx context.Context, keys string, hold bool) error {
	switch {
	case keys == "" || len(keys) > MaxKeys:
		return errorf(Invalid, "keys must be 1-%d keys", MaxKeys)
	case strings.Trim(keys, KeypadKeys) != "":
		return errorf(Invalid, "keys may only contain %s", KeypadKeys)
	case hold && len(keys) != 1:
		return errorf(Invalid, "hold presses one key")
	}
	// Keys may be an access code, so only their count is logged.
	return s.run(ctx, "keypad", func(ctx context.Context) error {
		if hold {
			return s.opts.Commands.LongPress(ctx, keys[0])
		}
		return s.opts.Commands.PressKeys(ctx, keys)
	}, zap.Int("keys", len(keys)), zap.Bool("hold", hold))
}

// PanicTypes maps the names Panic accepts to panic types.
var PanicTypes = map[string]protocol.PanicType{
	"fire":      protocol.PanicFire,
	"ambulance": protocol.PanicAmbulance,
	"police":    protocol.PanicPolice,
}

// Panic raises a fire, ambulance or police panic alarm.
func (s *Service) Panic(ctx context.Context, kind string) error {
	t, ok := PanicTypes[kind]
	if !ok {
		return errorf(Invalid, "type must be fire, ambulance or police")
	}
	s.log.Warn("panic alarm requested", zap.String("type", kind), zap.String("by", Caller(ctx)))
	return s.run(ctx, "panic", func(ctx context.Context) error { return s.opts.Commands.Panic(ctx, t) },
		zap.String("type", kind))
}

type callerKey struct{}

// WithCaller records who is making requests on ctx (an address), for the
// audit log.
func WithCaller(ctx context.Context, who string) context.Context {
	return context.WithValue(ctx, callerKey{}, who)
}

// Caller returns what WithCaller recorded.
func Caller(ctx context.Context) string {
	s, _ := ctx.Value(callerKey{}).(string)
	return s
}

// run sends a command: it fails at once if the IT-100 is down, bounds the
// time it takes, logs it, and classifies its error.
func (s *Service) run(ctx context.Context, what string, send func(context.Context) error, fields ...zap.Field) error {
	if !s.opts.Commands.Connected() {
		return errorf(Unavailable, "the IT-100 is not connected")
	}
	s.log.Info("command: "+what, append(fields, zap.String("by", Caller(ctx)))...)
	ctx, cancel := context.WithTimeout(ctx, CommandTimeout)
	defer cancel()
	err := send(ctx)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, it100.ErrDisconnected), errors.Is(err, it100.ErrStopped):
		return &Error{Unavailable, "the IT-100 is not connected", err}
	case errors.Is(err, it100.ErrAckTimeout), errors.Is(err, context.DeadlineExceeded):
		return &Error{Timeout, "the IT-100 didn't acknowledge the command", err}
	case errors.Is(err, it100.ErrCommandError):
		return &Error{Rejected, "the IT-100 rejected the command", err}
	case errors.Is(err, context.Canceled):
		return err
	}
	s.log.Error("command failed", zap.String("command", what), zap.Error(err))
	return err
}

// Watching.

// Update is one item in a Watch stream. Value is a State, Zone, Partition,
// Keypad, Troubles, Thermostat, Link or Activity, or nil for a heartbeat.
type Update struct {
	Value any
}

// Watch calls send with the full State, then with each change, until ctx
// is done, the bus closes (nil), or send fails (its error). If the watcher
// falls behind and events are dropped, it sends the activity it still has,
// then the full State again. With
// heartbeat > 0, it sends an Update with a nil Value when nothing else has
// been sent for that long.
func (s *Service) Watch(ctx context.Context, name string, heartbeat time.Duration, send func(Update) error) error {
	sub := s.opts.Bus.Subscribe(name, watchBuffer)
	defer sub.Close()
	if err := send(Update{s.State()}); err != nil {
		return err
	}
	var tick <-chan time.Time
	if heartbeat > 0 {
		t := time.NewTicker(heartbeat)
		defer t.Stop()
		tick = t.C
	}
	var dropped uint64
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick:
			if err := send(Update{}); err != nil {
				return err
			}
		case e, ok := <-sub.C:
			if !ok {
				return nil
			}
			if d := sub.Dropped(); d != dropped {
				dropped = d
				// Events still buffered are older than the state sent
				// next, so delivering them after it would undo it. Their
				// activity is still news.
				for _, a := range drainActivity(sub, e) {
					if err := send(Update{a}); err != nil {
						return err
					}
				}
				if err := send(Update{s.State()}); err != nil {
					return err
				}
				continue
			}
			for _, v := range Updates(e) {
				if err := send(Update{v}); err != nil {
					return err
				}
			}
		}
	}
}

// drainActivity empties sub's buffer and returns the activity entries in e
// and the events it removed.
func drainActivity(sub *eventbus.Subscription, e eventbus.Event) []Activity {
	var out []Activity
	for {
		if a, ok := NewActivity(e); ok {
			out = append(out, a)
		}
		select {
		case next, ok := <-sub.C:
			if !ok {
				return out // Watch sees the closed channel next
			}
			e = next
		default:
			return out
		}
	}
}

// Updates returns what e changed, as model values, in order: state
// changes, then the link, then the activity entry.
func Updates(e eventbus.Event) []any {
	var out []any
	for _, c := range e.Changes {
		switch c := c.(type) {
		case panel.ZoneChange:
			out = append(out, NewZone(c.New))
		case panel.PartitionChange:
			if c.New.Present {
				out = append(out, NewPartition(c.New))
			}
		case panel.KeypadChange:
			out = append(out, NewKeypad(c.New))
		case panel.TroublesChange:
			out = append(out, NewTroubles(c.New))
		case panel.ThermostatChange:
			out = append(out, NewThermostat(c.New))
		}
	}
	if e.Link != nil {
		out = append(out, NewLink(e.Link, e.Time))
	}
	if a, ok := NewActivity(e); ok {
		out = append(out, a)
	}
	return out
}

// Waiting for the panel.

// AwaitTimeout bounds how long the *AndWait commands wait for the panel to
// act after the IT-100 acknowledges.
const AwaitTimeout = 10 * time.Second

// awaitSettle is how long to keep watching once the goal is reached: the
// panel reports a change in steps (disarmed, then ready).
const awaitSettle = 400 * time.Millisecond

// Outcome is what the panel did after a command the IT-100 acknowledged.
type Outcome struct {
	// Confirmed reports whether the partition reached the goal state.
	// False means the panel hadn't reported it within AwaitTimeout.
	Confirmed bool
	// Partition is the partition's state at the end.
	Partition Partition
}

// refusal returns why the panel refused a command about partition p, if a
// says it did.
func refusal(a Activity, p int) (string, bool) {
	if a.Partition != p && a.Partition != 0 {
		return "", false
	}
	if a.Event == "system_error" {
		// The IT-100 acknowledges a command, then says why it can't do it.
		return fmt.Sprintf("the IT-100 refused: %v", a.Fields["Error"]), true
	}
	msg, ok := refusals[a.Event]
	return msg, ok
}

// refusals maps the events a panel refuses a command with to messages.
var refusals = map[string]string{
	"invalid_access_code":    "the panel rejected the access code",
	"fail_to_arm":            "the panel failed to arm (are zones open?)",
	"function_not_available": "the panel says that isn't available now",
	"keypad_lockout":         "the keypad is locked out after too many wrong codes",
}

// ArmAndWait is Arm, then waits for the panel to report the partition
// armed. A refusal (fail to arm, wrong code) is a Rejected error.
func (s *Service) ArmAndWait(ctx context.Context, p int, mode, code string) (Outcome, error) {
	return s.await(ctx, p, func(q Partition) bool { return q.Armed || q.ExitDelay },
		func(ctx context.Context) error { return s.Arm(ctx, p, mode, code) })
}

// DisarmAndWait is Disarm, then waits for the panel to report the
// partition disarmed. A refusal (wrong code, lockout) is a Rejected error.
func (s *Service) DisarmAndWait(ctx context.Context, p int, code string) (Outcome, error) {
	return s.await(ctx, p, func(q Partition) bool { return !q.Armed && !q.Alarm && !q.ExitDelay },
		func(ctx context.Context) error { return s.Disarm(ctx, p, code) })
}

// await sends a command about partition p and watches for the panel's
// answer: done reports the goal state. The IT-100 acknowledges commands
// before the panel acts on them, so watching is the only way to know.
// The subscription starts before the command, so a quick answer isn't
// missed.
func (s *Service) await(ctx context.Context, p int, done func(Partition) bool, send func(context.Context) error) (Outcome, error) {
	sub := s.opts.Bus.Subscribe("await", watchBuffer)
	defer sub.Close()
	if err := send(ctx); err != nil {
		return Outcome{}, err
	}
	timer := time.NewTimer(AwaitTimeout)
	defer timer.Stop()
	var out Outcome
	reached := func(q Partition) {
		if !out.Confirmed {
			timer.Reset(awaitSettle)
		}
		out = Outcome{Confirmed: true, Partition: q}
	}
	for {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-timer.C:
			if !out.Confirmed {
				out.Partition, _ = s.Partition(p)
			}
			return out, nil
		case e, ok := <-sub.C:
			if !ok {
				return out, errorf(Unavailable, "dscd is stopping")
			}
			for _, v := range Updates(e) {
				switch v := v.(type) {
				case Partition:
					if v.Number == p && (out.Confirmed || done(v)) {
						reached(v)
					}
				case Activity:
					if msg, ok := refusal(v, p); ok {
						return out, errorf(Rejected, "%s", msg)
					}
				}
			}
		}
	}
}

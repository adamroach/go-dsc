package it100

import (
	"context"
	"log/slog"
	"time"
)

// Option configures a Client.
type Option func(*options)

type options struct {
	logger        *slog.Logger
	ackTimeout    time.Duration
	minBackoff    time.Duration
	maxBackoff    time.Duration
	baud          int
	timeSync      time.Duration
	location      *time.Location
	virtualKeypad bool
	accessCode    func(ctx context.Context, partition int) (string, error)
	connState     func(connected bool, err error)
}

func defaultOptions() options {
	return options{
		logger:     slog.New(slog.DiscardHandler),
		ackTimeout: 2 * time.Second,
		minBackoff: time.Second,
		maxBackoff: time.Minute,
		location:   time.Local,
	}
}

// WithLogger sets where the client logs. The default discards everything.
func WithLogger(l *slog.Logger) Option {
	return func(o *options) { o.logger = l }
}

// WithAckTimeout sets how long to wait for the IT-100 to acknowledge a
// command before giving up on it and sending the next. The default is 2s.
func WithAckTimeout(d time.Duration) Option {
	return func(o *options) { o.ackTimeout = d }
}

// WithBackoff sets the delay between reconnection attempts. It starts at min
// and doubles after each failure up to max. The defaults are 1s and 1m.
func WithBackoff(min, max time.Duration) Option {
	return func(o *options) { o.minBackoff, o.maxBackoff = min, max }
}

// WithBaudRate makes the client keep the IT-100 at bps (9600, 19200, 38400,
// 57600 or 115200). After each connect it finds the module's current speed
// and, if it differs, changes it with BaudRateChange. This needs a
// connection that implements BaudSetter, such as a transport.SerialPort;
// with other connections the option does nothing.
func WithBaudRate(bps int) Option {
	return func(o *options) { o.baud = bps }
}

// WithTimeSync sets the panel clock to the current time in loc after each
// connect and every interval after that. A nil loc means time.Local.
func WithTimeSync(interval time.Duration, loc *time.Location) Option {
	return func(o *options) {
		o.timeSync = interval
		if loc != nil {
			o.location = loc
		}
	}
}

// WithVirtualKeypad turns on the IT-100's virtual keypad output (LCD text,
// LEDs, beeps: messages 901-907) after each connect.
func WithVirtualKeypad(on bool) Option {
	return func(o *options) { o.virtualKeypad = on }
}

// WithAccessCode makes the client answer CodeRequired (900) automatically
// with the code f returns for the partition. Without it, the client ignores
// CodeRequired and the caller must send CodeSend itself.
func WithAccessCode(f func(ctx context.Context, partition int) (string, error)) Option {
	return func(o *options) { o.accessCode = f }
}

// WithConnStateHandler calls f when the connection comes up (connected is
// true, after the startup sequence succeeds) and when it fails (connected is
// false, with the reason). f is called from the client's goroutines and must
// not block.
func WithConnStateHandler(f func(connected bool, err error)) Option {
	return func(o *options) { o.connState = f }
}

// Package it100 talks to a DSC IT-100 integration module.
//
// A [Client] owns the connection: it dials, runs the startup sequence,
// reconnects with backoff when the link fails, and sends commands one at a
// time, waiting for the IT-100 to acknowledge each before sending the next.
// Messages from the panel go to handlers registered with [Client.OnMessage].
//
//	c := it100.New(transport.Serial{Device: "/dev/ttyUSB0"},
//		it100.WithBaudRate(115200))
//	c.OnMessage(func(m protocol.Message) { fmt.Println(m) })
//	go c.Run(ctx)
//	err := c.ArmStay(ctx, 1)
//
// The package does no state tracking; see package panel for that.
package it100

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adamroach/go-dsc/protocol"
)

// Dialer opens a connection to an IT-100. transport.Serial and
// transport.TCP implement it.
type Dialer interface {
	Dial(ctx context.Context) (io.ReadWriteCloser, error)
}

// DialerFunc adapts a function to the Dialer interface.
type DialerFunc func(ctx context.Context) (io.ReadWriteCloser, error)

// Dial calls f.
func (f DialerFunc) Dial(ctx context.Context) (io.ReadWriteCloser, error) { return f(ctx) }

// BaudSetter is implemented by connections whose speed can be changed, such
// as serial ports. See WithBaudRate.
type BaudSetter interface {
	SetBaud(bps int) error
}

// InputFlusher is implemented by connections that can discard input
// received but not yet read. The client flushes after connecting and after
// changing speed, so stale or garbled bytes aren't parsed.
type InputFlusher interface {
	FlushInput() error
}

// Errors returned by command methods. Test for them with errors.Is.
var (
	// ErrAckTimeout means the IT-100 didn't acknowledge a command in time.
	ErrAckTimeout = errors.New("it100: no acknowledgement from the IT-100")
	// ErrCommandError means the IT-100 answered a command with Command
	// Error (501): it received a bad checksum or format.
	ErrCommandError = errors.New("it100: IT-100 reported a command error")
	// ErrDisconnected means the connection failed while a command was
	// outstanding.
	ErrDisconnected = errors.New("it100: connection lost")
	// ErrNotResponding is why a session ended when the connection stayed
	// open but the IT-100 stopped answering.
	ErrNotResponding = errors.New("it100: the IT-100 stopped responding")
	// ErrStopped means Run has returned.
	ErrStopped = errors.New("it100: client stopped")
)

// otherBauds lists the IT-100's speeds, fastest first, for probing.
var otherBauds = []int{115200, 57600, 38400, 19200, 9600}

// Client is a connection to an IT-100. Create one with New and start it
// with Run. Its methods are safe for concurrent use.
type Client struct {
	dialer Dialer
	o      options

	reqs    chan *request
	stopped chan struct{}
	running atomic.Bool
	up      atomic.Bool
	probing atomic.Bool
	// keys is held while a sequence of keys is pressed, so that two
	// callers' keys don't mix.
	keys chan struct{}

	mu       sync.Mutex
	handlers map[uint64]func(protocol.Message)
	nextID   uint64
}

type request struct {
	msg     protocol.Message
	timeout time.Duration
	done    chan error // buffered: the writer never blocks on it
}

// conn is one connection's state.
type conn struct {
	rwc  io.ReadWriteCloser
	acks chan protocol.Message
	fail context.CancelCauseFunc // ends the session

	ready    atomic.Bool  // startup is done
	heard    atomic.Int64 // valid frames received
	start    time.Time    // when the connection was made
	heardAt  atomic.Int64 // when the last one came: a Duration since start
	timeouts int          // commands in a row with no answer and nothing heard; used by writeLoop
}

// maxTimeouts is how many commands in a row the IT-100 may leave
// unanswered, sending nothing else either, before the client reconnects.
const maxTimeouts = 3

// New returns a client that connects with d. Call Run to start it.
func New(d Dialer, opts ...Option) *Client {
	o := defaultOptions()
	for _, opt := range opts {
		opt(&o)
	}
	return &Client{
		dialer:   d,
		o:        o,
		reqs:     make(chan *request),
		stopped:  make(chan struct{}),
		keys:     make(chan struct{}, 1),
		handlers: map[uint64]func(protocol.Message){},
	}
}

// OnMessage registers h to receive every message from the IT-100, including
// acknowledgements, in order. h runs on the client's read goroutine, so it
// must return quickly; hand slow work to another goroutine. The returned
// function unregisters h.
func (c *Client) OnMessage(h func(protocol.Message)) (remove func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.nextID
	c.nextID++
	c.handlers[id] = h
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.handlers, id)
	}
}

func (c *Client) dispatch(m protocol.Message) {
	c.mu.Lock()
	hs := make([]func(protocol.Message), 0, len(c.handlers))
	for _, h := range c.handlers {
		hs = append(hs, h)
	}
	c.mu.Unlock()
	for _, h := range hs {
		h(m)
	}
}

// Connected reports whether the client has a working connection: it has
// dialed and the startup sequence succeeded.
func (c *Client) Connected() bool { return c.up.Load() }

// Run connects and keeps the client connected until ctx is cancelled, then
// returns nil. Run may be called only once.
func (c *Client) Run(ctx context.Context) error {
	if !c.running.CompareAndSwap(false, true) {
		return errors.New("it100: Run called twice")
	}
	defer close(c.stopped)

	backoff := c.o.minBackoff
	for {
		start := time.Now()
		err := c.session(ctx)
		c.setUp(false, err)
		if ctx.Err() != nil {
			return nil
		}
		// A session that stayed up a while was healthy: start over.
		if time.Since(start) > c.o.maxBackoff {
			backoff = c.o.minBackoff
		}
		c.o.logger.Warn("IT-100 connection failed", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, c.o.maxBackoff)
	}
}

func (c *Client) setUp(up bool, err error) {
	if c.up.Swap(up) == up {
		return
	}
	if up {
		c.o.logger.Info("IT-100 connected")
	}
	if c.o.connState != nil {
		c.o.connState(up, err)
	}
}

// session runs one connection until it fails or ctx is cancelled, and
// returns why it ended.
func (c *Client) session(parent context.Context) error {
	rwc, err := c.dialer.Dial(parent)
	if err != nil {
		return fmt.Errorf("dialing: %w", err)
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)

	cn := &conn{rwc: rwc, acks: make(chan protocol.Message, 4), fail: cancel, start: time.Now()}
	c.flush(rwc)

	var wg sync.WaitGroup
	wg.Go(func() { cancel(c.readLoop(ctx, cn)) })
	wg.Go(func() { c.writeLoop(ctx, cn) })
	wg.Go(func() {
		if err := c.startup(ctx, rwc); err != nil {
			cancel(fmt.Errorf("startup: %w", err))
			return
		}
		cn.ready.Store(true)
		c.setUp(true, nil)
		wg.Go(func() { c.keepAlive(ctx, cn) })
		c.syncTimeLoop(ctx)
	})

	<-ctx.Done()
	rwc.Close() // unblocks the reader
	wg.Wait()
	return context.Cause(ctx)
}

func (c *Client) flush(rwc io.ReadWriteCloser) {
	if f, ok := rwc.(InputFlusher); ok {
		if err := f.FlushInput(); err != nil {
			c.o.logger.Debug("flushing input", "err", err)
		}
	}
}

func (c *Client) readLoop(ctx context.Context, cn *conn) error {
	sc := bufio.NewScanner(cn.rwc)
	sc.Buffer(make([]byte, 0, 128), 4096)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		m, err := protocol.Decode(line)
		if err != nil {
			// Expected while probing at the wrong speed.
			level := c.o.logger.Warn
			if c.probing.Load() {
				level = c.o.logger.Debug
			}
			level("bad frame from IT-100", "err", err, "frame", fmt.Sprintf("%q", line))
			continue
		}
		cn.heardAt.Store(int64(time.Since(cn.start)))
		cn.heard.Add(1)
		c.o.logger.Debug("received", "msg", m)

		switch m := m.(type) {
		case protocol.CommandAcknowledge, protocol.CommandError:
			select {
			case cn.acks <- m:
			default: // nobody waiting; drop
			}
		case protocol.CodeRequired:
			if c.o.accessCode != nil {
				go c.answerCodeRequired(ctx, m)
			}
		}
		c.dispatch(m)
	}
	if err := sc.Err(); err != nil {
		// Includes io.ErrNoProgress, when a vanished device returns empty
		// reads: we reconnect instead of spinning.
		return fmt.Errorf("reading: %w", err)
	}
	return fmt.Errorf("reading: %w", io.EOF)
}

func (c *Client) writeLoop(ctx context.Context, cn *conn) {
	for {
		var req *request
		select {
		case <-ctx.Done():
			return
		case req = <-c.reqs:
		}
		heard := cn.heard.Load()
		err := c.exchange(ctx, cn, req)
		req.done <- err
		// Startup has its own error handling: it expects silence while it
		// looks for the module's speed.
		if !cn.ready.Load() {
			continue
		}
		if !errors.Is(err, ErrAckTimeout) || cn.heard.Load() != heard {
			cn.timeouts = 0
			continue
		}
		if cn.timeouts++; cn.timeouts >= maxTimeouts {
			cn.fail(ErrNotResponding)
			return
		}
	}
}

// keepAlive polls the IT-100 when nothing has arrived for a while, so that
// one that has gone silent on an open connection (lost power, a cable
// pulled behind a serial adapter) is noticed. writeLoop ends the session
// when polls go unanswered.
func (c *Client) keepAlive(ctx context.Context, cn *conn) {
	if c.o.keepAlive <= 0 {
		return
	}
	t := time.NewTimer(c.o.keepAlive)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		silent := time.Since(cn.start) - time.Duration(cn.heardAt.Load())
		if silent >= c.o.keepAlive {
			// After an unanswered poll, try again at once.
			for ctx.Err() == nil && errors.Is(c.Send(ctx, protocol.Poll{}), ErrAckTimeout) {
			}
			silent = 0
		}
		t.Reset(c.o.keepAlive - silent)
	}
}

// exchange writes one command and waits for its acknowledgement.
func (c *Client) exchange(ctx context.Context, cn *conn, req *request) error {
	frame, err := protocol.Encode(req.msg)
	if err != nil {
		return err
	}
	// Discard acknowledgements of earlier commands that timed out.
	for len(cn.acks) > 0 {
		<-cn.acks
	}
	c.o.logger.Debug("sending", "msg", req.msg)
	if _, err := cn.rwc.Write(frame); err != nil {
		return fmt.Errorf("%w: writing: %w", ErrDisconnected, err)
	}

	timer := time.NewTimer(req.timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ErrDisconnected, context.Cause(ctx))
		case <-timer.C:
			return fmt.Errorf("%w: %v", ErrAckTimeout, req.msg.Code())
		case ack := <-cn.acks:
			switch ack := ack.(type) {
			case protocol.CommandAcknowledge:
				if ack.Command == req.msg.Code() {
					return nil
				}
				// A late acknowledgement of an earlier command; keep waiting.
			case protocol.CommandError:
				return fmt.Errorf("%w: %v", ErrCommandError, req.msg.Code())
			}
		}
	}
}

// Send sends m and waits for the IT-100 to acknowledge it. If the client
// isn't connected, Send waits until it is, or until ctx is done.
func (c *Client) Send(ctx context.Context, m protocol.Message) error {
	return c.send(ctx, m, c.o.ackTimeout)
}

func (c *Client) send(ctx context.Context, m protocol.Message, timeout time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err // the select below could pick sending anyway
	}
	req := &request{msg: m, timeout: timeout, done: make(chan error, 1)}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.stopped:
		return ErrStopped
	case c.reqs <- req:
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-req.done:
		return err
	}
}

// startup runs after each connect: it finds the module's speed, checks the
// link, and configures the module.
func (c *Client) startup(ctx context.Context, rwc io.ReadWriteCloser) error {
	if bs, ok := rwc.(BaudSetter); ok && c.o.baud != 0 {
		if err := c.syncBaud(ctx, rwc, bs); err != nil {
			return err
		}
	} else if err := c.probe(ctx); err != nil {
		return err
	}

	steps := []protocol.Message{protocol.TimeStampControl{Enable: false}}
	if c.o.timeSync > 0 {
		steps = append(steps, c.timeMessage())
	}
	steps = append(steps,
		protocol.VirtualKeypadControl{Enable: c.o.virtualKeypad},
		protocol.LabelsRequest{},
		protocol.StatusRequest{},
	)
	for _, m := range steps {
		if err := c.Send(ctx, m); err != nil {
			return err
		}
	}
	return nil
}

// probe checks that the IT-100 answers a Poll. A Command Error counts as an
// answer at the wrong moment (the module saw garbage first), so it retries.
func (c *Client) probe(ctx context.Context) error {
	var err error
	for range 2 {
		err = c.send(ctx, protocol.Poll{}, c.o.ackTimeout)
		if err == nil || !(errors.Is(err, ErrCommandError) || errors.Is(err, ErrAckTimeout)) {
			return err
		}
	}
	return err
}

func (c *Client) syncBaud(ctx context.Context, rwc io.ReadWriteCloser, bs BaudSetter) error {
	target := c.o.baud
	rate, err := protocol.BaudRateOf(target)
	if err != nil {
		return err
	}
	c.probing.Store(true)
	defer c.probing.Store(false)

	candidates := append([]int{target}, slices.DeleteFunc(slices.Clone(otherBauds), func(b int) bool { return b == target })...)
	for _, bps := range candidates {
		if err := bs.SetBaud(bps); err != nil {
			return err
		}
		c.flush(rwc)
		err := c.probe(ctx)
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		if err != nil {
			c.o.logger.Debug("no answer from IT-100", "baud", bps, "err", err)
			continue
		}
		if bps == target {
			return nil
		}
		c.o.logger.Info("IT-100 is at the wrong speed; changing it", "from", bps, "to", target)
		if err := c.Send(ctx, protocol.BaudRateChange{Rate: rate}); err != nil {
			return fmt.Errorf("changing baud rate: %w", err)
		}
		if err := bs.SetBaud(target); err != nil {
			return err
		}
		c.flush(rwc)
		return c.probe(ctx)
	}
	return fmt.Errorf("no answer from the IT-100 at any speed (tried %v)", candidates)
}

func (c *Client) timeMessage() protocol.Message {
	return protocol.SetTimeAndDate{Time: protocol.PanelTimeOf(time.Now().In(c.o.location))}
}

func (c *Client) syncTimeLoop(ctx context.Context) {
	if c.o.timeSync <= 0 {
		return
	}
	t := time.NewTicker(c.o.timeSync)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.Send(ctx, c.timeMessage()); err != nil && ctx.Err() == nil {
				c.o.logger.Warn("setting panel time", "err", err)
			}
		}
	}
}

func (c *Client) answerCodeRequired(ctx context.Context, m protocol.CodeRequired) {
	code, err := c.o.accessCode(ctx, m.Partition)
	if err != nil {
		c.o.logger.Warn("no access code for partition", "partition", m.Partition, "err", err)
		return
	}
	// Codes are sent as 6 digits; shorter codes are padded with zeros, then
	// cut to the length the panel asked for.
	if len(code) < 6 {
		code += strings.Repeat("0", 6-len(code))
	}
	if m.Length > 0 && m.Length < len(code) {
		code = code[:m.Length]
	}
	if err := c.Send(ctx, protocol.CodeSend{Partition: m.Partition, AccessCode: protocol.AccessCode(code)}); err != nil && ctx.Err() == nil {
		c.o.logger.Warn("answering code request", "partition", m.Partition, "err", err)
	}
}

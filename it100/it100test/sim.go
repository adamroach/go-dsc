// Package it100test provides a simulated IT-100 for tests.
//
// A [Sim] implements it100.Dialer. Each Dial returns one end of an in-memory
// pipe; the Sim plays the IT-100 on the other end. It acknowledges commands,
// answers status and label requests, arms and disarms partition 1, follows
// baud rate changes, and lets the test inject panel events.
//
//	sim := it100test.New()
//	c := it100.New(sim)
//	go c.Run(ctx)
//	sim.OpenZone(3) // the client receives protocol.ZoneOpen{Zone: 3}
//
// It works inside testing/synctest bubbles.
package it100test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"slices"
	"sync"

	"github.com/adamroach/go-dsc/protocol"
)

// DefaultAccessCode is the code a new Sim accepts.
const DefaultAccessCode = "1234"

// FirmwareVersion is the version a Sim reports.
const FirmwareVersion = "010102"

// Sim is a simulated IT-100 with one partition. The zero value is not
// usable; call New.
type Sim struct {
	mu           sync.Mutex
	baud         int // the module's speed
	accessCode   string
	labels       map[int]string
	openZones    map[int]bool
	armed        bool
	armMode      protocol.ArmMode
	unresponsive bool
	dialErr      error
	dials        int
	received     []protocol.Message
	onReceive    func(protocol.Message)
	cur          *session
}

// New returns a Sim at 9600 baud with partition 1 disarmed and ready, and
// access code DefaultAccessCode.
func New() *Sim {
	return &Sim{
		baud:       9600,
		accessCode: DefaultAccessCode,
		labels:     map[int]string{},
		openZones:  map[int]bool{},
	}
}

// Dial connects a new client, dropping any earlier connection. It
// implements it100.Dialer.
func (s *Sim) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dials++
	if s.dialErr != nil {
		return nil, s.dialErr
	}
	if s.cur != nil {
		s.cur.close()
	}
	client, panel := net.Pipe()
	sess := &session{sim: s, panel: panel}
	s.cur = sess
	go sess.serve()
	return &Conn{Conn: client, sess: sess}, nil
}

// Conn is the client's end of a simulated connection. Like a serial port,
// it has a speed: traffic is garbled unless it matches the Sim's.
type Conn struct {
	net.Conn
	sess *session
}

// SetBaud sets the client side's speed. It implements it100.BaudSetter.
func (c *Conn) SetBaud(bps int) error {
	c.sess.sim.mu.Lock()
	defer c.sess.sim.mu.Unlock()
	c.sess.clientBaud = bps
	return nil
}

// FlushInput does nothing: the pipe has no buffer. It implements
// it100.InputFlusher.
func (c *Conn) FlushInput() error { return nil }

type session struct {
	sim        *Sim
	panel      net.Conn
	clientBaud int // 0 until SetBaud: assume it matches
	writeMu    sync.Mutex
}

func (ss *session) close() { ss.panel.Close() }

// garbled reports whether the speeds differ. Call with sim.mu held.
func (ss *session) garbled() bool {
	return ss.clientBaud != 0 && ss.clientBaud != ss.sim.baud
}

func (ss *session) write(m protocol.Message) error {
	frame, err := protocol.Encode(m)
	if err != nil {
		return err
	}
	ss.sim.mu.Lock()
	if ss.garbled() {
		frame = []byte("\xf0\x0f\xaa\r\n")
	}
	ss.sim.mu.Unlock()
	ss.writeMu.Lock()
	defer ss.writeMu.Unlock()
	_, err = ss.panel.Write(frame)
	return err
}

func (ss *session) serve() {
	defer func() {
		ss.panel.Close()
		ss.sim.mu.Lock()
		if ss.sim.cur == ss {
			ss.sim.cur = nil // the client went away
		}
		ss.sim.mu.Unlock()
	}()
	sc := bufio.NewScanner(ss.panel)
	for sc.Scan() {
		ss.sim.mu.Lock()
		garbled, mute := ss.garbled(), ss.sim.unresponsive
		ss.sim.mu.Unlock()
		if garbled || mute {
			continue
		}
		m, err := protocol.Decode(sc.Bytes())
		if err != nil {
			if ss.write(protocol.CommandError{}) != nil {
				return
			}
			continue
		}
		if err := ss.handle(m); err != nil {
			return
		}
	}
}

// handle acknowledges m and acts on it.
func (ss *session) handle(m protocol.Message) error {
	s := ss.sim
	s.mu.Lock()
	s.received = append(s.received, m)
	f := s.onReceive
	s.mu.Unlock()
	if f != nil {
		f(m)
	}

	if err := ss.write(protocol.CommandAcknowledge{Command: m.Code()}); err != nil {
		return err
	}

	var replies []protocol.Message
	s.mu.Lock()
	switch m := m.(type) {
	case protocol.BaudRateChange:
		if bps := m.Rate.BitsPerSecond(); bps != 0 {
			s.baud = bps
		}
	case protocol.StatusRequest:
		replies = s.statusLocked()
	case protocol.LabelsRequest:
		for _, n := range slices.Sorted(maps.Keys(s.labels)) {
			replies = append(replies, protocol.BroadcastLabel{Label: n, Text: fmt.Sprintf("%-32s", s.labels[n])})
		}
	case protocol.PartitionArmAway:
		replies = s.armLocked(m.Partition, protocol.ArmedAway)
	case protocol.PartitionArmStay:
		replies = s.armLocked(m.Partition, protocol.ArmedStay)
	case protocol.PartitionArmNoEntryDelay:
		replies = s.armLocked(m.Partition, protocol.ArmedZeroEntryAway)
	case protocol.PartitionArmWithCode:
		if !s.codeOKLocked(string(m.AccessCode)) {
			replies = []protocol.Message{protocol.InvalidAccessCode{Partition: m.Partition}}
		} else {
			replies = s.armLocked(m.Partition, protocol.ArmedAway)
		}
	case protocol.PartitionDisarm:
		switch {
		case m.Partition != 1:
			replies = []protocol.Message{protocol.FunctionNotAvailable{Partition: m.Partition}}
		case !s.codeOKLocked(string(m.AccessCode)):
			replies = []protocol.Message{protocol.InvalidAccessCode{Partition: m.Partition}}
		default:
			s.armed = false
			replies = []protocol.Message{
				protocol.UserOpening{Partition: 1, User: 1},
				protocol.PartitionDisarmed{Partition: 1},
				s.readinessLocked(),
			}
		}
	}
	s.mu.Unlock()

	for _, r := range replies {
		if err := ss.write(r); err != nil {
			return err
		}
	}
	return nil
}

// codeOKLocked reports whether code matches the access code. Arm and disarm
// commands carry 6 digits, with 4-digit codes padded with "00".
func (s *Sim) codeOKLocked(code string) bool {
	return code == s.accessCode || (len(s.accessCode) == 4 && code == s.accessCode+"00")
}

func (s *Sim) readinessLocked() protocol.Message {
	if len(s.openZones) > 0 {
		return protocol.PartitionNotReady{Partition: 1}
	}
	return protocol.PartitionReady{Partition: 1}
}

// statusLocked answers StatusRequest in the order a real IT-100 does:
// version, keybus status, partition status, trouble LEDs, then all 64 zones.
func (s *Sim) statusLocked() []protocol.Message {
	out := []protocol.Message{
		protocol.SoftwareVersion{Version: FirmwareVersion},
		protocol.KeybusFaultRestore{},
	}
	if s.armed {
		out = append(out, protocol.PartitionArmed{Partition: 1, Mode: s.armMode})
	} else {
		out = append(out, s.readinessLocked())
	}
	out = append(out, protocol.TroubleLEDOff{Partition: 1})
	for z := 1; z <= 64; z++ {
		if s.openZones[z] {
			out = append(out, protocol.ZoneOpen{Zone: z})
		} else {
			out = append(out, protocol.ZoneRestored{Zone: z})
		}
	}
	return out
}

func (s *Sim) armLocked(p int, mode protocol.ArmMode) []protocol.Message {
	switch {
	case p != 1:
		return []protocol.Message{protocol.FunctionNotAvailable{Partition: p}}
	case s.armed || len(s.openZones) > 0:
		return []protocol.Message{protocol.FailToArm{Partition: 1}}
	}
	s.armed, s.armMode = true, mode
	return []protocol.Message{
		protocol.ExitDelayInProgress{Partition: 1},
		protocol.PartitionArmed{Partition: 1, Mode: mode},
	}
}

// ErrNotConnected is returned by methods that send to the client when no
// client is connected.
var ErrNotConnected = errors.New("it100test: no client connected")

// Send sends m to the connected client as if the panel had.
func (s *Sim) Send(m protocol.Message) error {
	s.mu.Lock()
	sess := s.cur
	s.mu.Unlock()
	if sess == nil {
		return ErrNotConnected
	}
	return sess.write(m)
}

// SendRaw writes b to the connected client unmodified, for testing how
// clients handle malformed input.
func (s *Sim) SendRaw(b []byte) error {
	s.mu.Lock()
	sess := s.cur
	s.mu.Unlock()
	if sess == nil {
		return ErrNotConnected
	}
	sess.writeMu.Lock()
	defer sess.writeMu.Unlock()
	_, err := sess.panel.Write(b)
	return err
}

// OpenZone marks zone z open and reports it, and partition 1's readiness,
// to the client.
func (s *Sim) OpenZone(z int) error {
	s.mu.Lock()
	s.openZones[z] = true
	ready := s.readinessLocked()
	s.mu.Unlock()
	if err := s.Send(protocol.ZoneOpen{Zone: z}); err != nil {
		return err
	}
	return s.Send(ready)
}

// CloseZone marks zone z closed and reports it, and partition 1's
// readiness, to the client.
func (s *Sim) CloseZone(z int) error {
	s.mu.Lock()
	delete(s.openZones, z)
	ready := s.readinessLocked()
	s.mu.Unlock()
	if err := s.Send(protocol.ZoneRestored{Zone: z}); err != nil {
		return err
	}
	return s.Send(ready)
}

// Disconnect drops the current connection, as if the cable were pulled.
func (s *Sim) Disconnect() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cur != nil {
		s.cur.close()
		s.cur = nil
	}
}

// SetBaud sets the module's speed.
func (s *Sim) SetBaud(bps int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.baud = bps
}

// Baud returns the module's speed.
func (s *Sim) Baud() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.baud
}

// SetLabel sets the text label n reports, as LabelsRequest returns it.
func (s *Sim) SetLabel(n int, text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.labels[n] = text
}

// SetAccessCode sets the code the Sim accepts.
func (s *Sim) SetAccessCode(code string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accessCode = code
}

// SetUnresponsive makes the Sim ignore everything the client sends.
func (s *Sim) SetUnresponsive(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unresponsive = on
}

// SetDialError makes Dial fail with err; nil makes it succeed again.
func (s *Sim) SetDialError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dialErr = err
}

// Dials returns how many times Dial has been called.
func (s *Sim) Dials() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dials
}

// Received returns every message the Sim has accepted from clients, oldest
// first. Garbled and ignored traffic isn't included.
func (s *Sim) Received() []protocol.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.received)
}

// OnReceive sets a function to call with each message the client sends,
// before the Sim answers it. It must not block or call the Sim.
func (s *Sim) OnReceive(f func(protocol.Message)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onReceive = f
}

// ClearReceived forgets the messages Received would return.
func (s *Sim) ClearReceived() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.received = nil
}

// Package transport opens connections to an IT-100: directly over a serial
// port, or over TCP through a serial-to-network bridge such as ser2net.
//
// Serial and TCP both have a Dial method matching it100.Dialer, so either can
// be passed to it100.New.
package transport

import (
	"context"
	"fmt"
	"io"
	"net"

	"go.bug.st/serial"
)

// DefaultBaud is the IT-100's factory speed.
const DefaultBaud = 9600

// Serial dials a local serial port.
type Serial struct {
	// Device is the port's path, such as /dev/ttyUSB0. Prefer a stable
	// /dev/serial/by-id/... path, which survives replugging into another USB
	// port.
	Device string
	// Baud is the speed to open the port at. Zero means DefaultBaud. The
	// it100 client can change the speed later (see it100.WithBaudRate).
	Baud int
}

// Dial opens the port at 8 data bits, no parity, 1 stop bit.
func (s Serial) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	baud := s.Baud
	if baud == 0 {
		baud = DefaultBaud
	}
	p, err := serial.Open(s.Device, mode(baud))
	if err != nil {
		return nil, fmt.Errorf("transport: opening %s: %w", s.Device, err)
	}
	return &SerialPort{port: p, device: s.Device}, nil
}

func mode(baud int) *serial.Mode {
	return &serial.Mode{BaudRate: baud, DataBits: 8, Parity: serial.NoParity, StopBits: serial.OneStopBit}
}

// SerialPort is an open serial port. Besides io.ReadWriteCloser, it
// implements it100.BaudSetter and it100.InputFlusher.
type SerialPort struct {
	port   serial.Port
	device string
}

func (p *SerialPort) Read(b []byte) (int, error)  { return p.port.Read(b) }
func (p *SerialPort) Write(b []byte) (int, error) { return p.port.Write(b) }

// Close closes the port. A Read blocked in another goroutine returns.
func (p *SerialPort) Close() error { return p.port.Close() }

// SetBaud changes the port's speed.
func (p *SerialPort) SetBaud(bps int) error {
	if err := p.port.SetMode(mode(bps)); err != nil {
		return fmt.Errorf("transport: setting %s to %d baud: %w", p.device, bps, err)
	}
	return nil
}

// FlushInput discards bytes received but not yet read.
func (p *SerialPort) FlushInput() error { return p.port.ResetInputBuffer() }

// TCP dials a serial-to-network bridge.
type TCP struct {
	// Addr is host:port.
	Addr string
}

// Dial connects to t.Addr.
func (t TCP) Dial(ctx context.Context) (io.ReadWriteCloser, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "tcp", t.Addr)
	if err != nil {
		return nil, fmt.Errorf("transport: %w", err)
	}
	return c, nil
}

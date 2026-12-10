package transport_test

import (
	"context"
	"io"
	"net"
	"testing"

	"github.com/adamroach/go-dsc/it100"
	"github.com/adamroach/go-dsc/transport"
)

// Both dialers satisfy it100's interfaces.
var (
	_ it100.Dialer       = transport.Serial{}
	_ it100.Dialer       = transport.TCP{}
	_ it100.BaudSetter   = (*transport.SerialPort)(nil)
	_ it100.InputFlusher = (*transport.SerialPort)(nil)
)

func TestTCP(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		io.WriteString(c, "00090\r\n")
	}()

	conn, err := transport.TCP{Addr: ln.Addr().String()}.Dial(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	buf := make([]byte, 7)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "00090\r\n" {
		t.Errorf("read %q, %v", buf, err)
	}
}

func TestSerialMissingDevice(t *testing.T) {
	_, err := transport.Serial{Device: "/dev/no-such-port"}.Dial(t.Context())
	if err == nil {
		t.Fatal("opened a missing device")
	}
}

func TestSerialCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (transport.Serial{Device: "/dev/null"}).Dial(ctx); err == nil {
		t.Fatal("dialed with a cancelled context")
	}
}

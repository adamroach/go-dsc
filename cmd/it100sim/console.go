package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/protocol"
)

const help = `Commands (zones are 1-64; the simulated panel has partition 1):
  open N...           open zones          close N...      close zones
  alarm N             zone N alarm, partition 1 in alarm
  restore N           zone N alarm restored
  tamper N [off]      zone tamper or its restore
  fault N [off]       zone fault or its restore
  trouble KIND [off]  ac, battery, bell, tlm or tamper; turns the trouble LED on
  lcd TEXT            show TEXT on the keypad display (32 characters)
  label N TEXT        set label N; sent when the client next asks for labels
  code CODE           change the access code
  send FRAME          send any message: code and data, no checksum (e.g. 6501)
  drop                disconnect the client, as if the cable were pulled
  mute on|off         stop or resume answering the client
  help                this list
  quit                stop (on stdin) or close this connection (--control)`

var errQuit = errors.New("quit")

type console struct {
	sim *it100test.Sim
}

type trouble struct{ on, off protocol.Message }

var troubles = map[string]trouble{
	"ac":      {protocol.PanelACTrouble{}, protocol.PanelACRestore{}},
	"battery": {protocol.PanelBatteryTrouble{}, protocol.PanelBatteryTroubleRestore{}},
	"bell":    {protocol.SystemBellTrouble{}, protocol.SystemBellTroubleRestore{}},
	"tlm":     {protocol.TLMLine1Trouble{}, protocol.TLMLine1TroubleRestore{}},
	"tamper":  {protocol.SystemTamper{}, protocol.SystemTamperRestore{}},
}

// exec runs one command line and returns its output, if any.
func (c *console) exec(line string) (string, error) {
	f := strings.Fields(line)
	if len(f) == 0 || strings.HasPrefix(f[0], "#") {
		return "", nil
	}
	cmd, args := strings.ToLower(f[0]), f[1:]
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), f[0]))

	off := len(args) == 2 && strings.EqualFold(args[1], "off")

	switch cmd {
	case "help", "?":
		return help, nil
	case "quit", "exit":
		return "", errQuit
	case "open", "close":
		if len(args) == 0 {
			return "", fmt.Errorf("usage: %s N...", cmd)
		}
		var zs []int
		for _, a := range args {
			z, err := zone(a)
			if err != nil {
				return "", err
			}
			zs = append(zs, z)
		}
		for _, z := range zs {
			var err error
			if cmd == "open" {
				err = c.sim.OpenZone(z)
			} else {
				err = c.sim.CloseZone(z)
			}
			if err != nil {
				return "", notConnected(err, " (the zone change is kept for the next status report)")
			}
		}
		return "", nil
	case "alarm", "restore":
		if len(args) != 1 {
			return "", fmt.Errorf("usage: %s N", cmd)
		}
		z, err := zone(args[0])
		if err != nil {
			return "", err
		}
		if cmd == "alarm" {
			return "", c.send(protocol.ZoneAlarm{Partition: 1, Zone: z}, protocol.PartitionInAlarm{Partition: 1})
		}
		return "", c.send(protocol.ZoneAlarmRestore{Partition: 1, Zone: z})
	case "tamper", "fault":
		if len(args) == 0 || len(args) > 2 || (len(args) == 2 && !off) {
			return "", fmt.Errorf("usage: %s N [off]", cmd)
		}
		z, err := zone(args[0])
		if err != nil {
			return "", err
		}
		switch {
		case cmd == "tamper" && !off:
			return "", c.send(protocol.ZoneTamper{Partition: 1, Zone: z})
		case cmd == "tamper":
			return "", c.send(protocol.ZoneTamperRestore{Partition: 1, Zone: z})
		case !off:
			return "", c.send(protocol.ZoneFault{Zone: z})
		default:
			return "", c.send(protocol.ZoneFaultRestore{Zone: z})
		}
	case "trouble":
		if len(args) == 0 || len(args) > 2 || (len(args) == 2 && !off) {
			return "", fmt.Errorf("usage: trouble ac|battery|bell|tlm|tamper [off]")
		}
		t, ok := troubles[strings.ToLower(args[0])]
		if !ok {
			return "", fmt.Errorf("trouble %q: must be ac, battery, bell, tlm or tamper", args[0])
		}
		if off {
			return "", c.send(t.off, protocol.TroubleLEDOff{Partition: 1})
		}
		return "", c.send(t.on, protocol.TroubleLEDOn{Partition: 1})
	case "lcd":
		text := rest
		if len(text) > 32 {
			return "", fmt.Errorf("the display has 32 characters; that has %d", len(text))
		}
		return "", c.send(protocol.LCDUpdate{Line: 0, Column: 0, Text: fmt.Sprintf("%-32s", text)})
	case "label":
		if len(args) < 2 {
			return "", fmt.Errorf("usage: label N TEXT")
		}
		n, err := strconv.Atoi(args[0])
		if err != nil || n < 1 || n > 255 {
			return "", fmt.Errorf("label %q: must be 1-255", args[0])
		}
		text := strings.TrimSpace(strings.TrimPrefix(rest, args[0]))
		if len(text) > 32 {
			return "", fmt.Errorf("labels have 32 characters; that has %d", len(text))
		}
		c.sim.SetLabel(n, text)
		return "", nil
	case "code":
		if len(args) != 1 || (len(args[0]) != 4 && len(args[0]) != 6) || strings.Trim(args[0], "0123456789") != "" {
			return "", fmt.Errorf("usage: code NNNN (4 or 6 digits)")
		}
		c.sim.SetAccessCode(args[0])
		return "", nil
	case "send":
		if len(args) != 1 {
			return "", fmt.Errorf("usage: send FRAME, e.g. send 6501")
		}
		frame := fmt.Appendf(nil, "%s%02X", args[0], protocol.Checksum([]byte(args[0])))
		m, err := protocol.Decode(frame)
		if err != nil {
			return "", err
		}
		return "", c.send(m)
	case "drop":
		c.sim.Disconnect()
		return "", nil
	case "mute":
		if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
			return "", fmt.Errorf("usage: mute on|off")
		}
		c.sim.SetUnresponsive(args[0] == "on")
		return "", nil
	}
	return "", fmt.Errorf("unknown command %q; try help", cmd)
}

func (c *console) send(ms ...protocol.Message) error {
	for _, m := range ms {
		if err := c.sim.Send(m); err != nil {
			return notConnected(err, "")
		}
	}
	return nil
}

// notConnected words the error for a missing client.
func notConnected(err error, note string) error {
	if errors.Is(err, it100test.ErrNotConnected) {
		return errors.New("no client is connected" + note)
	}
	return err
}

func zone(a string) (int, error) {
	z, err := strconv.Atoi(a)
	if err != nil || z < 1 || z > 64 {
		return 0, fmt.Errorf("zone %q: must be 1-64", a)
	}
	return z, nil
}

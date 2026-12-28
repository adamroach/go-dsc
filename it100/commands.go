package it100

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/adamroach/go-dsc/protocol"
)

// Each method sends one command and waits for the IT-100 to acknowledge it.
// An acknowledgement means the module accepted the command, not that the
// panel acted on it: watch for the resulting messages (PartitionArmed,
// InvalidAccessCode, ...) with OnMessage.

func checkPartition(p int) error {
	if p < 1 || p > 8 {
		return fmt.Errorf("it100: partition %d is outside 1-8", p)
	}
	return nil
}

// ArmAway arms partition p in away mode.
func (c *Client) ArmAway(ctx context.Context, p int) error {
	if err := checkPartition(p); err != nil {
		return err
	}
	return c.Send(ctx, protocol.PartitionArmAway{Partition: p})
}

// ArmStay arms partition p in stay mode.
func (c *Client) ArmStay(ctx context.Context, p int) error {
	if err := checkPartition(p); err != nil {
		return err
	}
	return c.Send(ctx, protocol.PartitionArmStay{Partition: p})
}

// ArmNoEntryDelay arms partition p with no entry delay.
func (c *Client) ArmNoEntryDelay(ctx context.Context, p int) error {
	if err := checkPartition(p); err != nil {
		return err
	}
	return c.Send(ctx, protocol.PartitionArmNoEntryDelay{Partition: p})
}

// sixDigitCode checks an access code and pads a 4-digit code to the 6
// digits that arm and disarm commands require ("1234" becomes "123400").
func sixDigitCode(code string) (protocol.AccessCode, error) {
	for i := range len(code) {
		if code[i] < '0' || code[i] > '9' {
			return "", fmt.Errorf("it100: access code must be digits")
		}
	}
	switch len(code) {
	case 4:
		return protocol.AccessCode(code + "00"), nil
	case 6:
		return protocol.AccessCode(code), nil
	}
	return "", fmt.Errorf("it100: access code must be 4 or 6 digits, not %d", len(code))
}

// ArmWithCode arms partition p in away mode with a 4- or 6-digit access
// code. The IT-100 answers SystemError 024 if the partition isn't ready.
func (c *Client) ArmWithCode(ctx context.Context, p int, code string) error {
	if err := checkPartition(p); err != nil {
		return err
	}
	six, err := sixDigitCode(code)
	if err != nil {
		return err
	}
	return c.Send(ctx, protocol.PartitionArmWithCode{Partition: p, AccessCode: six})
}

// Disarm disarms partition p, silencing any alarm, with a 4- or 6-digit
// access code. The IT-100 answers SystemError 023 if the partition isn't
// armed.
func (c *Client) Disarm(ctx context.Context, p int, code string) error {
	if err := checkPartition(p); err != nil {
		return err
	}
	six, err := sixDigitCode(code)
	if err != nil {
		return err
	}
	return c.Send(ctx, protocol.PartitionDisarm{Partition: p, AccessCode: six})
}

// Keypad keys for PressKeys and LongPress, besides 0-9, * and #.
const (
	KeyFire       = 'F' // [F] panic key
	KeyAuxiliary  = 'A' // [A] panic key
	KeyPanic      = 'P' // [P] panic key
	KeyLeft       = '<'
	KeyRight      = '>'
	KeyBothArrows = '='
	KeyBreak      = '^' // releases the previous key
	// Function keys 1-5 are 'a' to 'e'.
)

const validKeys = "0123456789*#FAPabcde<>=^"

// LongPressDuration is how long LongPress holds a key.
const LongPressDuration = 1500 * time.Millisecond

// PressKeys presses each key in keys on the virtual keypad and releases it
// with a break (^), as the IT-100 requires. Virtual keypad control must be
// on; it is off by default, so pass WithVirtualKeypad(true) to New.
// Sequences from concurrent calls don't mix. If ctx ends partway, the rest
// of the keys aren't pressed, but the current one is still released.
func (c *Client) PressKeys(ctx context.Context, keys string) error {
	if err := checkKeys(keys); err != nil {
		return err
	}
	unlock, err := c.lockKeys(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	for i := range len(keys) {
		if err := c.press(ctx, keys[i], 0); err != nil {
			return err
		}
	}
	return nil
}

// LongPress holds key for LongPressDuration, which some keypad functions
// need, then releases it.
func (c *Client) LongPress(ctx context.Context, key byte) error {
	if err := checkKeys(string(key)); err != nil {
		return err
	}
	unlock, err := c.lockKeys(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return c.press(ctx, key, LongPressDuration)
}

// lockKeys waits for other key sequences to finish.
func (c *Client) lockKeys(ctx context.Context) (unlock func(), err error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case c.keys <- struct{}{}:
		return func() { <-c.keys }, nil
	}
}

func checkKeys(keys string) error {
	for i := range len(keys) {
		if !strings.ContainsRune(validKeys, rune(keys[i])) {
			return fmt.Errorf("it100: %q is not a keypad key (want one of %s)", keys[i], validKeys)
		}
	}
	return nil
}

// releaseTimeout bounds sending the break after the caller has given up.
const releaseTimeout = 5 * time.Second

func (c *Client) press(ctx context.Context, key byte, hold time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := c.Send(ctx, protocol.KeyPressed{Key: key})
	if key == KeyBreak || errors.Is(err, ErrDisconnected) || errors.Is(err, ErrStopped) {
		return err
	}
	if err == nil && hold > 0 {
		select {
		case <-ctx.Done():
			err = ctx.Err()
		case <-time.After(hold):
		}
	}
	// Release the key even if ctx has ended or the press wasn't
	// acknowledged: the panel may have it, and would see it held down.
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	return cmp.Or(err, c.Send(rctx, protocol.KeyPressed{Key: KeyBreak}))
}

// Panic triggers a fire, ambulance or police panic alarm.
func (c *Client) Panic(ctx context.Context, t protocol.PanicType) error {
	return c.Send(ctx, protocol.TriggerPanicAlarm{Type: t})
}

// SetTime sets the panel clock to t's wall-clock time. Convert t to the
// panel's time zone first.
func (c *Client) SetTime(ctx context.Context, t time.Time) error {
	return c.Send(ctx, protocol.SetTimeAndDate{Time: protocol.PanelTimeOf(t)})
}

// CommandOutput activates command output (1-4) on partition p.
func (c *Client) CommandOutput(ctx context.Context, p, output int) error {
	if err := checkPartition(p); err != nil {
		return err
	}
	return c.Send(ctx, protocol.CommandOutputControl{Partition: p, Output: output})
}

// RequestStatus asks the panel to report every zone, partition and trouble.
func (c *Client) RequestStatus(ctx context.Context) error {
	return c.Send(ctx, protocol.StatusRequest{})
}

// RequestLabels asks the panel to broadcast every programmed label.
func (c *Client) RequestLabels(ctx context.Context) error {
	return c.Send(ctx, protocol.LabelsRequest{})
}

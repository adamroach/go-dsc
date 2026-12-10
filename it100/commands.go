package it100

import (
	"context"
	"fmt"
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

// ArmWithCode arms partition p with an access code.
func (c *Client) ArmWithCode(ctx context.Context, p int, code string) error {
	if err := checkPartition(p); err != nil {
		return err
	}
	return c.Send(ctx, protocol.PartitionArmWithCode{Partition: p, AccessCode: code})
}

// Disarm disarms partition p with an access code.
func (c *Client) Disarm(ctx context.Context, p int, code string) error {
	if err := checkPartition(p); err != nil {
		return err
	}
	return c.Send(ctx, protocol.PartitionDisarm{Partition: p, AccessCode: code})
}

// PressKeys sends keys to the virtual keypad, one KeyPressed per character:
// 0-9, *, #, F, A, P (fire, auxiliary, panic), a-e (function keys 1-5), <
// and > (arrows), = (both arrows) and ^ (break).
func (c *Client) PressKeys(ctx context.Context, keys string) error {
	for i := range len(keys) {
		if err := c.Send(ctx, protocol.KeyPressed{Key: keys[i]}); err != nil {
			return err
		}
	}
	return nil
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

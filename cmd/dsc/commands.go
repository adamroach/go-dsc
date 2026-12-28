package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	dscv1 "github.com/adamroach/go-dsc/api/dsc/v1"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

func newStatusCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show partitions, open zones and troubles",
		Args:  cobra.NoArgs,
		RunE: run(g, func(ctx context.Context, c *client) error {
			s, err := c.state(ctx)
			if err != nil {
				return err
			}
			w := c.out
			if g.json {
				return printJSON(w, s)
			}
			return printStatus(w, s)
		}),
	}
}

func printStatus(w io.Writer, s *dscv1.State) error {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if l := s.GetLink(); !l.GetConnected() {
		fmt.Fprintf(tw, "IT-100\tdisconnected%s\t%s\n", since(l.GetSince().AsTime()), l.GetError())
	}
	for _, p := range s.GetPartitions() {
		detail := ""
		if p.GetArmed() && p.GetLastUserName() != "" {
			detail = "by " + p.GetLastUserName()
		}
		if p.GetChanged() != nil {
			detail = strings.TrimSpace(detail + since(p.GetChanged().AsTime()))
		}
		if p.GetTrouble() {
			detail = strings.TrimSpace(detail + "  [trouble light]")
		}
		fmt.Fprintf(tw, "%d %s\t%s\t%s\n", p.GetNumber(), p.GetName(), partitionStatus(p.GetStatus()), detail)
	}
	tw.Flush()

	var open []string
	for _, z := range s.GetZones() {
		if z.GetOpen() || z.GetAlarm() {
			open = append(open, fmt.Sprintf("%s%s", z.GetName(), zoneFlags(z)))
		}
	}
	if len(open) > 0 {
		fmt.Fprintf(w, "\nOpen: %s\n", strings.Join(open, ", "))
	} else {
		fmt.Fprintln(w, "\nAll zones closed.")
	}
	for _, t := range s.GetTroubles().GetActive() {
		fmt.Fprintf(w, "Trouble: %s\n", t.GetTitle())
	}
	return nil
}

var statusText = map[dscv1.PartitionStatus]string{
	dscv1.PartitionStatus_PARTITION_STATUS_ALARM:                 "ALARM",
	dscv1.PartitionStatus_PARTITION_STATUS_ENTRY_DELAY:           "entry delay",
	dscv1.PartitionStatus_PARTITION_STATUS_EXIT_DELAY:            "exit delay",
	dscv1.PartitionStatus_PARTITION_STATUS_ARMED_AWAY:            "armed away",
	dscv1.PartitionStatus_PARTITION_STATUS_ARMED_STAY:            "armed stay",
	dscv1.PartitionStatus_PARTITION_STATUS_ARMED_ZERO_ENTRY_AWAY: "armed away (instant)",
	dscv1.PartitionStatus_PARTITION_STATUS_ARMED_ZERO_ENTRY_STAY: "armed stay (instant)",
	dscv1.PartitionStatus_PARTITION_STATUS_READY:                 "ready",
	dscv1.PartitionStatus_PARTITION_STATUS_READY_TO_FORCE_ARM:    "ready to force arm",
	dscv1.PartitionStatus_PARTITION_STATUS_NOT_READY:             "not ready",
}

func partitionStatus(s dscv1.PartitionStatus) string {
	if t, ok := statusText[s]; ok {
		return t
	}
	return s.String()
}

func zoneFlags(z *dscv1.Zone) string {
	var f []string
	if z.GetAlarm() {
		f = append(f, "ALARM")
	}
	if z.GetTamper() {
		f = append(f, "tamper")
	}
	if z.GetFault() {
		f = append(f, "fault")
	}
	if z.GetLowBattery() {
		f = append(f, "low battery")
	}
	if len(f) == 0 {
		return ""
	}
	return " (" + strings.Join(f, ", ") + ")"
}

func since(t time.Time) string {
	if t.IsZero() || t.Unix() == 0 {
		return ""
	}
	d := time.Since(t).Round(time.Second)
	switch {
	case d < time.Minute:
		return " just now"
	case d < time.Hour:
		return fmt.Sprintf(" %d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf(" %.0f h ago", d.Hours())
	}
	return " since " + t.Local().Format("Jan 2 15:04")
}

func newZonesCmd(g *globals) *cobra.Command {
	var all, openOnly bool
	cmd := &cobra.Command{
		Use:   "zones",
		Short: "List zones (named or open ones; --all for every zone)",
		Args:  cobra.NoArgs,
		RunE: run(g, func(ctx context.Context, c *client) error {
			s, err := c.state(ctx)
			if err != nil {
				return err
			}
			anyNamed := false
			for _, z := range s.GetZones() {
				anyNamed = anyNamed || z.GetNamed()
			}
			tw := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
			defer tw.Flush()
			for _, z := range s.GetZones() {
				notable := z.GetOpen() || z.GetAlarm() || z.GetTamper() || z.GetFault() || z.GetLowBattery()
				switch {
				case openOnly && !z.GetOpen() && !z.GetAlarm():
					continue
				case !all && anyNamed && !z.GetNamed() && !notable:
					continue
				case !z.GetSeen() && !z.GetNamed():
					continue
				}
				if g.json {
					if err := printJSON(c.out, z); err != nil {
						return err
					}
					continue
				}
				state := "closed"
				switch {
				case !z.GetSeen():
					state = "not reported"
				case z.GetOpen():
					state = "OPEN"
				}
				line := fmt.Sprintf("%2d\t%s\t%s%s", z.GetNumber(), z.GetName(), state, zoneFlags(z))
				if when := strings.TrimSpace(since(z.GetChanged().AsTime())); when != "" {
					line += "\t" + when
				}
				fmt.Fprintln(tw, line)
			}
			return nil
		}),
	}
	cmd.Flags().BoolVar(&all, "all", false, "include unnamed zones")
	cmd.Flags().BoolVar(&openOnly, "open", false, "only open zones")
	return cmd
}

func newActivityCmd(g *globals) *cobra.Command {
	var n int
	cmd := &cobra.Command{
		Use:   "activity",
		Short: "Show recent events",
		Args:  cobra.NoArgs,
		RunE: run(g, func(ctx context.Context, c *client) error {
			rctx, cancel := c.ctx(ctx)
			defer cancel()
			r, err := c.ListActivity(rctx, &dscv1.ListActivityRequest{})
			if err != nil {
				return err
			}
			acts := r.GetActivities()
			if n > 0 && len(acts) > n {
				acts = acts[len(acts)-n:]
			}
			for _, a := range acts {
				if g.json {
					if err := printJSON(c.out, a); err != nil {
						return err
					}
				} else {
					printActivity(c.out, a)
				}
			}
			return nil
		}),
	}
	cmd.Flags().IntVarP(&n, "number", "n", 20, "how many events; 0 for all dscd has")
	return cmd
}

func printActivity(w io.Writer, a *dscv1.Activity) {
	mark := " "
	switch a.GetSeverity() {
	case dscv1.Severity_SEVERITY_ALARM:
		mark = "!"
	case dscv1.Severity_SEVERITY_TROUBLE:
		mark = "*"
	}
	t := a.GetTime().AsTime().Local()
	layout := "15:04:05"
	if !sameDay(t, time.Now()) {
		layout = "Jan 2 15:04:05"
	}
	fmt.Fprintf(w, "%s %s %s\n", t.Format(layout), mark, describe(a))
}

func sameDay(a, b time.Time) bool {
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}

func newWatchCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "watch",
		Short: "Print events as they happen (--json for every update)",
		Long: `Print events as they happen until interrupted. With --json, print every
update from dscd's stream as one JSON object per line: the full state
first, then zone, partition, keypad, troubles, link and activity changes.`,
		Args: cobra.NoArgs,
		RunE: run(g, func(ctx context.Context, c *client) error {
			stream, err := c.WatchEvents(c.stream(ctx), &dscv1.WatchEventsRequest{})
			if err != nil {
				return err
			}
			for {
				m, err := stream.Recv()
				if err != nil {
					if ctx.Err() != nil {
						return nil // interrupted
					}
					return err
				}
				switch {
				case g.json:
					if err := printJSON(c.out, m); err != nil {
						return err
					}
				case m.GetState() != nil:
					printStatus(c.out, m.GetState())
					fmt.Fprintln(c.out, "\nWatching; press Ctrl-C to stop.")
				case m.GetActivity() != nil:
					printActivity(c.out, m.GetActivity())
				}
			}
		}),
	}
}

var armModes = map[string]dscv1.ArmMode{
	"away":  dscv1.ArmMode_ARM_MODE_AWAY,
	"stay":  dscv1.ArmMode_ARM_MODE_STAY,
	"night": dscv1.ArmMode_ARM_MODE_NIGHT,
}

func newArmCmd(g *globals) *cobra.Command {
	var codeFile string
	cmd := &cobra.Command{
		Use:   "arm <partition> [away|stay|night]",
		Short: "Arm a partition (away by default)",
		Long: `Arm a partition. Away arms everything and starts the exit delay; stay
leaves interior zones off; night is stay with no entry delay.

The panel arms without a code if quick arming is on, or asks dscd for its
configured code. --code-file arms away with the code in that file.`,
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode := dscv1.ArmMode_ARM_MODE_AWAY
			if len(args) == 2 {
				m, ok := armModes[strings.ToLower(args[1])]
				if !ok {
					return fmt.Errorf("mode must be away, stay or night")
				}
				mode = m
			}
			return run(g, func(ctx context.Context, c *client) error {
				p, err := c.partition(ctx, args[0])
				if err != nil {
					return err
				}
				code := ""
				if codeFile != "" {
					if code, err = readCode(cmd, codeFile); err != nil {
						return err
					}
				}
				return c.commandAndWait(ctx, p, "arming", func(p *dscv1.Partition) bool { return p.GetArmed() || p.GetExitDelay() }, func(ctx context.Context) error {
					_, err := c.Arm(ctx, &dscv1.ArmRequest{Partition: p.GetNumber(), Mode: mode, Code: code})
					return err
				})
			})(cmd, args)
		},
	}
	cmd.Flags().StringVar(&codeFile, "code-file", "", "file holding an access code to arm with")
	return cmd
}

func newDisarmCmd(g *globals) *cobra.Command {
	var codeFile string
	cmd := &cobra.Command{
		Use:   "disarm <partition>",
		Short: "Disarm a partition",
		Long: `Disarm a partition. The access code is read from --code-file, or from the
terminal without echo, or as one line from stdin. It is never taken as an
argument, where other users and shell history could see it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(g, func(ctx context.Context, c *client) error {
				p, err := c.partition(ctx, args[0])
				if err != nil {
					return err
				}
				code, err := readCode(cmd, codeFile)
				if err != nil {
					return err
				}
				return c.commandAndWait(ctx, p, "disarming", func(p *dscv1.Partition) bool { return !p.GetArmed() && !p.GetAlarm() && !p.GetExitDelay() }, func(ctx context.Context) error {
					_, err := c.Disarm(ctx, &dscv1.DisarmRequest{Partition: p.GetNumber(), Code: code})
					return err
				})
			})(cmd, args)
		},
	}
	cmd.Flags().StringVar(&codeFile, "code-file", "", "file holding the access code")
	return cmd
}

// commandAndWait sends an arm or disarm command and reports the panel's
// answer: success, an invalid code, or a refusal. The IT-100 acknowledges
// commands before the panel acts on them, so watching for the result is
// the only way to know it. The watch starts before the command, so a quick
// answer isn't missed.
func (c *client) commandAndWait(parent context.Context, p *dscv1.Partition, doing string, done func(*dscv1.Partition) bool, send func(context.Context) error) error {
	ctx, cancel := context.WithCancel(c.stream(parent))
	defer cancel()
	stream, err := c.WatchEvents(ctx, &dscv1.WatchEventsRequest{})
	if err != nil {
		return err
	}
	if _, err := stream.Recv(); err != nil { // the initial state
		return err
	}
	rctx, rcancel := c.ctx(parent)
	err = send(rctx)
	rcancel()
	if err != nil {
		return err
	}
	timer := time.AfterFunc(5*time.Second, cancel)
	defer timer.Stop()
	// The panel reports a change in steps (disarmed, then ready), so once
	// the goal is reached, wait briefly for it to settle.
	var final *dscv1.Partition
	reached := func(q *dscv1.Partition) {
		if final == nil {
			timer.Reset(400 * time.Millisecond)
		}
		final = q
	}
	for {
		m, err := stream.Recv()
		if err != nil {
			if parent.Err() != nil {
				return parent.Err()
			}
			if final != nil {
				fmt.Fprintf(c.out, "%s: %s\n", final.GetName(), partitionStatus(final.GetStatus()))
				return nil
			}
			fmt.Fprintf(c.out, "%s %s: sent, but the panel hasn't confirmed yet\n", strings.ToUpper(doing[:1])+doing[1:], p.GetName())
			return nil
		}
		if s := m.GetState(); s != nil { // resent after a gap
			for _, q := range s.GetPartitions() {
				if q.GetNumber() == p.GetNumber() && (final != nil || done(q)) {
					reached(q)
				}
			}
		}
		if q := m.GetPartition(); q.GetNumber() == p.GetNumber() && (final != nil || done(q)) {
			reached(q)
		}
		if a := m.GetActivity(); a != nil && (a.GetPartition() == p.GetNumber() || a.GetPartition() == 0) {
			switch a.GetEvent() {
			case "system_error":
				return fmt.Errorf("%s: the IT-100 refused: %s", p.GetName(), a.GetFields()["Error"])
			case "invalid_access_code":
				return fmt.Errorf("%s: the panel rejected the access code", p.GetName())
			case "fail_to_arm":
				return fmt.Errorf("%s: the panel failed to arm (are zones open?)", p.GetName())
			case "function_not_available":
				return fmt.Errorf("%s: the panel says that isn't available now", p.GetName())
			case "keypad_lockout":
				return fmt.Errorf("%s: the keypad is locked out after too many wrong codes", p.GetName())
			}
		}
	}
}

func newKeysCmd(g *globals) *cobra.Command {
	var hold bool
	cmd := &cobra.Command{
		Use:   "keys <keys>",
		Short: "Press keys on the virtual keypad",
		Long: `Press keys on the virtual keypad, in order: 0-9 * # F A P (panic keys),
a-e (function keys 1-5), < > (arrows) and = (both arrows). --hold holds a
single key for a long press. For example: dsc keys '*4' toggles door chime.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return run(g, func(ctx context.Context, c *client) error {
				rctx, cancel := c.ctx(ctx)
				defer cancel()
				_, err := c.PressKeys(rctx, &dscv1.PressKeysRequest{Keys: args[0], Hold: hold})
				return err
			})(cmd, args)
		},
	}
	cmd.Flags().BoolVar(&hold, "hold", false, "hold the key (one key only)")
	return cmd
}

var panicTypes = map[string]dscv1.PanicType{
	"fire":      dscv1.PanicType_PANIC_TYPE_FIRE,
	"ambulance": dscv1.PanicType_PANIC_TYPE_AMBULANCE,
	"medical":   dscv1.PanicType_PANIC_TYPE_AMBULANCE,
	"police":    dscv1.PanicType_PANIC_TYPE_POLICE,
}

func newPanicCmd(g *globals) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "panic <fire|ambulance|police>",
		Short: "Raise a panic alarm",
		Long: `Raise a fire, ambulance (medical) or police panic alarm, as the keypad's
F, A and P keys do. This sounds the alarm and may dispatch help. It asks
for confirmation on a terminal; elsewhere it needs --yes.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			kind := strings.ToLower(args[0])
			t, ok := panicTypes[kind]
			if !ok {
				return fmt.Errorf("type must be fire, ambulance or police")
			}
			if !yes {
				f, isFile := cmd.InOrStdin().(*os.File)
				if !isFile || !term.IsTerminal(int(f.Fd())) {
					return fmt.Errorf("refusing to raise a %s panic alarm without --yes", kind)
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "This raises a %s panic alarm. Type %q to confirm: ", kind, kind)
				var answer string
				fmt.Fscanln(f, &answer)
				if !strings.EqualFold(strings.TrimSpace(answer), kind) {
					return fmt.Errorf("not confirmed")
				}
			}
			return run(g, func(ctx context.Context, c *client) error {
				rctx, cancel := c.ctx(ctx)
				defer cancel()
				if _, err := c.Panic(rctx, &dscv1.PanicRequest{Type: t}); err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "%s panic alarm sent\n", strings.ToUpper(kind[:1])+kind[1:])
				return nil
			})(cmd, args)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "don't ask for confirmation")
	return cmd
}

func newOutputCmd(g *globals) *cobra.Command {
	return &cobra.Command{
		Use:   "output <partition> <1-4>",
		Short: "Activate a command output (PGM)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			o, err := strconv.Atoi(args[1])
			if err != nil {
				return fmt.Errorf("output must be 1-4")
			}
			return run(g, func(ctx context.Context, c *client) error {
				p, err := c.partition(ctx, args[0])
				if err != nil {
					return err
				}
				rctx, cancel := c.ctx(ctx)
				defer cancel()
				_, err = c.TriggerOutput(rctx, &dscv1.TriggerOutputRequest{Partition: p.GetNumber(), Output: int32(o)})
				return err
			})(cmd, args)
		},
	}
}

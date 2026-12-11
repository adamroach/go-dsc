package mcpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/internal/view"
	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Tool inputs. A `jsonschema` tag is the property's description.

type noArgs struct{}

type zonesArgs struct {
	Filter string `json:"filter,omitempty" jsonschema:"which zones: named (the default: named zones, or every reported zone if none is named), open, attention (alarm, tamper, fault or low battery) or all (all 64)"`
}

type zoneArgs struct {
	Zone any `json:"zone" jsonschema:"the zone's number (1-64) or name"`
}

type activityArgs struct {
	Limit int `json:"limit,omitempty" jsonschema:"how many events, newest first (default 20, at most 200)"`
	Zone  any `json:"zone,omitempty" jsonschema:"only events for this zone, by number or name"`
}

type armArgs struct {
	Partition any    `json:"partition" jsonschema:"the partition's number or name"`
	Mode      string `json:"mode" jsonschema:"away (nobody home), stay (people home: interior motion sensors off) or night (stay with no entry delay)"`
}

type disarmArgs struct {
	Partition any    `json:"partition" jsonschema:"the partition's number or name"`
	Code      string `json:"code" jsonschema:"the user's 4- or 6-digit access code; ask the user for it, never guess"`
}

type outputArgs struct {
	Partition any `json:"partition" jsonschema:"the partition's number or name"`
	Output    int `json:"output" jsonschema:"the command output, 1-4"`
}

// Tool outputs. They reuse view's JSON model.

// Status is get_status's answer.
type Status struct {
	// Summary is the status in a few sentences.
	Summary   string `json:"summary"`
	Time      string `json:"time"`
	Connected bool   `json:"connected"`
	LinkError string `json:"link_error,omitempty"`
	// Partitions are the partitions the panel has reported.
	Partitions []view.Partition `json:"partitions"`
	OpenZones  []view.Zone      `json:"open_zones"`
	// AttentionZones are in alarm, tampered, faulted or low on battery.
	AttentionZones []view.Zone    `json:"attention_zones"`
	Troubles       []view.Trouble `json:"troubles"`
}

// ZoneList is list_zones's answer.
type ZoneList struct {
	Zones []view.Zone `json:"zones"`
}

// PartitionList is list_partitions's answer.
type PartitionList struct {
	Partitions []view.Partition `json:"partitions"`
}

// ActivityList is get_activity's answer.
type ActivityList struct {
	Activity []view.Activity `json:"activity"`
}

// CommandResult is the answer of arm, disarm and trigger_output.
type CommandResult struct {
	// Result says what happened, in a sentence.
	Result string `json:"result"`
	// Confirmed reports whether the panel reported the expected change.
	Confirmed bool            `json:"confirmed"`
	Partition *view.Partition `json:"partition,omitempty"`
}

var (
	readOnly    = &mcp.ToolAnnotations{ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: new(false)}
	destructive = &mcp.ToolAnnotations{DestructiveHint: new(true), OpenWorldHint: new(true)}
)

func (s *Server) addTools() {
	addTool(s, &mcp.Tool{Name: "get_status", Title: "Alarm status", Annotations: readOnly,
		Description: "The panel at a glance: whether dscd can reach it, each partition's state (ready, armed, alarm), open zones, zones needing attention, and troubles. Call this first."},
		s.getStatus)
	addTool(s, &mcp.Tool{Name: "list_zones", Title: "List zones", Annotations: readOnly,
		Description: "Zones with their state: open, alarm, tamper, fault, low battery, and when they last opened or closed."},
		s.listZones)
	addTool(s, &mcp.Tool{Name: "get_zone", Title: "Get a zone", Annotations: readOnly,
		Description: "One zone's state, by number or name."},
		s.getZone)
	addTool(s, &mcp.Tool{Name: "list_partitions", Title: "List partitions", Annotations: readOnly,
		Description: "Each partition's state: ready, armed and how, alarm, entry or exit delay, and who last armed or disarmed it and when."},
		s.listPartitions)
	addTool(s, &mcp.Tool{Name: "get_activity", Title: "Recent activity", Annotations: readOnly,
		Description: "Recent events (zones opening and closing, arming, disarming, alarms, troubles), newest first."},
		s.getActivity)
	addTool(s, &mcp.Tool{Name: "get_keypad", Title: "Keypad display", Annotations: readOnly,
		Description: "What the keypad shows: its two LCD lines and its LEDs (ready, armed, trouble, ...)."},
		s.getKeypad)
	if !s.opts.Commands {
		return
	}
	addTool(s, &mcp.Tool{Name: "arm", Title: "Arm a partition", Annotations: destructive,
		Description: "Arm a partition and report what the panel did. Confirm with the user first. Arming fails if zones are open."},
		s.arm)
	addTool(s, &mcp.Tool{Name: "disarm", Title: "Disarm a partition", Annotations: destructive,
		Description: "Disarm a partition (this also silences an alarm) and report what the panel did. Needs the user's access code: ask for it, never guess. Confirm with the user first."},
		s.disarm)
	addTool(s, &mcp.Tool{Name: "trigger_output", Title: "Trigger a command output", Annotations: destructive,
		Description: "Activate one of a partition's command outputs (1-4), which an installer may have wired to a garage door, lights or a siren. Confirm with the user first."},
		s.triggerOutput)
}

// addTool registers a typed tool, with an output schema that knows how
// view's types marshal.
func addTool[In, Out any](s *Server, t *mcp.Tool, h mcp.ToolHandlerFor[In, Out]) {
	schema, err := jsonschema.For[Out](schemaOptions)
	if err != nil {
		panic(fmt.Sprintf("mcpapi: output schema for %s: %v", t.Name, err))
	}
	t.OutputSchema = schema
	mcp.AddTool(s.mcp, t, h)
}

// schemaOptions describes types whose JSON differs from their Go kind.
var schemaOptions = &jsonschema.ForOptions{TypeSchemas: map[reflect.Type]*jsonschema.Schema{
	reflect.TypeFor[eventbus.Severity](): {Type: "string", Enum: []any{"debug", "info", "trouble", "alarm"}},
}}

func marshal(v any) ([]byte, error) { return json.Marshal(v) }

// Read tools.

func (s *Server) getStatus(_ context.Context, _ *mcp.CallToolRequest, _ noArgs) (*mcp.CallToolResult, Status, error) {
	st := s.view.State()
	out := Status{
		Time:           st.Time.Format(time.RFC3339),
		Connected:      st.Link.Connected,
		LinkError:      st.Link.Error,
		Partitions:     st.Partitions,
		OpenZones:      []view.Zone{},
		AttentionZones: []view.Zone{},
		Troubles:       st.Troubles.Active,
	}
	if out.Troubles == nil {
		out.Troubles = []view.Trouble{}
	}
	for _, z := range st.Zones {
		if z.Open {
			out.OpenZones = append(out.OpenZones, z)
		}
		if needsAttention(z) {
			out.AttentionZones = append(out.AttentionZones, z)
		}
	}
	out.Summary = summary(out)
	return nil, out, nil
}

func summary(s Status) string {
	var b strings.Builder
	if !s.Connected {
		b.WriteString("dscd can't reach the panel (the IT-100 is disconnected); the state below may be stale. ")
	}
	for _, p := range s.Partitions {
		fmt.Fprintf(&b, "%s: %s. ", p.Name, strings.ReplaceAll(p.Status, "_", " "))
	}
	names := func(zs []view.Zone) string {
		var n []string
		for _, z := range zs {
			n = append(n, z.Name)
		}
		return strings.Join(n, ", ")
	}
	switch len(s.OpenZones) {
	case 0:
		b.WriteString("All zones are closed. ")
	case 1:
		fmt.Fprintf(&b, "1 zone open: %s. ", names(s.OpenZones))
	default:
		fmt.Fprintf(&b, "%d zones open: %s. ", len(s.OpenZones), names(s.OpenZones))
	}
	if len(s.AttentionZones) > 0 {
		fmt.Fprintf(&b, "Needing attention: %s. ", names(s.AttentionZones))
	}
	if len(s.Troubles) == 0 {
		b.WriteString("No troubles.")
	} else {
		var t []string
		for _, tr := range s.Troubles {
			t = append(t, tr.Title)
		}
		fmt.Fprintf(&b, "Troubles: %s.", strings.Join(t, ", "))
	}
	return b.String()
}

func needsAttention(z view.Zone) bool { return z.Alarm || z.Tamper || z.Fault || z.LowBattery }

func (s *Server) listZones(_ context.Context, _ *mcp.CallToolRequest, in zonesArgs) (*mcp.CallToolResult, ZoneList, error) {
	zones := s.view.State().Zones
	var keep func(view.Zone) bool
	switch in.Filter {
	case "", "named":
		if slices.ContainsFunc(zones, func(z view.Zone) bool { return z.Named }) {
			keep = func(z view.Zone) bool { return z.Named }
		} else {
			keep = func(z view.Zone) bool { return z.Seen }
		}
	case "open":
		keep = func(z view.Zone) bool { return z.Open || z.Alarm }
	case "attention":
		keep = needsAttention
	case "all":
		keep = func(view.Zone) bool { return true }
	default:
		return nil, ZoneList{}, fmt.Errorf("filter must be named, open, attention or all")
	}
	out := ZoneList{Zones: []view.Zone{}}
	for _, z := range zones {
		if keep(z) {
			out.Zones = append(out.Zones, z)
		}
	}
	return nil, out, nil
}

func (s *Server) getZone(_ context.Context, _ *mcp.CallToolRequest, in zoneArgs) (*mcp.CallToolResult, view.Zone, error) {
	n, err := s.zoneNumber(in.Zone)
	if err != nil {
		return nil, view.Zone{}, err
	}
	z, err := s.view.Zone(n)
	return nil, z, err
}

func (s *Server) listPartitions(context.Context, *mcp.CallToolRequest, noArgs) (*mcp.CallToolResult, PartitionList, error) {
	return nil, PartitionList{Partitions: s.view.State().Partitions}, nil
}

func (s *Server) getActivity(_ context.Context, _ *mcp.CallToolRequest, in activityArgs) (*mcp.CallToolResult, ActivityList, error) {
	limit := in.Limit
	switch {
	case limit == 0:
		limit = 20
	case limit < 0 || limit > 200:
		return nil, ActivityList{}, fmt.Errorf("limit must be 1-200")
	}
	zone := 0
	if in.Zone != nil {
		var err error
		if zone, err = s.zoneNumber(in.Zone); err != nil {
			return nil, ActivityList{}, err
		}
	}
	all := s.view.Activity() // oldest first
	out := ActivityList{Activity: []view.Activity{}}
	for i := len(all) - 1; i >= 0 && len(out.Activity) < limit; i-- {
		if zone == 0 || all[i].Zone == zone {
			out.Activity = append(out.Activity, all[i])
		}
	}
	return nil, out, nil
}

func (s *Server) getKeypad(context.Context, *mcp.CallToolRequest, noArgs) (*mcp.CallToolResult, view.Keypad, error) {
	return nil, s.view.Keypad(), nil
}

// Command tools.

func (s *Server) arm(ctx context.Context, req *mcp.CallToolRequest, in armArgs) (*mcp.CallToolResult, CommandResult, error) {
	p, err := s.partitionNumber(in.Partition)
	if err != nil {
		return nil, CommandResult{}, err
	}
	if in.Mode == "" {
		return nil, CommandResult{}, fmt.Errorf("mode must be away, stay or night")
	}
	o, err := s.view.ArmAndWait(view.WithCaller(ctx, caller(req)), p, in.Mode, "")
	if err != nil {
		return nil, CommandResult{}, err
	}
	return commandResult(o, "arming")
}

func (s *Server) disarm(ctx context.Context, req *mcp.CallToolRequest, in disarmArgs) (*mcp.CallToolResult, CommandResult, error) {
	p, err := s.partitionNumber(in.Partition)
	if err != nil {
		return nil, CommandResult{}, err
	}
	o, err := s.view.DisarmAndWait(view.WithCaller(ctx, caller(req)), p, in.Code)
	if err != nil {
		return nil, CommandResult{}, err
	}
	return commandResult(o, "disarming")
}

func commandResult(o view.Outcome, doing string) (*mcp.CallToolResult, CommandResult, error) {
	p := o.Partition
	out := CommandResult{Confirmed: o.Confirmed, Partition: &p}
	if o.Confirmed {
		out.Result = fmt.Sprintf("%s is now %s.", p.Name, strings.ReplaceAll(p.Status, "_", " "))
	} else {
		out.Result = fmt.Sprintf("The panel acknowledged %s %s but hasn't reported a change yet; it is %s. Check again with get_status.",
			doing, p.Name, strings.ReplaceAll(p.Status, "_", " "))
	}
	return text(out.Result), out, nil
}

func (s *Server) triggerOutput(ctx context.Context, req *mcp.CallToolRequest, in outputArgs) (*mcp.CallToolResult, CommandResult, error) {
	p, err := s.partitionNumber(in.Partition)
	if err != nil {
		return nil, CommandResult{}, err
	}
	if err := s.view.TriggerOutput(view.WithCaller(ctx, caller(req)), p, in.Output); err != nil {
		return nil, CommandResult{}, err
	}
	out := CommandResult{Result: fmt.Sprintf("Command output %d triggered on partition %d.", in.Output, p), Confirmed: true}
	return text(out.Result), out, nil
}

func text(s string) *mcp.CallToolResult {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: s}}}
}

// Names and numbers.

// number reads a number given as a JSON number or a numeric string.
func number(v any) (int, bool) {
	switch v := v.(type) {
	case float64:
		if v == float64(int(v)) {
			return int(v), true
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n, true
		}
	}
	return 0, false
}

func (s *Server) zoneNumber(v any) (int, error) {
	if n, ok := number(v); ok {
		return n, nil
	}
	name, _ := v.(string)
	for _, z := range s.view.State().Zones {
		if name != "" && strings.EqualFold(z.Name, strings.TrimSpace(name)) {
			return z.Number, nil
		}
	}
	return 0, &view.Error{Kind: view.NotFound, Msg: fmt.Sprintf("no zone named %q; list_zones shows the names", name)}
}

func (s *Server) partitionNumber(v any) (int, error) {
	if n, ok := number(v); ok {
		return n, nil
	}
	name, _ := v.(string)
	for _, p := range s.view.State().Partitions {
		if name != "" && strings.EqualFold(p.Name, strings.TrimSpace(name)) {
			return p.Number, nil
		}
	}
	return 0, &view.Error{Kind: view.NotFound, Msg: fmt.Sprintf("no partition named %q; list_partitions shows the names", name)}
}

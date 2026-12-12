package hooks

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"github.com/adamroach/go-dsc/internal/config"
	"github.com/adamroach/go-dsc/internal/eventbus"
	"github.com/adamroach/go-dsc/panel"
	"go.uber.org/zap"
)

// LinkSettle is how long after the IT-100 connects the left-open timers
// wait before firing, so the status report can first say which zones
// closed while the link was down.
const LinkSettle = 30 * time.Second

// LeftOpen raises zone_left_open events for zones that stay open, on the
// schedules (after, repeat) of the hooks that ask for them. It follows the
// panel through the event bus and publishes its events back to it, so they
// reach hooks, logs and the activity feed like any other event.
//
// A schedule's times count from when the zone opened, so they hold across
// restarts when the panel's state is saved. Times that passed before dscd
// saw the zone open don't fire (a restart doesn't repeat alerts). While
// the IT-100 is disconnected, and for LinkSettle after it reconnects,
// nothing fires; a time that passed meanwhile fires late, once.
type LeftOpen struct {
	log     *zap.Logger
	publish func(eventbus.Event)
	hooks   atomic.Pointer[config.Hooks]
	reload  chan struct{}
}

// NewLeftOpen returns a LeftOpen for cfg's zone_left_open hooks that
// publishes its events with publish.
func NewLeftOpen(cfg config.Hooks, publish func(eventbus.Event), log *zap.Logger) *LeftOpen {
	l := &LeftOpen{log: log, publish: publish, reload: make(chan struct{}, 1)}
	l.hooks.Store(&cfg)
	return l
}

// SetConfig replaces the hooks, e.g. after a config reload. Zones already
// open keep their opening time; a new schedule's times that have already
// passed don't fire.
func (l *LeftOpen) SetConfig(cfg config.Hooks) {
	l.hooks.Store(&cfg)
	select {
	case l.reload <- struct{}{}:
	default:
	}
}

// schedule is one distinct (after, repeat) pair, with the zone filters of
// the hooks that use it.
type schedule struct {
	after, repeat time.Duration
	filters       []config.Filter
}

func (s schedule) wants(zone int) bool {
	return slices.ContainsFunc(s.filters, func(f config.Filter) bool { return f.ZoneOK(zone) })
}

// next returns the schedule's first time after t for a zone open since
// since, and whether there is one.
func (s schedule) next(since, t time.Time) (time.Time, bool) {
	due := since.Add(s.after)
	if due.After(t) {
		return due, true
	}
	if s.repeat <= 0 {
		return time.Time{}, false
	}
	n := t.Sub(due)/s.repeat + 1
	return due.Add(n * s.repeat), true
}

func schedules(h *config.Hooks) []schedule {
	var out []schedule
	add := func(f config.Filter) {
		if !f.LeftOpen() || f.After <= 0 {
			return
		}
		for i := range out {
			if out[i].after == f.After && out[i].repeat == f.Repeat {
				out[i].filters = append(out[i].filters, f)
				return
			}
		}
		out = append(out, schedule{after: f.After, repeat: f.Repeat, filters: []config.Filter{f}})
	}
	for _, x := range h.Exec {
		add(x.Filter)
	}
	for _, w := range h.Webhooks {
		add(w.Filter)
	}
	return out
}

type openZone struct {
	name       string
	since      time.Time
	sinceKnown bool
	// checked is the time up to which schedules have been handled.
	checked time.Time
}

// Run follows events from sub until ctx is done or sub closes.
func (l *LeftOpen) Run(ctx context.Context, sub *eventbus.Subscription) error {
	open := map[int]*openZone{}
	linkUp := false
	var resume time.Time // when firing may start after the link came up
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()

	for {
		reloaded := false
		select {
		case <-ctx.Done():
			return nil
		case e, ok := <-sub.C:
			if !ok {
				return nil
			}
			if e.LeftOpen != nil {
				continue // ours
			}
			if e.Link != nil {
				linkUp = e.Link.Up
				if linkUp {
					resume = e.Time.Add(LinkSettle)
				}
			}
			for _, c := range e.Changes {
				zc, ok := c.(panel.ZoneChange)
				if !ok {
					continue
				}
				l.zoneChanged(open, zc, e.Time)
			}
		case <-l.reload:
			reloaded = true
		case <-timer.C:
		}

		now := time.Now()
		scheds := schedules(l.hooks.Load())
		active := linkUp && !now.Before(resume)
		if active && reloaded {
			// Times of the new schedules that have already passed don't
			// fire. (The old schedules' times up to now have fired.)
			for _, z := range open {
				z.checked = now
			}
		}
		if active {
			l.fire(open, scheds, now)
		}

		// Sleep until the next time anything is due.
		var wake time.Time
		earliest := func(t time.Time) {
			if wake.IsZero() || t.Before(wake) {
				wake = t
			}
		}
		if linkUp && !active {
			earliest(resume)
		}
		if active {
			for n, z := range open {
				for _, s := range scheds {
					if t, ok := s.next(z.since, z.checked); ok && s.wants(n) {
						earliest(t)
					}
				}
			}
		}
		timer.Stop()
		if !wake.IsZero() {
			timer.Reset(max(time.Until(wake), 0))
		}
	}
}

func (l *LeftOpen) zoneChanged(open map[int]*openZone, c panel.ZoneChange, t time.Time) {
	n := c.New.Number
	if !c.New.Open {
		delete(open, n)
		return
	}
	if z := open[n]; z != nil {
		z.name = c.New.Name // a rename
		return
	}
	z := &openZone{name: c.New.Name, since: c.New.Changed, sinceKnown: !c.New.Changed.IsZero(), checked: t}
	if !z.sinceKnown {
		z.since = t
	}
	open[n] = z
}

// fire publishes an event for each zone and schedule with a time in
// (checked, now]. Several passed times (after a long disconnect) fire
// once.
func (l *LeftOpen) fire(open map[int]*openZone, scheds []schedule, now time.Time) {
	for n, z := range open {
		for _, s := range scheds {
			t, ok := s.next(z.since, z.checked)
			if !ok || t.After(now) || !s.wants(n) {
				continue
			}
			e := eventbus.Event{
				Time: now, Zone: n, ZoneName: z.name,
				LeftOpen: &eventbus.LeftOpen{Since: z.since, SinceKnown: z.sinceKnown, After: s.after, Repeat: s.repeat},
			}
			l.log.Info("zone left open", zap.Int("zone", n), zap.String("zone_name", z.name),
				zap.Duration("open_for", now.Sub(z.since).Round(time.Second)), zap.Duration("after", s.after),
				zap.Bool("since_known", z.sinceKnown))
			l.publish(e)
		}
		z.checked = now
	}
}

package panel

import (
	"maps"
	"time"
)

// History is the part of the state that the IT-100 can't report again: when
// each zone and partition last changed, and who last armed or disarmed a
// partition. The status report after a connect says whether a zone is open,
// not since when.
//
// A program that restarts can keep it: save [Panel.History] (it marshals to
// JSON) and pass it to [WithHistory] on the next start.
type History struct {
	Zones      map[int]ZoneHistory      `json:"zones,omitempty"`
	Partitions map[int]PartitionHistory `json:"partitions,omitempty"`
}

// ZoneHistory is what History keeps for a zone.
type ZoneHistory struct {
	Open    bool      `json:"open"`
	Changed time.Time `json:"changed"`
}

// PartitionHistory is what History keeps for a partition.
type PartitionHistory struct {
	Armed    bool      `json:"armed"`
	Changed  time.Time `json:"changed,omitzero"`
	LastUser int       `json:"last_user,omitempty"`
}

// WithHistory restores a History saved by an earlier Panel. Each entry is
// used at the panel's first report of that zone or partition, and only if
// the reported state matches the saved one: a zone saved as closed that is
// now open changed while nobody was watching, at a time no one knows, so
// its Changed stays zero.
//
// A zone that opened and closed again while the program was down looks
// unchanged, so it keeps the older time. The IT-100 doesn't buffer events,
// so nothing can tell.
func WithHistory(h History) Option {
	return func(p *Panel) {
		p.restoreZones = maps.Clone(h.Zones)
		p.restoreParts = maps.Clone(h.Partitions)
	}
}

// History returns the state worth saving across restarts: zones and
// partitions with a known change time or last user. Entries restored by
// WithHistory but not yet matched by a report are kept, so saving before
// the first status report loses nothing.
func (p *Panel) History() History {
	p.mu.RLock()
	defer p.mu.RUnlock()
	h := History{Zones: map[int]ZoneHistory{}, Partitions: map[int]PartitionHistory{}}
	maps.Copy(h.Zones, p.restoreZones)
	maps.Copy(h.Partitions, p.restoreParts)
	for _, z := range p.zones {
		if z.Seen && !z.Changed.IsZero() {
			h.Zones[z.Number] = ZoneHistory{Open: z.Open, Changed: z.Changed}
		}
	}
	for i, pt := range p.parts {
		if pt.Present && p.armedKnown[i] && (!pt.Changed.IsZero() || pt.LastUser != 0) {
			h.Partitions[pt.Number] = PartitionHistory{Armed: pt.Armed, Changed: pt.Changed, LastUser: pt.LastUser}
		}
	}
	return h
}

// restoreZone runs at the first report of zone z, before z is updated.
func (p *Panel) restoreZone(z *Zone, open bool) {
	h, ok := p.restoreZones[z.Number]
	if !ok {
		return
	}
	delete(p.restoreZones, z.Number)
	if h.Open == open {
		z.Changed = h.Changed
	}
}

// restorePartition runs at the first report of whether pt is armed, before
// pt is updated. It reports whether it set pt.Changed.
func (p *Panel) restorePartition(pt *Partition, armed bool) bool {
	h, ok := p.restoreParts[pt.Number]
	if !ok {
		return false
	}
	delete(p.restoreParts, pt.Number)
	if h.Armed != armed {
		return false
	}
	pt.Changed = h.Changed
	if pt.LastUser == 0 {
		pt.LastUser = h.LastUser
	}
	return true
}

package panel_test

import (
	"context"
	"fmt"

	"github.com/adamroach/go-dsc/it100"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/panel"
	"github.com/adamroach/go-dsc/protocol"
)

// Example wires a Panel to an it100.Client. A simulated IT-100 stands in for
// a real one.
func Example() {
	sim := it100test.New()
	p := panel.New(panel.WithNames(panel.Names{
		Zones:      map[int]string{3: "Back Door"},
		Partitions: map[int]string{1: "House"},
	}))

	statusDone := make(chan struct{})
	opened := make(chan panel.Zone, 1)
	c := it100.New(sim)
	c.OnMessage(func(m protocol.Message) {
		for _, ch := range p.Apply(m) {
			zc, ok := ch.(panel.ZoneChange)
			switch {
			case !ok:
			case !zc.Old.Seen && zc.New.Number == panel.MaxZones:
				// The status report ends with zone 64.
				close(statusDone)
			case zc.Old.Seen && zc.New.Open:
				opened <- zc.New
			}
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	<-statusDone

	sim.OpenZone(3)
	z := <-opened
	fmt.Println(z.Name, "opened")

	for z := range p.Snapshot().OpenZones() {
		fmt.Println("open:", z.Number, z.Name)
	}
	// Output:
	// Back Door opened
	// open: 3 Back Door
}

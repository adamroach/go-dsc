package it100_test

import (
	"context"
	"fmt"

	"github.com/adamroach/go-dsc/it100"
	"github.com/adamroach/go-dsc/it100/it100test"
	"github.com/adamroach/go-dsc/protocol"
)

func Example() {
	// In production, dial a real port:
	//   d := transport.Serial{Device: "/dev/ttyUSB0"}
	// Here, a simulated IT-100 stands in.
	sim := it100test.New()

	connected := make(chan struct{})
	armed := make(chan protocol.PartitionArmed, 1)
	c := it100.New(sim,
		it100.WithConnStateHandler(func(up bool, _ error) {
			if up {
				close(connected)
			}
		}))
	c.OnMessage(func(m protocol.Message) {
		if m, ok := m.(protocol.PartitionArmed); ok {
			armed <- m
		}
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Run(ctx)
	<-connected

	if err := c.ArmStay(ctx, 1); err != nil {
		fmt.Println("arming:", err)
		return
	}
	m := <-armed
	fmt.Printf("partition %d armed (%v)\n", m.Partition, m.Mode)
	// Output: partition 1 armed (stay)
}

package protocol_test

import (
	"fmt"

	"github.com/adamroach/go-dsc/protocol"
)

func ExampleEncode() {
	frame, err := protocol.Encode(protocol.PartitionArmAway{Partition: 1})
	if err != nil {
		panic(err)
	}
	fmt.Printf("%q\n", frame)
	// Output: "0301C4\r\n"
}

func ExampleDecode() {
	msg, err := protocol.Decode([]byte("60900130\r\n"))
	if err != nil {
		panic(err)
	}
	switch m := msg.(type) {
	case protocol.ZoneOpen:
		fmt.Println("zone", m.Zone, "opened")
	case protocol.ZoneRestored:
		fmt.Println("zone", m.Zone, "closed")
	}
	// Output: zone 1 opened
}

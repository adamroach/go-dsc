// Package protocol encodes and decodes the serial protocol of the DSC IT-100
// integration module for PowerSeries alarm panels.
//
// Every message travels as one line of ASCII:
//
//	CCC<data>KK\r\n
//
// CCC is a 3-digit decimal command code, <data> is zero or more characters
// whose layout depends on the code, and KK is a checksum: the low 8 bits of
// the sum of the bytes of CCC<data>, written as two uppercase hex digits.
// Codes below 500 go from the application to the IT-100; 500 and above come
// from the IT-100.
//
// Each known code has its own message type, such as [ZoneOpen] or
// [PartitionArmAway], generated from the table in messages.spec. A code the
// table doesn't know decodes to [Raw].
//
// The package does no I/O. Read lines from the IT-100 with any line reader
// (bufio.Scanner works) and hand them to [Decode]; write the output of
// [Encode] to the port.
package protocol

//go:generate go run ../internal/cmd/protocolgen -spec messages.spec -out messages_gen.go

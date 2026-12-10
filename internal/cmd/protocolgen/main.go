// Command protocolgen generates protocol/messages_gen.go from
// protocol/messages.spec. It is run by `go generate ./protocol`.
package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/adamroach/go-dsc/internal/protocolgen"
)

func main() {
	spec := flag.String("spec", "messages.spec", "spec table to read")
	out := flag.String("out", "messages_gen.go", "Go file to write")
	flag.Parse()

	if err := run(*spec, *out); err != nil {
		fmt.Fprintln(os.Stderr, "protocolgen:", err)
		os.Exit(1)
	}
}

func run(spec, out string) error {
	f, err := os.Open(spec)
	if err != nil {
		return err
	}
	defer f.Close()

	msgs, err := protocolgen.Parse(f)
	if err != nil {
		return fmt.Errorf("%s: %w", spec, err)
	}
	src, err := protocolgen.Generate(msgs)
	if err != nil {
		return err
	}
	return os.WriteFile(out, src, 0o644)
}
